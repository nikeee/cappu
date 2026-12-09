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

// A throws clause that names a type variable of the method is written as its
// bound, like the rest of the head (#96). A head that declared the variable
// but left its parameters erased would override no method of a generic
// supertype, and calls would infer the variable from the throws clause
// alone: a caller that catches what its supplier makes, and a call in the
// body that throws the bound, would no longer compile.
func TestDecompileErasesAThrownTypeVariable(t *testing.T) {
	source := roundTrip(t, "Thrown", `import java.io.IOException;
import java.util.List;
import java.util.function.Supplier;
public class Thrown {
  static abstract class Base<T> {
    abstract <X extends Exception> T get(Supplier<X> s) throws X;
  }
  static class Sub extends Base<String> {
    <X extends Exception> String get(Supplier<X> s) throws X { return "sub"; }
  }
  interface ThrowingConsumer<T, X extends Throwable> { void accept(T t) throws X; }
  static <T, X extends Throwable> void forEach(List<T> list, ThrowingConsumer<T, X> action) throws X {
    for (T t : list) action.accept(t);
  }
  static <X extends Exception> void f(boolean b, Supplier<X> s) throws X {
    if (b) throw s.get();
  }
  static String caught() throws Exception {
    try {
      f(true, () -> new IOException("io"));
      return "none";
    } catch (IOException e) {
      return "caught " + e.getMessage();
    }
  }
  public static void main(String[] args) throws Throwable {
    Base<String> b = new Sub();
    StringBuilder out = new StringBuilder(b.get(IllegalStateException::new));
    forEach(List.of("a", "b"), out::append);
    System.out.println(out + " " + caught());
  }
}
`)
	wantText(t, source, "Object get(Supplier arg0) throws Exception;", "void f(boolean arg0, Supplier arg1) throws Exception {")
	wantNoText(t, source, "throws X")
}
