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
// with a constant false - into the constant it comes to. Written as the
// initializer, that constant would make the field a constant variable, whose
// reads javac inlines: reading it would no longer initialize the interface,
// and the program would print without "initialized" first.
func TestDecompileKeepsAFoldedInterfaceFieldNoConstant(t *testing.T) {
	source := roundTrip(t, "Folded", `public class Folded {
  interface Flags {
    boolean DEBUG = false;
    int LEVEL = DEBUG ? Integer.parseInt("7") : 0;
    boolean LOG = DEBUG && Boolean.getBoolean("log");
    String NAME = DEBUG ? String.valueOf(LEVEL) : "-";
    char MARK = DEBUG ? (char) LEVEL : 'm';
    double RATE = DEBUG ? Math.random() : Double.NaN;
    Object INIT = Folded.init();
  }
  static Object init() { System.out.println("initialized"); return null; }
  public static void main(String[] args) {
    System.out.println(Flags.LEVEL);
    System.out.println(Flags.LOG + Flags.NAME + Flags.MARK + Flags.RATE);
  }
}
`)
	wantText(t, source, "int LEVEL = true ? 0 : (", "Integer) null;", "char MARK = true ? 'm' : (", "Character) null;")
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
