package compiler

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The oracle for annotations (nikeee/cappu#71): what a class file says about
// its annotations has to be what the decompiled source says again. Text alone
// cannot tell - `@A int[] f` and `int @A [] f` differ by one space and mean
// different things - so the decompiled source is compiled again and the
// annotation attributes of both builds are compared, as javap reads them.

var (
	annotationSection = regexp.MustCompile(
		`^(?:Runtime(?:Inv|V)isible(?:Type|Parameter)?Annotations|AnnotationDefault):$|^Deprecated: true$`)
	poolIndex = regexp.MustCompile(`#\d+`)
)

// annotationAttributes is every annotation attribute of a class file on a
// declaration - the class, a field, a method, a record component - each line
// under the declaration javap prints it for. The ones inside a method body
// (a cast, a local) are no declaration's and are left out.
func annotationAttributes(t *testing.T, classFile string) []string {
	t.Helper()
	out, err := exec.Command("javap", "-v", "-p", classFile).Output()
	if err != nil {
		t.Fatalf("javap %s: %v", classFile, err)
	}
	indentOf := func(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }
	lines := strings.Split(string(out), "\n")
	owner := "class"
	var got []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		indent, trimmed := indentOf(line), strings.TrimSpace(line)
		if line == "}" {
			owner = "class"
			continue
		}
		if indent == 2 && strings.HasSuffix(trimmed, ";") && !strings.HasPrefix(trimmed, "#") {
			// Members come back erased (nikeee/cappu#70), which is not what
			// this compares.
			owner = eraseTypeArguments(trimmed)
			continue
		}
		if indent > 4 || !annotationSection.MatchString(trimmed) {
			continue
		}
		got = append(got, owner+" | "+trimmed)
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" && indentOf(lines[i+1]) > indent {
			i++
			got = append(got, owner+" |   "+poolIndex.ReplaceAllString(strings.TrimSpace(lines[i]), "#"))
		}
	}
	// Members may come back in another order; what each one carries may not.
	sort.SliceStable(got, func(a, b int) bool {
		left, _, _ := strings.Cut(got[a], " | ")
		right, _, _ := strings.Cut(got[b], " | ")
		return left < right
	})
	return got
}

