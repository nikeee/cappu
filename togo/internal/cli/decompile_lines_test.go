package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
)

// The debugger shows the text `cappu decompile` prints, laid out by the
// formatter, at the lines its stack frames speak: the long statement the
// formatter wraps maps to the line it starts on, the `return` javac adds to a
// void method to the brace that ends it, and the first statement of a `case`
// to its line, though the formatter moves the marker in front of it onto the
// label. The marker in front of a line can push a string literal on it past
// the column limit, which the formatter then cuts where the text has none.
// The statements of a lambda's block, which the formatter puts on lines of
// their own, map to those.
func TestDecompileToSourceMappedFollowsTheFormatter(t *testing.T) {
	classes := compileFixture(t, map[string]string{"Wrapped.java": `public class Wrapped {
  static String f(String first, String second, String third) {
    String joined = String.join(", ", first, second, third, first + second, second + third, third + first);
    if (joined.length() > 3) {
      joined = joined.trim();
    }
    return joined;
  }
  static void v() {
  }
  static int sw(int k) {
    int r = 0;
    switch (k) {
      case 1:
        r = 10;
        break;
      case 2:
        r = 20;
        break;
    }
    return r;
  }
  static String lit() {
    return "a long string literal that a marker in front of it pushes past the column limit, ok";
  }
  static java.util.function.IntSupplier block(int a) {
    return () -> {
      int b = a * 3;
      return b + 1;
    };
  }
}
`})
	path := filepath.Join(classes, "Wrapped.class")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	siblings := compiler.SiblingsBeside(path, "Wrapped")
	text, lines, err := DecompileToSourceMapped(b, siblings)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := DecompileToSourceWith(b, siblings)
	if err != nil {
		t.Fatal(err)
	}
	if text != plain || strings.Contains(text, "/*@") {
		t.Errorf("the mapped text is not DecompileToSourceWith's:\n%s\nvs\n%s", text, plain)
	}
	output := strings.Split(text, "\n")
	for line, want := range map[int]string{
		3: "String var3 =", 4: "if (", 5: "trim()", 7: "return ", 10: "}",
		12: "= 0;", 13: "switch (", 15: "= 10;", 18: "= 20;", 21: "return ", 24: "return ",
		27: "return () -> {", 28: "* 3;", 29: "+ 1;",
	} {
		at, ok := 0, false
		for _, of := range lines {
			if one, found := of[line]; found {
				at, ok = one, true
			}
		}
		if !ok || at < 1 || at > len(output) || !strings.Contains(output[at-1], want) {
			t.Errorf("line %d maps to %d (%v), which does not hold %q:\n%s", line, at, ok, want, text)
		}
	}
}

// The lines of the marked layout go over to the plain one where only the
// whitespace and the cuts of long string literals differ. A text that
// differs in anything else carries nothing over: DecompileToSourceMapped
// then returns the plain text with an empty map, not the marked layout.
func TestCarryLinesFollowsOnlyTheLayout(t *testing.T) {
	key := compiler.MethodKey{Class: "A", Name: "f", Descriptor: "()V"}
	from := "String a =\n    \"a long\"\n        + \" text\";\nreturn a;"
	to := "String a = \"a long text\";\nreturn a;"
	carried, ok := carryLines(from, to, compiler.LineMap{key: {5: 1, 6: 4}})
	if !ok || carried[key][5] != 1 || carried[key][6] != 2 {
		t.Errorf("carried %v (%v), want 5 at 1 and 6 at 2", carried, ok)
	}
	if carried, ok := carryLines("return a;", "return b;", compiler.LineMap{key: {5: 1}}); ok {
		t.Errorf("a different text carried %v", carried)
	}
	keys := []compiler.MethodKey{key}
	if lines := carriedOver("/*@0:5*/ return a;", "return a;", keys); lines[key][5] != 1 {
		t.Errorf("the same text carried %v, want 5 at 1", lines)
	}
	if lines := carriedOver("/*@0:5*/ return b;", "return a;", keys); len(lines) != 0 {
		t.Errorf("a different text carried %v, want nothing", lines)
	}
}
