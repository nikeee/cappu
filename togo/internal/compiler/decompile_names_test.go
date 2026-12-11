package compiler

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Simple names and the imports behind them (#72): the program still compiles
// and runs the same, which is what says every name still means its class.
func TestDecompileWritesSimpleNamesAndImports(t *testing.T) {
	source := roundTripAll(t, "demo.Simple", map[string]string{"Simple.java": `package demo;
import java.util.*;
import java.util.function.Function;
public class Simple {
  private final List<String> items = new ArrayList<>();
  static class Node { Map.Entry<String, Integer> entry; Node next; }
  int compareTo(Simple other) { return Integer.compare(items.size(), other.items.size()); }
  Map<String, List<String>> group(Function<String, String> key) {
    Map<String, List<String>> out = new HashMap<>();
    for (String item : items) out.computeIfAbsent(key.apply(item), k -> new ArrayList<>()).add(item);
    return out;
  }
  public static void main(String[] z) {
    Simple s = new Simple();
    s.items.add("a"); s.items.add("b");
    Node n = new Node();
    n.entry = new AbstractMap.SimpleEntry<>("k", 1);
    System.out.println(s.group(String::toUpperCase) + " " + n.entry.getKey() + Objects.hash(1, 2) + s.compareTo(s));
  }
}
`})["Simple"]
	wantText(t, source,
		"package demo;\n\nimport java.lang.Integer;\n",
		"import java.lang.String;\nimport java.lang.System;\nimport java.util.AbstractMap;\nimport java.util.ArrayList;\n",
		"import java.util.function.Function;\n",
		"public class Simple {",
		"private final List items;",
		"Map.Entry entry;",
		"Simple.Node next;",
		"public static void main(String[] arg0) {",
		"new AbstractMap.SimpleEntry(",
		"System.out.println(")
	wantNoText(t, source, "(java.lang.", "new java.", "java.util.List items", "demo.Simple", "import demo.")
}

// A simple name that could be read as something else stays qualified.
func TestDecompileKeepsANameQualifiedWhereTheSimpleOneIsTaken(t *testing.T) {
	// Two classes of one simple name; a class the file declares under the name
	// of one it uses; fields called like a class.
	source := roundTripAll(t, "demo.Taken", map[string]string{"Taken.java": `package demo;
public class Taken {
  static class List { int size = 3; }
  static class Date { }
  int Integer = 4;
  static Object Math = "m";
  static String both(java.util.Date a, java.sql.Date b) { return a.getClass().getSimpleName() + b.getClass().getSimpleName(); }
  public static void main(String[] z) {
    java.util.List<String> real = new java.util.ArrayList<>();
    real.add("x");
    System.out.println(new List().size + real.size() + new Taken().Integer + java.lang.Integer.valueOf(5)
        + java.lang.Math.max(1, 2) + Math.toString() + both(new java.util.Date(0), new java.sql.Date(0)) + new Date().hashCode() * 0);
  }
}
`})["Taken"]
	wantText(t, source, "java.lang.Integer.valueOf(5)", "java.lang.Math.max(1, 2)", "new Taken.List()", "new Taken.Date()",
		"java.util.Date arg0", "java.sql.Date arg1", "import java.util.ArrayList;", "String both(")
	wantNoText(t, source, "import java.util.Date;", "import java.sql.Date;", "import java.lang.Integer;", "import java.lang.Math;")
}

// The name the file declares its class under is that class, even where
// nothing in it names the class.
func TestDecompileKeepsANameQualifiedThatTheFileDeclares(t *testing.T) {
	source := roundTripAll(t, "demo.Date", map[string]string{"Date.java": `package demo;
public class Date {
  public static void main(String[] z) { System.out.println(new java.util.Date(0L).getTime()); }
}
`})["Date"]
	wantText(t, source, "new java.util.Date(0L)")
	wantNoText(t, source, "import java.util.Date;")
}

// A member class or a field a class inherits is in scope in its body and
// stands in front of an import: `Entry` in a class that implements Map is
// Map.Entry, whatever the file imports.
func TestDecompileKeepsANameQualifiedThatAnInheritedMemberTakes(t *testing.T) {
	source := roundTripAll(t, "demo.Shadow", map[string]string{"Shadow.java": `package demo;
import java.util.*;
public class Shadow extends AbstractMap<String, String> {
  public Set<Map.Entry<String, String>> entrySet() { return Collections.emptySet(); }
  static q.Entry other() { return new q.Entry(); }
  public static void main(String[] z) {
    Map.Entry<String, String> e = new SimpleEntry<>("a", "b");
    System.out.println(other().name() + e.getKey() + new Shadow().size());
  }
}
`, "Entry.java": `package q; public class Entry { public String name() { return "q"; } }`})["Shadow"]
	wantText(t, source, "q.Entry other()", "new q.Entry()", "import java.util.AbstractMap;")
	wantNoText(t, source, "import q.Entry;")
}

// A supertype that cannot be read may hand down any name, so nothing is
// written simply; with the supertype beside the class, everything is.
func TestDecompileKeepsEveryNameQualifiedUnderAnUnknownSupertype(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Base", `public class Base { public static class String2 {} }`)
	classFile := compileWithJavacOn(t, dir, "Derived",
		`public class Derived extends Base { java.util.List<String> xs; }`, dir)
	alone, err := Decompile(readFile(t, classFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(alone, "java.util.List xs;") || strings.Contains(alone, "import ") {
		t.Errorf("a class whose supertype is not there was written with simple names:\n%s", alone)
	}
	beside, err := DecompileWith(readFile(t, classFile), siblingsIn(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(beside, "import java.util.List;") || !strings.Contains(beside, "\nList xs;") {
		t.Errorf("a class whose supertype is beside it kept its qualified names:\n%s", beside)
	}
}

// A class of java.lang is imported by name: a class of the same package called
// the same, which the class files at hand need not hold, would stand in front
// of it otherwise.
func TestDecompileImportsAClassOfJavaLang(t *testing.T) {
	sources := map[string]string{
		"JL.java":      `package demo; public class JL { public static void main(String[] a) { System.out.println(java.lang.Integer.valueOf(5)); } }`,
		"Integer.java": `package demo; public class Integer { public static String valueOf(int x) { return "demo" + x; } }`,
	}
	wantText(t, roundTripAll(t, "demo.JL", sources)["JL"], "import java.lang.Integer;", "println(Integer.valueOf(5))")
	// Without the class beside it too.
	dir, _ := decompileProgram(t, sources)
	alone, err := Decompile(readFile(t, dir+"/demo/JL.class"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, alone, "import java.lang.Integer;")
}

// A string of the program that looks like a descriptor names no class.
func TestDecompileReadsNoClassOffAString(t *testing.T) {
	source := roundTripAll(t, "demo.Str", map[string]string{"Str.java": `package demo;
public class Str {
  static final String DESC = "Ljava/util;";
  static String prefix = "(Ljava/lang;";
  static java.util.List<String> xs = new java.util.ArrayList<>();
  public static void main(String[] a) { xs.add(DESC + prefix); System.out.println(xs + java.util.Objects.toString(1)); }
}
`})["Str"]
	wantText(t, source, "import java.util.List;", "static List xs;", "Objects.toString(")
	wantNoText(t, source, "import java.util;", "import java.lang;")
}

// A name that is a class and the package of another class, which javac does
// not write: `c.d` after `import p.c;` would be a member of the class.
func TestDecompileKeepsAClassQualifiedThatIsAPackageToo(t *testing.T) {
	utf8 := func(text string) *Constant { return &Constant{Tag: TagUtf8, Text: text} }
	class := func(index uint16) *Constant { return &Constant{Tag: TagClass, Index: index} }
	top := &ClassFile{ThisClass: "demo/Ob", SuperClass: "java/lang/Object", Major: 65, Pool: []*Constant{
		nil, utf8("p/c"), class(1), utf8("p/c/d"), class(3), utf8("r/E"), class(5), utf8("(Lq/F;)Ljava/lang/Object;"), utf8("Lq/F/g;"),
	}}
	const text = "package demo;\n\nclass Ob {\nObject a = p.c.S + p.c.d.S + r.E.S;\nq.F f(q.F.g x) { return null; }\n}\n"
	const want = "package demo;\n\nimport r.E;\n\nclass Ob {\nObject a = p.c.S + p.c.d.S + E.S;\nq.F f(q.F.g x) { return null; }\n}\n"
	if got := withSimpleNames(text, top); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// One member of a class is written without the rest of it, and what the rest
// declares is still in scope: a field or a member class called like a class.
func TestDecompileMemberKeepsANameQualifiedThatTheClassDeclares(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir, _ := decompileProgram(t, map[string]string{"Mem.java": `package demo;
public class Mem {
  static class List { }
  static String Integer = "field";
  int foo() { return java.lang.Integer.valueOf(5) + new java.util.ArrayList<String>().size(); }
  java.util.List<String> bar() { return null; }
  Object baz() { return new List(); }
}
`})
	class := readFile(t, dir+"/demo/Mem.class")
	for member, want := range map[string]string{
		"foo": "return java.lang.Integer.valueOf(5).intValue() + new ArrayList().size();",
		"bar": "java.util.List bar() {",
		"baz": "return new Mem.List();",
	} {
		got, err := DecompileMember(class, siblingsIn(dir+"/demo"), member)
		if err != nil {
			t.Fatal(err)
		}
		wantText(t, got, want)
	}
}

// `$` is a legal character of a top-level class's name: `lib.Lib$Gen` is no
// member of Lib unless an InnerClasses says so, and only those names are
// written with a `.` (#72). The supertype of an anonymous class is listed in
// the anonymous class's.
func TestDecompileKeepsTheDollarOfATopLevelClassName(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir, _ := decompileProgram(t, map[string]string{
		"Lib$Gen.java": "package lib;\npublic class Lib$Gen { public static int v() { return 7; } }\n",
		"Lib.java": `package lib;
public class Lib {
  static class In { static int w() { return 2; } }
  static int f(Lib$Gen g) {
    java.util.Map.Entry<Integer, Integer> e = java.util.Map.entry(1, 2);
    return Lib$Gen.v() + In.w() + e.getKey();
  }
  static Object g() { return new java.util.AbstractMap.SimpleEntry<Integer, Integer>(1, 2) { }; }
}
`})
	got, err := DecompileWith(readFile(t, dir+"/lib/Lib.class"), siblingsIn(dir+"/lib"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, "f(Lib$Gen arg0)", "Lib$Gen.v()", "Map.Entry ", "Lib.In.w()",
		"new AbstractMap.SimpleEntry<Integer, Integer>(")
	wantNoText(t, got, "Lib.Gen")
}

// javac writes no InnerClasses into a class that names no nested class, so a
// file without one may still name `$` classes, which are top-level then. The
// named class's own file says so: a nested class lists itself in its
// InnerClasses (#96).
func TestDecompileKeepsTheDollarWithoutInnerClasses(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	sources := map[string]string{
		"A$B.java":    "package dl;\npublic class A$B {}\n",
		"A$Ex.java":   "package dl;\npublic class A$Ex extends Exception {\n  public A$Ex(String m) { super(m); }\n}\n",
		"A$C$Ex.java": "package dl;\npublic class A$C$Ex extends Exception {\n  public A$C$Ex(String m) { super(m); }\n}\n",
		"Q.java": `package dl;
public class Q {
  public static int q(Object o) throws A$Ex {
    if (o instanceof A$B) throw new A$Ex("q");
    return 1;
  }
  public static int r(Object o) throws A$C$Ex {
    if (o == null) throw new A$C$Ex("r");
    return 2;
  }
  public static void main(String[] args) throws Exception {
    System.out.println(q("x"));
  }
}
`,
	}
	classes, decompiled := decompileProgram(t, sources)
	q, err := ReadClassFile(readClass(t, classes, "dl/Q"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := FindAttribute(q.Attributes, "InnerClasses"); ok {
		t.Fatal("javac wrote an InnerClasses into Q: the test no longer covers a file without one")
	}
	got := decompiled["Q"]
	wantText(t, got, "throws A$Ex", "instanceof A$B", `new A$Ex("q")`, "throws A$C$Ex", `new A$C$Ex("r")`)
	wantNoText(t, got, "A.Ex", "A.B")
	again := recompile(t, map[string]string{
		"Q": got, "A$B": sources["A$B.java"], "A$Ex": sources["A$Ex.java"], "A$C$Ex": sources["A$C$Ex.java"],
	})
	if actual, expected := runJava(t, again, "dl.Q"), runJava(t, classes, "dl.Q"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// The spec asks InnerClasses to list only the nested classes the class
// constants name; javac lists every one, but a file may leave out one its
// descriptors and signatures name. The named class is nested all the same:
// the JDK's table says so for `java.util.Map$Entry`, and the class's own file
// for `dl.Other$M` (#96). (Taking an entry out leaves the class constant javac
// wrote for it, which the spec would want listed; the decompiler reads class
// constants and descriptors alike, so that makes no difference.)
func TestDecompileNamesANestedClassInnerClassesLeavesOut(t *testing.T) {
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	other := "package dl;\npublic class Other {\n  public static class M { public int m() { return 5; } }\n}\n"
	classes, _ := decompileProgram(t, map[string]string{"Other.java": other, "Sig.java": `package dl;
import java.util.*;
public class Sig {
  static class N { static int n() { return 4; } }
  public static Object loc() { Map.Entry<String, String> e = null; Object o = e; return o; }
  public static int pick(Map.Entry<String, Integer> e) { return e == null ? N.n() : 0; }
  public static int take(Other.M m) { return m == null ? 6 : 0; }
  public static void main(String[] a) { System.out.println(loc() + " " + pick(null) + " " + take(null)); }
}
`})
	file := classes + "/dl/Sig.class"
	stripped := withoutInnerClass(t, readFile(t, file), "java/util/Map$Entry")
	stripped = withoutInnerClass(t, stripped, "dl/Other$M")
	if err := os.WriteFile(file, stripped, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := DecompileWith(readFile(t, file), siblingsIn(classes+"/dl"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, "Map.Entry", "Other.M")
	wantNoText(t, got, "Map$Entry", "Other$M")
	again := recompile(t, map[string]string{"Sig": got, "Other": other})
	if actual, expected := runJava(t, again, "dl.Sig"), runJava(t, classes, "dl.Sig"); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q", actual, expected)
	}
}

// A `$` nothing says anything of splits only where the class has no
// InnerClasses at all: a list that does not hold the class says it is
// top-level.
func TestTypeScopeFallsBackOnTheListOfNestedClasses(t *testing.T) {
	if !(typeScope{}).member("lib.Outer$In") {
		t.Error("with no InnerClasses, a `$` nothing knows of is a member's")
	}
	if (typeScope{nested: map[string]bool{"lib.Other$X": true}}).member("lib.Outer$In") {
		t.Error("a list that does not hold the class says it is top-level")
	}
}

// withoutInnerClass is the class file b with the entry for inner left out of
// its InnerClasses, which the JVM does not check against the constant pool.
// That attribute is the class's own, after every member, so nothing else of the
// file moves.
func withoutInnerClass(t *testing.T, b []byte, inner string) []byte {
	t.Helper()
	read, err := ReadClassFile(b)
	if err != nil {
		t.Fatal(err)
	}
	attribute, ok := FindAttribute(read.Attributes, "InnerClasses")
	if !ok {
		t.Fatal("no InnerClasses")
	}
	at := bytes.Index(b, attribute.Bytes)
	if at < 4 || bytes.Contains(b[at+1:], attribute.Bytes) {
		t.Fatal("the InnerClasses attribute is not where it can be cut")
	}
	kept := []byte{0, 0}
	count := 0
	for entry := attribute.Bytes[2:]; len(entry) >= 8; entry = entry[8:] {
		if PoolClassName(read.Pool, binary.BigEndian.Uint16(entry)) == inner {
			continue
		}
		kept = append(kept, entry[:8]...)
		count++
	}
	if count == int(binary.BigEndian.Uint16(attribute.Bytes)) {
		t.Fatalf("InnerClasses lists no %s", inner)
	}
	binary.BigEndian.PutUint16(kept, uint16(count))
	out := append([]byte{}, b[:at-4]...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(kept)))
	out = append(out, kept...)
	return append(out, b[at+len(attribute.Bytes):]...)
}

func TestJavaTokensLeaveOutLiteralsAndComments(t *testing.T) {
	var got []string
	for _, token := range javaTokens(`a.b /* x.y */ "q.r\"" 'c' 1.5e-3f 0x1p-2 .5 x... // z.w` + "\n" + `"""` + "\nt.u\n" + `""" v 0xe-1 '"' '\'' w /* open`) {
		got = append(got, token.text)
	}
	if want := "a . b 0 0 0 0 0 x ... 0 v 0 - 0 0 0 w"; strings.Join(got, " ") != want {
		t.Errorf("tokens = %q, want %q", strings.Join(got, " "), want)
	}
}

// A class written inside the one that declares it names itself as source
// does, and its outer class may be a top-level class with a `$` in its name:
// `lib.Lib$Gen.X`, not `lib.Lib.Gen.X` (#96). A body written around a part
// may name the class itself, which it would not be by the other name: the
// body would be refused whole.
func TestDecompileNamesANestedClassOfADollarClass(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir, _ := decompileProgram(t, map[string]string{"Lib$Gen.java": `package lib;
public class Lib$Gen {
  public static class X {
    int v;
    static int around(int[] a) {
      if (a == null) return -1;
      X x = new X();
      int sum = x.v;
      for (int one : a) sum += one;
      if (sum > 100) {
        class Twice { int of(int v) { return 2 * v; } }
        sum = new Twice().of(sum);
      }
      return sum * 3;
    }
  }
}
`})
	got, err := DecompileWith(readFile(t, dir+"/lib/Lib$Gen.class"), siblingsIn(dir+"/lib"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, "part not decompiled")
	wantNoText(t, got, "Lib.Gen", `"cappu: not decompiled"`)
	recompile(t, map[string]string{"Lib$Gen": got})
}

// roundTripWith is roundTripAll with the top-level classes named decompiled as
// well, which a `$` in their name keeps out of it.
func roundTripWith(t *testing.T, main string, sources map[string]string, names ...string) map[string]string {
	t.Helper()
	return roundTripWithFlags(t, main, sources, nil, names...)
}

// roundTripWithFlags is roundTripWith compiling with javac's flags as well.
func roundTripWithFlags(t *testing.T, main string, sources map[string]string, flags []string, names ...string) map[string]string {
	t.Helper()
	if !hasTool("javac") || !hasTool("java") {
		t.Skip("no JDK (javac/java)")
	}
	classes, decompiled := decompileProgram(t, sources, flags...)
	for _, name := range names {
		at := filepath.Join(classes, name+".class")
		text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, name))
		if err != nil {
			t.Fatal(err)
		}
		decompiled[name] = text
	}
	again := recompile(t, decompiled)
	if actual, expected := runJava(t, again, main), runJava(t, classes, main); actual != expected {
		t.Errorf("the decompiled program runs differently: %q vs %q\n%s", actual, expected, decompiled[main])
	}
	return decompiled
}

// A top-level class named like an anonymous one is created by its name, not
// written in place as an anonymous class's body (#96).
func TestDecompileCreatesATopLevelDollarClassByItsName(t *testing.T) {
	source := roundTripWith(t, "Made", map[string]string{
		"Made$1.java": "public class Made$1 {\n  static int count;\n  Made$1() { count++; }\n  int v() { return 1; }\n}\n",
		"Made.java": `public class Made {
  static int use() { return new Made$1().v(); }
  static int kept() {
    Made$1 m = new Made$1();
    return m.v() + 1;
  }
  public static void main(String[] args) {
    System.out.println(use() + " " + kept() + " " + Made$1.count);
  }
}
`}, "Made$1")["Made"]
	wantText(t, source, "new Made$1().v()", "Made$1 var0 = new Made$1();")
	wantNoText(t, source, "new Object()")
}

// A `$` before a digit or another `$` may be part of a top-level class's name
// too, and a class nested in it is named through it: `Top$1.X`, not
// `Top$1$X`, and `A$.B`, not `A$$B` (#96).
func TestDecompileNamesANestedClassOfADigitDollarClass(t *testing.T) {
	source := roundTripWith(t, "Main", map[string]string{
		"Top$1.java": `public class Top$1 {
  int f = 3;
  public static class X {
    int v = 2;
    X self() { return this; }
    static X make() { return new X(); }
    int viaAnon() {
      java.util.function.IntSupplier s = new java.util.function.IntSupplier() {
        public int getAsInt() { return v + 1; }
      };
      return s.getAsInt();
    }
  }
  public class In {
    int g() { return f * 2; }
  }
}
`,
		"A$.java": `public class A$ {
  public static class B {
    int v = 2;
    B self() { return this; }
    int viaAnon() {
      java.util.function.IntSupplier s = new java.util.function.IntSupplier() {
        public int getAsInt() { return v + 1; }
      };
      return s.getAsInt();
    }
  }
}
`,
		"Main.java": `public class Main {
  public static void main(String[] args) {
    Top$1.X x = Top$1.X.make();
    A$.B b = new A$.B();
    System.out.println((x.self() == x) + " " + x.viaAnon() + " " + new Top$1().new In().g() + " " +
        (b.self() == b) + " " + b.viaAnon());
  }
}
`}, "Top$1", "A$")
	wantNoText(t, source["Top$1"], "Top$1$X", "Top.1", "cappu:")
	wantNoText(t, source["A$"], "A$$B", "A..B", "cappu:")
}

// A class nested in a local class has no name source can write, so a body of
// it written around a part may not name it (writtenInPart) - not even itself,
// which its binary name, `Outer$1Loc$Deep`, would not compile as in the file
// of the local class (#96). Where it is written, it is written so that the
// file still parses.
func TestDecompileKeepsAClassNestedInALocalOneFromNamingItself(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	classes, _ := decompileProgram(t, map[string]string{"Outer.java": `public class Outer {
  int run() {
    class Loc {
      class Deep {
        int k = 1;
        Deep make() { return new Deep(); }
        int viaAnon() {
          java.util.function.IntSupplier s = new java.util.function.IntSupplier() {
            public int getAsInt() { return k + 1; }
          };
          return s.getAsInt();
        }
        int local() {
          Deep d = this;
          return d.k + 5;
        }
        int around(int[] a) {
          Deep d = make();
          int sum = d.k;
          for (int one : a) sum += one;
          if (sum > 100) {
            class Twice { int of(int v) { return 2 * v; } }
            sum = new Twice().of(sum);
          }
          return sum * 3;
        }
      }
    }
    return new Loc().new Deep().around(new int[] {1});
  }
}
`})
	at := filepath.Join(classes, "Outer$1Loc.class")
	got, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Outer$1Loc"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, got, `"cappu: not decompiled"`)
	wantNoText(t, got, "Outer$1Loc$Deep var2", "part not decompiled", "Outer.1Loc")
	if diagnostics := ParseSourceFile("Outer$1Loc.java", got).AsSourceFile().ParseDiagnostics; len(diagnostics) > 0 {
		t.Errorf("Outer$1Loc does not parse: %s\n%s", diagnostics[0].MessageText, got)
	}
}

// Only a local or an anonymous class has an EnclosingMethod: one whose files
// have lost their InnerClasses is still no top-level class to create by its
// name, which nothing would write a file for (#96).
func TestDecompileTakesAClassWithAnEnclosingMethodForANestedOne(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	classes, _ := decompileProgram(t, map[string]string{"Sw.java": `public class Sw {
  int anon() {
    java.util.function.IntSupplier s = new java.util.function.IntSupplier() {
      public int getAsInt() { return 7; }
    };
    return s.getAsInt();
  }
}
`})
	for _, name := range []string{"Sw", "Sw$1"} {
		at := filepath.Join(classes, name+".class")
		b := readFile(t, at)
		stripped := bytes.Replace(b, []byte("InnerClasses"), []byte("InnerClassez"), 1)
		if bytes.Equal(stripped, b) {
			t.Fatalf("%s has no InnerClasses", name)
		}
		if err := os.WriteFile(at, stripped, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	at := filepath.Join(classes, "Sw.class")
	got, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Sw"))
	if err != nil {
		t.Fatal(err)
	}
	wantNoText(t, got, "new Sw$1(")
}

// A local named like a static field of the class shadows it, also in its own
// initializer: `String factory = factory;` reads the local, which javac
// refuses (`might not have been initialized`), and a declaration hoisted
// above an assignment of the field takes the assignment. So the field is
// qualified wherever the debug table names such a local, also that of the
// methods a lambda is written into, and in a top-level class whose name has a
// `$` - but a blank `static final` is assigned by its simple name, or javac
// refuses that, which a local of its name declared before takes, so that
// body is refused, and an anonymous class written inline has no name to
// qualify its own field with, so its body is refused. An instance field is
// assigned through `this` and stays as it is.
func TestDecompileQualifiesAStaticFieldALocalOfItsNameShadows(t *testing.T) {
	sources := roundTripWithFlags(t, "Shadow", map[string]string{"Made$1.java": `public class Made$1 {
  static String factory = "m";
  static String make(boolean b) {
    if (b) {
      String factory = Made$1.factory;
      return factory + "!";
    }
    return "-";
  }
}
`, "Shadow.java": `public class Shadow {
  static String factory = "f";
  static int count;
  static final int LIMIT;
  static {
    LIMIT = 3;
    int LIMIT = 4;
    System.out.println(LIMIT);
  }
  static String make(boolean b) {
    if (b) {
      String factory = Shadow.factory;
      return factory + "!";
    }
    return "-";
  }
  static int hoisted(int n) {
    Shadow.count = n;
    int count;
    if (n > 2) {
      count = 1;
    } else {
      count = 2;
    }
    return count + Shadow.count;
  }
  static String s = "s";
  static String pattern(Object o) {
    String r = s;
    if (o instanceof String s) {
      r += s;
    }
    return r;
  }
  static String lambda(boolean b) {
    java.util.function.Supplier<String> get = () -> factory;
    String factory;
    if (b) {
      factory = "x";
    } else {
      factory = "y";
    }
    return get.get() + factory;
  }
  static String nested(boolean b) {
    java.util.function.Supplier<java.util.function.Supplier<String>> get = () -> () -> factory;
    String factory;
    if (b) {
      factory = "x";
    } else {
      factory = "y";
    }
    return get.get().get() + factory;
  }
  static Runnable anonymous() {
    return new Runnable() {
      static int count;
      public void run() {
        count = 4;
        System.out.print(count);
        int count = 5;
        System.out.print(count);
      }
    };
  }
  static class Blank {
    static final int LIMIT;
    static {
      if (System.nanoTime() > 0) {
        int LIMIT = 4;
        System.out.println(LIMIT);
      }
      LIMIT = 3;
    }
  }
  static Object holder() {
    return new Object() {
      int x;
      void set(int x) { this.x = x; }
      public String toString() { set(2); return "h" + x; }
    };
  }
  public static void main(String[] args) {
    System.out.println(make(true) + make(false) + hoisted(5) + hoisted(1) + LIMIT + holder());
    System.out.println(pattern("t") + pattern(1) + lambda(true) + lambda(false) + nested(true));
    System.out.println(Made$1.make(true) + (anonymous() != null));
  }
}
`}, []string{"-g"}, "Made$1")
	source := sources["Shadow"]
	wantText(t, source, "factory = Shadow.factory;", "int count;\nShadow.count = n;", "\nLIMIT = 3;",
		"r = Shadow.s;", "-> Shadow.factory", "a static field of an anonymous class a local of its name shadows",
		"a blank final a local of its name shadows", "this.x = x;")
	wantNoText(t, source, "Shadow$1.count")
	wantText(t, sources["Made$1"], "factory = Made$1.factory;")
}

// An inner class reads the instance the class around it was created against
// through that class's own field: `this.this$1.this$0`, which source wrote
// `Chain.this` - or left out, as for `v` here. Written nested, that is what it
// reads as, in a class nested twice and in an anonymous class inside one, and
// outwards through as many classes as there are.
func TestDecompileReadsTheInstanceOfTheClassAroundTheClassAround(t *testing.T) {
	source := roundTrip(t, "Chain", `public class Chain {
  int v = 7;
  class Mid {
    int w = 2;
    class In {
      int get() { return v + w; }
    }
    Runnable run() {
      return new Runnable() {
        public void run() { System.out.println(v * w); }
      };
    }
    class Deep {
      int d = 3;
      Runnable run() {
        return new Runnable() {
          public void run() { System.out.println(v * 100 + w * 10 + d); }
        };
      }
    }
  }
  public static void main(String[] args) {
    Chain.Mid mid = new Chain().new Mid();
    System.out.println(mid.new In().get());
    mid.run().run();
    mid.new Deep().run().run();
  }
}
`)
	wantNoText(t, source, "this$", "cappu:")
}

// `Outer.this` names the instance only where the text is written inside
// Outer: a class decompiled on its own is inside nothing, and keeps reading
// through the field it declares, and the classes written in it are inside it
// alone, whatever their names say. A top-level class with a `$` in its name,
// `$$` too, has a name to be written inside by, and a field source named like
// javac's is read as it is.
func TestDecompileReadsTheInstanceOfTheClassAroundOnlyInsideIt(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	classes, _ := decompileProgram(t, map[string]string{"Loc.java": `public class Loc {
  int v = 7;
  int go() {
    class Local { class Inner { int g() { return v; } } }
    return new Local().new Inner().g();
  }
}
`})
	at := filepath.Join(classes, "Loc$1Local.class")
	got, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "Loc$1Local"))
	if err != nil {
		t.Fatal(err)
	}
	wantNoText(t, got, "Loc.this")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Loc$1Local", got, classes)
	classes, _ = decompileProgram(t, map[string]string{"Chain.java": `public class Chain {
  int v = 7;
  class Mid {
    Runnable mid() { return new Runnable() { public void run() { System.out.println(v); } }; }
    class Deep {
      Runnable run() { return new Runnable() { public void run() { System.out.println(v); } }; }
    }
  }
}
`})
	at = filepath.Join(classes, "Chain$Mid.class")
	if got, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Chain$Mid")); err != nil {
		t.Fatal(err)
	}
	wantNoText(t, got, "Chain.this")
	compileWithJavacOn(t, filepath.Join(t.TempDir(), "again"), "Chain$Mid", got, classes)
	// A field read through the field of a class nested in it is not the
	// instance of Chain either (that class still names itself by the nesting
	// in the original file, which does not compile).
	classes, _ = decompileProgram(t, map[string]string{"Chain.java": `public class Chain {
  int v = 7;
  class Mid { class Deep { int direct() { return v; } } }
}
`})
	at = filepath.Join(classes, "Chain$Mid.class")
	if got, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "Chain$Mid")); err != nil {
		t.Fatal(err)
	}
	wantNoText(t, got, "Chain.this")
	sources := roundTripWith(t, "Run", map[string]string{"Top$1.java": `public class Top$1 {
  int f = 3;
  public class In { public class Deep { public int g() { return f * 2; } } }
}
`, "A$$B.java": `public class A$$B {
  int f = 5;
  public class C {
    public class D { public int g() { return f + 1; } }
    public Runnable r() { return new Runnable() { public void run() { System.out.println(f * 3); } }; }
  }
}
`, "Src.java": `public class Src {
  int v = 9;
  class Mid {
    Object this$0 = null;
    class In { int g() { return Mid.this.this$0 == null ? v : -1; } }
  }
}
`, "Run.java": `public class Run {
  public static void main(String[] args) {
    System.out.println(new Top$1().new In().new Deep().g());
    System.out.println(new Src().new Mid().new In().g());
    System.out.println(new A$$B().new C().new D().g());
    new A$$B().new C().r().run();
  }
}
`}, "Top$1", "A$$B")
	wantText(t, sources["Top$1"], "Top$1.this.f")
	wantText(t, sources["A$$B"], "A$$B.this.f + 1", "A$$B.this.f * 3")
}

// A nested class reaches what only the class around it may - a protected
// member of its superclass in another package, the superclass's method
// through `super` - through a static method javac adds to the class around,
// `access$000`, which the text does not declare. The call is written as the
// access it makes, as source wrote it: through `super` where it reads a field
// the class around hides, on an instance cast to the class around where the
// instance is of a subclass, whose own members would bind instead.
func TestDecompileWritesAnAccessorAsTheAccessItMakes(t *testing.T) {
	sources := map[string]string{
		"Base.java": `package p;
public class Base {
  protected int count = 3;
  protected long big = 5L;
  protected static String label = "L";
  protected String name() { return "base"; }
  protected static int twice(int v) { return v * 2; }
  protected void bump(int by, String why) { count += by; }
}
`,
		"Outer.java": `package q;
public class Outer extends p.Base {
  protected String name() { return "outer"; }
  class Inner {
    int read() { return count; }
    String sup() { return Outer.super.name(); }
    void set(int v) { count = v; }
    int setValue(int v) { return count = v; }
    long setBig(long v) { return big = v; }
    String lab() { return label; }
    String relabel(String s) { return label = s; }
    int tw(int v) { return twice(v); }
    void bp() { bump(2, "x"); }
    int viaOuter(Sub s) { return ((Outer) s).count; }
  }
  static class Sub extends Outer { int count = 99; }
  static class Hide extends p.Base {
    int count = 77;
    class In {
      int base() { return Hide.super.count; }
      void reset(int v) { Hide.super.count = v; }
    }
    int direct() {
      return new java.util.function.IntSupplier() { public int getAsInt() { return Hide.super.count; } }.getAsInt();
    }
    String named() {
      return new java.util.function.Supplier<String>() { public String get() { return Hide.super.toString().substring(0, 2); } }.get();
    }
  }
  void more() {
    Runnable r = new Runnable() {
      public void run() { count = count + 1; System.out.println(name() + " " + label); }
    };
    r.run();
  }
  public static void main(String[] args) {
    Outer o = new Outer();
    Inner i = o.new Inner();
    i.set(7);
    i.bp();
    o.more();
    Hide h = new Hide();
    Hide.In in = h.new In();
    in.reset(4);
    System.out.println(in.base() + " " + h.count + " " + i.viaOuter(new Sub()));
    System.out.println(h.direct() + " " + h.named());
    System.out.println(i.read() + " " + i.sup() + " " + i.setValue(9) + " " + i.setBig(11L) + " "
        + i.lab() + " " + i.relabel("M") + " " + i.tw(5) + " " + o.count);
  }
}
`,
	}
	// Before Java 11 javac wrote one for every private member too, the private
	// method called with invokespecial.
	private := map[string]string{"Priv.java": `public class Priv {
  private int v = 4;
  private static int s = 2;
  private int twice(int x) { return x * 2; }
  private String twice(String x) { return x + x; }
  private static String st(String a, long b) { return a + b; }
  private String pick(Object o) { return "object"; }
  private String pick(String s) { return "string"; }
  static class Kid extends Priv {
    int twice(int x) { return -1; }
    int viaSuper() { return super.twice(3); }
    class Deep { int g() { return Kid.super.twice(4); } }
  }
  class In {
    int get() { return v + s; }
    void put(int x) { v = x; s = x + 1; }
    int call() { return twice(v); }
    String text() { return twice((String) null); }
    String sc() { return st("a", 5L); }
    String pk() { Object o = "x"; return pick(o); }
  }
  public static void main(String[] args) {
    Priv p = new Priv();
    In i = p.new In();
    i.put(6);
    System.out.println(i.get() + " " + i.call() + " " + i.text() + " " + i.sc() + " " + i.pk() + " " + p.v);
    Kid k = new Kid();
    System.out.println(k.viaSuper() + " " + k.new Deep().g());
  }
}
`}
	for _, flags := range [][]string{nil, {"-g"}} {
		text := roundTripAll(t, "q.Outer", sources, flags...)["Outer"]
		wantNoText(t, text, "access$")
		wantText(t, text, "Outer.super.name()", "Outer.twice(", ".big = ", "Outer.label = ", ".bump(2, \"x\")",
			"Hide.super.count")
		if !strings.Contains(text, "Outer) arg0).count") && !strings.Contains(text, "Outer) s).count") {
			t.Errorf("the instance of a subclass is not cast to the class around:\n%s", text)
		}
		text = roundTripAll(t, "Priv", private, append([]string{"--release", "8"}, flags...)...)["Priv"]
		wantNoText(t, text, "access$")
		wantText(t, text, ".v = ", "Priv.s = ", "Priv.st(\"a\", 5L)", ".twice((String) null)")
	}
}

// An anonymous class written where it is created has no name, so a body of
// it that names its own type - a variable of it, a cast to it - is refused,
// where its binary name did not compile.
func TestDecompileRefusesAnAnonymousClassNamingItsOwnType(t *testing.T) {
	source := roundTrip(t, "Own", `public class Own {
  static String a() {
    return new Object() { int n = 3; public String toString() { var self = this; return "m" + self.n; } }.toString();
  }
  static String b() {
    return new Object() { int n = 4; public String toString() { var list = java.util.List.of(this); return "v" + list.get(0).n; } }.toString();
  }
  static String c() {
    return new Object() { int n = 5; public String toString() { return "w" + this.n; } }.toString();
  }
  public static void main(String[] args) { System.out.println(c() + (args.length > 0 ? a() + b() : "")); }
}
`)
	wantNoText(t, source, "Own$1", "Own$2")
	wantText(t, source, "an anonymous class whose body names its own type", `return "w" + this.n;`)
}

// javac names the type of the instance source wrote as a member's owner. A
// package-private member is none of a subclass in another package, and that
// subclass may declare one of its own of the name: read through an instance
// of it, the member is cast to the owner, as source wrote it
// (`((AWTEvent) e).isPosted` on a FocusEvent), also one the owner inherits
// (Mid's n). So is a private one, of a nested class's subclass, and a field
// of any access a subclass or an interface it implements hides, also where
// only the decompiled variable is of the subclass. Through `this`, a field
// of the superclass is `super.p`, a protected one of another package too,
// and only a field of it; a method keeps its cast, which still dispatches
// (GSub's call). A `new Iface() { .. }` is of the class javac wrote for it:
// its own members are read off it, the type it extends is cast to where
// the body hides a field or the member is private or package-private, and
// a conditional or a switch of one is read as it is. Through a `var` of
// one, a conditional or an assignment of it or a capture, a field or method
// the class declares apart is read through a cast that does not compile,
// not silently through the type it extends, also a JDK one.
func TestDecompileCastsTheInstanceToTheOwnerOfAMember(t *testing.T) {
	sources := map[string]string{
		"Ev.java": `package a;
public class Ev { boolean posted; int n = 1; protected int p = 1; public int q = 1; void copyInto(Ev o) { o.n = n + 10; } }
`,
		"Mid.java": `package a;
public class Mid extends Ev {}
`,
		"Sub.java": `package a.b;
public class Sub extends a.Ev {
  public boolean posted = true; public int p = 2; public int q = 2;
  public int both() { return super.p * 10 + p; }
}
`,
		"Sub3.java": `package a.b;
public class Sub3 extends a.Mid {}
`,
		"Sub4.java": `package a.b;
public class Sub4 extends Sub {}
`,
		"Mgr.java": `package a;
import a.b.Sub;
public class Mgr {
  public static void main(String[] args) {
    Sub s = new Sub();
    Sub t = new Sub();
    ((Ev) s).posted = true;
    ((Ev) s).copyInto(t);
    System.out.println(((Ev) s).posted + " " + s.posted + " " + ((Ev) t).n);
    ((Ev) s).p = 5;
    Ev e = new Sub();
    a.b.Sub3 m = new a.b.Sub3();
    ((Mid) m).n = 6;
    PSub ps = new PSub();
    PSub2 ps2 = new PSub2();
    Ev e4 = new a.b.Sub4();
    Ev e5 = new a.b.Sub3();
    System.out.println(((Ev) s).p + " " + s.p + " " + e.q + " " + ((Mid) m).n + " " + ((Priv) ps).r + " " + ps.r
        + " " + ((Priv) ps2).r + " " + e4.q + " " + e5.q);
    Sub5 s5 = new Sub5();
    System.out.println(s.both() + " " + ((Ev5) s5).k + " " + new Object() { private int f = 3; }.f
        + new Object() { private int m() { return 4; } }.m() + new Object() { int g = 5; }.g);
    GSub g = new GSub(), h = new GSub();
    ((GBase) h).f = 9;
    System.out.println(g.call() + " " + g.other(h) + " " + g.grand() + " " + ((Ev5) new Ev5() { public int k = 3; }).k
        + ((Priv) new Priv() {}).r + new Ev5() {}.k);
    boolean c = args.length == 0;
    int which = args.length;
    System.out.println((c ? new Ev5() { int m5() { return 3; } } : null).m5() + (c ? new Ev5() { public int k = 4; } : null).k
        + (switch (which) { case 0 -> new Ev5() { int m6() { return 6; } }; default -> null; }).m6());
  }
  static class Ev5 { public int k = 1; }
  interface I5 { int k = 3; }
  interface J5 extends I5 {}
  static class Sub5 extends Ev5 implements J5 {}
  static class G { int f = 1; }
  static class GBase extends G { int f = 2; String m() { return "base"; } }
  static class GSub extends GBase {
    int f = 3;
    String m() { return "sub"; }
    String call() { return ((GBase) this).m(); }
    int other(GSub o) { return ((GBase) o).f; }
    int grand() { return ((G) this).f; }
  }
  static class Priv { private int r = 7; }
  static class PSub extends Priv { int r = 8; }
  static class PSub2 extends Priv {}
}
`,
	}
	for _, flags := range [][]string{nil, {"-g"}} {
		text := roundTripAll(t, "a.Mgr", sources, flags...)["Mgr"]
		wantText(t, text, "(Ev) ", ").posted = true", ").copyInto(", ").n)", "(Mid) ", "(Mgr.Priv) ")
		wantNoText(t, text, ").q)")
	}
	classes, _ := decompileProgram(t, map[string]string{"V.java": `public class V {
  public static class Ev { public int k = 1; public int m(Object o) { return 1; } }
  static int get() { var o = new Ev() { public int k = 3; }; return o.k; }
  static int call() { var o = new Ev() { public int m(String s) { return 3; } }; return o.m("x"); }
  static int point() { var o = new java.awt.Point(1, 2) { public int x = 5; }; return o.x; }
  static int cond(boolean c) { var o = new Ev() { public int k = 3; }; return (c ? o : null).k; }
  static int assign() { var o = new Ev() { public int k = 3; }; var q = o; return (q = o).k; }
  static int captured() {
    var o = new Ev() { public int k = 3; };
    return new java.util.function.IntSupplier() { public int getAsInt() { return o.k; } }.getAsInt();
  }
  static int inherited() { var o = new Ev() { public int m(Object x) { return 2; } }; return o.k + o.m("x"); }
}
`})
	at := filepath.Join(classes, "V.class")
	text, err := DecompileWith(readFile(t, at), SiblingsBeside(at, "V"))
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "(V$1) ", "(V$2) ", "(V$3) ", "(V$4) ", "(V$5) ", "(V$6) ")
	wantNoText(t, text, "(V$8) ")
	// A member a class of a variable inherits or overrides, of a sibling or of
	// the JDK's, binds the same through the type the text declares; a class's
	// own field is read through `this`.
	text = roundTripAll(t, "Run", map[string]string{"Run.java": `import java.util.*;
public class Run {
  static class Base<T> { int p = 1; String m() { return "base"; } }
  public static void main(String[] args) {
    var r = new Runnable() { public void run() { System.out.print("ran"); } };
    r.run();
    var list = new ArrayList<String>() {{ add("a"); }};
    var b = new Base<String>() { String m() { return "anon"; } };
    var e = new Base<String>() { int q = 4; };
    System.out.println(list.size() + b.m() + b.p + e.p
        + new Object() { int z = 2; int f() { return z; } }.f());
  }
}
`})["Run"]
	wantNoText(t, text, "(Run$")
	// Read through the type it extends, an anonymous class's member keeps the
	// cast that picks it among the overloads there, also one it inherits or
	// a default method's; an override of a grandparent's, or of Object's,
	// binds the same.
	text = roundTripAll(t, "OA", map[string]string{"OA.java": `public class OA {
  static class B { String m(Object o) { return "B.obj"; } String m(String s) { return "B.str"; } }
  static class D { String m(Object o) { return "D.obj"; } String m(Integer i) { return "D.int"; } }
  interface I { String m(Object o); default String m(String s) { return "I.str"; } }
  static class G { String g() { return "G"; } }
  static class H extends G {}
  public static void main(String[] args) {
    var o = new B() { String m(Object x) { return "A.obj"; } };
    var d = new D() { int extra = 0; };
    var i = new I() { public String m(Object x) { return "I.obj"; } };
    var h = new H() { String g() { return "anonG"; } };
    var r = new Runnable() { public void run() {} public String toString() { return "R"; } };
    var t = new G() { public String toString() { return "T"; } };
    System.out.println(o.m((Object) "x") + d.m((Object) 5) + i.m((Object) "x") + h.g() + r.toString() + t.toString());
  }
}
`})["OA"]
	wantText(t, text, "m((Object) ")
	wantNoText(t, text, "(OA$")
	// A method that overloads one of a type above, beside a supertype of the
	// JDK's, or that only shares the name of a private one there, binds
	// apart; so does one of a class whose file lost its InnerClasses, which
	// its name tells anonymous, one beside a varargs overload of fewer
	// parameters, also of more arguments than its array's one, and one that
	// overrides nothing where every type above is read, or that is not public
	// beside a JDK supertype; and one beside a package-private overload of the
	// package, a static one, an interface's too, which is not inherited (Si's;
	// Cn's, of the interface the text names: uncast, `accept((short) 1)` binds
	// the JDK's `accept(int)`; Sy's above Sx and Sp's above Ps2, of the
	// anonymous member's own descriptor, Sz's too, and needlessly Sr's above
	// Rx, whose JDK interface declares `run()`), a private one of the type
	// the text names in a class of this nest (In2's, Pi's, not In3's above
	// In4), also of the anonymous member's descriptor (In5's, Pj's), one of an
	// interface the siblings read (Act, which a lambda fits as well as a
	// Runnable), or one of a reference type beside a primitive (Ps's), as the
	// JDK's methods are not known: Ps's PrintStream takes `print((short) 5)`
	// as `print(int)`; an instance javac cast to the anonymous class is not
	// cast again (`id(new Sx() {..})`, also as an arm of a conditional, nested
	// too, whose other arms are null or conditionals of nulls, as a `new` of
	// the class is not), but beside an arm of the type it extends it is
	// (`c ? id(eo) : eo`). Not one beside overloads the call may
	// not take: of an unrelated parameter type, of more or fewer parameters, a
	// private one of another top-level class (Ib's of the package), a
	// package-private one of another package.
	classes, _ = decompileProgram(t, map[string]string{"JM.java": `public class JM {
  static class C implements Comparable<C> {
    public int compareTo(C o) { return 0; }
    public String m(Object o) { return "C"; }
    public String p(boolean b) { return "Cp"; }
    public String s(Integer i) { return "Cs"; }
    String t(Object o) { return "Ct"; }
    static String u(Object o) { return "Cu"; }
  }
  static class P { private int n() { return 1; } int call() { return n(); } }
  public static class Ev { public String m(Object o) { return "Ev"; } }
  static String go() {
    var c = new C() { public String m(String s) { return "anon"; } };
    var p = new P() { int n() { return 2; } };
    return c.m("y") + p.n() + p.call();
  }
  static String stripped() { var e = new Ev() { public String m(String s) { return "anon"; } }; return e.m("x"); }
  static abstract class In extends java.io.InputStream {
    public int read() { return 0; }
    public int read(String s) { return -2; }
    public static int read(byte[] b, String s) { return -3; }
  }
  static abstract class In2 extends java.io.InputStream { public int read() { return 0; } private int read(Object o) { return -4; } }
  static abstract class In3 extends java.io.InputStream { public int read() { return 0; } private int read(Object o) { return -6; } }
  static abstract class In4 extends In3 {}
  interface Pi extends Runnable { private String go(Object o) { return "P"; } }
  interface Act { void act(); }
  static final class Fin {}
  static abstract class In5 extends java.io.InputStream { public int read() { return 0; } private int read(Thread t) { return -4; } }
  interface Pj extends Runnable { private String go(Thread t) { return "P"; } }
  interface Si { static int read(Object o) { return -1; } }
  static abstract class In6 extends java.io.InputStream implements Si { public int read() { return 0; } }
  static class Ps extends java.io.PrintStream { Ps() { super(System.out, true); } public void print(Act a) {} }
  interface Cn extends java.util.function.IntConsumer { static void accept(Object o) {} }
  interface Sy { static void accept(short s) {} }
  interface Sx extends Sy, java.util.function.IntConsumer {}
  interface Sp { static void print(short s) {} }
  static class Ps2 extends java.io.PrintStream implements Sp { Ps2() { super(System.out, true); } }
  interface Sz extends java.util.function.IntConsumer { static void accept(short s) {} }
  interface Sr { static void run() {} }
  interface Rx extends Sr, Runnable {}
  static <T> T id(T t) { return t; }
  static abstract class Bf implements Runnable { public void run() {} public String go(Act a) { a.act(); return "B"; } }
  static class Va implements Comparable<Va> { public int compareTo(Va o) { return 0; } public String m(Object a, Object... rest) { return "Va"; } }
  static class Q {}
  static String more() throws Exception {
    var in = new In() { public int read() { return 1; } public int read(byte[] buf) { return 42; } };
    var va = new Va() { public String m(Object s) { return "anon"; } };
    var q = new Q() { public String q() { return "q"; } };
    var c = new C() { String r() { return "r"; } };
    var c2 = new C() { public String p(int i) { return "p"; } public String s(String x) { return "s"; } };
    var pb = new p.PBase() { public int read() { return 1; } public int read(byte[] b) { return 42; } };
    var ct = new C() { public String t(String s) { return "t"; } };
    var cu = new C() { public String u(String s) { return "u"; } };
    var in2 = new In2() { public int read(Thread t) { return 7; } };
    var f = new Bf() { public String go(Runnable r) { r.run(); return "R"; } };
    var va3 = new Va() { public String m(Object a, Object b, Object c) { return "anon3"; } };
    var in4 = new In4() { public int read(Thread t) { return 8; } };
    var pi = new Pi() { public void run() {} public String go(Thread t) { return "own"; } };
    var ib = new Ib() { public int read(Thread t) { return 9; } };
    var in5 = new In5() { public int read(Thread t) { return 7; } };
    var pj = new Pj() { public void run() {} public String go(Thread t) { return "own"; } };
    var in6 = new In6() { public int read(byte[] b) { return 42; } };
    var ps = new Ps() { public void print(short s) {} };
    ps.print((short) 5);
    var cn = new Cn() { public void accept(int i) {} public void accept(short s) {} };
    cn.accept((short) 1);
    var sx = new Sx() { public void accept(int i) {} public void accept(short s) {} };
    sx.accept((short) 1);
    var ps2 = new Ps2() { public void print(short s) {} };
    ps2.print((short) 5);
    var sz = new Sz() { public void accept(int i) {} public void accept(short s) {} };
    sz.accept((short) 1);
    var rx = new Rx() { public void run() {} };
    rx.run();
    id(new Sx() { public void accept(int i) {} public void accept(short s) {} }).accept((short) 1);
    (ps == null ? null : id(new Sx() { public void accept(int i) {} public void accept(short s) {} })).accept((short) 1);
    (ps == null ? null : in == null ? null : id(new Sx() { public void accept(int i) {} public void accept(short s) {} })).accept((short) 1);
    (ps != null ? id(new Sx() { public void accept(int i) {} public void accept(short s) {} }) : in == null ? null : null).accept((short) 1);
    (ps != null ? new Sx() { public void accept(int i) {} public void accept(short s) {} } : in == null ? null : null).accept((short) 1);
    (ps != null ? id(sx) : sx).accept((short) 1);
    (ps != null ? id(sx) : in == null ? null : sx).accept((short) 1);
    var eo = new Object() { public boolean equals(String x) { return true; } };
    if (!(ps != null ? id(eo) : eo).equals("x") || !(ps != null ? id(eo) : in != null ? eo : null).equals("x")
        || !(ps != null ? id(eo) : in == null ? null : eo).equals("x")) throw new AssertionError();
    (ps == null ? (in == null ? null : null) : (in != null ? new Sx() { public void accept(int i) {} public void accept(short s) {} } : null)).accept((short) 1);
    return in.read(new byte[2]) + va.m("y") + q.q() + c.r() + c2.p(1) + c2.s("z") + pb.read(new byte[1])
        + ct.t("x") + cu.u("x") + in2.read(Thread.currentThread()) + f.go((Runnable) () -> {}) + va3.m("a", "b", "c")
        + in4.read(Thread.currentThread()) + pi.go(Thread.currentThread()) + ib.read(Thread.currentThread())
        + in5.read(Thread.currentThread()) + pj.go(Thread.currentThread()) + in6.read(new byte[2]);
  }
}
`, "Ib.java": `public abstract class Ib extends java.io.InputStream {
  public int read() { return 0; }
  private int read(Object o) { return -7; }
}
`, "PBase.java": `package p;
public abstract class PBase extends java.io.InputStream {
  int read(Object o) { return -2; }
  private int read(java.io.Serializable s) { return -5; }
}
`})
	at = filepath.Join(classes, "JM.class")
	if text, err = DecompileWith(readFile(t, at), SiblingsBeside(at, "JM")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "((JM$1) ", "((JM$2) ", "((JM$3) ", "((JM$5) ", "((JM$6) ", "((JM$7) ", "((JM$10) ",
		"((JM$11) ", "((JM$12) ", "((JM$13) ", "((JM$14) ", "((JM$16) ",
		"((JM$18) ", "((JM$19) ", "((JM$20) ", "((JM$21) ", "((JM$22) ", "((JM$23) ", "((JM$24) ", "((JM$25) ",
		"((JM$26) ", "((JM$27) ", ": (JM$28) ", "((JM$23) (", "(JM$32) id(var23) : var23)).equals(", "? var23 : null)).equals(",
		"? null : var23)).equals(")
	wantNoText(t, text, "((JM$4) ", "((JM$8) ", "((JM$9) ", "((JM$15) ", "((JM$17) ", "(JM$27) (JM$27)", "((JM$28) (",
		"((JM$29) (", "((JM$30) (", "((JM$31) (", "((JM$33) (")
	// Of the classes read, an interface is related to any class but a final
	// one, and two classes only through their supertypes.
	d := &bodyDecompiler{classFile: &ClassFile{Major: 69, Siblings: SiblingsBeside(at, "JM")}}
	for _, c := range []struct {
		one, other string
		want       bool
	}{
		{"LJM$Act;", "Ljava/lang/Runnable;", true}, {"LJM$Q;", "LJM$Act;", true}, {"LJM$Act;", "LJM$Fin;", false},
		{"LJM$Q;", "LJM$Va;", false},
	} {
		if got := d.related(c.one, c.other); got != c.want {
			t.Errorf("related(%s, %s) = %v", c.one, c.other, got)
		}
	}
	stripped := bytes.ReplaceAll(readFile(t, at), []byte("InnerClasses"), []byte("InnerClassez"))
	if text, err = DecompileWith(stripped, SiblingsBeside(at, "JM")); err != nil {
		t.Fatal(err)
	}
	wantText(t, text, "((JM$3) ")
}

// One value is taken to fit parameters of both types where one is the other or
// below it, a type on the way is not known, both are primitive and neither or
// both boolean, or one is primitive, also boolean, and the other a reference,
// wider than boxing reaches; arrays where their reference elements are, and to
// Object, Cloneable and Serializable. An overload of as many parameters may
// take a call, and a varargs one of as many or fewer before its array, also of
// none.
func TestDecompileRelatesParameterTypes(t *testing.T) {
	d := &bodyDecompiler{classFile: &ClassFile{Major: 69}}
	for _, c := range []struct {
		one, other string
		want       bool
	}{
		{"I", "J", true}, {"Z", "I", false}, {"Z", "Z", true}, {"I", "Ljava/lang/Integer;", true},
		{"I", "Ljava/lang/String;", true}, {"I", "Ljava/lang/Number;", true}, {"Ljava/lang/Object;", "J", true},
		{"[B", "I", true}, {"[Ljava/lang/String;", "[Ljava/lang/Object;", true}, {"Z", "Ljava/lang/Object;", true},
		{"Ljava/lang/Short;", "Z", true},
		{"[Ljava/lang/String;", "[Ljava/lang/Integer;", false}, {"[I", "[J", false}, {"[I", "Ljava/lang/Object;", true},
		{"[I", "Ljava/lang/Cloneable;", true}, {"Ljava/io/Serializable;", "[I", true}, {"Ljava/lang/Number;", "[I", false},
		{"Ljava/lang/String;", "Ljava/lang/Integer;", false}, {"Ljava/lang/String;", "Ljava/lang/CharSequence;", true},
		{"Ljava/lang/CharSequence;", "Ljava/lang/String;", true}, {"Lq/Unknown;", "Ljava/lang/String;", true},
	} {
		if got := d.related(c.one, c.other); got != c.want {
			t.Errorf("related(%s, %s) = %v", c.one, c.other, got)
		}
	}
	varargs := Member{Descriptor: "(Ljava/lang/Object;[Ljava/lang/Object;)V", Flags: accVarargs}
	for _, c := range []struct {
		overload   Member
		descriptor string
		want       bool
	}{
		{varargs, "(Ljava/lang/Object;)V", true}, {varargs, "(Ljava/lang/Object;Ljava/lang/Object;Ljava/lang/Object;)V", true},
		{varargs, "()V", false}, {Member{Descriptor: "(Ljava/lang/Object;)V"}, "(Ljava/lang/Object;Ljava/lang/Object;)V", false},
		{Member{Descriptor: "()V", Flags: accVarargs}, "(Ljava/lang/Object;)V", true}, {Member{Descriptor: "(Z)V"}, "(I)V", false},
		{Member{Descriptor: "([Ljava/lang/Object;)V", Flags: accVarargs}, "()V", true},
	} {
		if got := d.overloadTakes(c.overload, c.descriptor); got != c.want {
			t.Errorf("overloadTakes(%s, %s) = %v", c.overload.Descriptor, c.descriptor, got)
		}
	}
}
