package bspserver

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
	junit "github.com/nikeee/cappu/internal/testing"
)

// junitProject writes a project with two test classes whose tests compile
// without `cappu install`: the console launcher (it bundles the Jupiter API)
// stands in for the installed testImplementation jars. Gated on javac and on
// the launcher, which comes from the package store (a download on first use
// only).
func junitProject(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	write(t, filepath.Join(dir, "src/test/java/p/ATest.java"), `package p;
import org.junit.jupiter.api.*;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
class ATest {
  @Test void one() { System.out.println("RAN A.one"); }
  @Test void two() { System.out.println("RAN A.two"); }
  @ParameterizedTest @ValueSource(ints = {7}) void sized(int n) { System.out.println("RAN A.sized" + n); }
}
`)
	write(t, filepath.Join(dir, "src/test/java/p/BTest.java"), `package p;
import org.junit.jupiter.api.*;
class BTest { @Test void one() { System.out.println("RAN B.one"); } }
`)
	write(t, filepath.Join(dir, "src/test/java/p/Fixtures.java"), `package p;
class Fixtures { static int answer() { return 42; } }
`)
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
	write(t, filepath.Join(cfg.ResolvePath(config.DefaultTestClassPath), "junit.jar"), string(jar))
	return dir
}

// runTests sends buildTarget/test with the given extra params and returns the
// status code plus the sorted "RAN <x>" markers the tests logged.
func runTests(t *testing.T, c *client, dir string, extra map[string]any) (int, []string) {
	t.Helper()
	params := map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=test"}}, "originId": "t"}
	for k, v := range extra {
		params[k] = v
	}
	res, notes := c.call("buildTarget/test", params)
	var r struct {
		StatusCode int `json:"statusCode"`
	}
	_ = json.Unmarshal(res, &r)
	var ran []string
	for _, n := range notes {
		var p struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if name, ok := strings.CutPrefix(strings.TrimSpace(p.Message), "RAN "); ok && n.Method == "build/logMessage" {
			ran = append(ran, name)
		}
	}
	slices.Sort(ran)
	return r.StatusCode, ran
}

// buildTarget/test runs the classes and methods the TestParams data selects
// (nikeee/cappu#53): selecting one of two test classes runs only that class.
func TestTestRunsTheSelection(t *testing.T) {
	dir := junitProject(t)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	target := targetID{URI: pathToURI(dir) + "?id=test"}
	all := []string{"A.one", "A.sized7", "A.two", "B.one"}
	cases := []struct {
		name  string
		extra map[string]any
		want  []string
	}{
		{"no data runs everything", nil, all},
		{"scala-test, one of two classes", map[string]any{"dataKind": "scala-test", "data": map[string]any{
			"testClasses": []map[string]any{{"target": target, "classes": []string{"p.BTest"}}},
		}}, []string{"B.one"}},
		{"scala-test, both classes", map[string]any{"dataKind": "scala-test", "data": map[string]any{
			"testClasses": []map[string]any{{"target": target, "classes": []string{"p.ATest", "p.BTest"}}},
		}}, all},
		{"suites selection, one of two classes", map[string]any{"dataKind": "scala-test-suites-selection", "data": map[string]any{
			"suites": []map[string]any{{"className": "p.ATest", "tests": []string{}}}, "jvmOptions": []string{}, "environmentVariables": []string{},
		}}, []string{"A.one", "A.sized7", "A.two"}},
		{"suites selection, one method", map[string]any{"dataKind": "scala-test-suites-selection", "data": map[string]any{
			"suites": []map[string]any{{"className": "p.ATest", "tests": []string{"two"}}},
		}}, []string{"A.two"}},
		{"suites selection, a method with parameters", map[string]any{"dataKind": "scala-test-suites-selection", "data": map[string]any{
			"suites": []map[string]any{{"className": "p.ATest", "tests": []string{"sized"}}},
		}}, []string{"A.sized7"}},
		{"suites selection, a method and a class", map[string]any{"dataKind": "scala-test-suites-selection", "data": map[string]any{
			"suites": []map[string]any{{"className": "p.ATest", "tests": []string{"one", "two"}}, {"className": "p.BTest"}},
		}}, []string{"A.one", "A.two", "B.one"}},
		{"an unknown data kind runs everything", map[string]any{"dataKind": "other", "data": map[string]any{"x": 1}}, all},
		{"an empty selection runs everything", map[string]any{"dataKind": "scala-test", "data": map[string]any{}}, all},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, ran := runTests(t, c, dir, tc.extra)
			if status != statusOK || !slices.Equal(ran, tc.want) {
				t.Errorf("status %d, ran %q, want %q", status, ran, tc.want)
			}
		})
	}

	// a selected class that does not exist fails the run instead of passing
	// with nothing run
	status, ran := runTests(t, c, dir, map[string]any{"dataKind": "scala-test", "data": map[string]any{
		"testClasses": []map[string]any{{"target": target, "classes": []string{"p.Missing"}}},
	}})
	if status != statusError || len(ran) != 0 {
		t.Errorf("missing class: status %d, ran %q", status, ran)
	}
}

