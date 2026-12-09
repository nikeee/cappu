package compiler

import (
	"fmt"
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
// (#76).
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
      int s = buf;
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
// callee's overloads, which this file does not have: doPrivileged takes a
// PrivilegedAction and a PrivilegedExceptionAction, and both fit (#76).
func TestDecompileRefusesAPartialBodyPassingALambda(t *testing.T) {
	source := roundTrip(t, "Priv", `import java.security.AccessController;
import java.security.PrivilegedAction;
public class Priv {
  @SuppressWarnings("removal")
  static String prop(String[] keys) {
    if (keys == null) return "-";
    String v = AccessController.doPrivileged((PrivilegedAction<String>) () -> System.getProperty("java.version"));
    for (String k : keys) {
      class Join { String of(String a, String b) { return a + b; } }
      v = new Join().of(v, k);
    }
    return v;
  }
  public static void main(String[] args) {
    System.out.println(args.length > 0 ? prop(null) : "-");
  }
}
`)
	wantRefusedWhole(t, source, 1)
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

// javac refuses a clause for a checked exception the body of its `try` cannot
// throw, and the throw a part is written as is unchecked: a cut that takes
// the last call that throws it takes the whole `try` (#96). Cut are the
// `try` whose body is the part alone, whose rest calls only what throws
// nothing, or something else, the one whose two parts are its only throwers,
// the one whose rest throws only into a `try` of its own that catches it, or
// calls a method two interfaces declare and only one of them with the
// exception, the one with a thrower only in front of it, and a multi-catch
// one of whose classes nothing else throws. A part stays where a call outside
// it throws a subclass or a superclass of the clause's class, or calls what
// the siblings do not read, where a `throw new` throws it, and in a `try`
// that catches only an unchecked exception, an error, or a class neither the
// siblings nor the JDK's table know.
func TestDecompileCutsTheWholeTryThatNoLongerThrowsWhatItCatches(t *testing.T) {
	source := roundTrip(t, "Thrown", `import java.io.FileReader;
import java.io.IOException;
public class Thrown {
  static class Base extends Exception {}
  static class Sub extends Base {}
  static class Other extends Exception {}
  static class Bad extends IllegalStateException {}
  static class Fatal extends Error {}
  interface Throws { int m() throws Base; }
  interface Quiet { int m(); }
  static abstract class Both implements Throws, Quiet {}
  static int plain(int v) { return v + 1; }
  static int base(int v) throws Base { if (v < 0) throw new Base(); return v; }
  static int sub(int v) throws Sub { if (v < 0) throw new Sub(); return v; }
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
  static int unrelated(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class U { int u(int x) throws Base { return base(x); } }
        r = new U().u(v);
      }
      r = other(r);
    } catch (Base e) {
      r = -203;
    } catch (Other e) {
      r = 1;
    }
    return r;
  }
  static int subclass(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class S { int s(int x) throws Base { return base(x); } }
        r = new S().s(v);
      }
      r = sub(r);
    } catch (Base e) {
      r = -204;
    }
    return r;
  }
  static int superclass(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class P { int p(int x) throws Sub { return sub(x); } }
        r = new P().p(v);
      }
      r = base(r);
    } catch (Sub e) {
      r = -205;
    } catch (Base e) {
      r = 2;
    }
    return r;
  }
  static int unread(String p) {
    if (p == null) return -1;
    int r = 0;
    try {
      if (p.length() > 2) {
        class F { int f(String s) throws IOException { if (s.isEmpty()) throw new IOException(); return 6; } }
        r = new F().f(p);
      }
      new FileReader(p).close();
    } catch (IOException e) {
      r = -206;
    }
    return r;
  }
  static int unchecked(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class B { int b(int x) { if (x > 9) throw new Bad(); return x; } }
        r = new B().b(v);
      }
    } catch (Bad e) {
      r = -207;
    }
    return r;
  }
  static int error(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class E { int e(int x) { if (x > 9) throw new Fatal(); return x; } }
        r = new E().e(v);
      }
    } catch (Fatal e) {
      r = -209;
    }
    return r;
  }
  static int twice(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class T1 { int t(int x) throws Base { return base(x); } }
        r = new T1().t(v);
      }
      if (v > 3) {
        class T2 { int t(int x) throws Base { return base(x); } }
        r = new T2().t(v);
      }
    } catch (Base e) {
      r = -208;
    }
    return r;
  }
  static int inner(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      try {
        r = base(v + r);
      } catch (Base e) {
        r = 5;
      }
      if (v > 2) {
        class I { int i(int x) throws Base { return base(x); } }
        r = new I().i(v);
      }
    } catch (Base e) {
      r = -210;
    }
    return r;
  }
  static int both(Both b, int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class M { int m(int x) throws Base { return base(x); } }
        r = new M().m(v);
      }
      r += b.m();
    } catch (Base e) {
      r = -211;
    }
    return r;
  }
  static int before(int v) throws Base {
    if (v < -100) return -1;
    int r = base(v);
    try {
      if (v > 2) {
        class O { int o(int x) throws Base { return base(x); } }
        r = new O().o(v);
      }
    } catch (Base e) {
      r = -212;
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
    } catch (Base | Other e) {
      r = -213;
    }
    return r;
  }
  static int thrownNew(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v < -50) throw new Base();
      if (v > 2) {
        class N { int n(int x) throws Base { return base(x); } }
        r = new N().n(v);
      }
    } catch (Base e) {
      r = -214;
    }
    return r;
  }
  static int unknown(int v) {
    if (v < -100) return -1;
    int r = 0;
    try {
      if (v > 2) {
        class K { int k(int x) { return x + 1; } }
        r = new K().k(v);
      }
    } catch (com.sun.jdi.VMDisconnectedException e) {
      r = -215;
    }
    return r;
  }
  public static void main(String[] args) throws Exception {
    System.out.println(only(null) + quiet(-200) + unrelated(-200) + subclass(-200) + superclass(-200)
        + unread(null) + unchecked(-200) + twice(-200) + error(-200) + inner(-200) + both(null, -200)
        + before(-200) + multi(-200) + thrownNew(-200) + unknown(-200));
  }
}
`)
	for _, caught := range []string{"-201;", "-202;", "-203;", "-208;", "-210;", "-211;", "-212;", "-213;"} {
		if strings.Contains(source, caught) {
			t.Errorf("a clause nothing written throws for is written (%s):\n%s", caught, source)
		}
	}
	wantText(t, source, "-204;", "-205;", "-206;", "-207;", "-209;", "-214;", "-215;")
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
		"com/sun/jna/Native":               false,
		"Foo":                              false,
		"javax/annotation/processing/Junk": true,
	} {
		if got := jdkClass(name); got != want {
			t.Errorf("jdkClass(%q) = %v, want %v", name, got, want)
		}
	}
}
