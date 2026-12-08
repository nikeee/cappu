package services

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
)

// runLenses renders the run lenses of text as "<name>: <class>[#<method>]"
// with a "test " prefix for a test lens.
func runLenses(text string) []string {
	return runLensesWith(nil, text)
}

// runLensesWith is runLenses with files (name -> text) as further project
// files.
func runLensesWith(files map[string]string, text string) []string {
	program := compiler.NewProgram()
	for name, content := range files {
		program.AddProjectFile(compiler.URI("file:///"+name), content)
	}
	program.SetOpenDocument("file:///T.java", text, 1)
	var out []string
	for _, e := range GetRunLenses(program, program.GetSourceFile("file:///T.java")) {
		target := e.Class
		if e.Method != "" {
			target += "#" + e.Method
		}
		prefix := ""
		if e.Test {
			prefix = "test "
		}
		out = append(out, fmt.Sprintf("%s%s: %s", prefix, e.Name.AsIdentifier().Text, target))
	}
	return out
}

func TestRunLensesOnMainMethods(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want []string
	}{
		{"package app;\npublic class App { public static void main(String[] args) {} }", []string{"main: app.App"}},
		{"class App { public static void main(String... args) {} }", []string{"main: App"}},
		{"class App { static public void main(final java.lang.String args[]) {} }", []string{"main: App"}},
		{"interface Tool { static void main(String[] args) {} }", []string{"main: Tool"}},
		{"package a.b;\nclass Outer { static class Inner { public static void main(String[] args) {} } }", []string{"main: a.b.Outer$Inner"}},
		{"enum E { A; public static void main(String[] args) {} }", []string{"main: E"}},
		{"record R(int x) { public static void main(String[] args) {} }", []string{"main: R"}},
		// not an entry point
		{"class App { public void main(String[] args) {} }", nil},
		{"class App { static void main(String[] args) {} }", nil},
		{"class App { public static int main(String[] args) { return 0; } }", nil},
		{"class App { public static void main(String args) {} }", nil},
		{"class App { public static void main(int[] args) {} }", nil},
		{"class App { public static void main(String[] args, int x) {} }", nil},
		{"class App { public static void main() {} }", nil},
		{"class App { void m() { class Local { public static void main(String[] args) {} } } }", nil},
		{"interface Tool { private static void main(String[] args) {} }", nil},
	} {
		if got := runLenses(tc.src); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.src, got, tc.want)
		}
	}
}

