package compiler

import (
	"strings"
	"testing"
)

// A test after the first one of a condition may assign as it tests - `data
// == null || (info = data.get()) == null`, the JDK's caches and HashMap are
// full of it - and that is a term of the condition, not an `if` of its own:
// written as one, the arm it shares with the first test was entered twice.
// Where folding it could still be undone it stays an `if` of its own.
func TestDecompileFoldsATestThatAssigns(t *testing.T) {
	source := roundTrip(t, "Assigns", `import java.util.HashMap;
import java.util.Map;

public class Assigns {
  static int calls;
  static String next(String s) { return s.length() > 1 ? s.substring(1) : null; }
  static void note() { calls += 10; }
  static Object find(Map<String, Object[]> m, String k) {
    Object v;
    Object[] box = m.get(k);
    if (box == null || (v = box[0]) == null) {
      v = k + "!";
      m.put(k, new Object[] {v});
    }
    return v;
  }
  static int three(int[] t, int i) {
    int[] tab;
    int n;
    int v;
    if ((tab = t) != null && (n = tab.length) > i && (v = tab[i]) > 0) {
      return v + n;
    }
    return 0;
  }
  static int ternary(String a) {
    String b;
    int v = a != null && (b = next(a)) != null ? b.length() : -1;
    return v;
  }
  static String last;
  static boolean field(String a) {
    return a == null || (last = next(a)) == null;
  }
  // A statement in front of the test: two ifs.
  static String nested(String a) {
    String x;
    if (a != null) {
      note();
      if ((x = next(a)) != null) {
        return x;
      }
    }
    return "-";
  }
  // A test that assigns under a chain of its own.
  static String deep(String a, boolean f) {
    String x = "";
    if (f || ((x = next(a)) != null && x.length() > 1)) {
      return "y" + x;
    }
    return "n" + x;
  }
  public static void main(String[] args) {
    Map<String, Object[]> m = new HashMap<>();
    System.out.println(find(m, "a") + " " + find(m, "a") + " " + three(new int[] {3, 4}, 1) + three(null, 0)
        + three(new int[] {0}, 0) + " " + ternary("abc") + ternary(null) + ternary("a") + " " + field("xy")
        + field("x") + last + " " + nested("abc") + nested(null) + nested("a") + " " + calls + " "
        + deep("abc", false) + deep("ab", false) + deep("abc", true));
  }
}
`)
	wantText(t, source,
		"if (var3 == null || (var2 = var3[0]) == null) {",
		"if ((var2 = arg0) != null && (var3 = var2.length) > arg1 && (var4 = var2[arg1]) > 0) {",
		"int var2 = arg0 != null && (var1 = next(arg0)) != null ? var1.length() : -1;",
		"return arg0 == null || (last = next(arg0)) == null;",
		"note();\nif ((var1 = next(arg0)) != null) {",
	)
	wantNoText(t, source, "cappu:")
}

// An arm that opens a `try` whose body returns goes on where the `catch`
// does, and that is the code after the `if`: the arm runs into the other one
// through the handler, which the flow without throwing edges does not show,
// and the `try` ends there, not at the `return` javac kept out of its range.
func TestDecompileEndsAnArmWhereItsCatchGoesOn(t *testing.T) {
	source := roundTrip(t, "Catches", `public class Catches {
  static boolean verbose = true;
  static String log = "";
  static Integer parse(String val, int defval) {
    if (val != null) {
      try {
        return Integer.decode(val);
      } catch (NumberFormatException ex) {
      }
    }
    return defval;
  }
  static StringBuilder named(String s) {
    if (s != null && s.indexOf('.') > 0 && !s.endsWith(".")) {
      try {
        return new StringBuilder(Integer.parseInt(s.substring(0, s.indexOf('.'))));
      } catch (NumberFormatException e) {
        if (verbose) {
          log += "bad " + s;
        }
      }
    }
    return null;
  }
  // The try around the if is no arm's own.
  static int outer(String s, boolean c) {
    try {
      if (c) {
        return Integer.parseInt(s);
      }
      s = s.trim();
    } catch (NumberFormatException e) {
      return -2;
    }
    return s.length();
  }
  public static void main(String[] args) {
    System.out.println(parse("12", 3) + " " + parse("x", 3) + " " + parse(null, 4) + " " + (named("5.x") != null)
        + named("a.b") + named(null) + " " + outer("5", true) + outer(" ab ", false) + outer("y", true) + " " + log);
  }
}
`)
	wantText(t, source,
		"} catch (NumberFormatException e) {\n}\n}\nreturn Integer.valueOf(arg1);",
		"log = log + \"bad \" + arg0;\n}\n}\n}\nreturn null;",
	)
	wantNoText(t, source, "cappu:")
}

