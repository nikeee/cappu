package javacdiag

import (
	"slices"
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
