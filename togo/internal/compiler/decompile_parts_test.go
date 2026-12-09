package compiler

import (
	"bytes"
	"fmt"
	"path/filepath"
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

// wantRefusedWhole asserts that every body of source is refused whole: written
// around their parts, they would not compile.
func wantRefusedWhole(t *testing.T, source string, bodies int) {
	t.Helper()
	if strings.Count(source, "cappu: part not decompiled") != 0 || strings.Count(source, `"cappu: not decompiled"`) != bodies {
		t.Errorf("want %d bodies refused whole and no part:\n%s", bodies, source)
	}
}

// A local or an anonymous class has only its binary name, which nothing
// resolves: the body around the part refused for it would name it in the
// statements it writes (#76).
func TestDecompileRefusesAPartialBodyNamingALocalClass(t *testing.T) {
	source := roundTrip(t, "Named", `public class Named {
  static int counted(int n) {
    if (n < 0) return -1;
    class Count { int c; }
    Count[] cols = new Count[n];
    for (int i = 0; i < n; i++) cols[i] = new Count();
    return cols.length;
  }
  public static void main(String[] args) {
    System.out.println(args.length > 0 ? counted(-1) : 0);
  }
}
`)
	wantRefusedWhole(t, source, 1)
}

// javac reaches a protected member of a superclass in another package from an
// inner class through an accessor it writes, which this file does not declare
// (#76). One that reads or assigns the member is written as the access it
// makes; one that increments it stays a call.
func TestDecompileRefusesAPartialBodyCallingAnAccessor(t *testing.T) {
	source := roundTripAll(t, "q.Outer", map[string]string{
		"Base.java": `package p;
public class Base { protected int buf = 7; }
`,
		"Outer.java": `package q;
public class Outer extends p.Base {
  class In {
    int get(int[] a) {
      if (a == null) return -1;
      int s = buf++;
      for (int x : a) {
        class One { int of() { return 1; } }
        s += new One().of();
      }
      return s;
    }
  }
  public static void main(String[] args) {
    System.out.println(args.length > 0 ? new Outer().new In().get(null) : 0);
  }
}
`,
	})["Outer"]
	wantRefusedWhole(t, source, 1)
}

// Which overload a bare lambda argument binds is javac's choice among the
// callee's overloads, which this file does not have (#76). Where the JDK's
// overloads are known to take a lambda alike - doPrivileged takes a
// PrivilegedAction and a PrivilegedExceptionAction, as does Subject.doAs -
// the lambda is written with its interface, and the body around a part with
// it, unless the lambda's own body passes another one as it is, or a method
// of an anonymous class the body writes does - one that is written: a method
// refused whole passes nothing.
func TestDecompileRefusesAPartialBodyPassingALambda(t *testing.T) {
	source := roundTrip(t, "Priv", `import java.security.AccessController;
import java.security.PrivilegedAction;
import java.util.Optional;
import javax.security.auth.Subject;
public class Priv {
  static String prop(String[] keys) {
    if (keys == null) return "-";
    String v = Optional.ofNullable(System.getProperty("java.version")).map(s -> s + "!").orElse("?");
    for (String k : keys) {
      class Join { String of(String a, String b) { return a + b; } }
      v = new Join().of(v, k);
    }
    return v;
  }
  @SuppressWarnings("removal")
  static String named(String[] keys) {
    if (keys == null) return "-";
    String v = AccessController.doPrivileged((PrivilegedAction<String>) () -> System.getProperty("java.version"));
    for (String k : keys) {
      class Join { String of(String a, String b) { return a + b; } }
      v = new Join().of(v, k);
    }
    return v;
  }
  @SuppressWarnings("removal")
  static Object nested(String[] keys) {
    if (keys == null) return "-";
    Object v = AccessController.doPrivileged((PrivilegedAction<Object>) () -> Optional.of("x").map(s -> s + "!").orElse("?"));
    for (String k : keys) {
      class Join { String of(Object a, String b) { return a + b; } }
      v = new Join().of(v, k);
    }
    return v;
  }
  static Object anon(String[] keys) throws Exception {
    if (keys == null) return "-";
    java.util.concurrent.Callable<Object> c = new java.util.concurrent.Callable<Object>() {
      public Object call() { return Optional.of("x").map(s -> s + "!").orElse("?"); }
    };
    Object v = c.call();
    for (String k : keys) {
      class Join { String of(Object a, String b) { return a + b; } }
      v = new Join().of(v, k);
    }
    return v;
  }
  static Object whole(String[] keys) throws Exception {
    if (keys == null) return "-";
    java.util.concurrent.Callable<Object> c = new java.util.concurrent.Callable<Object>() {
      public Object call() {
        Object v = Optional.of("x").map(s -> s + "!").orElse("?");
        for (String k : keys) {
          class Join { String of(Object a, String b) { return a + b; } }
          v = new Join().of(v, k);
        }
        return v;
      }
    };
    Object v = c.call();
    for (String k : keys) {
      class Join2 { String of(Object a, String b) { return a + b; } }
      v = new Join2().of(v, k);
    }
    return v;
  }
  static Object callable() throws Exception {
    return java.util.concurrent.Executors.callable((PrivilegedAction<Object>) () -> "c").call();
  }
  @SuppressWarnings("removal")
  static Object subject() {
    return Subject.doAs(new Subject(), (PrivilegedAction<Object>) () -> "doas");
  }
  @SuppressWarnings("removal")
  static Object block() {
    return AccessController.doPrivileged((PrivilegedAction<Object>) () -> { System.out.print(""); return null; });
  }
  public static void main(String[] args) throws Exception {
    System.out.println(args.length > 0 ? prop(null) + named(null) + nested(null) + anon(null) + whole(null) : "-" + block() + subject()
        + callable());
  }
}
`)
	if strings.Count(source, "cappu: part not decompiled") != 2 || strings.Count(source, `"cappu: not decompiled"`) != 4 {
		t.Errorf("want prop, nested, anon and whole's call refused whole and a part of named and whole:\n%s", source)
	}
	wantText(t, source, "doPrivileged((PrivilegedAction) () -> System.getProperty", "doPrivileged((PrivilegedAction) () -> {",
		"callable((PrivilegedAction) () -> ")
}

// A part throws where the program went on. A `catch` around it that catches
// that throw, or a cleanup that does not let it pass, would have the program go
// on somewhere else with no word of it: the part is then the whole `try`,
// handlers and all (#76).
func TestDecompileCutsTheWholeTryThatWouldCatchAPart(t *testing.T) {
	source := roundTrip(t, "Caught", `import java.util.List;
public class Caught {
  static int runtime(int[] a) {
    if (a == null) return -1;
    int r = 0;
    try {
      if (a.length > 2) {
        class L { int g() { return 5; } }
        r = new L().g();
      }
      r += 1;
    } catch (RuntimeException e) {
      r = -101;
    }
    return r;
  }
  static String exception(String s) {
    if (s == null) return "-";
    String out = "start";
    try {
      for (int i = 0; i < s.length(); i++) {
        class C { String up(char c) { return String.valueOf(Character.toUpperCase(c)); } }
        out = out + new C().up(s.charAt(i));
      }
    } catch (Exception e) {
      out = "failed";
    }
    return out;
  }
  static int throwable(int n) {
    int total = 0;
    for (int k = 0; k < n; k++) {
      try {
        while (total < k * 10) {
          class Step { int by() { return 3; } }
          total += new Step().by();
        }
      } catch (Throwable t) {
        total -= 103;
      }
    }
    return total;
  }
  static int unsupported(List<Integer> xs) {
    if (xs == null) return -1;
    int s = 0;
    try {
      if (xs.size() > 0) {
        class Sum { int of(List<Integer> l) { int t = 0; for (int x : l) t += x; return t; } }
        s = new Sum().of(xs);
      }
    } catch (UnsupportedOperationException e) {
      s = 104;
    }
    return s;
  }
  @SuppressWarnings("finally")
  static int returns(int n) {
    if (n < 0) return -1;
    int r = 1;
    try {
      for (int i = 0; i < n; i++) {
        class K { int k() { return 2; } }
        r *= new K().k();
      }
    } finally {
      return r + 1005;
    }
  }
  @SuppressWarnings("finally")
  static String continues(String[] xs) {
    if (xs == null) return "-";
    String acc = "";
    for (int j = 0; j < 2; j++) {
      try {
        if (xs.length > 0) {
          class J { String j(String s) { return s + "!"; } }
          acc = acc + new J().j(xs[0]);
        }
      } finally {
        acc = acc + j + "@";
        continue;
      }
    }
    return acc;
  }
  static int code = 3;
  static void exits(int k) {
    if (k < 0) return;
    int r = 0;
    try {
      if (k > 1) {
        class E { int e() { return 5; } }
        r = new E().e();
      }
      r += 1;
      System.out.println("r " + r);
      code = 0;
    } finally {
      System.out.println("exit " + code);
      System.exit(code);
    }
  }
  static void shutdown(int c) {
    System.out.println("down " + c);
    Runtime.getRuntime().halt(c);
  }
  static void stop(int c) { shutdown(c); }
  static void exitsThrough(int k) {
    if (k < 0) return;
    int r = 0;
    try {
      if (k > 1) {
        class F { int f() { return 5; } }
        r = new F().f();
      }
      r += 1;
      System.out.println("t " + r);
      code = 0;
    } finally {
      stop(code);
    }
  }
  public static void main(String[] args) {
    exits(-1);
    exitsThrough(-1);
    System.out.println(runtime(null) + exception(null) + throwable(0) + unsupported(null) + returns(-1) + continues(null));
  }
}
`)
	for _, caught := range []string{"-101;", `"failed"`, "103;", "104;", "1005;", `"@"`, `"exit "`, `"t "`} {
		if strings.Contains(source, caught) {
			t.Errorf("a handler that catches the part is written (%s):\n%s", caught, source)
		}
	}
}

// A `finally` that ends the program through a method of another class would
// let no throw out, the same as one that calls System.exit itself (#96). Each
// shape sits in a `finally` of its own, so that each check is the only one that
// can see it: a call into another class of the package, into a method that
// class only inherits, into a default method, one of a superinterface, the
// more specific of two, into an abstract one, into a nested class, into a
// library under javax., and a chain of calls deeper than exitsTheProgram
// follows, which counts as exiting though it ends in nothing. A call into a
// helper that returns leaves the `try` written around the part, and so do a
// class's own method in front of an interface's default that exits and a
// chain as deep into a package of the JDK's, whose calls are taken to return.
// A class of the JDK's follows the calls into its own nested classes, also
// after a call from another class has named them, and the very method it calls.
func TestDecompileCutsTheWholeTryWhoseFinallyExitsThroughACall(t *testing.T) {
	shapes := []struct {
		name, finally string
		exits         bool
	}{
		{"other", "ExitsUtil.shutdown(code);", true},
		{"inherited", "ExitsUtil.halt(code);", true},
		{"byDefault", "new ExitsImpl().bye(code);", true},
		{"bySuperDefault", "new ExitsImpl2().bye(code);", true},
		{"bySpecific", "new ExitsSpecC().m(code);", true},
		{"byOwn", "new ExitsOwn().bye(code);", false},
		{"byStatic", "new ExitsR().m(code);", false},
		{"byPrivate", "new ExitsR2().m(code);", false},
		{"byAbstract", "closer.close(code);", true},
		{"nested", "Helper.down(code);", true},
		{"deep", "l1(code);", true},
		{"returns", "ExitsUtil.log(code);", false},
		{"library", "javax.acme.Quit.quit(code);", true},
		{"jdk", "sun.cappu.Deep.a(code);", false},
	}
	var source, calls strings.Builder
	source.WriteString(`public class Exits {
  static int code = 3;
  static ExitsCloser closer;
  static class Helper { static void down(int c) { System.out.println("down " + c); System.exit(c); } }
  static void l1(int c) { l2(c); }
  static void l2(int c) { l3(c); }
  static void l3(int c) { l4(c); }
  static void l4(int c) { l5(c); }
  static void l5(int c) { System.out.println("l5 " + c); }
`)
	for _, shape := range shapes {
		fmt.Fprintf(&source, `  static void %[1]s(int k) {
    if (k < 0) return;
    int r = 0;
    try {
      if (k > 1) {
        class L { int g() { return 5; } }
        r = new L().g();
      }
      r += 1;
      System.out.println("%[1]s " + r);
      code = 0;
    } finally {
      %[2]s
    }
  }
`, shape.name, shape.finally)
		fmt.Fprintf(&calls, "    %s(-1);\n", shape.name)
	}
	source.WriteString("  public static void main(String[] args) {\n" + calls.String() + `    System.out.println("done");
  }
}

class ExitsBase {
  static void halt(int c) {
    System.out.println("halt " + c);
    Runtime.getRuntime().halt(c);
  }
}

class ExitsUtil extends ExitsBase {
  static void shutdown(int c) {
    System.out.println("exit " + c);
    System.exit(c);
  }
  static void log(int c) {
    System.out.println("log " + c);
  }
}

interface ExitsBye {
  default void bye(int c) {
    System.out.println("bye " + c);
    System.exit(c);
  }
}

class ExitsImpl implements ExitsBye {}

interface ExitsBye2 extends ExitsBye {}

class ExitsImpl2 implements ExitsBye2 {}

class ExitsOwn implements ExitsBye {
  public void bye(int c) {
    System.out.println("own " + c);
  }
}

interface ExitsSpecA {
  default void m(int c) {
    System.out.println("a " + c);
  }
}

interface ExitsSpecB extends ExitsSpecA {
  default void m(int c) {
    System.out.println("b " + c);
    System.exit(c);
  }
}

class ExitsSpecBase implements ExitsSpecB {}

class ExitsSpecC extends ExitsSpecBase implements ExitsSpecA {}

interface ExitsP {
  static void m(int c) {
    System.exit(c);
  }
}

interface ExitsQ {
  default void m(int c) {
    System.out.println("q " + c);
  }
}

class ExitsR implements ExitsP, ExitsQ {}

interface ExitsP2 {
  private void m(int c) {
    System.exit(c);
  }

  default void z() {
    m(0);
  }
}

class ExitsR2 implements ExitsP2, ExitsQ {}

abstract class ExitsCloser {
  abstract void close(int c);
}
`)
	decompiled := roundTripAll(t, "Exits", map[string]string{
		"Exits.java": source.String(),
		"Quit.java": `package javax.acme;
public class Quit {
  public static void quit(int c) { System.out.println("quit " + c); System.exit(c); }
}
`,
		"Own.java": `package sun.cappu;
public class Own {
  static int code = 3;
  public static class Inner {
    public static void x(int c) { System.out.println("x " + c); }
    public static void y(int c) { System.out.println("y " + c); System.exit(c); }
  }
  public static void run(int k) {
    if (k < 0) return;
    int r = 0;
    try {
      if (k > 1) {
        class L { int g() { return 5; } }
        r = new L().g();
      }
      r += 1;
      System.out.println("own " + r);
      code = 0;
    } finally {
      acme.Helper.h(code);
      Inner.y(code);
    }
  }
}
`,
		"Helper.java": `package acme;
public class Helper {
  public static void h(int c) {
    sun.cappu.Own.Inner.x(c);
    if (c > 100) sun.cappu.Own.Inner.y(c);
  }
}
`,
		"Deep.java": `package sun.cappu;
public class Deep {
  public static void a(int c) { b(c); }
  static void b(int c) { d(c); }
  static void d(int c) { e(c); }
  static void e(int c) { f(c); }
  static void f(int c) { System.out.println("f " + c); }
}
`,
	})
	text := decompiled["Exits"]
	for _, shape := range shapes {
		if written := strings.Contains(text, `"`+shape.name+` "`); written == shape.exits {
			t.Errorf("%s: the try around the part is written: %v, want %v", shape.name, written, !shape.exits)
		}
	}
	if parts := strings.Count(text, "cappu: part not decompiled"); parts != len(shapes) {
		t.Errorf("want %d parts, one in each method, got %d:\n%s", len(shapes), parts, text)
	}
	if own := decompiled["Own"]; strings.Contains(own, `"own "`) || !strings.Contains(own, "cappu: part not decompiled") {
		t.Errorf("the try of a JDK class whose finally exits through its own nested class is written:\n%s", own)
	}
}

// Two tries that begin at one pc are two statements: the inner one that
// catches the part is left out, and the outer one, which does not, is written
// around it.
func TestDecompileCutsOnlyTheInnerOfTwoTriesAtOnePc(t *testing.T) {
	source := roundTrip(t, "Same", `public class Same {
  static int same(int k) {
    if (k < 0) return -1;
    int r = 0;
    try {
      try {
        if (k > 1) {
          class L { int g() { return 5; } }
          r = new L().g();
        }
        r += 1;
      } catch (RuntimeException e) {
        r = -100;
      }
    } catch (Error e) {
      r = -200;
    }
    return r;
  }
  public static void main(String[] args) {
    System.out.println(same(-1));
  }
}
`)
	wantText(t, source, "-200;", "part not decompiled")
	if strings.Contains(source, "-100;") {
		t.Errorf("the handler that catches the part is written:\n%s", source)
	}
}

// The JDK's classes are those of java/, jdk/ and sun/, and of the packages of
// its table; a library may live under javax/ or com/sun/ as well (#96).
func TestJdkClassIsTheJdksPackages(t *testing.T) {
	for name, want := range map[string]bool{
		"java/lang/String":                 true,
		"jdk/internal/misc/Unsafe":         true,
		"sun/nio/ch/Net":                   true,
		"javax/swing/JFrame":               true,
		"org/w3c/dom/Node":                 true,
		"javax/servlet/Servlet":            false,
		"javax/annotation/Nullable":        false,
		"javax/xml/bind/JAXBContext":       false,
		"com/sun/jna/Native":               false,
		"Foo":                              false,
		"javax/annotation/processing/Junk": true,
	} {
		if got := jdkClass(name); got != want {
			t.Errorf("jdkClass(%q) = %v, want %v", name, got, want)
		}
	}
}

// javac refuses a clause for a checked exception the body of its `try` cannot
// throw, and the throw a part is written as is unchecked: where the part held
// the only call that throws it (#96), the part throws each class the tries
// around it catch in an `if (false)` as well, which javac counts and compiles
// to nothing. The try stays, with every clause: around the part alone, around
// it and a call that throws nothing or something else, a multi-catch, a
// clause an inner try's rethrow reaches, and nested tries both catching it.
// Not a part in a handler, which no clause of its own try covers, and not a
// try whose clause throws what it caught again, there or in a try inside it:
// javac takes that to throw only what the body can, which the part's throw
// would widen past what the method declares, so the try is cut instead. Where
// the method declares the class or Exception, the class is unchecked, a try
// around catches it, or the variable's slot is only taken over by another one
// that is thrown, the try stays - not for a class that is a Throwable and no
// Exception, which `throws Exception` does not cover. A lambda or an
// anonymous class the variable is handed to may throw it as precisely, and
// cuts the try too; a concatenation, a constructor of another class or a
// lambda made after it that does not take it does not.
func TestDecompileKeepsTheClausesOfATryAroundAPart(t *testing.T) {
	source := roundTrip(t, "Thrown", `import java.io.IOException;
public class Thrown {
  interface Opener { int open() throws java.io.FileNotFoundException; }
  static Opener kept;
  static class Odd extends Throwable {}
  static class OddSub extends Odd {}
  static int oddSub(int v) throws OddSub { if (v < 0) throw new OddSub(); return v; }
  static class Base extends Exception {}
  static class Other extends Exception {}
  static int plain(int v) { return v + 1; }
  static int base(int v) throws Base { if (v < 0) throw new Base(); return v; }
  static int other(int v) throws Other { if (v < 0) throw new Other(); return v; }
  static int only(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class R { int r(String s) throws IOException { if (s.isEmpty()) throw new IOException(); return 5; } }
        r = new R().r(p);
      }
    } catch (IOException e) {
      r = -201;
    }
    return r;
  }
  static int quiet(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class Q { int q(int x) throws Base { return base(x); } }
        r = new Q().q(v);
      }
      r = plain(r);
    } catch (Base e) {
      r = -202;
    }
    return r;
  }
  static int multi(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class U { int u(int x) throws Base { return base(x); } }
        r = new U().u(v);
      }
      r = other(r);
    } catch (Other | Base e) {
      r = -203;
    }
    return r;
  }
  static int rethrown(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      try {
        r = base(v + r);
      } catch (Base e) {
        r = 5;
        throw e;
      }
      if (v > 2) {
        class I { int i(int x) throws Base { return base(x); } }
        r = new I().i(v);
      }
    } catch (Base e) {
      r = -204;
    }
    return r;
  }
  static int nested(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      try {
        if (v > 2) {
          class N { int n(int x) throws Base { return base(x); } }
          r = new N().n(v);
        }
      } catch (Base e) {
        r = -205;
      }
      r = base(r);
    } catch (Base e) {
      r = -206;
    }
    return r;
  }
  static int handled(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      new java.io.FileInputStream(p).close();
    } catch (IOException e) {
      if (p.length() > 2) {
        class H { int h(String s) { return s.length(); } }
        r = new H().h(p);
      }
      r += 7;
    }
    return r;
  }
  static int again(String p) throws java.io.FileNotFoundException {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class A { int a(String s) { return s.length(); } }
        r = new A().a(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -207;
      throw e;
    }
    return r;
  }
  static int declared(String p) throws IOException {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class D { int d(String s) { return s.length(); } }
        r = new D().d(p);
      }
      new java.io.FileInputStream(p).close();
    } catch (IOException e) {
      r = -208;
      throw e;
    }
    return r;
  }
  static int inner(String p) throws java.io.FileNotFoundException {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class J { int j(String s) { return s.length(); } }
        r = new J().j(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -209;
      try {
        r = Integer.parseInt(p);
      } catch (NumberFormatException n) {
        throw e;
      }
    }
    return r;
  }
  static int reused(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class S { int s(int x) { return x; } }
        r = new S().s(v);
      }
      Thread.sleep(0);
    } catch (InterruptedException e) {
      r = -210;
    }
    if (r < -1000) {
      RuntimeException x = new IllegalStateException();
      throw x;
    }
    return r;
  }
  static int general(String p) throws Exception {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class G { int g(String s) { return s.length(); } }
        r = new G().g(p);
      }
      new java.io.FileInputStream(p).close();
    } catch (IOException e) {
      r = -211;
      throw e;
    }
    return r;
  }
  static int odd(int v) throws Exception, OddSub {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class O { int o(int x) { return x; } }
        r = new O().o(v);
      }
      r = oddSub(r);
    } catch (Odd e) {
      r = -212;
      throw e;
    }
    return r;
  }
  static int errored(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class E { int e(int x) { return x; } }
        r = new E().e(v);
      }
      r = plain(r);
    } catch (Error e) {
      r = -213;
      throw e;
    }
    return r;
  }
  static int wrapped(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      try {
        if (p.length() > 2) {
          class W { int w(String s) { return s.length(); } }
          r = new W().w(p);
        }
        new java.io.FileInputStream(p);
      } catch (IOException e) {
        r = -214;
        throw e;
      }
    } catch (IOException o) {
      r = -215;
    }
    return r;
  }
  static int captured(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class L { int l(String s) { return s.length(); } }
        r = new L().l(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -216;
      String tag = p;
      kept = () -> { System.out.print(e == null ? tag : ""); throw e; };
    }
    return r;
  }
  static int handed(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class H { int h(String s) { return s.length(); } }
        r = new H().h(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -217;
      kept = new Opener() { public int open() throws java.io.FileNotFoundException { throw e; } };
    }
    return r;
  }
  static int reported(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class P { int p(String s) { return s.length(); } }
        r = new P().p(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -218;
      System.out.println("failed " + e);
      throw new IllegalStateException(e);
    }
    return r;
  }
  static int stored(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class S { int s(String s) { return s.length(); } }
        r = new S().s(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -219;
      Object s = e;
      Runnable q = () -> {};
      q.run();
      System.out.println(s);
    }
    return r;
  }
  static int superArgument(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class A { int a(String s) { return s.length(); } }
        r = new A().a(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -220;
      throw new IllegalStateException(e) {};
    }
    return r;
  }
  static void note(Object o, String s) {}
  @SuppressWarnings("removal")
  static int logged(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class G { int g(String s) { return s.length(); } }
        r = new G().g(p);
      }
      new java.io.FileInputStream(p);
    } catch (IOException e) {
      r = -221;
      note(e, java.security.AccessController.doPrivileged((java.security.PrivilegedAction<String>) () -> "failed"));
    }
    return r;
  }
  public static void main(String[] args) throws Throwable {
    System.out.println(only(null) + quiet(-200) + multi(-200) + rethrown(-200) + nested(-200) + handled(null) + again(null) +
        declared(null) + inner(null) + reused(-200) + general(null) + odd(-200) + errored(-200) + wrapped(null)
        + captured(null) + handed(null) + reported(null) + stored(null) + superArgument(null) + logged(null));
  }
}
`)
	wantText(t, source, "if (false) throw (IOException) null;", "if (false) throw (Thrown.Base) null;",
		"if (false) throw (Thrown.Other) null;", "-201;", "-202;", "-203;", "-204;", "-205;", "-206;", "+= 7;",
		"-208;", "-210;", "-211;", "-213;", "-214;", "-215;", "-218;", "-219;", "-220;", "-221;")
	wantNoText(t, source, "-207;", "-209;", "-212;", "-216;", "-217;")
}

// A local interface holding a constant - a holder javac initializes lazily -
// is declared in the method, which this phase does not restore: the body
// reading it is refused, not written with the binary name nothing resolves.
// So is one reading a class declared in it or in an anonymous class, making
// one, or calling a local record's or enum's static method, also as a method
// reference. A top-level class named like a local one is none, beside or
// not, unless its name begins with the reading class's and a `$`, also read
// by a top-level `Top$X` without InnerClasses. A local
// class decompiled on its own would name its own members by the binary
// name too. A file stripped of its InnerClasses tells a local class by its
// name, also one declared in it, not javac's switch map nor a member class,
// and of its nest by NestHost or, stripped of that too, by its own name up
// to a `$` and a digit, also of an anonymous class in a local one.
func TestDecompileRefusesABodyReadingALocalInterface(t *testing.T) {
	source := roundTrip(t, "Lazy", `public class Lazy {
  static String get() {
    interface Holder { String VALUE = String.valueOf(System.nanoTime() > 0); }
    return Holder.VALUE;
  }
  static int boxed() {
    interface Outer { class Box { static final String V = String.valueOf(System.nanoTime() > 0); } }
    return Outer.Box.V.length();
  }
  static int twice() {
    record R(int x) { static int twice(int y) { return y * 2; } }
    return R.twice(21);
  }
  static int count() {
    enum C { A, B }
    return C.values().length;
  }
  static int anon() {
    Object o = new Object() {
      class In { static final String W = String.valueOf(System.nanoTime() > 0); }
      public String toString() { return In.W; }
    };
    return o.toString().length();
  }
  static java.util.function.IntUnaryOperator ref() {
    record R2(int x) { static int twice(int y) { return y * 2; } }
    return R2::twice;
  }
  static int made() {
    class Holder3 { static class Box3 { int v = 3; } }
    return new Holder3.Box3().v;
  }
  public static void main(String[] args) {
    System.out.println(args.length > 0 ? get() + boxed() + twice() + count() + anon() + ref().applyAsInt(1) + made() : "-");
  }
}
`)
	wantRefusedWhole(t, source, 7)
	wantNoText(t, source, "Lazy$1")
	classes, _ := decompileProgram(t, map[string]string{
		"Use.java":     "public class Use { static int top() { return Top$1B.X + Top$1B.x() + User$1B.X; } }\n",
		"Top$X.java":   "public class Top$X { static int top() { return Top$1B.X; } }\n",
		"User$1B.java": "public class User$1B { public static final int X = Integer.parseInt(\"5\"); }\n",
		"Top$1B.java":  "public class Top$1B { public static final int X = Integer.parseInt(\"3\"); public static int x() { return 4; } }\n",
		"Lz.java": `public class Lz {
  static int held() {
    class Holder2 {
      static class Box { static final String V = String.valueOf(System.nanoTime() > 0); }
      static int len() { return Box.V.length(); }
    }
    return Holder2.len();
  }
  static int boxed() {
    class Holder4 { static class Box4 { static int X = Integer.parseInt("4"); } }
    return Holder4.Box4.X;
  }
  static int pick(java.util.concurrent.TimeUnit unit) {
    switch (unit) { case SECONDS: return 1; default: return 0; }
  }
  static class Mem { static int X = Integer.parseInt("6"); }
  static int mem() { return Mem.X; }
}
`,
		"Lw.java": `public class Lw {
  static Object make() {
    class Holder5 { static int Y = Integer.parseInt("5"); }
    class Loc { Object in() { return new Object() { public String toString() { return "" + Holder5.Y; } }; } }
    return new Object() { public String toString() { return "" + Holder5.Y + new Loc().in(); } };
  }
}
`,
	})
	at := filepath.Join(classes, "Use.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Use"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "Top$1B.X + Top$1B.x()")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Use", text, classes)
	beside := SiblingsBeside(at, "Use")
	notBeside := func(binary string) ([]byte, bool) {
		if binary == "Top$1B" || binary == "User$1B" {
			return nil, false
		}
		return beside(binary)
	}
	if text, err = DecompileWith(readFile(t, at), notBeside); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "Top$1B.X + Top$1B.x()")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "notBeside"), "Use", text, classes)
	at = filepath.Join(classes, "Top$X.class")
	if text, err = DecompileWith(readFile(t, at), notBeside); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "return Top$1B.X;")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "top"), "Top$X", text, classes)
	at = filepath.Join(classes, "Lz.class")
	stripped := bytes.ReplaceAll(readFile(t, at), []byte("InnerClasses"), []byte("InnerClassez"))
	if text, err = DecompileWith(stripped, SiblingsBeside(at, "Lz")); err != nil {
		t.Fatal(err)
	}
	wantRefusedWhole(t, text, 2)
	wantNoText(t, text, "Lz$1Holder2.len()", "Lz$1Holder4$Box4.X")
	at = filepath.Join(classes, "Lw$1.class")
	stripped = bytes.ReplaceAll(readFile(t, at), []byte("InnerClasses"), []byte("InnerClassez"))
	if text, err = DecompileWith(stripped, SiblingsBeside(at, "Lw$1")); err != nil {
		t.Fatal(err)
	}
	wantRefusedWhole(t, text, 1)
	stripped = bytes.ReplaceAll(stripped, []byte("NestHost"), []byte("NestHosz"))
	if text, err = DecompileWith(stripped, SiblingsBeside(at, "Lw$1")); err != nil {
		t.Fatal(err)
	}
	wantRefusedWhole(t, text, 1)
	at = filepath.Join(classes, "Lw$1Loc$1.class")
	stripped = bytes.ReplaceAll(readFile(t, at), []byte("InnerClasses"), []byte("InnerClassez"))
	stripped = bytes.ReplaceAll(stripped, []byte("NestHost"), []byte("NestHosz"))
	if text, err = DecompileWith(stripped, SiblingsBeside(at, "Lw$1Loc$1")); err != nil {
		t.Fatal(err)
	}
	wantRefusedWhole(t, text, 1)
	at = filepath.Join(classes, "Lz$1Holder2.class")
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Lz$1Holder2")); err != nil {
		t.Fatal(err)
	}
	wantRefusedWhole(t, text, 1)
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Lz$1Holder2", text, classes)
}