func TestRunLensesOnTests(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want []string
	}{
		{"package app;\nimport org.junit.jupiter.api.Test;\nclass FooTest {\n  @Test void adds() {}\n  void helper() {}\n  @org.junit.jupiter.api.Test void subtracts() {}\n}",
			[]string{"test FooTest: app.FooTest", "test adds: app.FooTest#adds", "test subtracts: app.FooTest#subtracts"}},
		{"class FooTest { @ParameterizedTest @ValueSource(ints = 1) void each(int x) {} @RepeatedTest(3) void again() {} @TestFactory Object dyn() { return null; } @TestTemplate void tpl() {} }",
			[]string{"test FooTest: FooTest", "test each: FooTest#each", "test again: FooTest#again", "test dyn: FooTest#dyn", "test tpl: FooTest#tpl"}},
		// JUnit runs neither an abstract class nor an interface on its own
		{"abstract class BaseTest { @Test void shared() {} }", nil},
		{"interface Contract { @Test default void holds() {} }", nil},
		// an @Nested class runs with its outer class, which counts as a test class for it
		{"class OuterTest { @Nested class Inner { @Test void works() {} } }",
			[]string{"test OuterTest: OuterTest", "test Inner: OuterTest$Inner", "test works: OuterTest$Inner#works"}},
		// a static nested class does not
		{"class Outer { static class InnerTest { @Test void works() {} } }",
			[]string{"test InnerTest: Outer$InnerTest", "test works: Outer$InnerTest#works"}},
		{"class Plain { void m() {} @Override public String toString() { return \"\"; } }", nil},
		// a member class of an interface is static
		{"interface Outer { class InnerTest { @Test void works() {} } }",
			[]string{"test InnerTest: Outer$InnerTest", "test works: Outer$InnerTest#works"}},
		// @Nested classes nest, in a static member class too
		{"class ATest { @Nested class B { @Nested class C { @Test void t() {} } } }",
			[]string{"test ATest: ATest", "test B: ATest$B", "test C: ATest$B$C", "test t: ATest$B$C#t"}},
		{"class Outer { static class ATest { @Nested class B { @Test void t() {} } } }",
			[]string{"test ATest: Outer$ATest", "test B: Outer$ATest$B", "test t: Outer$ATest$B#t"}},
		// JUnit Jupiter runs none of these
		{"class Outer { class InnerTest { @Test void t() {} } }", nil},
		{"class Outer { @Nested static class InnerTest { @Test void t() {} } }", nil},
		{"abstract class Base { @Nested class Inner { @Test void t() {} } }", nil},
		{"class Outer { private static class InnerTest { @Test void t() {} } }", nil},
		{"class OuterTest { @Nested private class Inner { @Test void t() {} } }", nil},
		{"class Outer { class Mid { @Nested class B { @Test void t() {} } } }", nil},
		{"class FooTest { @Test private void t() {} @Test static void s() {} }", nil},
		{"class FooTest { @Test int value() { return 0; } @TestFactory void none() {} }", nil},
		{"class FooTest { @Test abstract void t(); }", nil},
	} {
		if got := runLenses(tc.src); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.src, got, tc.want)
		}
	}
}

// A class whose test methods are all inherited, from a superclass or as an
// interface's default methods declared in source, is a test class too; not
// so when it overrides them without @Test (JUnit then runs the override,
// which is no test).
func TestRunLensesOnInheritedTests(t *testing.T) {
	files := map[string]string{
		"app/BaseTest.java":   "package app;\npublic abstract class BaseTest { @Test void shared() {} }\n",
		"app/MidTest.java":    "package app;\npublic abstract class MidTest extends BaseTest {}\n",
		"app/Hidden.java":     "package app;\npublic abstract class Hidden { @Test private void t() {} }\n",
		"app/Loop.java":       "package app;\nclass Loop extends Loop2 {}\nclass Loop2 extends Loop {}\n",
		"app/NoTests.java":    "package app;\npublic abstract class NoTests { void helper() {} }\n",
		"lib/Contract.java":   "package lib;\npublic abstract class Contract { @Test void holds() {} }\n",
		"app/Spec.java":       "package app;\npublic interface Spec { @Test default void works() {} }\n",
		"app/SubSpec.java":    "package app;\npublic interface SubSpec extends Spec {}\n",
		"app/Abstract.java":   "package app;\npublic interface Abstract { @Test void must(); }\n",
		"app/Overrides.java":  "package app;\npublic abstract class Overrides extends BaseTest { @Override void shared() {} }\n",
		"app/ClassWins.java":  "package app;\npublic abstract class ClassWins implements Spec { public void works() {} }\n",
		"app/Overloads.java":  "package app;\npublic abstract class Overloads extends BaseTest { void shared(int x) {} }\n",
		"app/Overloads2.java": "package app;\npublic abstract class Overloads2 extends BaseTest { void shared(String s) {} }\n",
	}
	for _, tc := range []struct {
		src  string
		want []string
	}{
		{"package app;\nclass FooTest extends BaseTest {}", []string{"test FooTest: app.FooTest"}},
		{"package app;\nclass FooTest extends MidTest {}", []string{"test FooTest: app.FooTest"}},
		{"package app;\nimport lib.Contract;\nclass FooTest extends Contract {}", []string{"test FooTest: app.FooTest"}},
		{"package app;\nclass FooTest extends Hidden {}", nil},
		{"package app;\nclass FooTest extends Loop {}", nil},
		{"package app;\nclass FooTest extends NoTests {}", nil},
		{"package app;\nclass FooTest extends Missing {}", nil},
		{"package app;\nabstract class FooTest extends BaseTest {}", nil},
		{"package app;\nclass FooTest implements Spec {}", []string{"test FooTest: app.FooTest"}},
		{"package app;\nclass FooTest implements SubSpec {}", []string{"test FooTest: app.FooTest"}},
		{"package app;\nclass FooTest implements Abstract { public void must() {} }", nil},
		{"package app;\nclass FooTest extends BaseTest { @Override void shared() {} }", nil},
		{"package app;\nclass FooTest extends BaseTest { @Override @Test void shared() {} }",
			[]string{"test FooTest: app.FooTest", "test shared: app.FooTest#shared"}},
		{"package app;\nclass FooTest extends Overrides {}", nil},
		{"package app;\nclass FooTest extends ClassWins {}", nil},
		{"package app;\nclass FooTest extends Overloads {}", []string{"test FooTest: app.FooTest"}},
		{"package app;\nclass FooTest extends Overloads2 {}", []string{"test FooTest: app.FooTest"}},
	} {
		if got := runLensesWith(files, tc.src); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.src, got, tc.want)
		}
	}
}

