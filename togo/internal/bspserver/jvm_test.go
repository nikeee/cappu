package bspserver

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// emptyJar writes a jar without entries, which javac reads as an empty
// classpath entry (an empty file it refuses).
func emptyJar(t *testing.T, path string) {
	t.Helper()
	var b bytes.Buffer
	if err := zip.NewWriter(&b).Close(); err != nil {
		t.Fatal(err)
	}
	write(t, path, b.String())
}

type jvmTarget struct {
	JavaHome    string `json:"javaHome"`
	JavaVersion string `json:"javaVersion"`
}

func buildTargetData(t *testing.T, c *client) map[string]jvmTarget {
	t.Helper()
	res, _ := c.call("workspace/buildTargets", nil)
	var r struct {
		Targets []struct {
			DisplayName string    `json:"displayName"`
			DataKind    string    `json:"dataKind"`
			Data        jvmTarget `json:"data"`
		} `json:"targets"`
	}
	_ = json.Unmarshal(res, &r)
	data := map[string]jvmTarget{}
	for _, target := range r.Targets {
		if target.DataKind != "jvm" {
			t.Errorf("target %s: dataKind %q", target.DisplayName, target.DataKind)
		}
		data[target.DisplayName] = target.Data
	}
	return data
}

// Both targets carry "jvm" data (#51): the home of the JDK the build runs, and
// its version, compilerOptions.release when set.
func TestBuildTargetsCarryJvmData(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, ".cappu/jdks/temurin-21")
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	for _, tool := range []string{"java", "javac"} {
		write(t, filepath.Join(home, "bin", tool+exe), "#!/bin/sh\n")
		if err := os.Chmod(filepath.Join(home, "bin", tool+exe), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(home, "release"), "IMPLEMENTOR=\"Eclipse Adoptium\"\nJAVA_VERSION=\"21.0.2\"\n")
	write(t, filepath.Join(dir, "cappu.json"), `{ "jdk": "temurin-21" }`)
	write(t, filepath.Join(dir, "src/test/java/T.java"), "class T {}")
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real // a temp dir behind a link (macOS)
	}
	data := buildTargetData(t, start(t, dir))
	want := jvmTarget{JavaHome: pathToURI(home), JavaVersion: "21"}
	if len(data) != 2 || data["main"] != want || data["test"] != want {
		t.Errorf("provisioned JDK: %+v, want %+v", data, want)
	}

	write(t, filepath.Join(dir, "cappu.json"), `{ "jdk": "temurin-21", "compilerOptions": { "release": 17 } }`)
	if got := buildTargetData(t, start(t, dir))["main"]; got != (jvmTarget{JavaHome: pathToURI(home), JavaVersion: "17"}) {
		t.Errorf("with release 17: %+v", got)
	}
}

// Without a provisioned JDK the home is the one of the javac on PATH.
func TestBuildTargetsJvmDataFromPath(t *testing.T) {
	javac, err := exec.LookPath("javac")
	if err != nil {
		t.Skip("javac not available")
	}
	if real, err := filepath.EvalSymlinks(javac); err == nil {
		javac = real
	}
	home := filepath.Dir(filepath.Dir(javac))
	if _, err := os.Stat(filepath.Join(home, "release")); err != nil {
		t.Skipf("the JDK at %s has no release file", home)
	}
	got := buildTargetData(t, start(t, t.TempDir()))["main"]
	if got.JavaHome != pathToURI(home) || got.JavaVersion == "" {
		t.Errorf("got %+v, want the home %s", got, pathToURI(home))
	}
}

