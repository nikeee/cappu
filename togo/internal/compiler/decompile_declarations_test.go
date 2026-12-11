package compiler

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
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
// by the next one. A nested interface is one too. What javac leaves of
// `ON && false` - the condition tested for nothing, then `false` - is written
// back as that, which reads ON and is no constant.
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
    boolean ON = Boolean.getBoolean("fields.on");
    boolean TRACE = ON && false;
    boolean ALSO = ON || true;
    boolean BOTH = (ON || KEYS.length > 2) && false;
  }
  public static void main(String[] args) {
    Sizes.HELLO.run();
    System.out.println(Sizes.BLOCK + " " + Sizes.KEYS.length + " " + Sizes.NAMES + " " + Sizes.TWICE.applyAsInt(4) + " " + Sizes.SUM);
    System.out.println(Sizes.TRACE + " " + Sizes.ALSO + " " + Sizes.BOTH);
  }
}
`)
	wantText(t, source, "int[] KEYS = new int[]{16, 24, 32};", "int SUM = KEYS[0] + KEYS[2];",
		"boolean TRACE = ON && false;", "boolean ALSO = !ON || true;", "BOTH = (!ON && KEYS.length > 2) && false;")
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
// an inherited method. A raw supertype is raw all the way up, so a bridge for
// what it extends with type arguments of its own is written too. Not one a
// supertype written as it is reaches, also beside one written raw: a File's
// or a Delayed's compareTo is generic still, and so is an enum's interface,
// and javac writes the bridge. A type of the JDK's the siblings do not read
// reaches it where a generic type above it declares the method (`Delayed`
// below Comparable), not otherwise (`Runnable`, `RuntimeException`), and a
// private method reaches nothing. A
// bridge to an inherited method calls it virtually, as javac's own bridge in
// a subclass that overrides it would, and leaves the annotations javac copied
// onto it. One that hands a parameter on to a wider one of the superclass
// casts it, where the head writes that superclass raw (as it is, the call
// would take the bridge itself), and is not written where it does not:
// that superclass's method is generic, and javac writes the bridge.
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
  static class Shell extends java.io.File implements Supplier<String> {
    Shell() { super("s"); }
    public int compareTo(java.io.File f) { return 7; }
    public String get() { return "g"; }
  }
  static class Later implements java.util.concurrent.Delayed, java.util.concurrent.Callable<String> {
    public long getDelay(java.util.concurrent.TimeUnit u) { return 0; }
    public int compareTo(java.util.concurrent.Delayed o) { return 4; }
    public String call() { return "c"; }
  }
  enum None implements PrimitiveIterator.OfInt {
    A;
    public boolean hasNext() { return false; }
    public int nextInt() { return 0; }
    public void forEachRemaining(IntConsumer c) { c.accept(6); }
  }
  static class Plain extends java.io.File {
    Plain() { super("p"); }
    public int compareTo(java.io.File f) { return 8; }
  }
  static class G<T extends Comparable<T>> extends java.io.File {
    G() { super("g"); }
    public int compareTo(java.io.File f) { return 9; }
  }
  static class Took { public void accept(String s) { System.out.print("took" + s); } }
  static class Passed extends Took implements Consumer<String> {}
  static class Over extends Passed { public void accept(String s) { System.out.print("over" + s); } }
  static void pass(Consumer<String> c) { c.accept("x"); }
  interface Timed extends Comparable<Timed> { long at(); }
  interface Job<V> extends Timed { V run(); }
  static class Work implements Job<String>, java.io.Serializable {
    public long at() { return 2; }
    public int compareTo(Timed o) { return Long.compare(at(), o.at()); }
    public String run() { return "w"; }
  }
  record Pt(int x) implements Comparable<Pt> { public int compareTo(Pt o) { return x - o.x; } }
  static class Task implements Runnable, Comparable<Task> {
    public void run() {}
    public int compareTo(Task o) { return 10; }
  }
  static class Ex extends RuntimeException implements Function<String, Integer> {
    public Integer apply(String s) { return 11; }
  }
  static class Base3<C> { public boolean go(C c) { return c != null; } }
  interface Go<T> { boolean go(Consumer<? super T> c); }
  static class Of3<T> extends Base3<Consumer<? super T>> implements Go<T> {}
  static class PB { private Object apply(Object o) { return o; } }
  static class PC extends PB implements Function<String, Object> { public Object apply(String s) { return "pc"; } }
  interface Spread<T> { String m(T... ts); }
  static class Lists implements Spread<List<String>> {
    @SafeVarargs public final String m(List<String>... s) { return "lists" + s.length; }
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
    Comparable<java.util.concurrent.Delayed> later = new Later();
    Comparable<java.io.File> gen = new G<String>(), plain = new Plain();
    Spread<List<String>> spread = new Lists();
    System.out.println(later.compareTo(new Later()) + "" + gen.compareTo(new java.io.File("y"))
        + spread.m(List.of(), List.of()) + new Shell().get() + plain.compareTo(new java.io.File("z")));
    IntConsumer print = i -> System.out.println(i);
    None.A.forEachRemaining(print);
    Comparable<Timed> work = new Work();
    Comparable<Pt> pt = new Pt(5);
    System.out.println(work.compareTo(new Work()) + "" + pt.compareTo(new Pt(1)) + new Work().run());
    Comparable<Task> task = new Task();
    Function<String, Integer> ex = new Ex();
    Function<String, Object> pc = new PC();
    System.out.println(task.compareTo(new Task()) + "" + ex.apply("e") + pc.apply("p"));
    Go<String> go = new Of3<>();
    Consumer<Object> ignore = x -> {};
    System.out.println(go.go(ignore));
    pass(new Over());
    pass(new Passed());
    System.out.println();
  }
}
`)
	wantText(t, source, "public int compareTo(Object", "String set(Object", "public Object apply(Object",
		"this.go((Object) ")
	wantNoText(t, source, "Object clone()", "Object get()", "Number get()", "super.accept", "Object call()")
	// Decompiled on its own, against the classes it was compiled with, an enum
	// names its interface as it is - `Enum<Order>` is in its signature, not in
	// its head - and javac writes its bridge. An outline shows what source
	// declared, which no bridge is.
	classes, _ := decompileProgram(t, map[string]string{"Order.java": `import java.util.Comparator;
interface Pick extends Comparator<Order> {}
public enum Order implements Pick {
  A;
  public int compare(Order x, Order y) { return 0; }
}
`, "Lone.java": `public class Lone implements Comparable<Lone> { public int compareTo(Lone o) { return 0; } }
`, "Task.java": `public class Task implements Runnable, Comparable<Task> {
  public void run() {}
  public int compareTo(@Tag Task o) { return 0; }
}
`, "Tag.java": `@java.lang.annotation.Retention(java.lang.annotation.RetentionPolicy.RUNTIME) public @interface Tag {}
`, "Rec.java": `class Base2<T extends CharSequence> { public String m(T t) { return "base"; } }
class Mid2 extends Base2<String> {}
interface I2<T extends String> { String m(T t); }
public class Rec extends Mid2 implements I2<String> {}
`, "SpInt.java": `import java.util.Spliterator;
import java.util.function.*;
public class SpInt implements Spliterator.OfInt, Supplier<String> {
  public boolean tryAdvance(IntConsumer c) { return false; }
  public Spliterator.OfInt trySplit() { return null; }
  public long estimateSize() { return 0; }
  public int characteristics() { return 0; }
  public String get() { return "s"; }
}
`, "MyCal.java": `public class MyCal extends java.util.GregorianCalendar implements java.util.function.Supplier<String> {
  public int compareTo(java.util.Calendar c) { return 7; }
  public String get() { return "c"; }
}
`, "MyNumber.java": `public class MyNumber extends Number implements Comparable<Number> {
  public int compareTo(Number o) { return 1; }
  public int intValue() { return 0; }
  public long longValue() { return 0; }
  public float floatValue() { return 0; }
  public double doubleValue() { return 0; }
}
`, "Arr.java": `interface P extends java.util.function.Function<String[], Integer> {}
public class Arr implements P, java.util.function.Supplier<String> {
  public Integer apply(String[] s) { return s.length; }
  public String get() { return "a"; }
}
`, "Ord.java": `interface Q<T> extends java.util.Comparator<T> {}
interface R extends Q<Ord> {}
public class Ord implements R, java.util.function.Supplier<String> {
  public int compare(Ord a, Ord b) { return 0; }
  public String get() { return "o"; }
}
`, "D6.java": `class Mid6 extends java.util.Date {}
public class D6 extends Mid6 implements java.util.function.Supplier<String> {
  public int compareTo(java.util.Date d) { return 6; }
  public String get() { return "d"; }
}
`, "PVX.java": `class PVB<C> { public String m(C c) { return "pvb" + c; } }
interface PV { String m(String s); }
public class PVX extends PVB<String> implements PV {}
`, "Leo.java": `interface PL extends java.util.function.Function<Leo, Integer> {}
public class Leo implements PL, java.util.function.Supplier<String> {
  public Integer apply(Leo s) { return 1; }
  public String get() { return "l"; }
}
`, "Two.java": `interface Cmp<T> { int compareTo(T a, T b); }
public class Two extends java.util.GregorianCalendar implements Cmp<String> {
  public int compareTo(String a, String b) { return 2; }
}
`, "S7.java": `abstract class Base7<T> { abstract String m(T t); }
class Mid7 extends Base7<String> { String m(String s) { return "mid"; } }
public class S7 extends Mid7 implements java.util.function.Supplier<String> {
  String m(String s) { return "s7"; }
  public String get() { return "s"; }
}
`, "W.java": `interface Named extends java.util.function.Supplier<String> {}
interface Handler<T> { void handle(T t); }
public class W implements Named, Handler<String> {
  public String get() { return "w"; }
  public void handle(String s) {}
}
`, "MidX.java": `package q;
public class MidX extends p.PVC<String> {}
`, "PX.java": `package p;
interface GX<T> { String m(T t); }
public class PX extends q.MidX implements GX<String> { public String m(String s) { return "x" + s; } }
`, "Base8.java": `package p;
public abstract class Base8<T> { protected abstract String m(T t); }
`, "Mid8.java": `package q;
public class Mid8 extends p.Base8<String> { protected String m(String s) { return "mid"; } }
`, "S8.java": `public class S8 extends q.Mid8 implements java.util.function.Supplier<String> {
  protected String m(String s) { return "s8"; }
  public String get() { return "s"; }
}
`, "LibF.java": `public interface LibF<T> { int run(T t); }
`, "LibUser.java": `interface LP extends LibF<LibUser> {}
public class LibUser implements LP, java.util.function.Supplier<String> {
  public int run(LibUser u) { return 1; }
  public String get() { return "u"; }
}
`, "LibArr.java": `interface LQ extends LibF<String[][]> {}
public class LibArr implements LQ, java.util.function.Supplier<String> {
  public int run(String[][] s) { return 2; }
  public String get() { return "a"; }
}
`, "PI.java": `public class PI implements java.util.PrimitiveIterator.OfInt, java.util.function.Supplier<String> {
  public int nextInt() { return 0; }
  public boolean hasNext() { return false; }
  public void forEachRemaining(java.util.function.IntConsumer c) {}
  public String get() { return "p"; }
}
`, "SpInt2.java": `import java.util.Spliterator;
import java.util.function.*;
public class SpInt2 extends java.util.Spliterators.AbstractIntSpliterator implements Supplier<String> {
  SpInt2() { super(0, 0); }
  public boolean tryAdvance(IntConsumer c) { return false; }
  public void forEachRemaining(IntConsumer c) {}
  public String get() { return "s"; }
}
`, "MyB.java": `public class MyB extends javax.script.SimpleBindings implements java.util.function.Supplier<String> {
  public Object put(String k, Object v) { return v; }
  public String get() { return "b"; }
}
`, "Tif.java": `interface TI extends java.util.function.ToIntFunction<Tif> {}
public class Tif implements TI, java.util.function.Supplier<String> {
  public int applyAsInt(Tif t) { return 1; }
  public String get() { return "t"; }
}
`, "Leaf.java": `abstract class Node implements java.util.Map.Entry<String, Integer> {}
public class Leaf extends Node implements Comparable<Leaf> {
  public String getKey() { return "k"; }
  public Integer getValue() { return 1; }
  public Integer setValue(Integer v) { return v; }
  public int compareTo(Leaf o) { return 0; }
}
`, "Em.java": `enum Color { RED }
class EM extends java.util.EnumMap<Color, String> { EM() { super(Color.class); } }
public class Em extends EM implements Comparable<Em> {
  public String put(Color c, String s) { return s; }
  public int compareTo(Em o) { return 0; }
}
`, "PVC.java": `package p;
public class PVC<C> { String m(C c) { return "pvc"; } }
`, "PVY.java": `package q;
interface G<T> { String m(T t); }
class Mid extends p.PVC<String> {}
public class PVY extends Mid implements G<String> { public String m(String s) { return "pvy" + s; } }
`})
	at := filepath.Join(classes, "Order.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Order"))
	if err != nil {
		t.Fatal(err)
	}
	wantNoText(t, text, "compare(Object")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Order", text, classes)
	at = filepath.Join(classes, "Lone.class")
	if text, err = DecompileOutline(readFile(t, at), SiblingsBeside(at, "Lone")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "compareTo(Lone")
	wantNoText(t, text, "compareTo(Object")
	// Runnable, which the siblings do not read, does not keep Task's bridge
	// out, and the bridge has none of the method's annotations, its
	// parameters' neither.
	at = filepath.Join(classes, "Task.class")
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Task")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "compareTo(Object")
	if n := strings.Count(text, "@Tag"); n != 1 {
		t.Errorf("want @Tag once, on compareTo(Task):\n%s", text)
	}
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Task", text, classes)
	// Rec's bridge m(String) calls the m(CharSequence) it inherits: as a
	// method of its own, `this.m(arg0)` would call itself.
	at = filepath.Join(classes, "Rec.class")
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Rec")); err != nil {
		t.Fatal(err)
	}
	wantNoText(t, text, "m(String")
	// Of the JDK's plain types the supertypes are known: Spliterator.OfInt's
	// tryAdvance and GregorianCalendar's compareTo are generic above them
	// (javac writes the bridge), also behind a sibling without a signature,
	// and Number has none. A type argument a sibling hands on names the class
	// the bridge narrows to, or an array of it, by its whole name (Leo, not
	// eo) - of a library's type, LibF read nowhere; one of the JDK's reaches
	// a method of its name and parameters that takes a type variable, as
	// jdknames.txt lists them (ToIntFunction's applyAsInt, Map.Entry's
	// setValue, EnumMap's put(Enum, Object) of a bounded type variable), and
	// no other: Supplier<String> no handle(String). A plain interface's `m(String)` is not generic: it asks
	// for the bridge to PVB's raw m(Object). Calendar's compareTo takes one
	// parameter, not Cmp's two, and a package-private m(C) is not inherited
	// from another package, also through a class of another package between
	// (PX): neither keeps the bridge out. Of the same package it is, and a
	// protected one of any.
	for _, one := range []struct {
		name    string
		written bool
		bridge  string
	}{
		{"SpInt", false, "tryAdvance(Object"}, {"MyCal", false, "compareTo(Object"},
		{"MyNumber", true, "compareTo(Object"}, {"Arr", false, "apply(Object"}, {"Ord", false, "compare(Object"},
		{"D6", false, "compareTo(Object"}, {"PVX", true, "m(String"}, {"Leo", false, "apply(Object"},
		{"Two", true, "compareTo(Object arg0, Object"}, {"q/PVY", true, "m(Object"},
		{"S7", false, "m(Object"}, {"W", true, "handle(Object"}, {"p/PX", true, "m(Object"}, {"S8", false, "m(Object"},
		{"LibUser", false, "run(Object"}, {"LibArr", false, "run(Object"}, {"PI", false, "forEachRemaining(Object"},
		{"SpInt2", false, "forEachRemaining(Object"}, {"MyB", false, "put(Object"}, {"Tif", false, "applyAsInt(Object"},
		{"Leaf", false, "setValue(Object"}, {"Em", false, "put(Enum"},
	} {
		at = filepath.Join(classes, filepath.FromSlash(one.name)+".class")
		beside := SiblingsBeside(at, one.name)
		library := func(binary string) ([]byte, bool) {
			if binary == "LibF" {
				return nil, false
			}
			return beside(binary)
		}
		if text, err = DecompileWith(readFile(t, at), library); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, one.bridge) != one.written {
			t.Errorf("%s: want the bridge %s written %v:\n%s", one.name, one.bridge, one.written, text)
		}
		compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), path.Base(one.name), text, classes)
	}
}