// decompileProgram compiles the sources with javac and decompiles every
// top-level class of the result, the way the CLI reads a directory: a nested
// class is written inside the one that declares it. It reports where the
// classes are and the text of each decompiled file.
func decompileProgram(t *testing.T, sources map[string]string, flags ...string) (classes string, decompiled map[string]string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	classes = filepath.Join(dir, "classes")
	for _, one := range []string{src, classes} {
		if err := os.MkdirAll(one, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{"--release", "21", "-d", classes}, flags...)
	for name, source := range sources {
		at := filepath.Join(src, name)
		if err := os.WriteFile(at, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, at)
	}
	if out, err := exec.Command("javac", args...).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	decompiled = map[string]string{}
	for _, one := range classFilesIn(t, classes) {
		base := strings.TrimSuffix(filepath.Base(one), ".class")
		if strings.Contains(base, "$") {
			continue
		}
		b := readFile(t, one)
		read, err := ReadClassFile(b)
		if err != nil {
			t.Fatal(err)
		}
		text, err := DecompileWith(b, SiblingsBeside(one, read.ThisClass))
		if err != nil {
			t.Fatalf("decompile %s: %v", base, err)
		}
		if diagnostics := ParseSourceFile(base+".java", text).AsSourceFile().ParseDiagnostics; len(diagnostics) > 0 {
			t.Errorf("%s does not parse: %s\n%s", base, diagnostics[0].MessageText, text)
		}
		decompiled[base] = text
	}
	return classes, decompiled
}

func classFilesIn(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".class") {
			out = append(out, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// recompile hands the decompiled files back to javac and reports where the
// classes went.
func recompile(t *testing.T, decompiled map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	args := []string{"--release", "21", "-d", filepath.Join(dir, "classes")}
	all := ""
	for name, text := range decompiled {
		at := filepath.Join(dir, name+".java")
		if err := os.WriteFile(at, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, at)
		all += "// " + name + ".java\n" + text
	}
	if out, err := exec.Command("javac", args...).CombinedOutput(); err != nil {
		t.Fatalf("the decompiled source does not compile: %v\n%s\n%s", err, out, all)
	}
	return filepath.Join(dir, "classes")
}

// sameAnnotations compares the annotation attributes of every class file of the
// first build with the same file of the second.
func sameAnnotations(t *testing.T, classes, again string, decompiled map[string]string) {
	t.Helper()
	compared := 0
	for _, one := range classFilesIn(t, classes) {
		rel, err := filepath.Rel(classes, one)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(again, rel)); err != nil {
			t.Errorf("%s was not written again", rel)
			continue
		}
		expected, actual := annotationAttributes(t, one), annotationAttributes(t, filepath.Join(again, rel))
		if len(expected) > 0 {
			compared++
		}
		if strings.Join(actual, "\n") != strings.Join(expected, "\n") {
			top := strings.Split(strings.TrimSuffix(filepath.Base(rel), ".class"), "$")[0]
			t.Errorf("%s carries other annotations after the round trip:\n--- only from javac ---\n%s\n--- only after ---\n%s\n--- source ---\n%s",
				rel, strings.Join(onlyIn(expected, actual), "\n"), strings.Join(onlyIn(actual, expected), "\n"), decompiled[top])
		}
	}
	if compared == 0 {
		t.Fatal("no class file with an annotation attribute was compared")
	}
}

// onlyIn is the lines of one list the other does not hold.
func onlyIn(lines, other []string) []string {
	have := map[string]int{}
	for _, line := range other {
		have[line]++
	}
	var out []string
	for _, line := range lines {
		if have[line] == 0 {
			out = append(out, line)
			continue
		}
		have[line]--
	}
	return out
}

// Every element value kind (JVMS 4.7.16.1), on every kind of declaration.
const annotationKinds = `package fx;

import java.lang.annotation.*;

@Retention(RetentionPolicy.RUNTIME)
@Target({ElementType.TYPE, ElementType.FIELD, ElementType.METHOD, ElementType.PARAMETER, ElementType.CONSTRUCTOR,
    ElementType.ANNOTATION_TYPE, ElementType.PACKAGE, ElementType.RECORD_COMPONENT})
@Documented
@Inherited
public @interface Kinds {
  byte b() default 1;
  char c() default 'x';
  double d() default 1.5;
  float f() default 2.5f;
  int i() default 3;
  long j() default 4L;
  short s() default 5;
  boolean z() default true;
  String str() default "s";
  RetentionPolicy e() default RetentionPolicy.CLASS;
  Class<?> cls() default Object.class;
  Tag tag() default @Tag("t");
  int[] ints() default {1, 2};
  String[] strs() default {};
  Class<?>[] classes() default {int.class, void.class, String[].class, int[][].class, java.util.Map.Entry.class, Kinds.class};
  Tag[] tags() default {@Tag("a"), @Tag};
  RetentionPolicy[] es() default {RetentionPolicy.SOURCE, RetentionPolicy.RUNTIME};
  double nan() default Double.NaN;
  double positive() default Double.POSITIVE_INFINITY;
  double negative() default Double.NEGATIVE_INFINITY;
  float fnan() default Float.NaN;
  float fpositive() default Float.POSITIVE_INFINITY;
  float fnegative() default Float.NEGATIVE_INFINITY;
  double negativeZero() default -0.0;
  float tiny() default Float.MIN_VALUE;
  double huge() default Double.MAX_VALUE;
  long least() default Long.MIN_VALUE;
  int ileast() default Integer.MIN_VALUE;
  byte bleast() default -128;
  short sleast() default -32768;
  char quote() default '\'';
  char backslash() default '\\';
  char newline() default '\n';
  char zero() default '\0';
  char accent() default 'é';
  char last() default '￿';
  boolean[] flags() default {true, false};
  char[] chars() default {'a', '"'};
  long[] longs() default {-1L};
  String escapes() default "a\"b\\c\n\t\r\0é😀 */ /* '";
  int noDefault();
}
`

const annotationHelpers = `package fx;

import java.lang.annotation.*;

@Retention(RetentionPolicy.RUNTIME)
@Repeatable(Tags.class)
@interface Tag {
  String value() default "";
  int n() default 0;
}

@Retention(RetentionPolicy.RUNTIME)
@interface Tags {
  Tag[] value();
}

// CLASS retention: the invisible attributes.
@Retention(RetentionPolicy.CLASS)
@interface Unseen {
  String[] value() default {};
}

@Retention(RetentionPolicy.RUNTIME)
@Target({ElementType.FIELD, ElementType.METHOD, ElementType.PARAMETER, ElementType.RECORD_COMPONENT})
@interface C {}

@Retention(RetentionPolicy.RUNTIME)
@Target(ElementType.FIELD)
@interface F {}

@Retention(RetentionPolicy.RUNTIME)
@Target(ElementType.TYPE_USE)
@interface U {
  int value() default 0;
}

@Retention(RetentionPolicy.CLASS)
@Target(ElementType.TYPE_USE)
@interface V {}

@Retention(RetentionPolicy.RUNTIME)
@Target(ElementType.TYPE_USE)
@interface W {
  String value();
}

// A declaration annotation that is a type annotation too: javac writes it into
// both attributes from the one place source wrote it.
@Retention(RetentionPolicy.RUNTIME)
@Target({ElementType.FIELD, ElementType.METHOD, ElementType.PARAMETER, ElementType.TYPE_USE})
@interface Both {}

class Base {}
`

const annotationUses = `package fx;

import java.lang.annotation.RetentionPolicy;

@Kinds(
    b = -128, c = '\'', d = Double.NaN, f = Float.NEGATIVE_INFINITY, i = Integer.MIN_VALUE, j = Long.MIN_VALUE,
    s = -32768, z = false, str = "a\"b\\c\n\t\0é😀 */", e = RetentionPolicy.SOURCE, cls = void.class,
    tag = @Tag(value = "x", n = 2), ints = {}, strs = {"a", "b"}, classes = {long[].class, Use.In.class},
    tags = {@Tag("a")}, es = {}, noDefault = 7)
@Unseen({"u", "v"})
@Deprecated(since = "9", forRemoval = true)
public class Use extends @U(1) Base implements @U(2) Runnable, java.io.@U(3) @V Serializable {
  @Kinds(noDefault = 1) @Deprecated @Unseen public int field;
  @Both String both;
  @Both String[] bothArray;
  @Both int bothPrimitive;
  @Both java.util.Map.Entry bothNested;
  java.util.Map.@U(4) Entry entry;
  @U(5) int @U(6) [] @U(7) [] array;
  Use.@U(8) In inner;
  @U(9) Use.In outerOfInner;
  Nested.@U(10) Deep deep;
  @Tag("only") static final int CONSTANT = 1;

  @Tag("m") @Tag(value = "m2", n = 2) void repeated() {}

  void levels(String @U(21) [] @U(22) ... more) {}

  @Both String method(@Both String p, @Tag("q") @Unseen int q, long wide, java.lang.@U(11) String... rest)
      throws java.io.@U(13) IOException, RuntimeException {
    return null;
  }

  @Tag("ctor") Use(@Tag("cp") int x) {}

  @U(14) Use() {}

  static void statics(@Tag("s") long a, @Tag("t") double b, @Tag("u") int c) {}

  public void run() {}

  class In {
    In(@Tag("in") int x, @U(15) String y) {}

    @U(19) In() {}
  }

  static class Nested {
    Nested(@Tag("n") int x) {}

    class Deep {}
  }

  enum E {
    @Tag("one") ONE(1),
    @Deprecated TWO(2),
    THREE(3);

    E(@Tag("e") int v, @U(16) String... more) {}
  }

  record R(@C int a, @F @U(17) String b, @Tag("c") int c) {
    R {
      if (a < 0) {
        throw new IllegalArgumentException();
      }
    }
  }

  record G(@C int a, @U(18) String b, @Deprecated long c) {}

  // The field's order of annotations is the one source wrote.
  record O(@F @C int a) {}

  // A string that says "class " in the head of a nested declaration.
  record S(@Tag("the class of things") int a) {}

  interface J extends @W("a class act") Runnable {}

  enum K implements @W("first class ") Runnable {
    ONLY;

    public void run() {}
  }

  record X(@C int a) {
    X(@Tag("explicit") int a) {
      this.a = a;
    }

    @Tag("accessor")
    public int a() {
      return a;
    }
  }

  interface I {
    @Tag("abstract") int f(@Tag("ip") int x);

    @Tag("default") default void g() {}
  }

  @FunctionalInterface
  interface Fn {
    void run();
  }
}
`

func TestDecompileWritesAnnotationsBack(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	classes, decompiled := decompileProgram(t, map[string]string{
		"Kinds.java":        annotationKinds,
		"Helpers.java":      annotationHelpers,
		"Use.java":          annotationUses,
		"package-info.java": "@Kinds(noDefault = 0) @Unseen\npackage fx;\n",
	})
	for name, text := range decompiled {
		// Nothing here is beyond what this phase writes, so nothing may be
		// left out with a note.
		if strings.Contains(text, "cappu:") {
			t.Errorf("%s was not written back whole:\n%s", name, text)
		}
	}
	sameAnnotations(t, classes, recompile(t, decompiled), decompiled)
}

// javac records `@deprecated` in a doc comment as the Deprecated attribute
// alone, and the annotation as that attribute and the annotation: either way
// source says `@Deprecated`, once.
func TestDecompileWritesDeprecatedOnce(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	classes, decompiled := decompileProgram(t, map[string]string{"Old.java": `
/** @deprecated use something else */
public class Old {
  /** @deprecated */
  public int field;
  @Deprecated public int annotated;
  /** @deprecated */
  public void method() {}
  /** @deprecated */
  public Old() {}
  public void current() {}
}
`})
	text := decompiled["Old"]
	if got := strings.Count(text, "@Deprecated"); got != 5 {
		t.Errorf("%d @Deprecated, want one on each of the five deprecated declarations:\n%s", got, text)
	}
	again := recompile(t, decompiled)
	// The attribute is on the same declarations after the round trip; the
	// annotation that says so now is what was asked for.
	deprecated := func(dir string) []string {
		var out []string
		for _, line := range annotationAttributes(t, filepath.Join(dir, "Old.class")) {
			if strings.HasSuffix(line, "| Deprecated: true") {
				out = append(out, line)
			}
		}
		return out
	}
	if expected, actual := deprecated(classes), deprecated(again); len(expected) != 5 ||
		strings.Join(actual, "\n") != strings.Join(expected, "\n") {
		t.Errorf("deprecated declarations differ:\n%v\nvs\n%v", expected, actual)
	}
}

// A type annotation where this phase writes no type - a type argument, a type
// parameter, a receiver - is said to be left out, and everything else still
// goes back where it was.
func TestDecompileSaysWhichTypeAnnotationsItLeavesOut(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	_, decompiled := decompileProgram(t, map[string]string{"Left.java": `
import java.lang.annotation.*;
import java.util.List;

@Retention(RetentionPolicy.RUNTIME) @Target({ElementType.TYPE_USE, ElementType.TYPE_PARAMETER})
@interface U { int value() default 0; }

public class Left<@U(1) T extends @U(2) Object> implements java.util.function.Supplier<@U(3) String> {
  List<@U(4) String> argument;
  @U(5) List<? extends @U(6) Number> wildcard;
  void receiver(@U(7) Left<T> this) {}
  <@U(8) Z> void parameter(@U(9) Z z) {}
  void rest(@U(10) String @U(11) ... rest) {}
  Object anonymous() { return new @U(12) Runnable() { public void run() {} }; }
  public String get() { return null; }
}
`})
	text := decompiled["Left"]
	for _, left := range []string{"@U(1)", "@U(2)", "@U(3)", "@U(4)", "@U(6)", "@U(7)", "@U(8)", "@U(12)"} {
		found := false
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "cappu: a type annotation not written back") && strings.Contains(line, left+" ") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s is not said to be left out:\n%s", left, text)
		}
	}
	for _, written := range []string{"java.util.@U(5) List wildcard;", "parameter(java.lang.@U(9) Object ", "rest(java.lang.@U(10) String @U(11) ... arg0)"} {
		if !strings.Contains(text, written) {
			t.Errorf("%q is missing:\n%s", written, text)
		}
	}
	recompile(t, decompiled)
}