func TestJdkVersion(t *testing.T) {
	for release, want := range map[string]string{
		`JAVA_VERSION="21.0.13.1"`:                   "21",
		`JAVA_VERSION="17"`:                          "17",
		`JAVA_VERSION="25-ea"`:                       "25",
		`JAVA_VERSION="1.8.0_392"`:                   "1.8",
		"OTHER=\"x\"\r\nJAVA_VERSION=\"11.0.2\"\r\n": "11",
		`JAVA_RUNTIME_VERSION="21"`:                  "",
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "release"), release)
		if got := jdkVersion(dir); got != want {
			t.Errorf("%q: got %q, want %q", release, got, want)
		}
	}
	if got := jdkVersion(t.TempDir()); got != "" {
		t.Errorf("no release file: got %q", got)
	}
}

type jvmEnvironment struct {
	Target               targetID          `json:"target"`
	Classpath            []string          `json:"classpath"`
	JvmOptions           []string          `json:"jvmOptions"`
	WorkingDirectory     string            `json:"workingDirectory"`
	EnvironmentVariables map[string]string `json:"environmentVariables"`
	MainClasses          []struct {
		ClassName string   `json:"className"`
		Arguments []string `json:"arguments"`
	} `json:"mainClasses"`
}

func jvmEnvironments(t *testing.T, c *client, method string, targets ...targetID) []jvmEnvironment {
	t.Helper()
	res, _ := c.call(method, map[string]any{"targets": targets})
	var r struct {
		Items []jvmEnvironment `json:"items"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		t.Fatalf("%s: %v: %s", method, err, res)
	}
	return r.Items
}

func javacClasspath(t *testing.T, c *client, target targetID) (classpath []string, classDir string) {
	t.Helper()
	res, _ := c.call("buildTarget/javacOptions", map[string]any{"targets": []targetID{target}})
	var r struct {
		Items []struct {
			Classpath      []string `json:"classpath"`
			ClassDirectory string   `json:"classDirectory"`
		} `json:"items"`
	}
	_ = json.Unmarshal(res, &r)
	if len(r.Items) != 1 {
		t.Fatalf("javacOptions: %s", res)
	}
	return r.Items[0].Classpath, r.Items[0].ClassDirectory
}

// buildTarget/jvmRunEnvironment and jvmTestEnvironment report what
// buildTarget/run and buildTarget/test start the JVM with (#51): the class
// directory and the classpath javacOptions reports, runOptions / testOptions
// jvmArgs and env, the project directory, and for main the main classes the
// last compile found.
func TestJvmEnvironments(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "classPath": ["lib/dep.jar"] },
  "runOptions": { "jvmArgs": ["-Xmx64m"], "env": { "RUN": "1" } },
  "testOptions": { "jvmArgs": ["-Dt=1"], "env": { "TEST": "2" } } }`)
	emptyJar(t, filepath.Join(dir, "lib/dep.jar"))
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M { public static void main(String[] a) {} }")
	write(t, filepath.Join(dir, "src/main/java/app/N.java"), "package app; public class N { public static void main(String[] a) {} }")
	write(t, filepath.Join(dir, "src/test/java/app/MTest.java"), "package app; class MTest {}")
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}

	// before any compile there are no main classes to report
	if run := jvmEnvironments(t, c, "buildTarget/jvmRunEnvironment", main); len(run) != 1 || len(run[0].MainClasses) != 0 {
		t.Errorf("before a compile: %+v", run)
	}
	if res, _ := c.call("buildTarget/compile", map[string]any{"targets": []targetID{main}}); !strings.Contains(string(res), `"statusCode":1`) {
		t.Fatalf("compile: %s", res)
	}

	classpath, classDir := javacClasspath(t, c, main)
	run := jvmEnvironments(t, c, "buildTarget/jvmRunEnvironment", main, test)
	if len(run) != 1 {
		t.Fatalf("run environments: %+v", run)
	}
	var mains []string
	for _, m := range run[0].MainClasses {
		mains = append(mains, m.ClassName)
		if m.Arguments == nil || len(m.Arguments) != 0 {
			t.Errorf("main class %s: arguments %v", m.ClassName, m.Arguments)
		}
	}
	slices.Sort(mains)
	if r := run[0]; r.Target != main || !slices.Equal(r.Classpath, append([]string{classDir}, classpath...)) ||
		!slices.Equal(r.JvmOptions, []string{"-Xmx64m"}) || r.WorkingDirectory != dir ||
		len(r.EnvironmentVariables) != 1 || r.EnvironmentVariables["RUN"] != "1" || !slices.Equal(mains, []string{"app.M", "app.N"}) {
		t.Errorf("run environment: %+v, javacOptions classpath %v + %s", r, classpath, classDir)
	}

	classpath, classDir = javacClasspath(t, c, test)
	tests := jvmEnvironments(t, c, "buildTarget/jvmTestEnvironment", main, test)
	if len(tests) != 1 {
		t.Fatalf("test environments: %+v", tests)
	}
	if e := tests[0]; e.Target != test || !slices.Equal(e.Classpath, append([]string{classDir}, classpath...)) ||
		!slices.Equal(e.JvmOptions, []string{"-Dt=1"}) || e.WorkingDirectory != dir ||
		len(e.EnvironmentVariables) != 1 || e.EnvironmentVariables["TEST"] != "2" || e.MainClasses != nil {
		t.Errorf("test environment: %+v, javacOptions classpath %v + %s", e, classpath, classDir)
	}

	// A failed compile leaves the class directory as it was, and so the main
	// classes (#56 review).
	write(t, filepath.Join(dir, "src/main/java/app/N.java"), "package app; public class N { broken }")
	if res, _ := c.call("buildTarget/compile", map[string]any{"targets": []targetID{main}}); !strings.Contains(string(res), `"statusCode":2`) {
		t.Fatalf("broken compile: %s", res)
	}
	mains = nil
	for _, m := range jvmEnvironments(t, c, "buildTarget/jvmRunEnvironment", main)[0].MainClasses {
		mains = append(mains, m.ClassName)
	}
	slices.Sort(mains)
	if !slices.Equal(mains, []string{"app.M", "app.N"}) {
		t.Errorf("main classes after a failed compile: %v", mains)
	}
}

