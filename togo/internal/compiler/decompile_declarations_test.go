package compiler

import (
	"strings"
	"testing"
)

// roundTrip compiles one source file with javac, decompiles every top-level
// class it wrote with its nested classes beside it, compiles the result again
// and runs both: the text of the class called name comes back, and a program
// that no longer compiles or prints something else fails.
func roundTrip(t *testing.T, name, source string) string {
	t.Helper()
	return roundTripAll(t, name, map[string]string{name + ".java": source})[name]
}

// roundTripAll is roundTrip for several source files, which may declare
// packages: main is the class to run by its qualified name, and the text of
// every top-level class comes back by its simple one.
func roundTripAll(t *testing.T, main string, sources map[string]string, flags ...string) map[string]string {
	t.Helper()
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	classes, decompiled := decompileProgram(t, sources, flags...)
	again := recompile(t, decompiled)
	if actual, expected := runJava(t, again, main), runJava(t, classes, main); actual != expected {
		simple := main[strings.LastIndex(main, ".")+1:]
		t.Errorf("the decompiled program runs differently: %q vs %q\n%s", actual, expected, decompiled[simple])
	}
	return decompiled
}

func wantText(t *testing.T, source string, wanted ...string) {
	t.Helper()
	for _, want := range wanted {
		if !strings.Contains(source, want) {
			t.Errorf("missing %q in:\n%s", want, source)
		}
	}
}

func wantNoText(t *testing.T, source string, unwanted ...string) {
	t.Helper()
	for _, one := range unwanted {
		if strings.Contains(source, one) {
			t.Errorf("unexpected %q in:\n%s", one, source)
		}
	}
}

// The class file of a nested class cannot say `private` or `protected` - its
// own flags hold package access and `public` instead - so the access source
// wrote is the one its outer class records in InnerClasses.
func TestDecompileKeepsTheAccessOfANestedDeclaration(t *testing.T) {
	source := roundTrip(t, "Access", `public class Access {
  protected static class Prot { int x; }
  private static class Priv { int y; }
  private class PrivInner { int z; }
  private enum E { A, B }
  protected interface PI { int v(); }
  private record R(int a) {}
  public static class Pub { private Pub() {} }
  static class Pkg { protected Pkg() {} }
  public static void main(String[] z) {
    PI pi = () -> 4;
    System.out.println(new Prot().x + new Priv().y + new Access().new PrivInner().z + E.B.ordinal() + pi.v()
        + new R(5).a() + new Pub().hashCode() * 0 + new Pkg().hashCode() * 0);
  }
}
`)
	wantText(t, source,
		"protected static class Prot {", "private static class Priv {", "private class PrivInner {",
		"private enum E {", "protected interface PI {", "private record R(int a) {",
		// A constructor whose access is not its class's is source's.
		"private Pub() {", "protected Pkg() {")
	// The constructor javac writes for a class that declares none carries the
	// access of the class, which for a nested class is the recorded one.
	wantNoText(t, source, "Prot() {", "Priv() {", "PrivInner() {", " E() {")
}

// A sealed top-level class whose subclasses are private classes nested in it
// cannot name them in its header: source left `permits` out, and so does this.
// One nested in it can name its private siblings.
func TestDecompileLeavesOutAPermitsClauseThatNamesAPrivateClass(t *testing.T) {
	source := roundTrip(t, "Closed", `public abstract sealed class Closed {
  abstract int area();
  private static final class Square extends Closed { int area() { return 4; } }
  private static final class Dot extends Closed { int area() { return 0; } }
  sealed interface Inner permits A, B {}
  private record A() implements Inner {}
  private record B() implements Inner {}
  public static void main(String[] z) {
    Closed c = new Square();
    Closed d = new Dot();
    Inner i = new A();
    System.out.println(c.area() + d.area() + " " + (i instanceof A) + Closed.class.getPermittedSubclasses().length);
  }
}
`)
	wantText(t, source, "public abstract sealed class Closed {", "sealed interface Inner permits Closed.A, Closed.B {")
}

// The constructor javac gives an enum that declares none only hands its name
// and ordinal on; one that takes or does anything more is source's.
func TestDecompileLeavesOutTheConstructorJavacGivesAnEnum(t *testing.T) {
	source := roundTrip(t, "Plain", `public enum Plain {
  A, B;
  enum WithState { X(1), Y(2); final int n; WithState(int n) { this.n = n; } }
  enum Counting { P, Q; static int made; int own; Counting() { own = 7; } }
  public static void main(String[] z) {
    System.out.println(B.ordinal() + WithState.Y.n + Counting.Q.own + valueOf("A").name());
  }
}
`)
	wantNoText(t, source, "Plain()")
	wantText(t, source, "private WithState(int arg2) {", "private Counting() {")
}

