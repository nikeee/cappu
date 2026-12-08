package compiler

import (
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

func TestJavaTokensLeaveOutLiteralsAndComments(t *testing.T) {
	var got []string
	for _, token := range javaTokens(`a.b /* x.y */ "q.r\"" 'c' 1.5e-3f 0x1p-2 .5 x... // z.w` + "\n" + `"""` + "\nt.u\n" + `""" v 0xe-1 '"' '\'' w /* open`) {
		got = append(got, token.text)
	}
	if want := "a . b 0 0 0 0 0 x ... 0 v 0 - 0 0 0 w"; strings.Join(got, " ") != want {
		t.Errorf("tokens = %q, want %q", strings.Join(got, " "), want)
	}
}
