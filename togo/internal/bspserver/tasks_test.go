package bspserver

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// taskNote is a build/taskStart or build/taskFinish notification.
type taskNote struct {
	Method string
	TaskID struct {
		ID      string   `json:"id"`
		Parents []string `json:"parents"`
	} `json:"taskId"`
	OriginID  string          `json:"originId"`
	EventTime int64           `json:"eventTime"`
	Status    int             `json:"status"`
	DataKind  string          `json:"dataKind"`
	Data      json.RawMessage `json:"data"`
}

// taskNotes are the task notifications among notes, in order. Every task
// that starts finishes, after its children, and ids are not reused.
func taskNotes(t *testing.T, notes []msg) []taskNote {
	t.Helper()
	var tasks []taskNote
	open := map[string]bool{}
	seen := map[string]bool{}
	for _, n := range notes {
		if n.Method != "build/taskStart" && n.Method != "build/taskFinish" && n.Method != "build/taskProgress" {
			continue
		}
		task := taskNote{Method: n.Method}
		if err := json.Unmarshal(n.Params, &task); err != nil {
			t.Fatal(err)
		}
		if task.EventTime == 0 {
			t.Errorf("%s without eventTime: %s", n.Method, n.Params)
		}
		id := task.TaskID.ID
		switch n.Method {
		case "build/taskStart":
			if seen[id] {
				t.Errorf("task id %q started twice", id)
			}
			for _, parent := range task.TaskID.Parents {
				if !open[parent] {
					t.Errorf("task %q starts under %q, which is not running", id, parent)
				}
			}
			seen[id], open[id] = true, true
		case "build/taskFinish":
			if !open[id] {
				t.Errorf("task %q finishes without running", id)
			}
			delete(open, id)
		}
		tasks = append(tasks, task)
	}
	for id := range open {
		t.Errorf("task %q never finishes", id)
	}
	return tasks
}

type compileReport struct {
	Target   targetID `json:"target"`
	Errors   int      `json:"errors"`
	Warnings int      `json:"warnings"`
	Time     *int64   `json:"time"`
}

// compileTasks are the compile tasks of notes as "<target> <status>
// <errors>" (the target's name), checking that each task's start names the
// target its report does.
func compileTasks(t *testing.T, dir string, notes []msg) []string {
	t.Helper()
	started := map[string]targetID{}
	var got []string
	for _, task := range taskNotes(t, notes) {
		switch {
		case task.Method == "build/taskStart" && task.DataKind == "compile-task":
			var data struct {
				Target targetID `json:"target"`
			}
			_ = json.Unmarshal(task.Data, &data)
			started[task.TaskID.ID] = data.Target
		case task.Method == "build/taskFinish" && task.DataKind == "compile-report":
			var report compileReport
			_ = json.Unmarshal(task.Data, &report)
			if report.Target != started[task.TaskID.ID] || report.Time == nil || *report.Time < 0 || task.OriginID != "o" {
				t.Errorf("compile report %s for the task of %v (origin %q)", task.Data, started[task.TaskID.ID], task.OriginID)
			}
			name := map[targetID]string{{URI: pathToURI(dir) + "?id=main"}: "main", {URI: pathToURI(dir) + "?id=test"}: "test"}[report.Target]
			got = append(got, name+" "+string(rune('0'+task.Status))+" "+string(rune('0'+report.Errors)))
		}
	}
	return got
}

// buildTarget/compile wraps each target's compile in a compile-task with a
// compile-report (#52), even when there is nothing to compile.
func TestCompileTaskWithoutSources(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	_, notes := c.call("buildTarget/compile", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}, "originId": "o"})
	if got := compileTasks(t, dir, notes); !slices.Equal(got, []string{"main 1 0"}) {
		t.Errorf("compile tasks %q", got)
	}
}

