package compiler

import "testing"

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