// buildTarget/scalaTestClasses lists the test target's test classes: the
// source files with a test annotation, not helpers, and nothing for main.
func TestTestClassesAdvertised(t *testing.T) {
	dir := junitProject(t)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	res, _ := c.call("buildTarget/scalaTestClasses", map[string]any{"targets": []targetID{main, test}})
	var r struct {
		Items []struct {
			Target    targetID `json:"target"`
			Framework string   `json:"framework"`
			Classes   []string `json:"classes"`
		} `json:"items"`
	}
	_ = json.Unmarshal(res, &r)
	if len(r.Items) != 1 || r.Items[0].Target != test || r.Items[0].Framework != "JUnit" ||
		!slices.Equal(r.Items[0].Classes, []string{"p.ATest", "p.BTest"}) {
		t.Fatalf("scalaTestClasses: %s", res)
	}
}

func TestTestParamsSelection(t *testing.T) {
	cases := []struct {
		kind, data string
		want       junit.Selection
	}{
		{"", ``, junit.Selection{}},
		{"scala-test", `{"testClasses":[{"classes":["a.A","a.B"]},{"classes":["c.C"]}],"jvmOptions":[]}`,
			junit.Selection{Classes: []string{"a.A", "a.B", "c.C"}}},
		{"scala-test-suites-selection", `{"suites":[{"className":"a.A","tests":["x","y"]},{"className":"a.B","tests":[]}]}`,
			junit.Selection{Classes: []string{"a.B"}, Methods: []string{"a.A#x", "a.A#y"}}},
		{"scala-test", `not json`, junit.Selection{}},
		{"scala-main-class", `{"class":"a.A"}`, junit.Selection{}},
	}
	for _, tc := range cases {
		got := testParams{DataKind: tc.kind, Data: json.RawMessage(tc.data)}.selection()
		if !slices.Equal(got.Classes, tc.want.Classes) || !slices.Equal(got.Methods, tc.want.Methods) {
			t.Errorf("%s %s: got %+v, want %+v", tc.kind, tc.data, got, tc.want)
		}
	}
}

