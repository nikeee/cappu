package compiler

import (
	"strings"
	"testing"
)

// A refusal inside one statement leaves that statement as its bytecode and a
// throw; the rest of the body is written around it. The program runs the same
// as long as it does not reach the statement (#76).
func TestDecompileWritesTheRestOfABodyAroundARefusedPart(t *testing.T) {
	source := roundTrip(t, "Parts", `public class Parts {
  static int around(int[] a) {
    if (a == null) return -1;
    int sum = 0;
    for (int x : a) sum += x;
    if (sum > 100) {
      class Twice { int of(int v) { return 2 * v; } }
      sum = new Twice().of(sum);
    }
    return sum * 3;
  }
  static int first(int[] a) {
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
  static String locked(Object lock, String s) {
    if (s == null) return "-";
    synchronized (lock) {
      class Trim { String of(String v) { return v.trim(); } }
      s = new Trim().of(s);
    }
    return s + "!";
  }
  static int parsed(String s) {
    if (s == null) return -2;
    try {
      class Parse { int of(String v) { return Integer.parseInt(v); } }
      return new Parse().of(s);
    } catch (NumberFormatException e) {
      return -1;
    }
  }
  static class Base { Base(int x) {} }
  static class Kid extends Base {
    int v;
    Kid(Object o) {
      super(1);
      if (o != null) {
        class Hash { int of(Object v) { return v.hashCode(); } }
        v = new Hash().of(o);
      }
    }
  }
  public static void main(String[] args) {
    System.out.println(around(null) + " " + locked(null, null) + " " + parsed(null));
  }
}
`)
	wantText(t, source,
		"/* cappu: a local class; the bytecode of this part is:",
		`if (true) throw new UnsupportedOperationException("cappu: part not decompiled");`,
		// The loop in front of the part is written, and the return after it.
		"while (var4 < var3) {", "return var1 * 3;",
		// A synchronized is over where its handler is.
		`return arg1 + "!";`,
		// A try every way out of which returns: nothing follows the throw,
		// which has to stay one the method cannot run past.
		"\nthrow new UnsupportedOperationException(\"cappu: part not decompiled\");\n}")
	// r is first stored in the part and read after it: that body stays refused.
	// So does the constructor whose part holds its super(1), which it cannot
	// do without.
	wantText(t, source, "super(1);")
	if strings.Count(source, "cappu: part not decompiled") != 3 || strings.Count(source, `"cappu: not decompiled"`) != 2 {
		t.Errorf("want three parts and two refused bodies:\n%s", source)
	}
}
