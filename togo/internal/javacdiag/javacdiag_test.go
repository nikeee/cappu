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
