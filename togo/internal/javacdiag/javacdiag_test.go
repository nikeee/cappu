package javacdiag

import (
	"slices"
	"strings"
	"testing"
)

// The column is the 1-based index of the caret javac prints two lines below
// the located line (#56): tabs count one each, CRLF output works, and a
// diagnostic whose second line after the header is no caret (a multi-line
// message, or no source line at all) has column 0, even when a caret follows
// further down.
func TestParseJavacDiagnosticsColumn(t *testing.T) {
	stderr := "" +
		// a tab and a space before the caret: column 3
		"src/A.java:3: error: cannot find symbol\n" +
		"\t zz();\n" +
		"\t ^\n" +
		"  symbol:   method zz()\n" +
		"  location: class A\n" +
		// CRLF line endings
		"src/A.java:5: warning: [rawtypes] found raw type: List\r\n" +
		"        List l;\r\n" +
		"        ^\r\n" +
		// a message spanning lines before the source: no column
		"src/B.java:7: error: incompatible types: inference variable T has incompatible bounds\n" +
		"    equality constraints: String\n" +
		"    lower bounds: Integer\n" +
		"        f(1);\n" +
		"         ^\n" +
		// no source line at all
		"src/C.java:1: error: class D is public, should be declared in a file named D.java\n" +
		"3 errors\n" +
		"1 warning\n"
	type location struct {
		severity, file string
		line, column   int
	}
	var got []location
	for _, d := range ParseJavacDiagnostics(stderr) {
		got = append(got, location{d.Severity, d.File, d.Line, d.Column})
	}
	want := []location{
		{"error", "src/A.java", 3, 3},
		{"warning", "src/A.java", 5, 9},
		{"error", "src/B.java", 7, 0},
		{"error", "src/C.java", 1, 0},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// A javac run that succeeded keeps its located warnings; the notes it prints
// unlocated are no error then.
func TestParseJavacWarnings(t *testing.T) {
	stderr := "" +
		"/p/M.java:3: warning: [rawtypes] found raw type: List\n" +
		"  List l;\n" +
		"  ^\n" +
		"  missing type arguments for generic class List<E>\n" +
		"1 warning\n" +
		"Note: /p/M.java uses or overrides a deprecated API.\n" +
		"Note: Recompile with -Xlint:deprecation for details.\n"
	got := ParseJavacWarnings(stderr)
	want := []CompileDiagnostic{{Severity: "warning", File: "/p/M.java", Line: 3, Column: 3, Message: "[rawtypes] found raw type: List"}}
	if !slices.Equal(got, want) {
		t.Errorf("ParseJavacWarnings = %+v, want %+v", got, want)
	}
	if got := ParseJavacWarnings("Note: Some input files use unchecked or unsafe operations.\n"); len(got) != 0 {
		t.Errorf("notes only: %+v", got)
	}
}

// A failed javac run always holds an error: with -Werror javac fails over
// located warnings only, and its unlocated lines become the error (notes left
// out). Without any such line the fallback is the error; a located error
// needs none.
func TestParseJavacFailure(t *testing.T) {
	werror := "" +
		"/p/M.java:3: warning: [rawtypes] found raw type: List\n" +
		"class M { List l; }\n" + // the echoed source line is no reason
		"          ^\n" +
		"  missing type arguments for generic class List<E>\n" +
		"error: warnings found and -Werror specified\n" +
		"Note: Some input files use unchecked or unsafe operations.\n" +
		"1 error\n" +
		"1 warning\n"
	want := []CompileDiagnostic{
		{Severity: "warning", File: "/p/M.java", Line: 3, Column: 11, Message: "[rawtypes] found raw type: List"},
		{Severity: "error", Message: "warnings found and -Werror specified"},
	}
	if got := ParseJavacFailure(werror, "javac failed"); !slices.Equal(got, want) {
		t.Errorf("-Werror: %+v, want %+v", got, want)
	}
	located := "/p/M.java:1: error: cannot find symbol\n  int x = y;\n          ^\n1 error\n"
	if got := ParseJavacFailure(located, "javac failed"); len(got) != 1 || got[0].File != "/p/M.java" {
		t.Errorf("located error: %+v", got)
	}
	warnings := "/p/M.java:3: warning: [rawtypes] found raw type: List\n  List l;\n  ^\n1 warning\n"
	if got := ParseJavacFailure(warnings, "javac failed"); len(got) != 2 || got[1] != (CompileDiagnostic{Severity: "error", Message: "javac failed"}) {
		t.Errorf("warnings only: %+v", got)
	}
}

// javac's unlocated warnings ("warning: [options] ...") are warnings without
// a file, and so is the line under a list it capped (-Xmaxwarns, 100 by
// default), whose total Counts reports instead of the warnings shown.
func TestParseJavacWarningsUnlocatedAndCapped(t *testing.T) {
	stderr := "" +
		"warning: [options] source value 8 is obsolete and will be removed in a future release\n" +
		"/p/M.java:3: warning: [rawtypes] found raw type: List\n" +
		"  List l;\n" +
		"  ^\n" +
		"  missing type arguments for generic class List<E>\n" +
		"100 warnings\n" +
		"only showing the first 100 warnings, of 153 total; use -Xmaxwarns if you would like to see more\n" +
		"Note: Some input files use unchecked or unsafe operations.\n"
	got := ParseJavacWarnings(stderr)
	want := []CompileDiagnostic{
		{Severity: "warning", Message: "[options] source value 8 is obsolete and will be removed in a future release"},
		{Severity: "warning", File: "/p/M.java", Line: 3, Column: 3, Message: "[rawtypes] found raw type: List"},
		{Severity: "warning", Message: "only showing the first 100 warnings, of 153 total; use -Xmaxwarns if you would like to see more"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("ParseJavacWarnings =\n%+v\nwant\n%+v", got, want)
	}
	if errors, warnings := Counts(got); errors != 0 || warnings != 153 {
		t.Errorf("Counts = %d errors, %d warnings, want 0 and 153", errors, warnings)
	}
	if errors, warnings := Counts(got[:2]); errors != 0 || warnings != 2 {
		t.Errorf("Counts of an uncapped list = %d errors, %d warnings, want 0 and 2", errors, warnings)
	}
}

// A failed run keeps the unlocated warnings too, out of its reason, and the
// line under a capped list of errors counts for Counts.
func TestParseJavacFailureUnlocatedAndCapped(t *testing.T) {
	stderr := "" +
		"warning: [path] bad path element \"/x.jar\": no such file or directory\n" +
		"/p/M.java:1: error: cannot find symbol\n" +
		"  int x = y;\n" +
		"          ^\n" +
		"100 errors\n" +
		"only showing the first 100 errors, of 150 total; use -Xmaxerrs if you would like to see more\n" +
		"1 warning\n"
	got := ParseJavacFailure(stderr, "javac failed")
	want := []CompileDiagnostic{
		{Severity: "warning", Message: "[path] bad path element \"/x.jar\": no such file or directory"},
		{Severity: "error", File: "/p/M.java", Line: 1, Column: 11, Message: "cannot find symbol"},
		{Severity: "error", Message: "only showing the first 100 errors, of 150 total; use -Xmaxerrs if you would like to see more"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("ParseJavacFailure =\n%+v\nwant\n%+v", got, want)
	}
	if errors, warnings := Counts(got); errors != 150 || warnings != 1 {
		t.Errorf("Counts = %d errors, %d warnings, want 150 and 1", errors, warnings)
	}
	werror := "warning: [path] bad path element \"/x.jar\": no such file or directory\nerror: warnings found and -Werror specified\n1 error\n1 warning\n"
	if got := ParseJavacFailure(werror, "javac failed"); len(got) != 2 || got[1] != (CompileDiagnostic{Severity: "error", Message: "warnings found and -Werror specified"}) {
		t.Errorf("-Werror over an unlocated warning: %+v", got)
	}
}

// The -Werror reason is javac's own line only: not a caret at column 0, not
// the JVM's "Picked up ..." and "WARNING: ..." lines, not the summary of
// CRLF output.
func TestParseJavacFailureReasonIsJavacsLine(t *testing.T) {
	werror := CompileDiagnostic{Severity: "error", Message: "warnings found and -Werror specified"}
	for name, stderr := range map[string]string{
		"caret at column 0": "/p/A.java:2: warning: [serial] serializable class A has no definition of serialVersionUID\n" +
			"class A implements java.io.Serializable {\n" +
			"^\n" +
			"error: warnings found and -Werror specified\n1 error\n1 warning\n",
		"JVM lines": "Picked up JAVA_TOOL_OPTIONS: -Xmx1g\n" +
			"WARNING: A terminally deprecated method in sun.misc.Unsafe has been called\n" +
			"/p/A.java:3: warning: [rawtypes] found raw type: List\n" +
			"class A { List l; }\n" +
			"          ^\n" +
			"error: warnings found and -Werror specified\n1 error\n1 warning\n",
		"CRLF": "/p/A.java:3: warning: [rawtypes] found raw type: List\r\n" +
			"class A { List l; }\r\n" +
			"          ^\r\n" +
			"error: warnings found and -Werror specified\r\n1 error\r\n1 warning\r\n",
	} {
		got := ParseJavacFailure(stderr, "javac failed")
		if len(got) != 2 || got[0].Severity != "warning" || strings.HasSuffix(got[0].Message, "\r") || got[1] != werror {
			t.Errorf("%s: %+v, want the warning and %+v", name, got, werror)
		}
	}
}

// A javac run that exited 0 has warnings only: a stray located "error" line
// (a processor's Messager) would otherwise fail `cappu test` after a passing
// compile.
func TestParseJavacWarningsKeepsWarningsOnly(t *testing.T) {
	got := ParseJavacWarnings("/p/A.java:1: error: stray\n/p/A.java:2: warning: real\nerror: processor said no\n")
	if len(got) != 1 || got[0].Message != "real" {
		t.Errorf("ParseJavacWarnings = %+v, want the warning only", got)
	}
}