// A failing main compile reports its errors and builds no test target; a
// fixed one compiles main, then test, each in its own task.
func TestCompileTasks(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M { int x = \"s\"; int y = zz; }")
	write(t, filepath.Join(dir, "src/test/java/app/MTest.java"), "package app; class MTest { M m; }")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	both := map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}, {URI: pathToURI(dir) + "?id=test"}}, "originId": "o"}
	_, notes := c.call("buildTarget/compile", both)
	if got := compileTasks(t, dir, notes); !slices.Equal(got, []string{"main 2 2"}) {
		t.Errorf("failing compile: tasks %q", got)
	}
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M {}")
	_, notes = c.call("buildTarget/compile", both)
	if got := compileTasks(t, dir, notes); !slices.Equal(got, []string{"main 1 0", "test 1 0"}) {
		t.Errorf("compile: tasks %q", got)
	}
}

// A compile that succeeds with javac warnings reports how many in its
// compile-report and publishes them, for main and for test.
func TestCompileReportsWarnings(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{"compilerOptions": {"javacOptions": ["-Xlint:rawtypes"]}}`)
	main := filepath.Join(dir, "src/main/java/app/M.java")
	write(t, main, "package app;\nimport java.util.*;\npublic class M {\n  List a;\n  List b;\n}\n")
	test := filepath.Join(dir, "src/test/java/app/MTest.java")
	write(t, test, "package app;\nimport java.util.*;\nclass MTest { List c; }\n")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	_, notes := c.call("buildTarget/compile", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=test"}}, "originId": "o"})
	if got := compileTasks(t, dir, notes); !slices.Equal(got, []string{"main 1 0", "test 1 0"}) {
		t.Errorf("compile tasks %q", got)
	}
	var warnings []int
	for _, task := range taskNotes(t, notes) {
		if task.DataKind == "compile-report" {
			var report compileReport
			_ = json.Unmarshal(task.Data, &report)
			warnings = append(warnings, report.Warnings)
		}
	}
	if !slices.Equal(warnings, []int{2, 1}) {
		t.Errorf("compile-report warnings %v, want [2 1]", warnings)
	}
	published := map[string][]int{}
	for _, n := range notes {
		if n.Method != "build/publishDiagnostics" {
			continue
		}
		var d struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Diagnostics []struct {
				Severity int `json:"severity"`
			} `json:"diagnostics"`
		}
		_ = json.Unmarshal(n.Params, &d)
		for _, diag := range d.Diagnostics {
			published[d.TextDocument.URI] = append(published[d.TextDocument.URI], diag.Severity)
		}
	}
	if got := published[pathToURI(main)]; !slices.Equal(got, []int{2, 2}) {
		t.Errorf("published for M.java: severities %v, want two warnings", got)
	}
	if got := published[pathToURI(test)]; !slices.Equal(got, []int{2}) {
		t.Errorf("published for MTest.java: severities %v, want one warning", got)
	}
}

// The compile-report counts every warning javac found: its unlocated ones
// (-Xlint:path) and, past the 100 it prints, the total it names.
func TestCompileReportCountsAllWarnings(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{"compilerOptions": {"javacOptions": ["-Xlint:rawtypes", "-Xlint:path", "-processorpath", "/nonexistent/p.jar"]}}`)
	source := "package app;\nimport java.util.*;\npublic class M {\n"
	for i := range 150 {
		source += fmt.Sprintf("  List f%d;\n", i)
	}
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), source+"}\n")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	_, notes := c.call("buildTarget/compile", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}, "originId": "o"})
	var warnings []int
	for _, task := range taskNotes(t, notes) {
		if task.DataKind == "compile-report" {
			var report compileReport
			_ = json.Unmarshal(task.Data, &report)
			warnings = append(warnings, report.Warnings)
		}
	}
	if !slices.Equal(warnings, []int{151}) {
		t.Errorf("compile-report warnings %v, want [151]", warnings)
	}
}