// A record whose last component is variable arity has a canonical constructor
// that is: the header says `String... xs`, and a caller passes the elements.
func TestDecompileWritesAVarargsRecordComponent(t *testing.T) {
	source := roundTrip(t, "Var", `public class Var {
  record Words(int n, String... xs) {}
  record Checked(String... xs) { Checked { if (xs.length == 0) throw new IllegalArgumentException(); } }
  record Plain(String[] xs) {}
  public static void main(String[] z) {
    System.out.println(new Words(1, "a", "b").xs().length + new Checked("c").xs()[0] + new Plain(z).xs().length);
  }
}
`)
	wantText(t, source, "record Words(int n, String... xs) {", "record Checked(String... xs) {",
		"record Plain(String[] xs) {")
}

// A sealed class whose permitted subclass sits in a private class cannot name
// it either; one that another file declares a subclass of has to name them
// all, and then the private one is declared with the package access its class
// file has.
func TestDecompileWritesPermitsAroundPrivateClasses(t *testing.T) {
	deep := roundTrip(t, "Deep", `public sealed class Deep {
  private static class Holder { static final class Sub extends Deep {} }
  public static void main(String[] z) { System.out.println(Deep.class.getPermittedSubclasses().length + new Holder.Sub().toString().length() * 0); }
}
`)
	wantText(t, deep, "public sealed class Deep {", "private static class Holder {")
	two := roundTrip(t, "Two", `public sealed class Two {
  private static final class P extends Two {}
  public static void main(String[] z) { System.out.println(Two.class.getPermittedSubclasses().length + new P().hashCode() * 0 + new TwoOther().hashCode() * 0); }
}
final class TwoOther extends Two {}
`)
	wantText(t, two, "public sealed class Two permits Two.P, TwoOther {", "\nfinal static class P extends Two {")
}

// The constructor javac writes for a class that declares none throws nothing,
// declares no type parameter and, in an inner class, only stores the instance
// it was created against first. One that says more is source's and stays.
func TestDecompileKeepsAConstructorThatOnlyLooksGenerated(t *testing.T) {
	source := roundTrip(t, "Ctors", `import java.io.IOException;
public class Ctors {
  int base = 3;
  class Reads { int twice() { return base * 2; } }
  class Throwing { Throwing() throws IOException {} }
  private static class Priv { private Priv() throws IOException {} }
  static class Generic { <T> Generic() {} }
  public static void main(String[] z) {
    try {
      new Ctors().new Throwing(); new Priv(); new Generic();
      System.out.println(new Ctors().new Reads().twice() + Throwing.class.getDeclaredConstructors()[0].getExceptionTypes().length);
    } catch (IOException e) { System.out.println("io"); }
  }
}
`)
	wantText(t, source, "Throwing() throws IOException {", "private Priv() throws IOException {", "Generic() {")
	wantNoText(t, source, "Reads() {")
}

// The array of a variable arity record component takes annotations like a
// parameter's, in front of its dots.
func TestDecompileWritesAnAnnotatedVarargsRecordComponent(t *testing.T) {
	source := roundTrip(t, "Marked", `import java.lang.annotation.*;
public class Marked {
  @Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE_USE) @interface A {}
  record Words(String @A ... xs) {}
  public static void main(String[] z) throws Exception {
    System.out.println(new Words("a", "b").xs().length
        + Words.class.getRecordComponents()[0].getAnnotatedType().getAnnotations().length);
  }
}
`)
	wantText(t, source, "record Words(String @Marked.A ... xs) {")
}

// javac folds an initializer it can - a conditional on a constant, a `&&`
// with a constant false - into the constant it comes to, or into an
// expression of constants. Written as the initializer, that would make the
// field a constant variable, whose reads javac inlines: reading it would no
// longer initialize its interface. Each interface prints when it is
// initialized, and only its folded field is read. A field whose value names
// something is no constant and stays as it is.
func TestDecompileKeepsAFoldedInterfaceFieldNoConstant(t *testing.T) {
	source := roundTrip(t, "Folded", `public class Folded {
  static final boolean DEBUG = false;
  interface Level { int V = DEBUG ? Integer.parseInt("7") : 0; Object I = init("level"); }
  interface Log { boolean V = DEBUG && Boolean.getBoolean("log"); Object I = init("log"); }
  interface Name { String V = DEBUG ? String.valueOf(1) : "a b"; Object I = init("name"); }
  interface Mark { char V = DEBUG ? (char) Integer.parseInt("7") : 'm'; Object I = init("mark"); }
  interface Rate { double V = DEBUG ? Math.random() : Double.NaN; Object I = init("rate"); }
  interface Sum { int V = (DEBUG ? Integer.parseInt("7") : 2) + 1; Object I = init("sum"); }
  interface Flip { long V = ~(DEBUG ? Long.parseLong("7") : 2L) * 3; Object I = init("flip"); }
  interface Plain { int[] SIZES = {16, 24}; int V = SIZES.length; Object I = init("plain"); }
  static Object init(String name) { System.out.println(name); return null; }
  public static void main(String[] args) {
    System.out.println(Level.V);
    System.out.println(Log.V);
    System.out.println(Name.V);
    System.out.println(Mark.V);
    System.out.println(Rate.V);
    System.out.println(Sum.V);
    System.out.println(Flip.V);
    System.out.println(Plain.V);
  }
}
`)
	wantText(t, source, "int V = true ? 0 : (", "boolean V = true ? false : (", `String V = true ? "a b" : (`,
		"char V = true ? 'm' : (", "int V = true ? (2 + 1) : (", "int V = SIZES.length;")
}

