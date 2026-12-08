package compiler

import (
	"path/filepath"
	"strings"
	"testing"
)

// linesSource is a class whose lines a debugger would stop on: statements,
// branches and loops, a lambda, an anonymous class, the `return` javac adds
// to a void method, and a bridge method javac generates.
const linesSource = `import java.util.function.IntSupplier;
public class Lines {
  int field = 3;
  static int f(int a) {
    int b = a * 2;
    if (b > 3) {
      b = b + 1;
    }
    for (int i = 0; i < a; i++) {
      b += i;
    }
    IntSupplier g = () -> a + 1;
    String s = String.valueOf(
        g.getAsInt());
    while (b > 100) {
      b -= 7;
    }
    return s.length() + b;
  }
  static void v(int a) {
    System.out.println(a);
  }
  static Object anonymous(int a) {
    return new Object() {
      public String toString() {
        return "x" + a;
      }
    };
  }
  static class Inner implements Comparable<Inner> {
    public int compareTo(Inner o) {
      return 7;
    }
  }
}
`

// linesWanted is what the line of the text a source line maps to holds.
var linesWanted = map[int]string{
	2:  "this.field = 3;", // the constructor's super(), which is not written
	3:  "this.field = 3;",
	5:  "= arg0 * 2;",
	6:  "if (",
	7:  "+ 1;",
	9:  "= 0;",
	10: "var1 = var1 + ",
	12: "->",
	13: "String.valueOf(",
	14: "String.valueOf(",
	15: "while (",
	16: "-= 7;",
	18: "return ",
	21: "println",
	22: "}", // the return javac adds
	24: "return new Object() {",
	26: "return new Object() {", // the anonymous class is written where it is created
	30: "class Inner",           // the bridge compareTo(Object)
	32: "return 7;",
}

// A debugger stops on a line of the class file's LineNumberTable and shows
// the decompiled text: the text says which of its lines each source line went
// to, and is the text Decompile writes.
func TestDecompileMapsTheSourceLines(t *testing.T) {
	classes := compileJava(t, map[string]string{"Lines.java": linesSource})
	b := readClass(t, classes, "Lines")
	siblings := SiblingsBeside(filepath.Join(classes, "Lines.class"), "Lines")
	text, lines, err := DecompileMapped(b, siblings)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := DecompileWith(b, siblings)
	if err != nil {
		t.Fatal(err)
	}
	if text != plain {
		t.Errorf("the mapped text is not Decompile's:\n%s\nvs\n%s", text, plain)
	}
	wantMappedLines(t, text, lines, linesWanted)
}

func wantMappedLines(t *testing.T, text string, lines LineMap, wanted map[int]string) {
	t.Helper()
	output := strings.Split(text, "\n")
	for line, want := range wanted {
		at, ok := lines[line]
		if !ok {
			t.Errorf("line %d is not mapped", line)
			continue
		}
		if at < 1 || at > len(output) || !strings.Contains(output[at-1], want) {
			t.Errorf("line %d maps to %d, which does not hold %q:\n%s", line, at, want, text)
		}
	}
}

// A line whose only code is a jump - a `break`, a `continue`, the jump back
// of a for-each, the way out of a `try` past its `finally` and the rethrow
// after it - maps to the jump where one is written, and else to the statement
// before it: never to one that runs later, in another branch.
func TestDecompileMapsAJumpToItsStatement(t *testing.T) {
	classes := compileJava(t, map[string]string{"Jumps.java": `public class Jumps {
  static int loops(int n) {
    int s = 0;
    outer:
    for (int a = 0; a < n; a++) {
      for (int b = 0; b < n; b++) {
        if (b > a) {
          continue outer;
        }
        if (a + b > 7) {
          break outer;
        }
        s += a * b;
      }
    }
    return s;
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
  static int each(java.util.List<Integer> xs) {
    int sum = 0;
    for (int x : xs) {
      sum += x;
    }
    return sum;
  }
  static int tcf(String s) {
    int n;
    try {
      n = Integer.parseInt(s);
    } catch (NumberFormatException e) {
      System.out.println("bad");
      n = -1;
    } finally {
      System.out.println("done");
    }
    return n;
  }
}
`})
	b := readClass(t, classes, "Jumps")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Jumps.class"), "Jumps"))
	if err != nil {
		t.Fatal(err)
	}
	wantMappedLines(t, text, lines, map[int]string{
		// `continue outer` from the last statement of the outer loop is the
		// inner loop's `break`.
		8:  "break;",
		11: "break label",
		13: "+ var",
		23: "break;",
		25: "= 20;",
		34: "+ ",       // the jump back: the statement before it
		41: "\"bad\"",  // the catch head: the first statement of the clause
		46: "parseInt", // the way out past the finally: the statement before it
	})
}

// A condition that goes on over several lines maps every line of it to the
// `if`, the `while` or the `do`'s `while` that holds it, not to the first
// statement of what it guards.
func TestDecompileMapsAConditionToItsStatement(t *testing.T) {
	classes := compileJava(t, map[string]string{"Tests.java": `public class Tests {
  static int conditions(String s, boolean c) {
    int r = 0;
    if (c
        && check(s)) {
      r++;
    }
    while (r < 10
        && check(s)) {
      r += 2;
    }
    do {
      r--;
    } while (r > 3
        && check(s));
    return r;
  }
  static boolean check(String s) {
    return s.length() > 1;
  }
}
`})
	b := readClass(t, classes, "Tests")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Tests.class"), "Tests"))
	if err != nil {
		t.Fatal(err)
	}
	wantMappedLines(t, text, lines, map[int]string{
		4: "if (", 5: "if (", 6: "++",
		8: "while (", 9: "while (", 10: "+= 2",
		// The `do` keeps only the last test; the first is an `if` in its body.
		13: "--", 14: "if (", 15: "} while (",
	})
}

// The markers survive a formatter that moves them around: one left alone on
// a line marks the line after it, one that maps only where no other does
// gives way, and what is left is the text without them.
func TestExtractLineMarkers(t *testing.T) {
	text, lines := ExtractLineMarkers(strings.Join([]string{
		"/*@~1,4*/class A {",
		"  void f() {",
		"    /*@2*/ g();",
		"    /*@3*/",
		"  }",
		"  /*@4*/ /*@5*/int x;",
		"  void s(int k) {",
		"    switch (k) {",
		"      case 1: /*@6*/",
		"        g();",
		"      case 2: /*@7*/ h();",
		"    }",
		"    /*@8*/ String t = \"/*@9*/\";",
		"  }",
		"}",
	}, "\n"))
	want := strings.Join([]string{
		"class A {",
		"  void f() {",
		"    g();",
		"  }",
		"  int x;",
		"  void s(int k) {",
		"    switch (k) {",
		"      case 1:",
		"        g();",
		"      case 2: h();",
		"    }",
		"    String t = \"/*@9*/\";",
		"  }",
		"}",
	}, "\n")
	if text != want {
		t.Errorf("text %q, want %q", text, want)
	}
	if _, ok := lines[9]; ok {
		t.Errorf("a marker in a string literal maps line 9 (%v)", lines)
	}
	for line, at := range map[int]int{1: 1, 2: 3, 3: 4, 4: 5, 5: 5, 6: 9, 7: 10, 8: 12} {
		if lines[line] != at {
			t.Errorf("line %d maps to %d, want %d (%v)", line, lines[line], at, lines)
		}
	}
}