// buildTarget/test starts the test JVM with testOptions.jvmArgs and env, then
// the request's jvmOptions and environmentVariables (nikeee/cappu#87), in the
// project directory (what jvmTestEnvironment reports, #51).
func TestTestPassesJvmArgsAndEnv(t *testing.T) {
	dir := junitProject(t)
	write(t, filepath.Join(dir, "cappu.json"), `{ "testOptions": {
  "jvmArgs": ["-Dfrom.config=c", "-Dboth=config"], "env": { "CAPPU_T_CONFIG": "e", "CAPPU_T_BOTH": "config" } } }`)
	write(t, filepath.Join(dir, "src/test/java/p/EnvTest.java"), `package p;
import org.junit.jupiter.api.*;
class EnvTest {
  @Test void show() throws Exception {
    System.out.println("RAN config=" + System.getProperty("from.config") + " both=" + System.getProperty("both")
        + " env=" + System.getenv("CAPPU_T_CONFIG") + " bothenv=" + System.getenv("CAPPU_T_BOTH") + " req=" + System.getenv("CAPPU_T_REQ")
        + " dir=" + new java.io.File(".").getCanonicalPath());
  }
}
`)
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	only := map[string]any{"testClasses": []map[string]any{{"classes": []string{"p.EnvTest"}}}}

	status, ran := runTests(t, c, dir, map[string]any{"dataKind": "scala-test", "data": only})
	if status != statusOK || !slices.Equal(ran, []string{"config=c both=config env=e bothenv=config req=null dir=" + realDir}) {
		t.Errorf("config only: status %d, ran %q", status, ran)
	}

	only["jvmOptions"] = []string{"-Dboth=request"}
	status, ran = runTests(t, c, dir, map[string]any{"dataKind": "scala-test", "data": only,
		"environmentVariables": map[string]string{"CAPPU_T_BOTH": "request", "CAPPU_T_REQ": "r"}})
	if status != statusOK || !slices.Equal(ran, []string{"config=c both=request env=e bothenv=request req=r dir=" + realDir}) {
		t.Errorf("with the request's own: status %d, ran %q", status, ran)
	}

	status, ran = runTests(t, c, dir, map[string]any{"dataKind": "scala-test-suites-selection", "data": map[string]any{
		"suites": []map[string]any{{"className": "p.EnvTest", "tests": []string{"show"}}}, "jvmOptions": []string{"-Dboth=suites"},
		"environmentVariables": []string{"CAPPU_T_BOTH=suites=x", "CAPPU_T_REQ=s", "=ignored", "ignored"},
	}})
	if status != statusOK || !slices.Equal(ran, []string{"config=c both=suites env=e bothenv=suites=x req=s dir=" + realDir}) {
		t.Errorf("suites selection: status %d, ran %q", status, ran)
	}
}

// buildTarget/run starts the program with runOptions.jvmArgs and env, the
// request's environmentVariables over the configured ones (nikeee/cappu#87).
func TestRunPassesJvmArgsAndEnv(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "runOptions": {
  "jvmArgs": ["-Dfrom.config=c"], "env": { "CAPPU_T_CONFIG": "e", "CAPPU_T_BOTH": "config" } } }`)
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), `package app; public class M {
  public static void main(String[] a) {
    System.out.println(a[0] + " config=" + System.getProperty("from.config") + " env=" + System.getenv("CAPPU_T_CONFIG")
        + " both=" + System.getenv("CAPPU_T_BOTH") + " req=" + System.getenv("CAPPU_T_REQ")); } }`)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	run := func(extra map[string]any) string {
		params := map[string]any{"target": targetID{URI: pathToURI(dir) + "?id=main"}, "originId": "r", "arguments": []string{"hi"}}
		for k, v := range extra {
			params[k] = v
		}
		_, notes := c.call("buildTarget/run", params)
		printed := ""
		for _, n := range notes {
			var p struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(n.Params, &p)
			if n.Method == "run/printStdout" {
				printed += p.Message
			}
		}
		return printed
	}
	if got := run(nil); got != "hi config=c env=e both=config req=null\n" {
		t.Errorf("config only: %q", got)
	}
	// scala-main-class data: its jvmOptions come after runOptions.jvmArgs
	got := run(map[string]any{"dataKind": "scala-main-class", "data": map[string]any{
		"class": "app.M", "arguments": []string{}, "jvmOptions": []string{"-Dfrom.config=data"}, "environmentVariables": []string{"CAPPU_T_REQ=d"},
	}})
	if got != "hi config=data env=e both=config req=d\n" {
		t.Errorf("scala-main-class data: %q", got)
	}
	got = run(map[string]any{"environmentVariables": map[string]string{"CAPPU_T_BOTH": "request", "CAPPU_T_REQ": "r"}})
	if got != "hi config=c env=e both=request req=r\n" {
		t.Errorf("with the request's environment: %q", got)
	}
}