// Where a loop ends when the latch's own way out is a `break`: javac writes
// every `break` as a lone `goto` to the end, the latch's among them, and a
// `for (Node q; (q = head) != null;) { if (c) { ..; break; } }` leaves its
// test to the end while the latch leaves to the code of the `break`. Taking
// the latch's way out for the end wrote the code after the loop inside it.
func TestDecompileEndsALoopWhereItsBreaksGo(t *testing.T) {
	source := roundTrip(t, "Breaks", `public class Breaks {
  static class Node { Node next; String v; Node(String v, Node next) { this.v = v; this.next = next; } }
  static Node head;
  static int tries;
  static boolean claim(Node q) { return ++tries % 2 == 0; }
  static int read(int[] in, int at) { return at < in.length ? in[at] : 0; }
  static String next(String s, int i) { return i < s.length() ? s.substring(i) : null; }
  static String lines(int[] in, int line) {
    StringBuilder out = new StringBuilder();
    int at = 0;
    int n;
    while (true) {
      n = read(in, at++);
      if (n == 0) {
        break;
      }
      out.append(n).append(',');
      if (n < line) {
        break;
      }
    }
    return out.append("end").toString();
  }
  static String drain() {
    StringBuilder out = new StringBuilder();
    for (Node q; (q = head) != null;) {
      if (claim(q)) {
        head = null;
        for (;;) {
          out.append(q.v);
          Node next = q.next;
          if (next == null) {
            break;
          }
          q = next;
        }
        break;
      }
    }
    return out.toString();
  }
  // Inside another loop the end is in its body.
  static String marks(String[] all) {
    StringBuilder out = new StringBuilder();
    for (String s : all) {
      int i = 0;
      String t;
      while ((t = next(s, i)) != null) {
        i++;
        if (t.startsWith("!")) {
          out.append('<').append(t).append('>');
          break;
        }
      }
      out.append(';');
    }
    return out.toString();
  }
  public static void main(String[] args) {
    head = new Node("a", new Node("b", null));
    System.out.println(lines(new int[] {5, 6, 2, 9}, 4) + " " + lines(new int[] {5, 0, 3}, 4) + " " + drain() + " "
        + tries + " " + marks(new String[] {"ab!c", "xy", "!"}));
  }
}
`)
	wantText(t, source,
		"break;\n}\nvar2.append(var4).append(',');",
		"break;\n}\nreturn var2.append(\"end\").toString();",
		"var1 = var2;\n}\n}\n}\nbreak;\n}\nreturn var0.toString();",
		"var1.append('<').append(var7).append('>');\n}\n}\nbreak;\n}\nvar1.append(';');",
	)
	wantNoText(t, source, "cappu:")
}

