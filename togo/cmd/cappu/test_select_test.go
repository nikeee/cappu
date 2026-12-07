package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
	junit "github.com/nikeee/cappu/internal/testing"
)

// junitProject is a project whose tests compile without `cappu install`: the
// console launcher (it bundles the Jupiter API) stands in for the installed
// testImplementation jars. Gated on javac and on the launcher, which comes
// from the package store (a download on first use only).
func junitProject(t *testing.T, files map[string]string) string {
	t.Helper()
	if !hasJavac() {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	if _, ok := files["cappu.json"]; !ok {
		files["cappu.json"] = "{}"
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := junit.ConsoleLauncherJar(cfg)
	if err != nil {
		t.Skipf("could not fetch console launcher: %v", err)
	}
	jar, err := os.ReadFile(launcher)
	if err != nil {
		t.Fatal(err)
	}
	lib := cfg.ResolvePath(config.DefaultTestClassPath)
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "junit.jar"), jar, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runCappu runs the binary in dir and returns its combined output and exit code.
func runCappu(t *testing.T, dir string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(cappu(t), args...)
	cmd.Dir = dir
	cmd.Env = childEnv(env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	}
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	return string(out), 0
}

// ranMarkers is the sorted "RAN <x>" markers a run printed.
func ranMarkers(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "RAN "); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// `cappu test` selects classes, methods and tags (nikeee/cappu#86).
func TestTestSelectsClassesMethodsAndTags(t *testing.T) {
	dir := junitProject(t, map[string]string{
		"src/test/java/p/ATest.java": `package p;
import org.junit.jupiter.api.*;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
class ATest {
  @Test void one() { System.out.println("RAN A.one"); }
  @Test @Tag("slow") void two() { System.out.println("RAN A.two"); }
  @ParameterizedTest @ValueSource(ints = {7}) void sized(int n) { System.out.println("RAN A.sized" + n); }
  @ParameterizedTest @ValueSource(strings = {"x"}) void sized(String s) { System.out.println("RAN A.sized" + s); }
  @Nested class Inner { @Test void deep() { System.out.println("RAN A.Inner.deep"); } }
}
`,
		"src/test/java/p/Base.java": `package p;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
abstract class Base {
  @ParameterizedTest @CsvSource("3, y") void pair(int n, String s) { System.out.println("RAN C.pair" + n + s); }
}
`,
		"src/test/java/p/CTest.java": `package p;
class CTest extends Base {}
`,
		"src/test/java/q/BTest.java": `package q;
import org.junit.jupiter.api.*;
class BTest implements Runnable {
  public void run() {}
  @Test void one() { System.out.println("RAN B.one"); }
}
`,
	})
	cases := []struct {
		name string
		args []string
		code int
		ran  []string
		text string
	}{
		{"everything", nil, 0, []string{"A.Inner.deep", "A.one", "A.sized7", "A.sizedx", "A.two", "B.one", "C.pair3y"}, "7 tests successful"},
		{"fully qualified class", []string{"--class", "q.BTest"}, 0, []string{"B.one"}, "1 tests successful"},
		{"simple class name", []string{"--class", "ATest"}, 0, []string{"A.Inner.deep", "A.one", "A.sized7", "A.sizedx", "A.two"}, ""},
		{"class pattern", []string{"--class", "q.*"}, 0, []string{"B.one"}, ""},
		{"nested class", []string{"--class", "ATest$Inner"}, 0, []string{"A.Inner.deep"}, ""},
		{"two classes", []string{"--class", "ATest", "--class", "BTest"}, 0, []string{"A.Inner.deep", "A.one", "A.sized7", "A.sizedx", "A.two", "B.one"}, ""},
		{"method", []string{"--method", "ATest#one"}, 0, []string{"A.one"}, ""},
		{"method, every overload", []string{"--method", "p.ATest#sized"}, 0, []string{"A.sized7", "A.sizedx"}, ""},
		{"method, one overload", []string{"--method", "ATest#sized(int)"}, 0, []string{"A.sized7"}, ""},
		{"inherited method", []string{"--method", "CTest#pair"}, 0, []string{"C.pair3y"}, ""},
		// a comma in the parameter list must not split the flag value
		{"overload with two parameters", []string{"--method", "CTest#pair(int,java.lang.String)"}, 0, []string{"C.pair3y"}, ""},
		{"method of a nested class", []string{"--method", "ATest$Inner#deep"}, 0, []string{"A.Inner.deep"}, ""},
		{"method of every matching class", []string{"--method", "*Test#one"}, 0, []string{"A.one", "B.one"}, ""},
		{"method only some matching classes have", []string{"--method", "*Test#two"}, 0, []string{"A.two"}, ""},
		{"explicit parameters, the matching classes that have the method", []string{"--method", "*Test#one()"}, 0, []string{"A.one", "B.one"}, ""},
		{"unknown method of a class with an interface", []string{"--method", "BTest#nope"}, 2, nil, "cappu: --method BTest#nope: q.BTest has no such method"},
		{"class and method", []string{"--class", "BTest", "--method", "ATest#two"}, 0, []string{"A.two", "B.one"}, ""},
		{"include tag", []string{"--include-tag", "slow"}, 0, []string{"A.two"}, ""},
		{"exclude tag", []string{"--exclude-tag", "slow"}, 0, []string{"A.Inner.deep", "A.one", "A.sized7", "A.sizedx", "B.one", "C.pair3y"}, ""},
		{"tag in a class", []string{"--class", "ATest", "--exclude-tag", "slow"}, 0, []string{"A.Inner.deep", "A.one", "A.sized7", "A.sizedx"}, ""},
		{"unknown class", []string{"--class", "NopeTest"}, 2, nil, "cappu: --class NopeTest matches no test class under ./src/test/java"},
		{"empty class", []string{"--class", ""}, 2, nil, "cappu: --class  matches no test class under ./src/test/java"},
		{"a path is not a class", []string{"--class", "p/ATest"}, 2, nil, "matches no test class"},
		{"unknown class of a method", []string{"--method", "NopeTest#one"}, 2, nil, "cappu: --method NopeTest#one matches no test class under ./src/test/java"},
		{"unknown method", []string{"--method", "ATest#nope"}, 2, nil, "cappu: --method ATest#nope: p.ATest has no such method"},
		{"method without a class", []string{"--method", "one"}, 2, nil, "cappu: --method needs <class>#<method>, got 'one'"},
		{"method without a name", []string{"--method", "ATest#"}, 2, nil, "cappu: --method needs <class>#<method>, got 'ATest#'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, code := runCappu(t, dir, nil, append([]string{"test"}, tc.args...)...)
			if got := ranMarkers(out); code != tc.code || !slices.Equal(got, tc.ran) || !strings.Contains(out, tc.text) {
				t.Errorf("exit %d (want %d), ran %q (want %q), want text %q\n%s", code, tc.code, got, tc.ran, tc.text, out)
			}
		})
	}
}

// `cappu test --fail-fast` stops at the first failing test (nikeee/cappu#86).
func TestTestFailFast(t *testing.T) {
	dir := junitProject(t, map[string]string{"src/test/java/OrderedTest.java": `
import org.junit.jupiter.api.*;
@TestMethodOrder(MethodOrderer.MethodName.class)
class OrderedTest {
  @Test void a() { System.out.println("RAN a"); }
  @Test void b() { System.out.println("RAN b"); Assertions.fail("boom"); }
  @Test void c() { System.out.println("RAN c"); }
}
`})
	out, code := runCappu(t, dir, nil, "test")
	if got := ranMarkers(out); code != 1 || !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("without --fail-fast: exit %d, ran %q\n%s", code, got, out)
	}
	out, code = runCappu(t, dir, nil, "test", "--fail-fast")
	if got := ranMarkers(out); code != 1 || !slices.Equal(got, []string{"a", "b"}) ||
		!strings.Contains(out, "cappu: OrderedTest#b() failed, stopping (--fail-fast)") {
		t.Errorf("--fail-fast: exit %d, ran %q\n%s", code, got, out)
	}
}
