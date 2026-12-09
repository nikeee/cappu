package compiler

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"
)

// linesSource is a class whose lines a debugger would stop on: statements,
// branches and loops, a lambda, an anonymous class, the `return` javac adds
// to a void method, a bridge method javac generates, a field initializer
// javac copies into both constructors, a lambda with a block, and an enum's
// constants, one with a body of its own.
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
  int other;
  Lines() {
  }
  Lines(int o) {
    other = o;
  }
  static IntSupplier block(int a) {
    return () -> {
      int b = a * 3;
      return b + 1;
    };
  }
  enum Color {
    RED(1),
    GREEN(2) {
      int weight() {
        return 20;
      }
    },
    BLUE(3);
    final int code;
    Color(int code) {
      this.code = code;
    }
    int weight() {
      return code;
    }
  }
}
`

// linesWanted is, per method (class and name), what the line of the text a
// source line maps to holds.
var linesWanted = map[[2]string]map[int]string{
	{"Lines", "<init>"}: {
		3:  "this.field = 3;", // in both constructors: see below
		36: "this.field = 3;", // the super(), which is not written
		37: "}",
		38: "this.field = 3;",
		39: "this.other = arg0;",
	},
	{"Lines", "f"}: {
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
	},
	// The lambda's own method, written where it is created.
	{"Lines", "lambda$f$0"}: {12: "->"},
	{"Lines", "v"}:          {21: "println", 22: "}"}, // 22: the return javac adds
	{"Lines", "anonymous"}:  {24: "return new Object() {"},
	// The anonymous class's own methods, written inside the expression that
	// creates it.
	{"Lines$1", "toString"}:      {26: `return "x" + `},
	{"Lines$Inner", "compareTo"}: {32: "return 7;"},
	// A lambda's block carries the lines of its own statements.
	{"Lines", "block"}:         {42: "return () -> {"},
	{"Lines", "lambda$block$"}: {43: "* 3;", 44: "+ 1;"},
	// The constants are built in the enum's static initializer.
	{"Lines$Color", "<clinit>"}: {48: "RED(1)", 49: "GREEN(2)", 54: "BLUE(3)"},
	{"Lines$Color$1", "weight"}: {51: "return 20;"},
	{"Lines$Color", "<init>"}:   {57: "this.code = "},
	{"Lines$Color", "weight"}:   {60: "return this.code;"},
}

// A debugger stops on a line of a method's LineNumberTable and shows the
// decompiled text: the text says which of its lines each source line of each
// method went to, and is the text Decompile writes. The bridge javac
// generates is written as a method of its own, and the line javac gave it -
// the class's - goes to it.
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
	for method, wanted := range linesWanted {
		wantMappedLines(t, text, methodMap(lines, method[0], method[1]), wanted)
	}
	// Each constructor runs the field initializer and maps it to its own copy.
	first := lines[MethodKey{"Lines", "<init>", "()V"}][3]
	second := lines[MethodKey{"Lines", "<init>", "(I)V"}][3]
	if first == 0 || second == 0 || first == second {
		t.Errorf("the field initializer maps to %d and %d, want one line per constructor:\n%s", first, second, text)
	}
	wantMappedLines(t, text, lines[MethodKey{"Lines$Inner", "compareTo", "(Ljava/lang/Object;)I"}],
		map[int]string{30: "return this.compareTo((Lines.Inner) "})
}

// methodMap is what lines maps for the methods of class called name. A name
// ending in "$" stands for the lambda methods it begins: javac 21 numbers them
// across the class (lambda$block$1), javac 25 per method (lambda$block$0).
func methodMap(lines LineMap, class, name string) map[int]int {
	out := map[int]int{}
	for key, of := range lines {
		named := key.Name == name || strings.HasSuffix(name, "$") && strings.HasPrefix(key.Name, name)
		if key.Class == class && named {
			maps.Copy(out, of)
		}
	}
	return out
}

// classMap is what lines maps for every method of class.
func classMap(lines LineMap, class string) map[int]int {
	out := map[int]int{}
	for key, of := range lines {
		if key.Class == class {
			maps.Copy(out, of)
		}
	}
	return out
}

func wantMappedLines(t *testing.T, text string, lines map[int]int, wanted map[int]string) {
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
  static int tern(double x, double y, boolean p) {
    int g = 0;
    while (x != 0.0) {
      if (++g > 6) break;
      if (!(p ? x + g > y : x >= y)) {
        break;
      }
      for (;;) {
        if (++g > 6) break;
        System.out.println(g);
      }
    }
    return g;
  }
}
`})
	b := readClass(t, classes, "Jumps")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Jumps.class"), "Jumps"))
	if err != nil {
		t.Fatal(err)
	}
	wantMappedLines(t, text, classMap(lines, "Jumps"), map[int]string{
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
		// The `break` a test of the condition lands on, past the arm before it.
		54: "break;",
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
	wantMappedLines(t, text, classMap(lines, "Tests"), map[int]string{
		4: "if (", 5: "if (", 6: "++",
		8: "while (", 9: "while (", 10: "+= 2",
		// The `do` keeps only the last test; the first is an `if` in its body.
		13: "--", 14: "if (", 15: "} while (",
	})
}

// A part inside a try maps its lines to the throw that runs, not to the
// throws of the classes the try catches written in front of it, which javac
// compiles to nothing.
func TestDecompileMapsAPartInATryToItsThrow(t *testing.T) {
	classes := compileJava(t, map[string]string{"Tried.java": `public class Tried {
  static int part(String p) {
    int r = 0;
    try {
      if (p.length() > 2) {
        class L { int l(String s) throws java.io.IOException { return s.length(); } }
        r = new L().l(p);
      }
    } catch (java.io.IOException e) {
      r = -1;
    }
    return r;
  }
}
`})
	b := readClass(t, classes, "Tried")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Tried.class"), "Tried"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "if (false) throw (IOException) null;")
	wantMappedLines(t, text, methodMap(lines, "Tried", "part"), map[int]string{
		5: "part not decompiled", 7: "part not decompiled",
	})
}

// A body refused whole maps every line of it to the throw that stands in for
// it; one written around a refused part maps the lines of the part to the
// part's throw and the rest to what is written. The lambdas and the local and
// anonymous classes in what is refused, which the text writes nowhere, go to
// the throw too.
func TestDecompileMapsARefusedBodyToItsThrow(t *testing.T) {
	classes := compileJava(t, map[string]string{"Refused.java": `public class Refused {
  static int whole(int[] a) {
    int sum = 0;
    for (int x : a) sum += x;
    int r;
    if (sum > 100) {
      class Thrice { int of(int v) { return 3 * v; } }
      r = new Thrice().of(sum);
    } else {
      r = -1;
    }
    return r + sum;
  }
  static int part(int[] a) {
    if (a == null) return -1;
    int sum = 0;
    for (int x : a) sum += x;
    if (sum > 100) {
      class Twice { int of(int v) { return 2 * v; } }
      sum = new Twice().of(sum);
    }
    return sum * 3;
  }
  static int made(int[] a) {
    int sum = 0;
    for (int x : a) sum += x;
    int r;
    if (sum > 100) {
      class Four { int of(int v) { return 4 * v; } }
      java.util.function.IntUnaryOperator f = v -> {
        java.util.function.IntSupplier w = () -> v + 1;
        return w.getAsInt() * 2;
      };
      Object o = new Object() {
        public String toString() { return "o"; }
      };
      r = f.applyAsInt(new Four().of(sum)) + o.hashCode();
    } else {
      r = -1;
    }
    return r + sum;
  }
}
`})
	b := readClass(t, classes, "Refused")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Refused.class"), "Refused"))
	if err != nil {
		t.Fatal(err)
	}
	refused := `"cappu: not decompiled"`
	wantMappedLines(t, text, methodMap(lines, "Refused", "whole"), map[int]string{
		3: refused, 4: refused, 6: refused, 8: refused, 10: refused, 12: refused,
	})
	wantMappedLines(t, text, methodMap(lines, "Refused", "part"), map[int]string{
		15: "== null", 16: "= 0;", 20: "part not decompiled", 22: "* 3;",
	})
	wantMappedLines(t, text, methodMap(lines, "Refused$1Thrice", "of"), map[int]string{7: refused})
	wantMappedLines(t, text, methodMap(lines, "Refused$1Twice", "of"), map[int]string{19: "part not decompiled"})
	wantMappedLines(t, text, methodMap(lines, "Refused", "made"), map[int]string{25: refused, 37: refused})
	wantMappedLines(t, text, methodMap(lines, "Refused$1Four", "of"), map[int]string{29: refused})
	wantMappedLines(t, text, methodMap(lines, "Refused", "lambda$made$"), map[int]string{31: refused, 32: refused})
	// The lambda inside that lambda too, whichever number javac gives each.
	made := 0
	for key, of := range lines {
		if key.Class == "Refused" && strings.HasPrefix(key.Name, "lambda$made$") {
			made++
			wantMappedLines(t, text, of, map[int]string{31: refused})
		}
	}
	if made != 2 {
		t.Errorf("%d lambdas of made have lines, want 2: %v", made, lines)
	}
	wantMappedLines(t, text, classMap(lines, "Refused$1"), map[int]string{34: refused, 35: refused})
}

// The statement that creates an anonymous class holds the lines of its
// constructor, which the text leaves out - not those of the bridge javac
// writes for its generic method, or a breakpoint on that line binds there.
func TestDecompileMapsNoBridgeOfAnAnonymousClass(t *testing.T) {
	classes := compileJava(t, map[string]string{"Anon6.java": `import java.util.function.Supplier;

public class Anon6 {
  static String make(int n) {
    int k = n * 2;
    Supplier<String> s = new Supplier<String>() {
      String prefix = "v";
      public String get() {
        return prefix + k;
      }
    };
    return s.get();
  }
}
`})
	b := readClass(t, classes, "Anon6")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Anon6.class"), "Anon6"))
	if err != nil {
		t.Fatal(err)
	}
	if bridge, ok := lines[MethodKey{"Anon6$1", "get", "()Ljava/lang/Object;"}]; ok {
		t.Errorf("the bridge of the anonymous class has lines: %v\n%s", bridge, text)
	}
	wantMappedLines(t, text, lines[MethodKey{"Anon6$1", "<init>", "(I)V"}], map[int]string{6: "new Supplier"})
	wantMappedLines(t, text, lines[MethodKey{"Anon6$1", "get", "()Ljava/lang/String;"}], map[int]string{9: "return "})
}

// The line that closes a `synchronized` block, where javac releases the
// monitor on the way out, maps to the `}` that closes it - not to the
// statement after it, which has not run yet.
func TestDecompileMapsTheEndOfASynchronizedBlockToItsBrace(t *testing.T) {
	classes := compileJava(t, map[string]string{"Sync.java": `public class Sync {
  static int sync(Object lock, int k) {
    synchronized (lock) {
      k++;
      if (k > 3) {
        return k;
      }
    }
    return -k;
  }
}
`})
	b := readClass(t, classes, "Sync")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Sync.class"), "Sync"))
	if err != nil {
		t.Fatal(err)
	}
	sync := methodMap(lines, "Sync", "sync")
	wantMappedLines(t, text, sync, map[int]string{3: "synchronized (", 4: "++", 9: "return -"})
	output := strings.Split(text, "\n")
	if at := sync[8]; at < 1 || at >= len(output) || strings.TrimSpace(output[at-1]) != "}" ||
		!strings.Contains(output[at], "return -") {
		t.Errorf("line 8 maps to %d, want the `}` before `return -`:\n%s", at, text)
	}
}

// Enum constants declared on one line map it to the first of them, as any
// other line goes to the first statement written on it - also where the
// text puts them on lines of their own, as a body in between does.
func TestDecompileMapsEnumConstantsOnOneLineToTheFirst(t *testing.T) {
	classes := compileJava(t, map[string]string{"Hue.java": `public enum Hue {
  RED, GREEN { int w() { return 2; } }, BLUE;
  int w() { return 1; }
}
`})
	b := readClass(t, classes, "Hue")
	text, lines, err := DecompileMapped(b, SiblingsBeside(filepath.Join(classes, "Hue.class"), "Hue"))
	if err != nil {
		t.Fatal(err)
	}
	wantMappedLines(t, text, methodMap(lines, "Hue", "<clinit>"), map[int]string{2: "RED"})
	wantMappedLines(t, text, methodMap(lines, "Hue$1", "w"), map[int]string{2: "return 2;"})
}

// The markers survive a formatter that moves them around: one left alone on
// a line marks the line after it, one behind a `case` label the line after
// that, a line one method names twice goes to the later marker, and what is
// left is the text without them.
func TestExtractLineMarkers(t *testing.T) {
	f, g := MethodKey{"A", "f", "()V"}, MethodKey{"A", "s", "(I)V"}
	text, lines := ExtractLineMarkers(strings.Join([]string{
		"class A {",
		"  void f() {",
		"    /*@0:2*/ g();",
		"    /*@0:3*/",
		"  }",
		"  /*@0:4*/ /*@0:5;1:5*/int x;",
		"  void s(int k) {",
		"    switch (k) {",
		"      case 1: /*@1:6*/",
		"        g();",
		"      case 2: /*@1:7,5*/ h();",
		"    }",
		"    /*@1:8*/ String t = \"/*@1:9*/\";",
		"  }",
		"}",
	}, "\n"), []MethodKey{f, g})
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
		"    String t = \"/*@1:9*/\";",
		"  }",
		"}",
	}, "\n")
	if text != want {
		t.Errorf("text %q, want %q", text, want)
	}
	if _, ok := lines[g][9]; ok {
		t.Errorf("a marker in a string literal maps line 9 (%v)", lines)
	}
	for key, wanted := range map[MethodKey]map[int]int{
		f: {2: 3, 3: 4, 4: 5, 5: 5},
		g: {5: 10, 6: 9, 7: 10, 8: 12},
	} {
		for line, at := range wanted {
			if lines[key][line] != at {
				t.Errorf("line %d of %s maps to %d, want %d (%v)", line, key.Name, lines[key][line], at, lines)
			}
		}
	}
}