// With -Werror a warning fails the test compile: its task ends with an error
// and buildTarget/compile answers StatusCode 2.
func TestCompileWerrorFailsTheTestCompile(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{"compilerOptions": {"javacOptions": ["-Xlint:rawtypes", "-Werror"]}}`)
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app;\npublic class M {}\n")
	write(t, filepath.Join(dir, "src/test/java/app/MTest.java"), "package app;\nimport java.util.*;\nclass MTest { List c; }\n")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	res, notes := c.call("buildTarget/compile", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=test"}}, "originId": "o"})
	var r struct {
		StatusCode int `json:"statusCode"`
	}
	_ = json.Unmarshal(res, &r)
	if got := compileTasks(t, dir, notes); r.StatusCode != statusError || !slices.Equal(got, []string{"main 1 0", "test 2 1"}) {
		t.Errorf("status %d, compile tasks %q, want 2 and [main 1 0, test 2 1]", r.StatusCode, got)
	}
}

type testFinish struct {
	DisplayName string `json:"displayName"`
	Message     string `json:"message"`
	Status      int    `json:"status"`
	Location    *struct {
		URI   string `json:"uri"`
		Range struct {
			Start struct {
				Line int `json:"line"`
			} `json:"start"`
		} `json:"range"`
	} `json:"location"`
}

// buildTarget/test reports the run as a test-task (#52): a test-start and
// test-finish per class and per test case below it, read from the launcher's
// junit-XML reports, and a closing test-report with the counts. A failing, a
// disabled and an aborted test end with their own status, the passing one
// with passed. A class fails with a failing test, is ignored when all its
// tests are and skipped when none of them ran, else passes. A test shows its
// display name, after the method for an invocation, also with output capture
// on and a test that prints a line like the launcher's own.
func TestTestTasks(t *testing.T) {
	dir := junitProject(t)
	write(t, filepath.Join(dir, "cappu.json"), `{"testOptions": {"jvmArgs": ["-Djunit.platform.output.capture.stdout=true"]}}`)
	write(t, filepath.Join(dir, "src/test/java/p/ReportTest.java"), `package p;
import org.junit.jupiter.api.*;
class ReportTest {
  @Test void passes() { System.out.println("display-name: impostor"); }

  @Test void fails() { Assertions.assertEquals(1, 2, "nope"); }
  @Disabled("not today") @Test void disabled() {}
  @Test void aborted() { Assumptions.assumeTrue(false, "assume fail"); }
  @Test @DisplayName("pretty name") void named() {}
  @org.junit.jupiter.params.ParameterizedTest @org.junit.jupiter.params.provider.ValueSource(ints = {7}) void sized(int n) {}
}
`)
	write(t, filepath.Join(dir, "src/test/java/p/OffTest.java"), `package p;
import org.junit.jupiter.api.*;
@Disabled("whole class off") class OffTest {
  @Test void x() {}
}
`)
	write(t, filepath.Join(dir, "src/test/java/p/NotRunTest.java"), `package p;
import org.junit.jupiter.api.*;
class NotRunTest {
  @Disabled("off") @Test void off() {}
  @Test void assumed() { Assumptions.assumeTrue(false, "nah"); }
}
`)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	test := targetID{URI: pathToURI(dir) + "?id=test"}
	res, notes := c.call("buildTarget/test", map[string]any{"targets": []targetID{test}, "originId": "o",
		"dataKind": "scala-test", "data": map[string]any{"testClasses": []map[string]any{{"target": test, "classes": []string{"p.ReportTest", "p.OffTest", "p.NotRunTest"}}}}})
	var r struct {
		StatusCode int `json:"statusCode"`
	}
	_ = json.Unmarshal(res, &r)
	if r.StatusCode != statusError {
		t.Errorf("status %d, want %d (a test fails)", r.StatusCode, statusError)
	}
	if got := compileTasks(t, dir, notes); !slices.Equal(got, []string{"main 1 0", "test 1 0"}) {
		t.Errorf("compile tasks %q", got)
	}

	file := func(class string) string { return pathToURI(filepath.Join(dir, "src/test/java/p", class+".java")) }
	var root string
	classes := map[string]bool{}
	var report map[string]any
	finished := map[string]testFinish{}
	for _, task := range taskNotes(t, notes) {
		switch task.DataKind {
		case "test-task":
			var data struct {
				Target targetID `json:"target"`
			}
			_ = json.Unmarshal(task.Data, &data)
			if root != "" || data.Target != test || task.OriginID != "o" || len(task.TaskID.Parents) != 0 {
				t.Errorf("test-task %+v", task)
			}
			root = task.TaskID.ID
		case "test-start":
			var data testFinish
			_ = json.Unmarshal(task.Data, &data)
			if strings.HasPrefix(data.DisplayName, "p.") {
				if !slices.Equal(task.TaskID.Parents, []string{root}) {
					t.Errorf("class task parents %v, want [%s]", task.TaskID.Parents, root)
				}
				classes[task.TaskID.ID] = true
			} else if len(task.TaskID.Parents) != 1 || !classes[task.TaskID.Parents[0]] {
				t.Errorf("test %s parents %v, want its class", data.DisplayName, task.TaskID.Parents)
			}
		case "test-finish":
			var data testFinish
			_ = json.Unmarshal(task.Data, &data)
			wantTask := statusOK
			if data.Status == 2 {
				wantTask = statusError
			}
			if task.Status != wantTask {
				t.Errorf("%s: task status %d with test status %d", data.DisplayName, task.Status, data.Status)
			}
			finished[data.DisplayName] = data
		case "test-report":
			if task.TaskID.ID != root || task.Status != statusError {
				t.Errorf("test-report finishes task %s with status %d", task.TaskID.ID, task.Status)
			}
			_ = json.Unmarshal(task.Data, &report)
		}
	}
	want := map[string]struct {
		class   string
		status  int
		message string
		line    int
	}{
		"p.ReportTest":     {"ReportTest", 2, "", 2},
		"passes()":         {"ReportTest", 1, "", 3},
		"fails()":          {"ReportTest", 2, "nope ==> expected: <1> but was: <2>", 5},
		"disabled()":       {"ReportTest", 3, "not today", 6},
		"aborted()":        {"ReportTest", 5, "org.opentest4j.TestAbortedException: Assumption failed: assume fail", 7},
		"pretty name":      {"ReportTest", 1, "", 8},
		"sized(int) [1] 7": {"ReportTest", 1, "", 9},
		"p.OffTest":        {"OffTest", 3, "", 2},
		"x()":              {"OffTest", 3, "parent was skipped: whole class off", 3},
		"p.NotRunTest":     {"NotRunTest", 5, "", 2},
		"off()":            {"NotRunTest", 3, "off", 3},
		"assumed()":        {"NotRunTest", 5, "org.opentest4j.TestAbortedException: Assumption failed: nah", 4},
	}
	for name, w := range want {
		got, ok := finished[name]
		if !ok {
			t.Errorf("no test-finish for %s", name)
			continue
		}
		if got.Status != w.status || got.Message != w.message || got.Location == nil || got.Location.URI != file(w.class) || got.Location.Range.Start.Line != w.line {
			t.Errorf("%s: %+v (location %+v), want status %d, message %q, line %d", name, got, got.Location, w.status, w.message, w.line)
		}
	}
	if len(finished) != len(want) {
		t.Errorf("test-finish for %d tasks, want %d", len(finished), len(want))
	}
	for key, n := range map[string]float64{"passed": 3, "failed": 1, "ignored": 3, "cancelled": 0, "skipped": 2} {
		if report[key] != n {
			t.Errorf("test-report %s = %v, want %v (%v)", key, report[key], n, report)
		}
	}
	if _, ok := report["time"].(float64); !ok {
		t.Errorf("test-report without time: %v", report)
	}
	if target, _ := report["target"].(map[string]any); target["uri"] != test.URI {
		t.Errorf("test-report target %v", report["target"])
	}
}

// With outputFormat "junit" the run's reports land in the configured
// reportsDir, and the test-report counts them only: the TEST-*.xml of an
// earlier run there are removed first.
func TestTestTasksUseTheConfiguredReportsDir(t *testing.T) {
	dir := junitProject(t)
	write(t, filepath.Join(dir, "cappu.json"), `{"testOptions": {"outputFormat": "junit", "reportsDir": "out/reports"}}`)
	reports := filepath.Join(dir, "out/reports")
	write(t, filepath.Join(reports, "TEST-old-engine.xml"), `<testsuite><testcase name="gone()" classname="p.GoneTest"/></testsuite>`)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	test := targetID{URI: pathToURI(dir) + "?id=test"}
	_, notes := c.call("buildTarget/test", map[string]any{"targets": []targetID{test},
		"dataKind": "scala-test", "data": map[string]any{"testClasses": []map[string]any{{"target": test, "classes": []string{"p.BTest"}}}}})
	var started []string
	var report map[string]any
	for _, task := range taskNotes(t, notes) {
		var data testFinish
		_ = json.Unmarshal(task.Data, &data)
		switch task.DataKind {
		case "test-start":
			started = append(started, data.DisplayName)
		case "test-report":
			_ = json.Unmarshal(task.Data, &report)
		}
	}
	if !slices.Equal(started, []string{"p.BTest", "one()"}) {
		t.Errorf("test-start for %q, want p.BTest and one()", started)
	}
	if report["passed"] != 1.0 {
		t.Errorf("test-report %v, want one passed", report)
	}
	if _, err := os.Stat(filepath.Join(reports, "TEST-old-engine.xml")); !os.IsNotExist(err) {
		t.Errorf("the old report stayed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(reports, "TEST-junit-jupiter.xml")); err != nil {
		t.Errorf("the run's report is not in the reportsDir: %v", err)
	}
}

// A cancelled test run ends its test-task with StatusCode 3 and no report:
// the launcher is killed before it writes one (#52). The test signals it
// runs, then blocks.
func TestTestCancelEndsTheTestTask(t *testing.T) {
	dir := junitProject(t)
	marker := filepath.Join(t.TempDir(), "running")
	t.Setenv("CAPPU_TEST_MARKER", marker)
	write(t, filepath.Join(dir, "src/test/java/p/BlockTest.java"), `package p;
import java.nio.file.*;
import org.junit.jupiter.api.*;
class BlockTest {
  @Test void blocks() throws Exception {
    Files.writeString(Path.of(System.getenv("CAPPU_TEST_MARKER")), "running");
    Thread.sleep(600_000);
  }
}
`)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	c.send(map[string]any{"jsonrpc": "2.0", "id": 9, "method": "buildTarget/test", "params": map[string]any{
		"targets": []targetID{{URI: pathToURI(dir) + "?id=test"}}, "originId": "o"}})
	before := c.awaitFile(marker)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": 9}})
	res, notes := c.response("9")
	notes = append(before, notes...)
	var r struct {
		StatusCode int `json:"statusCode"`
	}
	_ = json.Unmarshal(res.Result, &r)
	if r.StatusCode != statusCancelled {
		t.Fatalf("cancelled test run: %s", res.Result)
	}
	var root string
	var last taskNote
	for _, task := range taskNotes(t, notes) {
		switch task.DataKind {
		case "test-task":
			root = task.TaskID.ID
		case "test-start", "test-finish", "test-report":
			t.Errorf("a cancelled run reported %s: %s", task.DataKind, task.Data)
		}
		last = task
	}
	if root == "" || last.Method != "build/taskFinish" || last.TaskID.ID != root || last.Status != statusCancelled || last.DataKind != "" {
		t.Errorf("last task notification %+v, want the test-task finishing cancelled", last)
	}
}