// An interface has no static initializer: what its `<clinit>` assigns its
// fields is written back as their initializers, in the order they are
// declared - an array, a call, a lambda, an anonymous class, and a field read
// by the next one. A nested interface is one too.
func TestDecompileWritesAnInterfacesStaticInitializerAsItsFields(t *testing.T) {
	source := roundTrip(t, "Fields", `import java.util.List;
import java.util.function.IntUnaryOperator;
public class Fields {
  interface Sizes {
    int BLOCK = 16;
    int[] KEYS = {16, 24, 32};
    List<String> NAMES = List.of("a", "b");
    IntUnaryOperator TWICE = x -> 2 * x;
    Runnable HELLO = new Runnable() { public void run() { System.out.print("hello "); } };
    int SUM = KEYS[0] + KEYS[2];
  }
  public static void main(String[] args) {
    Sizes.HELLO.run();
    System.out.println(Sizes.BLOCK + " " + Sizes.KEYS.length + " " + Sizes.NAMES + " " + Sizes.TWICE.applyAsInt(4) + " " + Sizes.SUM);
  }
}
`)
	wantText(t, source, "int[] KEYS = new int[]{16, 24, 32};", "int SUM = KEYS[0] + KEYS[2];")
	if strings.Contains(source, "static {") {
		t.Errorf("an interface declares a static initializer:\n%s", source)
	}
}

// A class's supertypes are written raw, so their methods take the erased
// types, which only the bridges javac wrote override: without them a class
// implementing `Comparable<Ver>` or `Function<String, Integer>` with methods
// of the narrower types does not compile, and one extending `Base<String>`
// does not override its method at all - a call through Base runs Base's. So
// a bridge is written as a method of its own; one that only narrows the
// return type is not, which source overrides as it is, also where it calls
// an inherited method. Nor one of a class that names no generic supertype
// itself: a File's compareTo is generic still, and javac writes the bridge.
func TestDecompileWritesTheBridgeARawSupertypeNeeds(t *testing.T) {
	source := roundTrip(t, "Ver", `import java.util.*;
import java.util.function.*;
public class Ver implements Comparable<Ver> {
  final int v;
  Ver(int v) { this.v = v; }
  public int compareTo(Ver o) { return Integer.compare(v, o.v); }
  @Override public Ver clone() { return new Ver(v); }
  static class Base<T> { String set(T t) { return "base"; } }
  static class Sub extends Base<String> { String set(String s) { return "sub" + s.length(); } }
  static class Up implements Function<String, Integer>, Supplier<Number> {
    public Integer apply(String s) { return s.length(); }
    public Integer get() { return 5; }
  }
  interface Selfish<T> { T self(); }
  static class A { public A self() { return this; } public String toString() { return "a"; } }
  static class B extends A implements Selfish<A> {}
  static class Shell extends java.io.File {
    Shell() { super("s"); }
    public int compareTo(java.io.File f) { return 7; }
  }
  public static void main(String[] args) {
    List<Ver> l = new ArrayList<>(List.of(new Ver(3), new Ver(1)));
    Collections.sort(l);
    Base<String> b = new Sub();
    Function<String, Integer> f = new Up();
    Supplier<Number> g = new Up();
    System.out.println(l.get(0).v + b.set("xy") + f.apply("abc") + g.get() + new Ver(2).clone().v);
    Selfish<A> s = new B();
    Comparable<java.io.File> c = new Shell();
    System.out.println(s.self() + "" + c.compareTo(new java.io.File("x")));
  }
}
`)
	wantText(t, source, "public int compareTo(Object", "String set(Object", "public Object apply(Object")
	wantNoText(t, source, "Object clone()", "Object get()", "Number get()")
}