// A class reads the JDK's methods of the release it was compiled for, and
// the supertypes of that release: ArrayList has an addFirst from 21 on, so
// St, compiled for 17, needs the bridge Stack's addFirst asks for, which
// javac of 17 does not write, and K21, compiled for 21, has javac write it.
// ForkJoinPool is a ScheduledExecutorService only from 25, CompletableFuture
// has a completeOnTimeout from 9. javax.xml.bind left the JDK with 11: a
// library's XmlAdapter beside a class compiled for 17 is read as the JDK's of
// 10, whose API it has. Ad's unmarshal needs no bridge javac does not write
// itself, Cm's compare of a Comparator beside it does, also compiled for 10.
// Ov, compiled with `-target 8` but not `--release`, is below a class the
// JDK gained in 9, read as of the newest: javac writes visitRecordComponent's
// bridge itself. Each main has the method called through the type above
// (Cm's and Cn's by the JDK's sort), which takes the bridge.
func TestDecompileWritesTheBridgeTheJDKOfItsReleaseNeeds(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	adapter := `package javax.xml.bind.annotation.adapters;
public abstract class XmlAdapter<V, B> {
  public abstract B unmarshal(V v) throws Exception;
  public abstract V marshal(B v) throws Exception;
}
`
	comparing := func(name string) string {
		return strings.ReplaceAll(`abstract class BaseCm extends javax.xml.bind.annotation.adapters.XmlAdapter<String, Integer> {
  public String marshal(Integer v) { return "" + v; }
  public Integer unmarshal(String v) { return Integer.valueOf(v); }
}
public class Cm extends BaseCm implements java.util.Comparator<String> {
  public int compare(String a, String b) { return a.length() - b.length(); }
  public static void main(String[] a) {
    java.util.List<String> l = new java.util.ArrayList<>(java.util.List.of("ccc", "a", "bb"));
    l.sort(new Cm());
    System.out.print(l);
  }
}
`, "Cm", name)
	}
	for _, c := range []struct {
		release, name, source, bridge string
		written                       bool
		lib                           string
	}{
		{"17", "St", `interface Stack<T> { void addFirst(T t); }
class Base17 extends java.util.ArrayList<String> {}
public class St extends Base17 implements Stack<String> {
  public void addFirst(String s) { System.out.print("st" + s); }
  static void call(Stack<String> s) { s.addFirst("x"); }
  public static void main(String[] args) { call(new St()); }
}
`, `addFirst\([\w.]*Object `, true, ""},
		{"21", "K21", `class BaseK21 extends java.util.ArrayList<String> {}
public class K21 extends BaseK21 implements Comparable<K21> {
  public void addFirst(String s) { System.out.print("k" + s); }
  public int compareTo(K21 o) { return 0; }
  static void call(java.util.List<String> l) { l.addFirst("x"); }
  public static void main(String[] a) { call(new K21()); }
}
`, `addFirst\([\w.]*Object `, false, ""},
		{"17", "F17", `import java.util.concurrent.*;
class MyCall implements Callable<String> { public String call() { return "x"; } }
interface Sched<T extends Callable<?>> { void schedule(T c, long d, TimeUnit u); }
public class F17 extends ForkJoinPool implements Sched<MyCall> {
  public void schedule(MyCall c, long d, TimeUnit u) { System.out.print("f" + c.call()); }
  static void call(Sched<MyCall> s) { s.schedule(new MyCall(), 1, TimeUnit.SECONDS); }
  public static void main(String[] a) { call(new F17()); }
}
`, `schedule\([\w.]*Callable `, true, ""},
		{"8", "C8", `import java.util.concurrent.*;
interface Timed<T> { CompletableFuture<T> completeOnTimeout(T v, long t, TimeUnit u); }
class Base8 extends CompletableFuture<String> {}
public class C8 extends Base8 implements Timed<String> {
  public CompletableFuture<String> completeOnTimeout(String v, long t, TimeUnit u) { System.out.print("c" + v); return this; }
  static void call(Timed<String> x) { x.completeOnTimeout("x", 1, TimeUnit.SECONDS); }
  public static void main(String[] a) { call(new C8()); }
}
`, `completeOnTimeout\([\w.]*Object `, true, ""},
		{"17", "Ad", `abstract class BaseAd extends javax.xml.bind.annotation.adapters.XmlAdapter<String, Integer> {
  public String marshal(Integer v) { return "" + v; }
}
public class Ad extends BaseAd implements Comparable<Ad> {
  public Integer unmarshal(String v) { System.out.print("a" + v); return 1; }
  public int compareTo(Ad o) { return 0; }
  static Integer call(javax.xml.bind.annotation.adapters.XmlAdapter<String, Integer> x) throws Exception { return x.unmarshal("x"); }
  public static void main(String[] a) throws Exception { call(new Ad()); }
}
`, `unmarshal\([\w.]*Object `, false, adapter},
		{"17", "Cm", comparing("Cm"), "Object arg0, ", true, adapter},
		{"10", "Cn", comparing("Cn"), "Object arg0, ", true, adapter},
		{"t8", "Ov", `import javax.lang.model.element.*;
import javax.lang.model.util.*;
abstract class BaseOv extends AbstractElementVisitor9<Object, String> {
  public Object visitPackage(PackageElement e, String p) { return null; }
  public Object visitType(TypeElement e, String p) { return null; }
  public Object visitVariable(VariableElement e, String p) { return null; }
  public Object visitExecutable(ExecutableElement e, String p) { return null; }
  public Object visitTypeParameter(TypeParameterElement e, String p) { return null; }
  public Object visitModule(ModuleElement e, String p) { return null; }
}
public class Ov extends BaseOv implements Comparable<Ov> {
  public Object visitRecordComponent(RecordComponentElement e, String p) { System.out.print(p); return p; }
  public int compareTo(Ov o) { return 0; }
  static Object call(ElementVisitor<Object, String> r) { return r.visitRecordComponent(null, "x"); }
  public static void main(String[] a) { call(new Ov()); }
}
`, `visitRecordComponent\([\w.]*RecordComponentElement arg0, [\w.]*Object `, false, ""},
	} {
		release := []string{"--release", c.release}
		if c.release == "t8" {
			release = []string{"-source", "8", "-target", "8", "-Xlint:-options"}
		}
		dir := t.TempDir()
		classes, again, lib := filepath.Join(dir, "classes"), filepath.Join(dir, "again"), filepath.Join(dir, "lib")
		if c.lib != "" {
			at := filepath.Join(dir, regexp.MustCompile(`(?:class|interface) (\w+)`).FindStringSubmatch(c.lib)[1]+".java")
			if err := os.WriteFile(at, []byte(c.lib), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("javac", append(release, "-d", lib, at)...).CombinedOutput(); err != nil {
				t.Fatalf("javac: %v\n%s", err, out)
			}
		}
		at := filepath.Join(dir, c.name+".java")
		if err := os.WriteFile(at, []byte(c.source), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("javac", append(release, "-d", classes, "-cp", lib, at)...).CombinedOutput(); err != nil {
			t.Fatalf("javac: %v\n%s", err, out)
		}
		at = filepath.Join(classes, c.name+".class")
		text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, c.name))
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(c.bridge).MatchString(text) != c.written {
			t.Errorf("%s: want the bridge %s written %v:\n%s", c.name, c.bridge, c.written, text)
		}
		if err := os.MkdirAll(again, 0o755); err != nil {
			t.Fatal(err)
		}
		at = filepath.Join(again, c.name+".java")
		if err := os.WriteFile(at, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		path := classes + string(os.PathListSeparator) + lib
		if out, err := exec.Command("javac", append(release, "-d", again, "-cp", path, at)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: javac: %v\n%s\n%s", c.name, err, out, text)
		}
		if out, want := runJava(t, again+string(os.PathListSeparator)+path, c.name), runJava(t, path, c.name); out != want {
			t.Errorf("%s: want %q, not %q", c.name, want, out)
		}
	}
}
