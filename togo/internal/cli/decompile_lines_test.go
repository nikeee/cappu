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
// void method to the brace that ends it.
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
	if text != plain {
		t.Errorf("the mapped text is not DecompileToSourceWith's:\n%s\nvs\n%s", text, plain)
	}
	output := strings.Split(text, "\n")
	for line, want := range map[int]string{3: "String var3 =", 4: "if (", 5: "trim()", 7: "return ", 10: "}"} {
		at, ok := lines[line]
		if !ok || at < 1 || at > len(output) || !strings.Contains(output[at-1], want) {
			t.Errorf("line %d maps to %d (%v), which does not hold %q:\n%s", line, at, ok, want, text)
		}
	}
}
