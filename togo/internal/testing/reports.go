package testing

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CaseStatus is how a test case of a junit-XML report ended.
type CaseStatus int

const (
	CasePassed CaseStatus = iota
	CaseFailed
	// CaseIgnored is a disabled test (@Disabled): it never ran.
	CaseIgnored
	// CaseSkipped is an aborted test: it ran and an assumption failed.
	CaseSkipped
)

// CaseResult is one test case of a junit-XML report.
type CaseResult struct {
	// Class is the test class, with `$` before a nested class's name.
	Class string
	// Name is the launcher's legacy reporting name: "method()",
	// "method(int)[2]" for an invocation of a parameterized test.
	Name string
	// DisplayName is JUnit's display name of the test: its @DisplayName, an
	// invocation's "[2] 2", else the same as Name. "" when the testcase has
	// no display-name line.
	DisplayName string
	Status      CaseStatus
	// Message is the failure's or error's message, the reason a test was
	// disabled, or the first line of the exception that aborted it.
	Message string
}

type junitSuite struct {
	Cases []struct {
		Name    string        `xml:"name,attr"`
		Class   string        `xml:"classname,attr"`
		Failure *junitProblem `xml:"failure"`
		Error   *junitProblem `xml:"error"`
		Skipped *junitProblem `xml:"skipped"`
		// SystemOut's first element holds the launcher's "unique-id: ..."
		// and "display-name: ..." lines; with output capture on, more
		// elements follow with what the test printed.
		SystemOut []string `xml:"system-out"`
	} `xml:"testcase"`
}

// displayName is the display-name line of a testcase's first <system-out>,
// the launcher's own: a later one holds the test's output, which may print
// such a line too.
func displayName(systemOut []string) string {
	if len(systemOut) == 0 {
		return ""
	}
	for line := range strings.Lines(systemOut[0]) {
		if name, ok := strings.CutPrefix(line, "display-name: "); ok {
			return strings.TrimRight(name, "\r\n")
		}
	}
	return ""
}

type junitProblem struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// summary is the problem's message attribute, else the first line of its text.
func (p *junitProblem) summary() string {
	if p.Message != "" {
		return p.Message
	}
	first, _, _ := strings.Cut(strings.TrimSpace(p.Text), "\n")
	return strings.TrimSpace(first)
}

// ReadReports reads the test cases of the junit-XML reports (TEST-*.xml) the
// Console Launcher's --reports-dir wrote into dir, one file per engine, in
// file and then document order. The legacy format writes <skipped> for a
// disabled test (with the reason) and for an aborted one (with the stack trace
// of the exception), so a <skipped> whose text has a stack frame is an
// aborted test. A report that cannot be read is an error; the cases of the
// others are still returned. A missing dir holds no reports.
func ReadReports(dir string) ([]CaseResult, error) {
	files, _ := filepath.Glob(filepath.Join(dir, "TEST-*.xml"))
	var cases []CaseResult
	var errs []error
	for _, file := range files {
		data, err := os.ReadFile(file)
		var suite junitSuite
		if err == nil {
			err = xml.Unmarshal(data, &suite)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(file), err))
			continue
		}
		for _, c := range suite.Cases {
			result := CaseResult{Class: c.Class, Name: c.Name, DisplayName: displayName(c.SystemOut)}
			switch {
			case c.Failure != nil:
				result.Status, result.Message = CaseFailed, c.Failure.summary()
			case c.Error != nil:
				result.Status, result.Message = CaseFailed, c.Error.summary()
			case c.Skipped != nil && strings.Contains(c.Skipped.Text, "\n\tat "):
				result.Status, result.Message = CaseSkipped, c.Skipped.summary()
			case c.Skipped != nil:
				result.Status, result.Message = CaseIgnored, c.Skipped.summary()
			}
			cases = append(cases, result)
		}
	}
	return cases, errors.Join(errs...)
}