// Code being typed must not break the lenses, nor name a class without a
// name.
func TestRunLensesOnBrokenCode(t *testing.T) {
	for _, src := range []string{
		"class { public static void main(String[] args) {} }",
		"class A { class { @Test void t() {} } }",
		"class A { public static void (String[] args) {} }",
		"class A { public static void main( }",
		"class A { @ void t() {} @Test }",
		"@Test",
		"class A { public static main(String[] args) {} }",
	} {
		if got := runLenses(src); len(got) != 0 {
			t.Errorf("%s: lenses %v, want none", src, got)
		}
	}
}

// Every prefix of a file, and the file less any one character, as it is
// typed: neither the lenses nor completion may panic.
func TestRunLensesAndCompletionOnPartialCode(t *testing.T) {
	const src = "package a.b;\nimport org.junit.jupiter.api.*;\nimport static java.lang.Math.max;\n/** Doc {@code x} <b>y</b> */\n" +
		"public class FooTest<T extends Comparable<T>> extends Base {\n" +
		"  @Nested class Inner { @Test void works() {} @ParameterizedTest void each(int x) {} }\n" +
		"  public static void main(String... args) { int i = 0; String s = \"x\"; char c = 'y'; for (var v : args) { System.out.println(v); } }\n" +
		"  @Test void adds() { int x = max(1, 2); assert x == 2; } // done\n" +
		"  interface I { static void main(String[] a) {} private static void main(String[] a, int b) {} }\n" +
		"  enum E { A { void f() {} }, B; public static void main(String[] args) {} }\n" +
		"  record R(int x) { public static void main(String[] args) {} }\n" +
		"  void m() { class L {} new Object() { @Test void t() {} }; Runnable r = () -> { return; }; }\n}\n"
	check := func(text string, completeAll bool) {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v\n%s", r, text)
			}
		}()
		program := compiler.NewProgram()
		compiler.LoadJdkStub(program)
		program.AddProjectFile("file:///a/b/Base.java", "package a.b;\nabstract class Base extends FooTest<String> {}\n")
		program.SetOpenDocument("file:///T.java", text, 1)
		sf := program.GetSourceFile("file:///T.java")
		GetRunLenses(program, sf)
		if completeAll {
			checker := compiler.NewChecker(program)
			for offset := 0; offset <= len(text); offset++ {
				GetCompletions(program, checker, sf, offset, nil)
			}
		}
	}
	for n := 0; n <= len(src); n++ {
		check(src[:n], false)
		if n < len(src) {
			check(src[:n]+src[n+1:], false)
		}
	}
	check(src, true)
}

// A test class with a main method gets both.
func TestRunLensesMainAndTests(t *testing.T) {
	got := runLenses("class T { public static void main(String[] args) {} @Test void t() {} }")
	want := []string{"test T: T", "main: T", "test t: T#t"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