// The run classpath is the runtime one: runtimeOnly jars are on it and
// compileOnly ones are not, the other way round from javac's; the test
// classpath adds the test resources. A configured mainClass is the one main
// class.
func TestJvmEnvironmentsUseTheRuntimeClasspath(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "mainClass": "app.Main" } }`)
	write(t, filepath.Join(dir, ".cappu/lib/runtime-only/r.jar"), "")
	write(t, filepath.Join(dir, ".cappu/lib/compile-only/c.jar"), "")
	write(t, filepath.Join(dir, "src/test/resources/x.txt"), "")
	write(t, filepath.Join(dir, "src/test/java/app/MTest.java"), "package app; class MTest {}")
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	runtimeJar, compileJar := pathToURI(filepath.Join(dir, ".cappu/lib/runtime-only/r.jar")), pathToURI(filepath.Join(dir, ".cappu/lib/compile-only/c.jar"))

	javac, _ := javacClasspath(t, c, main)
	run := jvmEnvironments(t, c, "buildTarget/jvmRunEnvironment", main)[0]
	if !slices.Contains(run.Classpath, runtimeJar) || slices.Contains(run.Classpath, compileJar) ||
		slices.Contains(javac, runtimeJar) || !slices.Contains(javac, compileJar) {
		t.Errorf("run classpath %v, javac classpath %v", run.Classpath, javac)
	}
	if len(run.MainClasses) != 1 || run.MainClasses[0].ClassName != "app.Main" {
		t.Errorf("configured main class: %+v", run.MainClasses)
	}
	tests := jvmEnvironments(t, c, "buildTarget/jvmTestEnvironment", test)[0]
	if want := pathToURI(filepath.Join(dir, "src/test/resources")); tests.Classpath[len(tests.Classpath)-1] != want {
		t.Errorf("test classpath %v, want %s last", tests.Classpath, want)
	}
}