// A class named like an anonymous one, `Made$1`, may be a top-level class with
// a text of its own: a refused body of Made that creates it does not take its
// lines to its throw (#96). Only a class that lists itself in its own
// InnerClasses is one Made declares.
func TestDecompileMapsNoTopLevelDollarClassToAThrow(t *testing.T) {
	classes := compileJava(t, map[string]string{
		"Made$1.java": "public class Made$1 {\n  int v() {\n    return 1;\n  }\n}\n",
		"Made.java": `public class Made {
  static int whole(int[] a) {
    int sum = 0;
    for (int x : a) sum += x;
    int r;
    if (sum > 100) {
      class Thrice { int of(int v) { return 3 * v; } }
      r = new Thrice().of(sum) + new Made$1().v();
    } else {
      r = -1;
    }
    return r + sum;
  }
}
`})
	text, lines, err := DecompileMapped(readClass(t, classes, "Made"), SiblingsBeside(filepath.Join(classes, "Made.class"), "Made"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, `"cappu: not decompiled"`) {
		t.Fatalf("whole is not refused:\n%s", text)
	}
	wantMappedLines(t, text, methodMap(lines, "Made$1Thrice", "of"), map[int]string{7: `"cappu: not decompiled"`})
	for key := range lines {
		if key.Class == "Made$1" {
			t.Errorf("the top-level Made$1 has lines in Made's text: %v", key)
		}
	}
}

// An interface's static initializer is written as the initializers of its
// fields: every line of it maps to the field whose initializer holds it, and
// the text is still Decompile's.
func TestDecompileMapsAnInterfacesInitializersToTheirFields(t *testing.T) {
	classes := compileJava(t, map[string]string{"Keys.java": `public interface Keys {
  int[] SIZES = {16, 24};
  String NAME =
      String.valueOf(SIZES[0]);
  Runnable RUN = () -> System.out.print(NAME);
  boolean TRACE = SIZES.length > 3
      && false;
}
`})
	b := readClass(t, classes, "Keys")
	siblings := SiblingsBeside(filepath.Join(classes, "Keys.class"), "Keys")
	text, lines, err := DecompileMapped(b, siblings)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := DecompileWith(b, siblings); err != nil || text != plain {
		t.Errorf("the mapped text is not Decompile's (%v):\n%s\nvs\n%s", err, text, plain)
	}
	if strings.Contains(text, "static {") {
		t.Errorf("an interface declares a static initializer:\n%s", text)
	}
	wanted := map[int]string{2: "SIZES = ", 3: "NAME = ", 4: "NAME = ", 5: "RUN = ", 6: "TRACE = "}
	mapped := methodMap(lines, "Keys", "<clinit>")
	for line := range mapped {
		if _, ok := wanted[line]; !ok {
			t.Errorf("line %d of the static initializer is mapped, want only %v", line, wanted)
		}
	}
	wantMappedLines(t, text, mapped, wanted)
	wantMappedLines(t, text, methodMap(lines, "Keys", "lambda$static$"), map[int]string{5: "System.out.print"})
}
