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
	program := compiler.NewProgram()
	program.SetOpenDocument("file:///T.java", text, 1)
	var out []string
	for _, e := range GetRunLenses(program.GetSourceFile("file:///T.java")) {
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
	} {
		if got := runLenses(tc.src); !slices.Equal(got, tc.want) {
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

// A test class with a main method gets both.
func TestRunLensesMainAndTests(t *testing.T) {
	got := runLenses("class T { public static void main(String[] args) {} @Test void t() {} }")
	want := []string{"test T: T", "main: T", "test t: T#t"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
