package compiler

import "testing"

// A class's type parameters come back with a bound that the erased way the
// rest is written stays within (#70): a single one without type arguments.
// The classes of the program name each other with type arguments, extend each
// other raw and are handed erased type variables, and all of it compiles.
func TestDecompileWritesTheBoundsOfClassTypeParameters(t *testing.T) {
	decompiled := roundTripAll(t, "demo.Bounds", map[string]string{
		"Bounds.java": `package demo;
import java.io.Serializable;
import java.util.*;
import java.util.function.Supplier;
public class Bounds<T extends Comparable<T>, N extends Number, M extends N, S extends Number & Serializable> {
  T best; N count; M more; S both;
  T max(T a, T b) { return a.compareTo(b) >= 0 ? a : b; }
  int add(N a, M b) { return a.intValue() + b.intValue(); }
  interface Shape<F extends Shape<F>> { F self(); }
  static class Square implements Shape<Square> { public Square self() { return this; } }
  static class Node<K, V extends Map.Entry> { V entry; }
  static class Plain<A, B> { A a; B b; }
  static class Holder<H extends Shape> { H held; }
  abstract static class Op<X extends Number, Y extends Shape> { abstract int make(); }
  static <U extends Comparable<U>> Supplier<Bounds<U, Integer, Integer, Integer>> make() {
    return new Supplier<Bounds<U, Integer, Integer, Integer>>() { public Bounds<U, Integer, Integer, Integer> get() { return new Bounds<>(); } };
  }
  static <W extends Square> Supplier<Holder<W>> hold() {
    return new Supplier<Holder<W>>() { public Holder<W> get() { return new Holder<>(); } };
  }
  static Op<Integer, Square> op() { return new Op<Integer, Square>() { int make() { return 1; } }; }
  public static void main(String[] args) {
    Bounds<String, Integer, Integer, Integer> b = new Bounds<>();
    System.out.println(b.max("a", "b") + b.add(4, 5) + new Square().self().getClass().getSimpleName()
        + Bounds.<String>make().get().max("p", "q") + hold().get().held + op().make() + Other.use());
  }
}
`,
		"Other.java": `package demo;
import java.util.function.Supplier;
public class Other<Q extends Bounds.Shape> {
  static <W extends Bounds.Square> String use() {
    Supplier<Other<W>> s = new Supplier<Other<W>>() { public Other<W> get() { return new Other<>(); } };
    return s.get().getClass().getSimpleName();
  }
}
`})
	wantText(t, decompiled["Bounds"],
		"public class Bounds<T, N extends Number, M extends N, S> {",
		"interface Shape<F> {",
		"static class Node<K, V extends Map.Entry> {",
		"static class Plain<A, B> {",
		"static class Holder<H extends Bounds.Shape> {",
		"abstract static class Op<X extends Number, Y extends Bounds.Shape> {",
		"new Supplier<Bounds.Holder<Bounds.Square>>() {",
		"new Bounds.Op<Integer, Bounds.Square>() {",
		"Comparable max(Comparable arg0, Comparable arg1) {")
	wantText(t, decompiled["Other"], "public class Other<Q extends Bounds.Shape> {", "new Supplier<Other<Bounds.Square>>() {")
}

// A type variable with several bounds erases to the first, which is no type
// argument for a parameter bounded by another of them: the anonymous class
// that names it is not written with it.
func TestDecompileWritesNoErasureOfAVariableWithSeveralBounds(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	_, decompiled := decompileProgram(t, map[string]string{
		"Tag.java": `public interface Tag { }`,
		"Box.java": `public class Box<T extends Tag> { T v; }`,
		"User.java": `import java.util.function.Supplier;
public class User {
  static <U extends Runnable & Tag> Supplier<Box<U>> make() { return new Supplier<Box<U>>() { public Box<U> get() { return new Box<>(); } }; }
}
`})
	recompile(t, decompiled)
	wantText(t, decompiled["Box"], "public class Box<T extends Tag> {")
	wantText(t, decompiled["User"], "cappu: an anonymous class with a generic supertype")
	wantNoText(t, decompiled["User"], "Box<Runnable>")
}

// A method that throws its own type variable is written with its type
// parameters and `throws X` (#96): erased to its bound, every caller would
// have to catch that. The parameters stay erased, so a call infers X from
// the throws clause alone, as RuntimeException, and a value of the bound that
// is thrown is cast to X.
func TestDecompileThrowsAMethodTypeVariable(t *testing.T) {
	source := roundTrip(t, "Throwing", `import java.io.IOException;
import java.util.function.Supplier;
public class Throwing {
  static <X extends Throwable> void f(X x) throws X {
    throw x;
  }
  static void g() {
    f(new IllegalStateException("g"));
  }
  static <X extends Exception> void h(boolean b, Supplier<? extends X> s) throws IOException, X {
    if (b) throw s.get();
    if (s == null) throw new IOException("io");
  }
  static void k() {
    try {
      h(true, () -> new IllegalArgumentException("k"));
    } catch (IOException e) {
      System.out.println("io");
    }
  }
  public static void main(String[] args) {
    try { g(); } catch (IllegalStateException e) { System.out.println("caught " + e.getMessage()); }
    try { k(); } catch (IllegalArgumentException e) { System.out.println("caught " + e.getMessage()); }
  }
}
`)
	wantText(t, source,
		"static <X extends Throwable> void f(Throwable arg0) throws X {",
		"throw (X) arg0;",
		"static <X extends Exception> void h(boolean arg0, Supplier arg1) throws IOException, X {",
		"throw (X) (Exception) arg1.get();",
		`throw new IOException("io");`)
}
