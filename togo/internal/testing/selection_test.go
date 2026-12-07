package testing

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
)

// tail is the launcher arguments after the classpath: what a Selection adds.
func tail(t *testing.T, args []string) []string {
	t.Helper()
	i := indexOf(args, "--class-path")
	if i < 0 {
		t.Fatalf("no --class-path in %v", args)
	}
	return args[i+2:]
}

func TestRunArgsSelection(t *testing.T) {
	cfg := project(t)
	cases := []struct {
		name      string
		selection Selection
		want      []string
	}{
		{"nothing selected scans", Selection{}, []string{"--scan-class-path"}},
		{"classes", Selection{Classes: []string{"a.ATest", "b.BTest"}},
			[]string{"--select-class", "a.ATest", "--select-class", "b.BTest"}},
		{"methods", Selection{Methods: []string{"a.ATest#one", "a.ATest#two"}},
			[]string{"--select-method", "a.ATest#one", "--select-method", "a.ATest#two"}},
		{"class and method", Selection{Classes: []string{"b.BTest"}, Methods: []string{"a.ATest#one"}},
			[]string{"--select-class", "b.BTest", "--select-method", "a.ATest#one"}},
		{"tags filter a scan", Selection{IncludeTags: []string{"fast", "db & !slow"}, ExcludeTags: []string{"flaky"}},
			[]string{"--include-tag", "fast", "--include-tag", "db & !slow", "--exclude-tag", "flaky", "--scan-class-path"}},
		{"tags filter a selection", Selection{Classes: []string{"a.ATest"}, ExcludeTags: []string{"slow"}},
			[]string{"--exclude-tag", "slow", "--select-class", "a.ATest"}},
		{"explicit parameters pass through", Selection{Methods: []string{"a.ATest#one(int)"}},
			[]string{"--select-method", "a.ATest#one(int)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tail(t, TestRunArgs(cfg, "/l.jar", "", nil, tc.selection)); !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// --fail-fast puts the listener directory on the launcher's classpath, and
// nothing else changes.
func TestRunArgsFailFast(t *testing.T) {
	cfg := project(t)
	classPath := func(s Selection) string {
		args := TestRunArgs(cfg, "/l.jar", "", nil, s)
		return args[indexOf(args, "--class-path")+1]
	}
	plain, failFast := classPath(Selection{}), classPath(Selection{FailFast: true})
	if want := plain + string(os.PathListSeparator) + failFastDir(cfg); failFast != want {
		t.Errorf("class path = %q, want %q", failFast, want)
	}
	if got := tail(t, TestRunArgs(cfg, "/l.jar", "", nil, Selection{FailFast: true})); !slices.Equal(got, []string{"--scan-class-path"}) {
		t.Errorf("got %q", got)
	}
}

func TestResolveClasses(t *testing.T) {
	cfg := project(t)
	for _, class := range []string{"FooTest", "com/a/FooTest", "com/a/FooTest$Inner", "com/a/BarTest", "com/b/BarIT", "com/b/Helper$1"} {
		path := filepath.Join(TestClassesDir(cfg), filepath.FromSlash(class)+".class")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		want []string
	}{
		{"com.a.FooTest", []string{"com.a.FooTest"}},
		{"FooTest", []string{"FooTest", "com.a.FooTest"}}, // a simple name, in every package
		{"BarTest", []string{"com.a.BarTest"}},
		// a nested class needs its `$` name, qualified or not
		{"com.a.FooTest$Inner", []string{"com.a.FooTest$Inner"}},
		{"FooTest$Inner", []string{"com.a.FooTest$Inner"}},
		{"*$*", []string{"com.a.FooTest$Inner", "com.b.Helper$1"}},
		{"Bar*", []string{"com.a.BarTest", "com.b.BarIT"}},
		{"*Test", []string{"FooTest", "com.a.BarTest", "com.a.FooTest"}},
		{"com.a.*", []string{"com.a.BarTest", "com.a.FooTest"}},
		{"*", []string{"FooTest", "com.a.BarTest", "com.a.FooTest", "com.b.BarIT"}},
		{"com.a.Missing", nil},
		{"Inner", nil},
		{"Foo.est", nil}, // a `.` is literal, not a regex wildcard
		{"a.FooTest", nil},
		{"com/a/FooTest", nil}, // a path is not a class name
		{"", nil},
	}
	for _, tc := range cases {
		got := ResolveClasses(cfg, tc.name)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("ResolveClasses(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// liveTests compiles the given test sources (path under src/test/java ->
// content) into the test-classes tree of a fresh project. Gated on javac and
// on the console launcher, which comes from the package store (a download on
// first use only).
func liveTests(t *testing.T, sources map[string]string) (*config.Config, string) {
	t.Helper()
	if exec.Command("javac", "-version").Run() != nil {
		t.Skip("javac not on PATH")
	}
	cfg := project(t)
	launcher, err := ConsoleLauncherJar(cfg)
	if err != nil {
		t.Skipf("could not fetch console launcher: %v", err)
	}
	var files []string
	for name, content := range sources {
		path := filepath.Join(cfg.BaseDir, config.DefaultTestSourcePath, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, path)
	}
	if err := os.MkdirAll(TestClassesDir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	javac := append([]string{"-cp", launcher, "-d", TestClassesDir(cfg)}, files...)
	if out, err := exec.Command("javac", javac...).CombinedOutput(); err != nil {
		t.Fatalf("javac failed: %v\n%s", err, out)
	}
	return cfg, launcher
}

// ran is the sorted "RAN <x>" markers the tests printed.
func ran(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "RAN "); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

var selectionSources = map[string]string{
	"p/ATest.java": `package p;
import org.junit.jupiter.api.*;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
class ATest {
  @Test void one() { System.out.println("RAN A.one"); }
  @Test @Tag("slow") void two() { System.out.println("RAN A.two"); }
  @ParameterizedTest @ValueSource(ints = {1, 2}) void sized(int n) { System.out.println("RAN A.sized" + n); }
  @ParameterizedTest @ValueSource(strings = {"x"}) void sized(String s) { System.out.println("RAN A.sized" + s); }
  @Nested class Inner { @Test void deep() { System.out.println("RAN A.Inner.deep"); } }
}
`,
	"p/Base.java": `package p;
import org.junit.jupiter.api.*;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
abstract class Base {
  @ParameterizedTest @CsvSource("3, y") void pair(int n, String s) { System.out.println("RAN " + getClass().getSimpleName() + ".pair" + n + s); }
}
`,
	"p/Named.java": `package p;
import org.junit.jupiter.api.*;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
interface Named {
  @Test default void named() { System.out.println("RAN " + getClass().getSimpleName() + ".named"); }
  @ParameterizedTest @ValueSource(ints = {5}) default void numbered(int n) { System.out.println("RAN " + getClass().getSimpleName() + ".numbered" + n); }
}
`,
	"p/CTest.java": `package p;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
class CTest extends Base implements Named, java.io.Serializable {
  @ParameterizedTest @ValueSource(strings = {"z"}) void pair(String s) { System.out.println("RAN CTest.pair" + s); }
}
`,
	"p/BTest.java": `package p;
import org.junit.jupiter.api.*;
class BTest { @Test @Tag("slow") void one() { System.out.println("RAN B.one"); } }
`,
}

// End-to-end over the real launcher: a Selection runs exactly the selected
// classes, methods and tags.
func TestSelectionRunsOnlyTheSelectedTests(t *testing.T) {
	cfg, launcher := liveTests(t, selectionSources)
	cases := []struct {
		name      string
		selection Selection
		want      []string
	}{
		{"everything", Selection{},
			[]string{"A.Inner.deep", "A.one", "A.sized1", "A.sized2", "A.sizedx", "A.two", "B.one", "CTest.named", "CTest.numbered5", "CTest.pair3y", "CTest.pairz"}},
		{"overloads across the hierarchy", Selection{Methods: []string{"p.CTest#pair"}}, []string{"CTest.pair3y", "CTest.pairz"}},
		{"a method an interface supplies", Selection{Methods: []string{"p.CTest#named"}}, []string{"CTest.named"}},
		{"an interface method with parameters", Selection{Methods: []string{"p.CTest#numbered"}}, []string{"CTest.numbered5"}},
		{"one of two classes", Selection{Classes: []string{"p.BTest"}}, []string{"B.one"}},
		{"a class brings its nested classes", Selection{Classes: []string{"p.ATest"}},
			[]string{"A.Inner.deep", "A.one", "A.sized1", "A.sized2", "A.sizedx", "A.two"}},
		{"one method", Selection{Methods: []string{"p.ATest#one"}}, []string{"A.one"}},
		{"a method with parameters, every overload", Selection{Methods: []string{"p.ATest#sized"}},
			[]string{"A.sized1", "A.sized2", "A.sizedx"}},
		{"one overload", Selection{Methods: []string{"p.ATest#sized(int)"}}, []string{"A.sized1", "A.sized2"}},
		{"a method of a nested class", Selection{Methods: []string{"p.ATest$Inner#deep"}}, []string{"A.Inner.deep"}},
		{"a class and a method", Selection{Classes: []string{"p.BTest"}, Methods: []string{"p.ATest#two"}},
			[]string{"A.two", "B.one"}},
		{"include tag", Selection{IncludeTags: []string{"slow"}}, []string{"A.two", "B.one"}},
		{"exclude tag", Selection{ExcludeTags: []string{"slow"}},
			[]string{"A.Inner.deep", "A.one", "A.sized1", "A.sized2", "A.sizedx", "CTest.named", "CTest.numbered5", "CTest.pair3y", "CTest.pairz"}},
		{"tag within a class", Selection{Classes: []string{"p.ATest"}, IncludeTags: []string{"slow"}}, []string{"A.two"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(ResolveJava(cfg), TestRunArgs(cfg, launcher, "", nil, tc.selection)...).CombinedOutput()
			if err != nil {
				t.Fatalf("launcher run failed: %v\n%s", err, out)
			}
			if got := ran(string(out)); !slices.Equal(got, tc.want) {
				t.Errorf("ran %q, want %q\n%s", got, tc.want, out)
			}
		})
	}
}

// MethodSelectors reads the parameter types off the compiled classes, walks to
// the superclass that declares the method, and knows when there is none.
func TestMethodSelectors(t *testing.T) {
	cfg, _ := liveTests(t, selectionSources)
	cases := []struct {
		method string
		want   []string
		ok     bool
	}{
		{"p.ATest#one", []string{"p.ATest#one()"}, true},
		{"p.ATest#sized", []string{"p.ATest#sized(int)", "p.ATest#sized(java.lang.String)"}, true},
		{"p.ATest#sized(int)", []string{"p.ATest#sized(int)"}, true},
		// CTest's own overload and the one Base declares
		{"p.CTest#pair", []string{"p.CTest#pair(int,java.lang.String)", "p.CTest#pair(java.lang.String)"}, true},
		{"p.CTest#named", []string{"p.CTest#named()"}, true}, // a default method of its interface
		{"p.CTest#numbered", []string{"p.CTest#numbered(int)"}, true},
		{"p.ATest#nope", nil, false},
		{"p.ATest#nope(int)", nil, false},
		{"p.CTest#nope", nil, false},                       // through a superclass, two interfaces, one of the JDK
		{"p.Missing#one", []string{"p.Missing#one"}, true}, // not a class of the build tree: cannot tell
		{"no-method", []string{"no-method"}, true},
	}
	for _, tc := range cases {
		got, ok := MethodSelectors(cfg, tc.method)
		slices.Sort(got)
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("MethodSelectors(%q) = %q, %v, want %q, %v", tc.method, got, ok, tc.want, tc.ok)
		}
	}
	// a method that provably does not exist still reaches the launcher, which
	// reports it, rather than widening the run to everything
	if got := tail(t, TestRunArgs(cfg, "/l.jar", "", nil, Selection{Methods: []string{"p.ATest#nope"}})); !slices.Equal(got, []string{"--select-method", "p.ATest#nope"}) {
		t.Errorf("got %q", got)
	}
}

// End-to-end: with FailFast the run ends at the first failure, exits 1 and
// names the failed test; without it the later tests still run.
func TestFailFastStopsAtTheFirstFailure(t *testing.T) {
	cfg, launcher := liveTests(t, map[string]string{"OrderedTest.java": `
import org.junit.jupiter.api.*;
@TestMethodOrder(MethodOrderer.MethodName.class)
class OrderedTest {
  @Test void a() { System.out.println("RAN a"); }
  @Test void b() { System.out.println("RAN b"); Assertions.fail("boom"); }
  @Test void c() { System.out.println("RAN c"); }
}
`})
	run := func(selection Selection) (string, int) {
		out, err := exec.Command(ResolveJava(cfg), TestRunArgs(cfg, launcher, "", nil, selection)...).CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("a failing test must fail the run, got %v\n%s", err, out)
		}
		return string(out), exit.ExitCode()
	}

	out, code := run(Selection{})
	if got := ran(out); code != 1 || !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("without fail-fast: exit %d, ran %q\n%s", code, got, out)
	}

	if err := PrepareFailFast(cfg, launcher); err != nil {
		t.Fatal(err)
	}
	out, code = run(Selection{FailFast: true})
	if got := ran(out); code != 1 || !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("fail-fast: exit %d, ran %q\n%s", code, got, out)
	}
	if !strings.Contains(out, "cappu: OrderedTest#b() failed, stopping (--fail-fast)") || !strings.Contains(out, "boom") {
		t.Errorf("fail-fast must name the failed test and its cause:\n%s", out)
	}
}

// A fail-fast run cannot finish its XML reports, so an earlier run's must not
// survive it: PrepareFailFast clears them, and only them.
func TestPrepareFailFastDropsStaleReports(t *testing.T) {
	cfg, launcher := liveTests(t, selectionSources)
	reports := cfg.ResolvePath(cfg.TestOptions.ReportsDir)
	stale, kept := filepath.Join(reports, "TEST-junit-jupiter.xml"), filepath.Join(reports, "jacoco.exec")
	for _, file := range []string{stale, kept} {
		if err := os.MkdirAll(reports, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// outputFormat "text" writes no reports: nothing of the directory is cappu's
	if err := PrepareFailFast(cfg, launcher); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("text format must leave the reports dir alone: %v", err)
	}
	cfg.TestOptions.OutputFormat = "junit"
	if err := PrepareFailFast(cfg, launcher); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale report survived: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("only the XML reports may go: %v", err)
	}
}

// A passing run is untouched by the fail-fast listener.
func TestFailFastLeavesAGreenRunAlone(t *testing.T) {
	cfg, launcher := liveTests(t, selectionSources)
	if err := PrepareFailFast(cfg, launcher); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ResolveJava(cfg), TestRunArgs(cfg, launcher, "", nil, Selection{FailFast: true, Classes: []string{"p.BTest"}})...).CombinedOutput()
	if err != nil || !slices.Equal(ran(string(out)), []string{"B.one"}) || !strings.Contains(string(out), "1 tests successful") {
		t.Errorf("err %v\n%s", err, out)
	}
}
