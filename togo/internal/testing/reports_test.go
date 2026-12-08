package testing

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// What the Console Launcher's legacy junit-XML report (1.12) writes for a
// passing, a failing, an erroring, a disabled and an aborted test, a
// parameterized invocation and a test with a @DisplayName, abridged. The
// display name is a line of each testcase's first <system-out>; with output
// capture on (junit.platform.output.capture.stdout) more of them follow with
// what the test printed, which may look like one.
const jupiterReport = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="JUnit Jupiter" tests="8" skipped="2" failures="1" errors="1" time="0.051">
<properties>
<property name="file.encoding" value="UTF-8"/>
</properties>
<testcase name="aborted()" classname="p.ProbeTest" time="0.002">
<skipped><![CDATA[org.opentest4j.TestAbortedException: Assumption failed: assume fail
	at org.junit.jupiter.api.Assumptions.throwAssumptionFailed(Assumptions.java:321)
	at p.ProbeTest.aborted(ProbeTest.java:10)
]]></skipped>
<system-out><![CDATA[
unique-id: [engine:junit-jupiter]/[class:p.ProbeTest]/[method:aborted()]
display-name: aborted()
]]></system-out>
</testcase>
<testcase name="param(int)[2]" classname="p.ProbeTest" time="0">
<failure message="expected: &lt;true&gt; but was: &lt;false&gt;" type="org.opentest4j.AssertionFailedError"><![CDATA[org.opentest4j.AssertionFailedError: expected: <true> but was: <false>
	at p.ProbeTest.param(ProbeTest.java:12)
]]></failure>
<system-out><![CDATA[
unique-id: [engine:junit-jupiter]/[class:p.ProbeTest]/[test-template:param(int)]/[test-template-invocation:#2]
display-name: [2] 2
]]></system-out>
</testcase>
<testcase name="named()" classname="p.ProbeTest" time="0">
<system-out><![CDATA[
unique-id: [engine:junit-jupiter]/[class:p.ProbeTest]/[method:named()]
display-name: pretty name ✓ <x>
]]></system-out>
</testcase>
<testcase name="printsHello()" classname="p.ProbeTest" time="0.011">
<system-out><![CDATA[
unique-id: [engine:junit-jupiter]/[class:p.ProbeTest]/[method:printsHello()]
display-name: nice name
]]></system-out>
<system-out><![CDATA[

]]></system-out>
<system-out><![CDATA[
display-name: impostor

]]></system-out>
</testcase>
<testcase name="deep()" classname="p.ProbeTest$Inner" time="0"/>
<testcase name="disabled()" classname="p.ProbeTest" time="0">
<skipped><![CDATA[not today]]></skipped>
</testcase>
<testcase name="errors()" classname="p.ProbeTest" time="0.008">
<error message="boom" type="java.lang.IllegalStateException"><![CDATA[java.lang.IllegalStateException: boom
	at p.ProbeTest.errors(ProbeTest.java:8)
]]></error>
</testcase>
<testcase name="passes()" classname="p.ProbeTest" time="0"/>
</testsuite>
`

const vintageReport = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="JUnit Vintage" tests="1" skipped="0" failures="0" errors="0" time="0.001">
<testcase name="old" classname="p.OldTest" time="0"/>
</testsuite>
`

func TestReadReports(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"TEST-junit-jupiter.xml": jupiterReport,
		"TEST-junit-vintage.xml": vintageReport,
		"jacoco.exec":            "not a report",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadReports(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []CaseResult{
		{Class: "p.ProbeTest", Name: "aborted()", DisplayName: "aborted()", Status: CaseSkipped, Message: "org.opentest4j.TestAbortedException: Assumption failed: assume fail"},
		{Class: "p.ProbeTest", Name: "param(int)[2]", DisplayName: "[2] 2", Status: CaseFailed, Message: "expected: <true> but was: <false>"},
		{Class: "p.ProbeTest", Name: "named()", DisplayName: "pretty name ✓ <x>", Status: CasePassed},
		{Class: "p.ProbeTest", Name: "printsHello()", DisplayName: "nice name", Status: CasePassed},
		{Class: "p.ProbeTest$Inner", Name: "deep()", Status: CasePassed},
		{Class: "p.ProbeTest", Name: "disabled()", Status: CaseIgnored, Message: "not today"},
		{Class: "p.ProbeTest", Name: "errors()", Status: CaseFailed, Message: "boom"},
		{Class: "p.ProbeTest", Name: "passes()", Status: CasePassed},
		{Class: "p.OldTest", Name: "old", Status: CasePassed},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadReports =\n%+v\nwant\n%+v", got, want)
	}
}

// A report that is not XML is an error; the reports read before it are kept.
// No directory is no reports.
func TestReadReportsErrors(t *testing.T) {
	if got, err := ReadReports(filepath.Join(t.TempDir(), "missing")); err != nil || len(got) != 0 {
		t.Errorf("missing dir: %v, %v", got, err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "TEST-a.xml"), []byte(vintageReport), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "TEST-b.xml"), []byte("<testsuite><testcase"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadReports(dir)
	if err == nil || len(got) != 1 || got[0].Name != "old" {
		t.Errorf("broken report: %v, %v", got, err)
	}
}
