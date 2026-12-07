package compiler

import "testing"

// The names `javac -parameters` records (#72) are the ones source gave, also
// where no debug table has them - and for a method without a body, which has
// no debug table to have them.
func TestDecompileNamesParametersFromMethodParameters(t *testing.T) {
	source := roundTripAll(t, "demo.Named", map[string]string{"Named.java": `package demo;
import java.util.function.Function;
public class Named {
  static int calls;
  interface Shape { double area(double scale, String unit); }
  abstract static class Base { abstract int abs(int first, long second); native int nat(String text); }
  final int size;
  Named(int size) { this.size = size; }
  static int count(int calls, int var1) { int x = calls + var1; Named.calls += x; return Named.calls; }
  static String join(String e, String p, String... rest) {
    StringBuilder out = new StringBuilder(e).append(p);
    try {
      for (String r : rest) out.append(r);
      Function<String, String> f = s -> s + p;
      out.append(f.apply("z"));
    } catch (RuntimeException ex) { out.append("!"); }
    return out.toString();
  }
  class Inner { int v; Inner(int value) { v = value + size; } }
  enum Color { RED(1); final int code; Color(int code) { this.code = code; } }
  record Pair(int left, String right) { Pair { if (left < 0) throw new IllegalArgumentException(right); } }
  public static void main(String[] args) {
    System.out.println(count(2, 3) + join("a", "b", "c", "d") + new Named(4).new Inner(5).v + Color.RED.code + new Pair(1, "r"));
  }
}
`}, "-parameters")["Named"]
	wantText(t, source,
		"double area(double scale, String unit);",
		"abstract int abs(int first, long second);",
		"native int nat(String text);",
		"Named(int size) {",
		"static int count(int calls, int var1) {",
		"static String join(String e, String p, String... rest) {",
		"Inner(int value) {",
		"Color(int code) {",
		"public static void main(String[] args) {")
	wantText(t, source, "record Pair(int left, String right) {")
	wantNoText(t, source, "arg0", "arg1")
}

// A parameter called like the first word a class is written by would be read
// in its place: the simple name of a class without a package, the first
// package of another one - also of one that only an anonymous class inside the
// method names. That parameter keeps the name it had.
func TestDecompileKeepsAParameterNameOffAClassName(t *testing.T) {
	plain := roundTripAll(t, "B", map[string]string{"B.java": `public class B {
  static int calls = 10;
  static int helper() { return 1; }
  static class Other { int calls = 1000; int helper() { return 2000; } }
  static class N { static int m(Other B, int count) { return calls + helper() + count; } }
  public static void main(String[] args) { System.out.println(N.m(new Other(), 1)); }
}
`}, "-parameters")["B"]
	wantText(t, plain, "static int m(B.Other arg0, int count) {", "return B.calls + B.helper() + count;")

	packaged := roundTripAll(t, "demo.D", map[string]string{
		"D.java": `package demo;
import java.util.function.IntSupplier;
import org.acme.Util;
public class D {
  public static class X { public int of() { return 7; } }
  public static class Mid { public X Util = new X(); }
  public static class Holder { public Mid acme = new Mid(); }
  static int anonRoot(Holder org, int more) {
    return new IntSupplier() { public int getAsInt() { return Util.of(); } }.getAsInt() + (org == null ? 0 : more);
  }
  public static void main(String[] args) { System.out.println(anonRoot(new Holder(), 1)); }
}
`,
		"Util.java": `package org.acme; public class Util { public static int of() { return 1000; } }`,
	}, "-parameters")["D"]
	wantText(t, packaged, "static int anonRoot(D.Holder arg0, int more) {", "return org.acme.Util.of();")
}

// The debug table names a parameter where there is one, as before.
func TestDecompileNamesParametersFromTheDebugTableFirst(t *testing.T) {
	source := roundTripAll(t, "Both", map[string]string{"Both.java": `public class Both {
  static int twice(int amount) { int doubled = amount * 2; return doubled; }
  public static void main(String[] args) { System.out.println(twice(4)); }
}
`}, "-parameters", "-g")["Both"]
	wantText(t, source, "static int twice(int amount) {", "int doubled = amount * 2;")
}

// A name source could not have written says nothing, and then none of the
// method's names is taken: a class file may hold any string for one.
func TestParameterNamesTakesOnlyWhatSourceCanWrite(t *testing.T) {
	classFile := &ClassFile{Pool: []*Constant{
		nil, {Tag: TagUtf8, Text: "left"}, {Tag: TagUtf8, Text: "right"}, {Tag: TagUtf8, Text: "class"}, {Tag: TagUtf8, Text: "a b"},
		{Tag: TagUtf8, Text: "org"}, {Tag: TagUtf8, Text: "java"}, {Tag: TagUtf8, Text: "org/acme/Util"}, {Tag: TagClass, Index: 7},
	}}
	method := func(indexes ...byte) Member {
		bytes := []byte{byte(len(indexes))}
		for _, index := range indexes {
			bytes = append(bytes, 0, index, 0, 0)
		}
		return Member{Descriptor: "(IJ)V", Attributes: []Attribute{{Name: "MethodParameters", Bytes: bytes}}}
	}
	if got := parameterNames(method(1, 2), classFile); len(got) != 2 || got[0] != "left" || got[1] != "right" {
		t.Errorf("names = %q, want left and right", got)
	}
	for name, indexes := range map[string][]byte{
		"a keyword": {1, 3}, "no identifier": {1, 4}, "one name twice": {1, 1}, "no name": {1, 0},
		"fewer than the descriptor has": {1}, "a name outside the pool": {1, 19}, "a name that is no text": {1, 8},
	} {
		if got := parameterNames(method(indexes...), classFile); got != nil {
			t.Errorf("%s: names = %q, want none", name, got)
		}
	}
	// A name a class is written by stays what it was, and the others are taken.
	if got := parameterNames(method(5, 2), classFile); len(got) != 2 || got[0] != "arg0" || got[1] != "right" {
		t.Errorf("under the package of a class the file names: names = %q, want arg0 and right", got)
	}
	if got := parameterNames(method(1, 6), classFile); len(got) != 2 || got[0] != "left" || got[1] != "arg1" {
		t.Errorf("under the package of the JDK's: names = %q, want left and arg1", got)
	}
	if got := parameterNames(Member{Descriptor: "(IJ)V"}, classFile); got != nil {
		t.Errorf("without the attribute: names = %q", got)
	}
}