// What follows a `try` whose body only leaves by it - `throw`, or `return
// f(i)` - is not the body's when it can throw: written into the body, the
// catch would take its exceptions. Only a `return` of what was computed in
// the range moves in; the rest stays after the statement, wherever the
// handlers go on - the end of a `switch`, the update of a `for`, the test of
// a `while`, a labeled `continue`. Every path runs, the throwing ones too.
func TestDecompileKeepsWhatFollowsATryOutOfIt(t *testing.T) {
	source := roundTrip(t, "AfterTry", `public class AfterTry {
  static StringBuilder log = new StringBuilder();
  static void a(int i) { log.append("a" + i + ";"); if (i == 1) throw new RuntimeException("r" + i); }
  static void b() { log.append("b;"); }
  static int f(int i) {
    log.append("f" + i);
    if (i == 1) throw new IllegalArgumentException("i1");
    if (i == 2) throw new IllegalStateException("i2");
    return i * 10;
  }
  static void sw(int k, int i) {
    switch (k) {
      case 1:
        try {
          a(i);
        } catch (RuntimeException e) {
          b();
          break;
        }
        throw new IllegalStateException("ise" + i);
      case 2:
        b();
        break;
      default:
        log.append("d;");
    }
    log.append("after;");
  }
  static int sw2(int k, int i) {
    switch (k) {
      case 1:
        try {
          f(i);
        } catch (IllegalArgumentException e) {
          log.append("c");
          break;
        }
        return f(i + 1);
      default:
        log.append("d");
    }
    log.append("after");
    return -1;
  }
  static void loop(int n) {
    for (int i = 0; i < n; i++) {
      if (i == 2) {
        continue;
      }
      try {
        a(i);
      } catch (RuntimeException e) {
        b();
        continue;
      }
      throw new IllegalStateException("loop" + i);
    }
  }
  static int sum(int len) {
    int s = 0;
    for (int i = 0; i < len; i++) {
      if (i == 5) {
        continue;
      }
      try {
        s += f(i);
      } catch (IllegalArgumentException e) {
        continue;
      }
      return s + f(i + 1);
    }
    return s;
  }
  static int whileLoop(int n) {
    int i = 0;
    while (i < n) {
      i++;
      if (i == 3) {
        continue;
      }
      try {
        f(i);
      } catch (RuntimeException e) {
        log.append("c");
        continue;
      }
      throw new IllegalStateException("w" + i);
    }
    return i;
  }
  static int outer(int n) {
    int s = 0;
    outer:
    for (int i = 0; i < n; i++) {
      for (int j = 0; j < 2; j++) {
        if (j == 1) {
          continue outer;
        }
        try {
          s += f(i);
        } catch (IllegalArgumentException e) {
          log.append("c");
          continue outer;
        }
        s += f(i + 1);
        return s;
      }
    }
    return s;
  }
  static String arm(String s, int i) {
    if (s != null) {
      try {
        a(i);
        return s + i;
      } catch (RuntimeException e) {
        b();
      }
    }
    return "none";
  }
  static String arm2(boolean p, int i) {
    if (p) {
      try {
        a(i);
      } catch (RuntimeException e) {
        b();
        return "caught";
      }
      throw new IllegalStateException("arm2" + i);
    }
    return "np";
  }
  static void show(int which, int k, int i) {
    log.setLength(0);
    String r;
    try {
      switch (which) {
        case 0: sw(k, i); r = ""; break;
        case 1: r = "" + sw2(k, i); break;
        case 2: loop(i); r = ""; break;
        case 3: r = "" + sum(i); break;
        case 4: r = "" + outer(i); break;
        case 5: r = arm(k == 0 ? null : "s", i); break;
        case 6: r = arm2(k != 0, i); break;
        default: r = "" + whileLoop(i); break;
      }
    } catch (RuntimeException e) {
      r = "threw " + e.getMessage();
    }
    System.out.println(which + " " + k + " " + i + " " + r + " | " + log);
  }
  public static void main(String[] args) {
    for (int which = 0; which <= 7; which++) {
      for (int k = 0; k <= 2; k++) {
        for (int i = 0; i <= 4; i++) {
          show(which, k, i);
        }
      }
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
}

// javac closes the resource of a try-with-resources after the protected
// range, in the same run of code as the end of the body, or in a gap of the
// range before a `return`: the close is not covered by the catch that closes
// it again on a throw. Written into the body, a close that throws would run
// twice and suppress itself. A `synchronized` block's catch-all is not cut
// up that way, and its release on the way out of a `try` stays body.
func TestDecompileClosesAResourceOutsideItsTry(t *testing.T) {
	source := roundTrip(t, "Resources", `public class Resources {
  static StringBuilder log = new StringBuilder();
  static final Object LOCK = new Object();
  static class R implements AutoCloseable {
    final int mode;
    final String name;
    R(int mode) { this(mode, ""); }
    R(int mode, String name) { this.mode = mode; this.name = name; log.append("open" + name + ";"); }
    int read() { log.append("read" + name + ";"); if (mode == 1) throw new IllegalStateException("read" + name); return 7; }
    public void close() { log.append("close" + name + ";"); if (mode == 2) throw new IllegalArgumentException("close" + name); }
  }
  static int ret(int mode) {
    try (R r = new R(mode)) {
      return r.read();
    }
  }
  static int fall(int mode) {
    int v;
    try (R r = new R(mode)) {
      v = r.read();
    }
    return v + 1;
  }
  static int given(R r, int k) {
    int v = 0;
    try (r) {
      if (k > 0) {
        v = r.read();
      }
    }
    return v;
  }
  static int two(int first, int second) {
    try (R a = new R(first, "a"); R b = new R(second, "b")) {
      return a.read() + b.read();
    }
  }
  static int caught(int mode) {
    int v = -1;
    try (R r = new R(mode)) {
      v = r.read();
    } catch (IllegalArgumentException e) {
      log.append("caught;");
      v = -2;
    }
    return v;
  }
  static int locked(int mode) {
    synchronized (LOCK) {
      log.append("in;");
      if (mode == 1) {
        throw new IllegalStateException("locked");
      }
      return mode * 3;
    }
  }
  static int lockedTry(int mode) {
    synchronized (LOCK) {
      try {
        return new R(mode).read();
      } catch (IllegalStateException e) {
        log.append("c;");
      }
      return -4;
    }
  }
  static void show(int which, int mode) {
    log.setLength(0);
    String res;
    try {
      switch (which) {
        case 0: res = "" + ret(mode); break;
        case 1: res = "" + fall(mode); break;
        case 2: res = "" + given(new R(mode), 1); break;
        case 3: res = "" + given(new R(mode), 0); break;
        case 4: res = "" + given(null, 0); break;
        case 5: res = "" + two(mode, 0); break;
        case 6: res = "" + two(0, mode); break;
        case 7: res = "" + caught(mode); break;
        case 8: res = "" + locked(mode); break;
        default: res = "" + lockedTry(mode); break;
      }
    } catch (RuntimeException e) {
      res = "threw " + e.getMessage() + " suppressed " + e.getSuppressed().length;
    }
    System.out.println(which + " " + mode + " " + res + " | " + log);
  }
  public static void main(String[] args) {
    for (int which = 0; which <= 9; which++) {
      for (int mode = 0; mode <= 2; mode++) {
        show(which, mode);
      }
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
}

// A conditional used as a test - `if (e == null ? end != null :
// !e.equals(end))`, `o instanceof String s && (p && q ? a == b : p == q)` -
// is a test that picks one of two others, which end in the same two places.
// It was refused as a block entered a second time.
func TestDecompileFoldsAConditionalUsedAsATest(t *testing.T) {
	source := roundTrip(t, "Chooses", `public class Chooses {
  static StringBuilder log = new StringBuilder();
  static Integer end = null;
  static boolean t(String s, int v) { log.append(s); return v > 0; }
  static void setEnd(Integer e) {
    if ((e == null) ? (end != null) : !e.equals(end)) {
      end = e;
      log.append("set;");
    }
  }
  static boolean eq(boolean p1, boolean p2, int v1, int v2, Object o) {
    return o instanceof String s && (p1 && p2 ? v1 == v2 : p1 == p2) && s.length() > 0;
  }
  static int orAfter(int a, int b, int c) {
    if ((a > 0 ? t("x", b) : t("y", c)) || t("z", a + b + c - 5)) {
      return 1;
    }
    return 2;
  }
  static int nested(int a, int b, int c) {
    if (a > 0 ? (b > 0 ? t("p", c) : t("q", -c)) : t("r", b - c)) {
      log.append("then;");
      return 3;
    } else {
      log.append("else;");
      return 4;
    }
  }
  static int loop(int n, boolean up) {
    int i = 0;
    while (up ? i < n : i > -n) {
      i += up ? 1 : -1;
    }
    return i;
  }
  static String neg(int a, int b) {
    if (!(a > b ? t("g", a - 10) : t("l", b - 10))) {
      return "no";
    }
    return "yes";
  }
  public static void main(String[] args) {
    Integer[] ends = {null, 1, 2};
    for (Integer x : ends) {
      for (Integer y : ends) {
        end = x;
        log.setLength(0);
        setEnd(y);
        System.out.println("setEnd " + x + " " + y + " " + end + " " + log);
      }
    }
    Object[] objs = {null, "", "a", 3};
    for (int m = 0; m < 4; m++) {
      for (Object o : objs) {
        System.out.println("eq " + m + " " + o + " " + eq((m & 1) != 0, (m & 2) != 0, m, 1, o) + eq((m & 1) != 0, (m & 2) != 0, 1, 1, o));
      }
    }
    for (int a = -1; a <= 1; a++) {
      for (int b = -1; b <= 1; b++) {
        for (int c = -1; c <= 6; c += 7) {
          log.setLength(0);
          int r1 = orAfter(a, b, c);
          int r2 = nested(a, b, c);
          System.out.println("abc " + a + b + c + " " + r1 + r2 + neg(a * 11, b * 11) + loop(a + 2, b > 0) + " " + log);
        }
      }
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source, "if (arg0 == null ? end != null : !arg0.equals(end)) {")
	wantText(t, source, "if ((arg0 > 0 ? t(\"x\", arg1) : t(\"y\", arg2)) || t(\"z\", arg0 + arg1 + arg2 - 5)) {")
	wantText(t, source, "while (arg1 ? var2 < arg0 : var2 > -arg0) {")
}

// An arm of a conditional used as a test may be a `||` or `&&` of its own;
// javac ends the first arm's chain at the `goto` over the second, and the
// test that falls into it reaches the shared outcome only through it.
func TestDecompileFoldsAShortCircuitInAnArmOfATest(t *testing.T) {
	source := roundTrip(t, "Arms", `public class Arms {
  static StringBuilder log = new StringBuilder();
  static boolean t(String s, int v) { log.append(s); return v > 0; }
  static String strs(String s, String u) {
    if (s == null ? u == null || u.isEmpty() : s.equals(u) && !s.isEmpty()) {
      return "match";
    }
    return "no";
  }
  static int both(int a, int b, int c) {
    if (a > 0 ? t("a", b) && t("b", c) : t("c", b) || t("d", c)) {
      log.append("then;");
      return 1;
    } else {
      log.append("else;");
    }
    return 2;
  }
  static int loop(int n, boolean up) {
    int i = 0;
    while (up ? i < n && t("e", n - i) : i > -n || t("f", i)) {
      i += up ? 1 : -1;
      if (i > 5 || i < -5) {
        break;
      }
    }
    return i;
  }
  public static void main(String[] args) {
    String[] vs = {null, "", "a", "b"};
    for (String s : vs) {
      for (String u : vs) {
        System.out.println(s + " " + u + " " + strs(s, u));
      }
    }
    for (int a = -1; a <= 1; a++) {
      for (int b = -1; b <= 1; b++) {
        for (int c = -1; c <= 1; c++) {
          log.setLength(0);
          System.out.println(a + " " + b + " " + c + " " + both(a, b, c) + " " + loop(a + 2, b > 0) + " | " + log);
        }
      }
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source, "if (arg0 == null ? arg1 == null || arg1.isEmpty() : arg0.equals(arg1) && !arg0.isEmpty()) {")
}

// A float or double comparison is false when an operand is NaN, whichever
// way round it is written, so `!(x < y)` is not `x >= y`. javac picks
// fcmpl/dcmpl or fcmpg/dcmpg so that the branch it compiles goes the right
// way on NaN, and a branch that NaN takes is the negation of a comparison.
func TestDecompileKeepsAFloatComparisonFalseOnNaN(t *testing.T) {
	source := roundTrip(t, "NaNs", `public class NaNs {
  static String plain(double x, double y) { if (x < y) return "A"; return "B"; }
  static String not(double x, double y) { if (!(x < y)) return "A"; return "B"; }
  static String stored(double x, double y) { boolean b = !(x <= y); return b ? "A" : "B"; }
  static String and(double x, double y, boolean p) { if (p && !(x > y)) return "A"; return "B"; }
  static String or(float x, float y, boolean p) { while (!(x >= y) || p) { return "A"; } return "B"; }
  static String value(double x, double y) { return !(x > y) ? "A" : "B"; }
  static String equalsFalse(double x, double y) { if ((x < y) == false) return "A"; return "B"; }
  static String orTrue(double x, double y, boolean c) { if (c ? true : x < y) return "A"; return "B"; }
  static String loop(double x, double y) {
    int i = 0;
    while (true) {
      if (i++ > 2) return "L" + i;
      if (x <= y) break;
    }
    return "B" + i;
  }
  static String doWhile(double x, double y) { int i = 0; do { i++; } while (x > y && i < 3); return "n" + i; }
  static String choice(boolean c, double x, double y) { if (!(c ? x <= y : x >= y)) return "A"; return "B"; }
  static String arm(boolean c, double x, double y, boolean p) { if (!(c ? x < y && p : x > y)) return "A"; return "B"; }
  static String floats(boolean c, float x, float y) { if (!(c ? x < y : x > y)) return "A"; return "B"; }
  public static void main(String[] args) {
    double[] ds = {Double.NaN, -1.0, 0.0, 2.0};
    StringBuilder out = new StringBuilder();
    for (double x : ds) {
      for (double y : ds) {
        for (int k = 0; k < 2; k++) {
          boolean p = k == 1;
          out.append(plain(x, y)).append(not(x, y)).append(stored(x, y)).append(and(x, y, p))
              .append(or((float) x, (float) y, p)).append(value(x, y)).append(equalsFalse(x, y))
              .append(orTrue(x, y, p)).append(loop(x, y)).append(doWhile(x, y)).append(choice(p, x, y))
              .append(arm(p, x, y, !p)).append(arm(p, x, y, p)).append(floats(p, (float) x, (float) y))
              .append('\n');
        }
      }
    }
    System.out.print(out);
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source,
		"if (arg0 < arg1) {",
		"if (!(arg0 < arg1)) {",
		"if (arg2 && !(arg0 > arg1)) {",
		"} while (!(arg0 <= arg1));",
		"if (arg0 ? !(arg1 <= arg2) : !(arg1 >= arg2)) {")
}

// A conditional used as a test may be the first operand of `&&` or `||`.
// Once the first arm is folded, everything that reaches the test after the
// conditional comes from folded tests, and the second arm must not take it
// for a term of its own: it is where the first arm ends too.
func TestDecompileFoldsAConditionalBeforeAShortCircuit(t *testing.T) {
	source := roundTrip(t, "Before", `public class Before {
  static StringBuilder log = new StringBuilder();
  static boolean t(String s, int v) { log.append(s); return v > 0; }
  static int and(int c, int x, int y, int z, int w) {
    if ((t("c", c) ? t("x", x) || t("y", y) : t("z", z)) && t("w", w)) {
      return 5;
    }
    return 6;
  }
  static int or(int c, int x, int y, int z, int w) {
    if ((t("c", c) ? t("x", x) : t("z", z) && t("y", y)) || t("w", w)) {
      log.append("then;");
    } else {
      log.append("else;");
    }
    return 7;
  }
  static int loop(int c, int x, int y, int z, int w) {
    int n = 0;
    while ((t("c", c - n) ? t("x", x - n) || t("y", y - n) : t("z", z - n)) && t("w", w - n)) {
      n++;
    }
    return n;
  }
  public static void main(String[] args) {
    int[] v = {-1, 1, 2};
    for (int c : v) {
      for (int x : v) {
        for (int y : v) {
          for (int z : v) {
            for (int w : v) {
              log.setLength(0);
              String r = and(c, x, y, z, w) + " " + or(c, x, y, z, w) + " " + loop(c, x, y, z, w);
              System.out.println(c + " " + x + " " + y + " " + z + " " + w + " " + r + " | " + log);
            }
          }
        }
      }
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source, "if ((t(\"c\", arg0) ? t(\"x\", arg1) || t(\"y\", arg2) : t(\"z\", arg3)) && t(\"w\", arg4)) {")
}

// `for (..; i.hasNext(); ) { if (i.next() == o) { ..; return true; } }`:
// the jump back to the test is the `if`'s, so the loop's one latch is a
// branch whose other way returns. That way is the `if`'s body, not where
// the loop ends: the test's way out is.
func TestDecompileEndsAWhileWhereItsTestLeaves(t *testing.T) {
	source := roundTrip(t, "Leaves", `import java.util.ArrayList;
import java.util.Iterator;
import java.util.List;
public class Leaves {
  static boolean remove(List<Object> list, Object o) {
    for (Iterator<Object> i = list.iterator(); i.hasNext(); ) {
      if (i.next() == o) {
        i.remove();
        return true;
      }
    }
    return false;
  }
  static boolean contains(List<Object> list, Object o) {
    Iterator<Object> it = list.iterator();
    if (o == null) {
      while (it.hasNext())
        if (it.next() == null)
          return true;
    } else {
      while (it.hasNext())
        if (o.equals(it.next()))
          throw new IllegalStateException("found " + o);
    }
    return false;
  }
  public static void main(String[] args) {
    List<Object> base = new ArrayList<>();
    base.add("a");
    base.add(null);
    base.add("b");
    for (Object o : new Object[] {"a", "b", null, "c"}) {
      List<Object> copy = new ArrayList<>(base);
      String found;
      try {
        found = "" + contains(base, o);
      } catch (IllegalStateException e) {
        found = e.getMessage();
      }
      System.out.println(o + " " + remove(copy, o) + " " + copy + " " + found + " " + contains(new ArrayList<>(), o));
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source, "while (var2.hasNext()) {")
}

// `while (true) { if (a) { ..; } if (b) return x; ..; }`: the `if` at the
// head of the body is not the loop's test. The test after it is where the
// `if`'s body comes back too, so it is no part of a test at the header,
// and the loop is a `while (true)` that the return or a `break` leaves.
func TestDecompileKeepsAnIfAtTheHeadOfAForeverLoop(t *testing.T) {
	source := roundTrip(t, "Head", `public class Head {
  static StringBuilder log = new StringBuilder();
  static boolean t(String s, int v) { log.append(s).append(v).append(';'); return v > 0; }
  static int returns(int n) {
    int i = 0;
    while (true) {
      if (i % 2 == 0) {
        log.append("even;");
      }
      if (t("x", i - n)) {
        return i;
      }
      i++;
    }
  }
  static String breaks(int n) {
    int i = 0;
    while (true) {
      if (i > 1) {
        log.append("big;");
      }
      if (t("y", i - n)) {
        break;
      }
      i++;
    }
    return "after" + i;
  }
  public static void main(String[] args) {
    for (int n = -1; n < 6; n++) {
      log.setLength(0);
      String r = returns(n) + " " + breaks(n);
      System.out.println(n + " " + r + " | " + log);
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source, "while (true) {")
}

// The arms of a conditional used as a test are rendered when the `if` is
// written, against the types their locals have then: a later use can show
// that a local compared with 0 is a boolean - even while the conditional is
// still being folded, from a test after it.
func TestDecompileRendersTheArmsOfATestConditionalLate(t *testing.T) {
	source := roundTrip(t, "Late", `public class Late {
  static StringBuilder log = new StringBuilder();
  static boolean t(String s, boolean v) { log.append(s).append(v).append(';'); return v; }
  static int after(int a, boolean c) {
    boolean flag = true;
    if (a > 0) flag = false;
    if (c ? flag : a < -1) {
      return 1;
    }
    return t("x", flag) ? 2 : 3;
  }
  static int within(int a, boolean c) {
    boolean flag = a > 0;
    boolean other = true;
    if (a == 0) other = false;
    if ((c ? other : flag) && t("y", other)) return 1;
    return 0;
  }
  static int loop(int a, boolean c) {
    boolean flag = false;
    for (int i = 0; i < a; i++) flag = !flag;
    int r = 0;
    while (c ? !flag : a > 3) {
      r++;
      if (r > 2) break;
    }
    log.append(flag);
    return r;
  }
  public static void main(String[] args) {
    for (int a = -2; a <= 5; a++) {
      for (boolean c : new boolean[] {false, true}) {
        log.setLength(0);
        String r = after(a, c) + " " + within(a, c) + " " + loop(a, c);
        System.out.println(a + " " + c + " " + r + " | " + log);
      }
    }
  }
}
`)
	wantNoText(t, source, "cappu:")
	wantText(t, source, "if (arg1 ? var2 : arg0 < -1) {", "if ((arg1 ? var3 : var2 != 0) && t(\"y\", var3)) {")
}

// A condition stored in a variable, or a conditional over one, is rendered
// again when a local in it turns out a boolean after the store. A local read
// as an arm beside a materialized boolean was written as a number there, and
// a boolean found in it later is refused rather than written into an int.
func TestDecompileRendersAStoredConditionLate(t *testing.T) {
	source := roundTrip(t, "Stored", `public class Stored {
  static StringBuilder log = new StringBuilder();
  static boolean t(String s, boolean v) { log.append(s).append(v).append(';'); return v; }
  static int negated(int a, boolean c) {
    boolean f1 = true;
    if (a > 0) f1 = false;
    boolean v = !(c ? !f1 : a < -1);
    return t("u", f1) == v ? 1 : 0;
  }
  static int and(int a, boolean c) {
    boolean f1 = true;
    if (a > 0) f1 = false;
    boolean v = (c ? f1 : a < -1) && a != 1;
    return t("u", f1) == v ? 1 : 0;
  }
  static int chosen(int a, boolean c) {
    boolean f1 = true;
    if (a > 0) f1 = false;
    int r = (c ? f1 : a < -1) ? 5 : 6;
    return t("u", f1) ? r : -r;
  }
  static int counted(int a, boolean c) {
    boolean f1 = true;
    if (a > 0) f1 = false;
    int n = (c ? f1 : a < -1) ? 1 : 0;
    return n + (t("u", f1) ? 2 : 4);
  }
  static int arm(int a, boolean c) {
    boolean f1 = true;
    if (a > 0) f1 = false;
    boolean r = c ? f1 : a < -1;
    return (r ? 1 : 0) + (t("s", f1) ? 2 : 4);
  }
  public static void main(String[] args) {
    for (int a = -2; a <= 3; a++) {
      for (boolean c : new boolean[] {false, true}) {
        log.setLength(0);
        String r = negated(a, c) + " " + and(a, c) + " " + chosen(a, c) + " " + counted(a, c);
        System.out.println(a + " " + c + " " + r + " | " + log);
      }
    }
  }
}
`)
	wantText(t, source,
		"boolean var3 = arg1 ? var2 : arg0 >= -1;",
		"boolean var3 = (arg1 ? var2 : arg0 < -1) && arg0 != 1;",
		"int var3 = (arg1 ? var2 : arg0 < -1) ? 5 : 6;",
		"cappu: a variable used as both a number and a boolean")
	if strings.Count(source, "cappu: ") != 2 {
		t.Errorf("expected arm alone refused:\n%s", source)
	}
}
