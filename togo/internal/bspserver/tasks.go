package bspserver

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nikeee/cappu/internal/compile"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lsp"
	"github.com/nikeee/cappu/internal/testing"
)

// Structured build reports (nikeee/cappu#52): build/taskStart and
// build/taskFinish around each target's compile (compile-task,
// compile-report) and around a test run (test-task, test-report), with a
// test-start / test-finish task per test class and per test case below it. A
// cancelled task finishes with StatusCode 3 and no report.

// BSP TestStatus values.
const (
	testPassed  = 1
	testFailed  = 2
	testIgnored = 3
	testSkipped = 5
)

type taskID struct {
	ID      string   `json:"id"`
	Parents []string `json:"parents,omitempty"`
}

// newTask is a task id not used before in the session, below parent (if any).
func (s *Server) newTask(parent ...string) taskID {
	return taskID{ID: strconv.FormatUint(s.tasks.Add(1), 10), Parents: parent}
}

// taskStart sends build/taskStart; data is left out with an empty dataKind.
func (s *Server) taskStart(task taskID, originID, message, dataKind string, data any) {
	params := map[string]any{"taskId": task, "originId": originID, "eventTime": time.Now().UnixMilli(), "message": message}
	if dataKind != "" {
		params["dataKind"], params["data"] = dataKind, data
	}
	_ = s.conn.Notify("build/taskStart", params)
}

// taskFinish sends build/taskFinish; data is left out with an empty dataKind.
func (s *Server) taskFinish(task taskID, originID, message string, status int, dataKind string, data any) {
	params := map[string]any{"taskId": task, "originId": originID, "eventTime": time.Now().UnixMilli(), "message": message, "status": status}
	if dataKind != "" {
		params["dataKind"], params["data"] = dataKind, data
	}
	_ = s.conn.Notify("build/taskFinish", params)
}

// startCompile starts a target's compile-task; the returned func finishes it
// with a compile-report of the diagnostics, or, after a cancel, without one.
func (s *Server) startCompile(target, originID string, cancelled func() bool) func(ok bool, diags []compile.CompileDiagnostic) {
	task, started := s.newTask(), time.Now()
	s.taskStart(task, originID, "compiling "+target, "compile-task", map[string]any{"target": s.id(target)})
	return func(ok bool, diags []compile.CompileDiagnostic) {
		if cancelled() {
			s.taskFinish(task, originID, "compiling "+target+" cancelled", statusCancelled, "", nil)
			return
		}
		errors, warnings := 0, 0
		for _, d := range diags {
			if d.Severity == "error" {
				errors++
			} else {
				warnings++
			}
		}
		status := statusOK
		if !ok {
			status = statusError
		}
		s.taskFinish(task, originID, "compiled "+target, status, "compile-report", map[string]any{
			"target": s.id(target), "errors": errors, "warnings": warnings, "time": time.Since(started).Milliseconds(),
		})
	}
}