// javac leaves the parameters it adds itself out of the parameter annotations,
// so their count is not the descriptor's. Where the class file says which
// parameters are source's - an enum's, an inner member class's (both in the
// round trip above), a local class's whose constructor carries
// MethodParameters - the annotations go to those. A local class that captures
// a variable and says nothing of the kind is told so instead of guessed at.
func TestDecompileDoesNotGuessWhichParameterAnAnnotationIsOn(t *testing.T) {
	if !hasTool("javac") || !hasTool("javap") {
		t.Skip("no JDK (javac/javap)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Capture", `
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @interface A { String value(); }
public class Capture {
  static Object inStatic(int captured) {
    class Local { Local(@A("x") int x, long z) { System.out.println(captured + x); } }
    return new Local(1, 2);
  }
  Object inInstance(int captured) {
    class Local { Local(@A("x") int x, long z) { System.out.println(captured + x); } }
    return new Local(1, 2);
  }
}
`)
	told := 0
	for _, name := range []string{"Capture$1Local", "Capture$2Local"} {
		b := readFile(t, filepath.Join(dir, name+".class"))
		read, err := ReadClassFile(b)
		if err != nil {
			t.Fatal(err)
		}
		constructor := read.Methods[0]
		if constructor.Name != "<init>" || len(descriptorParameters(constructor.Descriptor)) < 3 {
			t.Fatalf("%s: javac wrote %s%s, not a constructor with a captured variable", name, constructor.Name, constructor.Descriptor)
		}
		text, err := Decompile(b)
		if err != nil {
			t.Fatal(err)
		}
		_, says := FindAttribute(constructor.Attributes, "MethodParameters")
		attributed := strings.Contains(text, `@A("x") int `)
		left := strings.Contains(text, "cappu: parameter annotations not written back")
		switch {
		case says && (!attributed || left || strings.Count(text, "@A(") != 1):
			t.Errorf("%s says which parameters are source's, and the annotation is not on the first of them:\n%s", name, text)
		case !says && (!left || strings.Contains(text, "@A(")):
			t.Errorf("%s does not say which parameters are source's, and the annotation was attributed or dropped without a word:\n%s", name, text)
		}
		if !says {
			told++
		}
	}
	if told == 0 {
		t.Log("this javac says which parameter is which for every local class: the refusal was not exercised")
	}
}

// A class file not written by javac may hold anything: an annotation whose
// bytes end early, or one of a class no source can name, is said to be left
// out, and the declaration is still written.
func TestDecompileSaysWhenAnAnnotationCannotBeRead(t *testing.T) {
	classFile := &ClassFile{
		ThisClass: "p/Broken",
		Pool: []*Constant{
			nil,
			{Tag: TagUtf8, Text: "Lp/Outer$1Local;"},
			{Tag: TagUtf8, Text: "Lp/Fine;"},
			{Tag: TagUtf8, Text: "value"},
			{Tag: TagInt, Int: 300},
			{Tag: TagUtf8, Text: "Lp/class;"},
			{Tag: TagUtf8, Text: "int"},
		},
	}
	// Values nested deeper than any source nests them: `{{{ .. 300 .. }}}`.
	deep := []byte{0, 1, 0, 2, 0, 1, 0, 3}
	for i := 0; i < 100000; i++ {
		deep = append(deep, '[', 0, 1)
	}
	deep = append(deep, 'I', 0, 4)
	field := func(bytes ...byte) Member {
		return Member{Name: "f", Descriptor: "I", Attributes: []Attribute{{Name: "RuntimeVisibleAnnotations", Bytes: bytes}}}
	}
	for name, one := range map[string]struct {
		field Member
		want  string
	}{
		"local class": {field(0, 2, 0, 2, 0, 0, 0, 1, 0, 0), "@p.Fine\n/* cappu: an annotation not written back: "},
		"truncated":   {field(0, 2, 0, 2, 0, 0, 0, 2, 0, 1), "@p.Fine\n/* cappu: annotations not written back: "},
		"byte range":  {field(0, 1, 0, 2, 0, 1, 0, 3, 'B', 0, 4), "/* cappu: an annotation not written back: "},
		"twice":       {field(0, 2, 0, 2, 0, 0, 0, 2, 0, 0), "@p.Fine\n/* cappu: an annotation not written back: @p.Fine stands there twice"},
		"keyword":     {field(0, 1, 0, 5, 0, 0), "/* cappu: an annotation not written back: "},
		"element":     {field(0, 1, 0, 2, 0, 1, 0, 6, 'I', 0, 4), "/* cappu: an annotation not written back: an element named "},
		"too deep":    {field(deep...), "/* cappu: annotations not written back: "},
	} {
		got := fieldSource(one.field, classFile, true, nil)
		if !strings.HasPrefix(got, one.want) || !strings.HasSuffix(got, " */\nint f;") {
			t.Errorf("%s: %q, want it to start with %q", name, got, one.want)
		}
	}
}

// A class named like an inner one whose InnerClasses entry is gone does not
// say whether its constructor is handed an enclosing instance, and with that
// not which parameter a type annotation counts to.
func TestDecompileDoesNotGuessParametersWithoutInnerClasses(t *testing.T) {
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
	}
	dir := t.TempDir()
	compileWithJavac(t, dir, "Outer", `
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME) @Target(ElementType.TYPE_USE) @interface U { int value(); }
public class Outer {
  class Inner { Inner(int x, @U(2) String y) {} }
}
`)
	read, err := ReadClassFile(readFile(t, filepath.Join(dir, "Outer$Inner.class")))
	if err != nil {
		t.Fatal(err)
	}
	whole, err := DecompileClass(read)
	if err != nil || !strings.Contains(whole, "java.lang.@U(2) String ") {
		t.Fatalf("with its InnerClasses entry the annotation is on the String: %v\n%s", err, whole)
	}
	read.Attributes = slices.DeleteFunc(read.Attributes, func(one Attribute) bool { return one.Name == "InnerClasses" })
	text, err := DecompileClass(read)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "@U(2) int") || strings.Contains(text, "@U(2) String") ||
		!strings.Contains(text, "cappu: a type annotation not written back: @U(2) on the type of a parameter") {
		t.Errorf("the annotation was attributed, or dropped without a word:\n%s", text)
	}
}