// reportTests sends a test-start and a test-finish for each class of the
// cases, sorted by name, with its cases below it, and returns the counts
// of a test-report. A class fails when one of its cases does, is ignored when
// all of them are, and skipped when none of them ran.
func (s *Server) reportTests(parent taskID, originID string, cases []testing.CaseResult) map[string]any {
	cases = slices.Clone(cases)
	slices.SortStableFunc(cases, func(a, b testing.CaseResult) int {
		return cmp.Or(cmp.Compare(a.Class, b.Class), cmp.Compare(a.Name, b.Name))
	})
	counts := map[testing.CaseStatus]int{}
	for len(cases) > 0 {
		class := cases[0].Class
		n := 1
		for n < len(cases) && cases[n].Class == class {
			n++
		}
		source := s.testSource(class)
		classTask := s.newTask(parent.ID)
		classStart := map[string]any{"displayName": class}
		classLocation := source.location("")
		if classLocation != nil {
			classStart["location"] = classLocation
		}
		s.taskStart(classTask, originID, "", "test-start", classStart)
		statuses := map[int]int{}
		for _, c := range cases[:n] {
			task := s.newTask(classTask.ID)
			name := caseName(c)
			start := map[string]any{"displayName": name}
			location := source.location(c.Name)
			if location != nil {
				start["location"] = location
			}
			s.taskStart(task, originID, "", "test-start", start)
			status, taskStatus := testStatus(c.Status), statusOK
			if status == testFailed {
				taskStatus = statusError
			}
			statuses[status]++
			finish := map[string]any{"displayName": name, "status": status}
			if c.Message != "" {
				finish["message"] = c.Message
			}
			if location != nil {
				finish["location"] = location
			}
			s.taskFinish(task, originID, "", taskStatus, "test-finish", finish)
			counts[c.Status]++
		}
		classStatus := testPassed
		switch {
		case statuses[testFailed] > 0:
			classStatus = testFailed
		case statuses[testIgnored] == n:
			classStatus = testIgnored
		case statuses[testIgnored]+statuses[testSkipped] == n:
			classStatus = testSkipped
		}
		classFinish := map[string]any{"displayName": class, "status": classStatus}
		if classLocation != nil {
			classFinish["location"] = classLocation
		}
		taskStatus := statusOK
		if classStatus == testFailed {
			taskStatus = statusError
		}
		s.taskFinish(classTask, originID, "", taskStatus, "test-finish", classFinish)
		cases = cases[n:]
	}
	return map[string]any{
		"passed": counts[testing.CasePassed], "failed": counts[testing.CaseFailed], "ignored": counts[testing.CaseIgnored],
		"cancelled": 0, "skipped": counts[testing.CaseSkipped],
	}
}

// caseName is how a case shows in the client: its display name, after its
// method for an invocation of a parameterized or dynamic test ("sized(int)
// [1] 7"), so the invocations of two methods stay apart; its legacy name
// without one.
func caseName(c testing.CaseResult) string {
	if c.DisplayName == "" {
		return c.Name
	}
	if method, _, invocation := strings.Cut(c.Name, ")["); invocation {
		return method + ") " + c.DisplayName
	}
	return c.DisplayName
}

func testStatus(status testing.CaseStatus) int {
	switch status {
	case testing.CaseFailed:
		return testFailed
	case testing.CaseIgnored:
		return testIgnored
	case testing.CaseSkipped:
		return testSkipped
	}
	return testPassed
}

// testSourceFile is the source of a test class, for the locations of its
// test-start / test-finish: the file of its top-level class in src/test/java
// and the line its own declaration starts on.
type testSourceFile struct {
	uri       string
	lines     []string
	classLine int
}

// testSource finds the source of a test class ("p.Outer$Inner"); its uri is
// "" when there is no such file.
func (s *Server) testSource(class string) testSourceFile {
	top, _, _ := strings.Cut(class, "$")
	file := filepath.Join(s.cfg.ResolvePath(config.DefaultTestSourcePath), filepath.FromSlash(strings.ReplaceAll(top, ".", "/"))+".java")
	text, err := os.ReadFile(file)
	if err != nil {
		return testSourceFile{}
	}
	source := testSourceFile{uri: pathToURI(file), lines: strings.Split(string(text), "\n")}
	simple := class[strings.LastIndexAny(class, ".$")+1:]
	declaration := regexp.MustCompile(`\b(class|interface|enum|record)\s+` + regexp.QuoteMeta(simple) + `\b`)
	for i, line := range source.lines {
		if declaration.MatchString(line) {
			source.classLine = i
			break
		}
	}
	return source
}

// location is where a test case ("method()", "method(int)[2]", or a JUnit 4
// name without parentheses) of the class is declared: the first line from
// the class's declaration on that names the method before a `(`, else the
// class's line. A text match like onTestClasses: an overload or a comment
// mentioning the method can be found first. Nil without a source file; the
// class itself for an empty name.
func (f testSourceFile) location(test string) map[string]any {
	if f.uri == "" {
		return nil
	}
	line := f.classLine
	if method, _, _ := strings.Cut(test, "("); method != "" {
		call := regexp.MustCompile(`\b` + regexp.QuoteMeta(method) + `\s*\(`)
		for i := f.classLine; i < len(f.lines); i++ {
			if call.MatchString(f.lines[i]) {
				line = i
				break
			}
		}
	}
	pos := lsp.Position{Line: line}
	return map[string]any{"uri": f.uri, "range": lsp.Range{Start: pos, End: pos}}
}
