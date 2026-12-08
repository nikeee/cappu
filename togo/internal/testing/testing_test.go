package testing

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/javacdiag"
	"github.com/nikeee/cappu/internal/packages"
)

func project(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A cancelled test compile returns soon even when javac is a wrapper whose
// child keeps stderr open (#56 review).
func TestCompileTestsCancelDoesNotWaitForAWrapperChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	cfg := project(t)
	javac := filepath.Join(cfg.BaseDir, "javac.sh")
	if err := os.WriteFile(javac, []byte("#!/bin/sh\nsleep 8\necho done >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.CompilerOptions.Javac = javac
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	diags := CompileTests(ctx, cfg, []string{filepath.Join(cfg.BaseDir, "T.java")})
	if elapsed := time.Since(start); elapsed > 5*time.Second || len(diags) != 1 {
		t.Errorf("CompileTests took %v: %+v", elapsed, diags)
	}
}

func TestFindTestSources(t *testing.T) {
	// A project with no src/test/java yields no test sources.
	if got := FindTestSources(project(t)); len(got) != 0 {
		t.Errorf("missing test dir should yield none, got %v", got)
	}

	cfg := project(t)
	src := filepath.Join(cfg.BaseDir, config.DefaultTestSourcePath, "com", "example")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "T.java"), []byte("class T {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := FindTestSources(cfg)
	if len(got) != 1 || !strings.HasSuffix(got[0], filepath.Join("com", "example", "T.java")) {
		t.Errorf("FindTestSources = %v", got)
	}
}

// CompileTests returns located diagnostics (not a flat error). When javac cannot
// run at all it collapses to one error diagnostic, matching compileTests in TS.
func TestCompileTestsJavacUnavailable(t *testing.T) {
	cfg := project(t)
	cfg.CompilerOptions.Javac = "cappu-no-such-javac"
	diags := CompileTests(context.Background(), cfg, []string{"X.java"})
	if len(diags) != 1 || diags[0].Severity != "error" || !strings.Contains(diags[0].Message, "compiling tests needs javac") {
		t.Errorf("diags = %+v", diags)
	}
}

// A cancelled test compile fails and leaves no test classes behind.
func TestCompileTestsCancelled(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	cfg := project(t)
	src := filepath.Join(cfg.BaseDir, "src", "test", "java", "T.java")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("class T {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if diags := CompileTests(ctx, cfg, []string{src}); len(diags) != 1 || diags[0].Severity != "error" {
		t.Errorf("diags = %+v", diags)
	}
	if _, err := os.Stat(TestClassesDir(cfg)); !os.IsNotExist(err) {
		t.Errorf("the test classes directory is left behind: %v", err)
	}
}

// compilerOptions.javacOptions reach the test compile, before the sources.
func TestCompileTestsArgsPassJavacOptions(t *testing.T) {
	cfg := project(t)
	cfg.CompilerOptions.JavacOptions = []string{"-parameters", "-Xlint:all"}
	args := CompileTestsArgs(cfg, []string{"T.java"})
	if got := args[len(args)-3:]; got[0] != "-parameters" || got[1] != "-Xlint:all" || got[2] != "T.java" {
		t.Errorf("args = %v", args)
	}
}

// testRuntimeOnly jars are on the launcher's classpath and on no compile's:
// a test cannot reference an engine, the run finds it.
func TestTestRuntimeOnlyIsOnTheRunClasspathOnly(t *testing.T) {
	cfg := project(t)
	api := filepath.Join(cfg.ResolvePath(config.DefaultTestClassPath), "api.jar")
	engine := filepath.Join(cfg.ResolvePath(config.DefaultTestRuntimeOnlyPath), "engine.jar")
	for _, jar := range []string{api, engine} {
		if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jar, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := CompileTestsArgs(cfg, nil)
	compileCP := filepath.SplitList(args[indexOf(args, "-cp")+1])
	if !slices.Contains(compileCP, api) || slices.Contains(compileCP, engine) {
		t.Errorf("test compile classpath = %v", compileCP)
	}
	if cp := TestCompileClassPath(cfg); !slices.Contains(cp, api) || slices.Contains(cp, engine) {
		t.Errorf("TestCompileClassPath = %v", cp)
	}
	runCP := TestRuntimeClassPath(cfg)
	if i, j := indexOf(runCP, api), indexOf(runCP, engine); i < 0 || j < i {
		t.Errorf("test runtime classpath = %v, want the engine after the API", runCP)
	}
}

// testAnnotationProcessor jars are the test compile's processor path, and
// their sources go to a directory of their own; without any the test compile
// gets neither.
// The test compile runs the testAnnotationProcessor jars only: an
// annotationProcessor jar is on neither its processor path nor its classpath.
func TestCompileTestsArgsTestProcessors(t *testing.T) {
	cfg := project(t)
	mainProcessor := filepath.Join(cfg.ResolvePath(config.DefaultProcessorPath), "main-proc.jar")
	if err := os.MkdirAll(filepath.Dir(mainProcessor), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainProcessor, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if args := CompileTestsArgs(cfg, nil); slices.Contains(args, "-processorpath") || slices.Contains(args, "-s") {
		t.Errorf("no test processors: %v", args)
	}
	dir := cfg.ResolvePath(config.DefaultTestProcessorPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b.jar", "a.jar"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := CompileTestsArgs(cfg, nil)
	i := indexOf(args, "-processorpath")
	if want := filepath.Join(dir, "a.jar") + string(os.PathListSeparator) + filepath.Join(dir, "b.jar"); i < 0 || args[i+1] != want {
		t.Errorf("-processorpath in %v, want %q", args, want)
	}
	if i := indexOf(args, "-s"); i < 0 || args[i+1] != GeneratedTestSourcesDir(cfg) {
		t.Errorf("-s in %v, want %q", args, GeneratedTestSourcesDir(cfg))
	}
	if strings.Contains(strings.Join(args, " "), "main-proc.jar") {
		t.Errorf("the annotationProcessor jar is in the test compile: %v", args)
	}
}

const testProcessorSource = `
import java.io.Writer;
import java.util.Set;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.TypeElement;

@SupportedAnnotationTypes("*")
public class GenProcessor extends AbstractProcessor {
  private boolean done;
  @Override
  public SourceVersion getSupportedSourceVersion() { return SourceVersion.latestSupported(); }
  @Override
  public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment env) {
    if (done) return false;
    done = true;
    try (Writer w = processingEnv.getFiler().createSourceFile("gen.Fixture").openWriter()) {
      w.write("package gen; public class Fixture { public static int value() { return 42; } }");
    } catch (Exception e) {
      throw new RuntimeException(e);
    }
    return false;
  }
}
`

// A testAnnotationProcessor runs in the test compile: the test uses the class
// it generates, and the generated source lands in GeneratedTestSourcesDir.
func TestCompileTestsRunsTestProcessors(t *testing.T) {
	if exec.Command("javac", "-version").Run() != nil {
		t.Skip("javac not on PATH")
	}
	cfg := project(t)
	work := t.TempDir()
	src := filepath.Join(work, "GenProcessor.java")
	if err := os.WriteFile(src, []byte(testProcessorSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("javac", "-proc:none", "-d", work, src).CombinedOutput(); err != nil {
		t.Fatalf("compile processor: %v\n%s", err, out)
	}
	class, err := os.ReadFile(filepath.Join(work, "GenProcessor.class"))
	if err != nil {
		t.Fatal(err)
	}
	jar := filepath.Join(cfg.ResolvePath(config.DefaultTestProcessorPath), "gen.jar")
	if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jar, compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "META-INF/services/javax.annotation.processing.Processor", Bytes: []byte("GenProcessor\n")},
		{Name: "GenProcessor.class", Bytes: class},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	test := filepath.Join(cfg.ResolvePath(config.DefaultTestSourcePath), "app", "UsesFixture.java")
	if err := os.MkdirAll(filepath.Dir(test), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(test, []byte("package app; class UsesFixture { int v = gen.Fixture.value(); }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if diags := CompileTests(context.Background(), cfg, FindTestSources(cfg)); len(diags) != 0 {
		t.Fatalf("test compile: %+v", diags)
	}
	if _, err := os.Stat(filepath.Join(GeneratedTestSourcesDir(cfg), "gen", "Fixture.java")); err != nil {
		t.Errorf("generated source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(TestClassesDir(cfg), "gen", "Fixture.class")); err != nil {
		t.Errorf("generated class: %v", err)
	}
}

// A test compile that succeeds returns javac's warnings, and no error.
func TestCompileTestsReturnsWarnings(t *testing.T) {
	if exec.Command("javac", "-version").Run() != nil {
		t.Skip("javac not on PATH")
	}
	cfg := project(t)
	cfg.CompilerOptions.JavacOptions = []string{"-Xlint:rawtypes"}
	test := filepath.Join(cfg.ResolvePath(config.DefaultTestSourcePath), "app", "RawTest.java")
	if err := os.MkdirAll(filepath.Dir(test), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(test, []byte("package app;\nimport java.util.*;\nclass RawTest { List l; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diags := CompileTests(context.Background(), cfg, FindTestSources(cfg))
	if len(diags) != 1 || diags[0].Severity != "warning" || diags[0].File != test || diags[0].Line != 3 {
		t.Errorf("diagnostics %+v, want the raw type warning on line 3", diags)
	}
	if _, err := os.Stat(filepath.Join(TestClassesDir(cfg), "app", "RawTest.class")); err != nil {
		t.Errorf("the test class: %v", err)
	}
}

// With -Werror javac fails over a warning; the test compile reports that as
// an error, so `cappu test` and the build server do not go on (it used to
// return the warning alone, which callers took for a passing compile).
func TestCompileTestsWerrorIsAnError(t *testing.T) {
	if exec.Command("javac", "-version").Run() != nil {
		t.Skip("javac not on PATH")
	}
	cfg := project(t)
	cfg.CompilerOptions.JavacOptions = []string{"-Xlint:rawtypes", "-Werror"}
	test := filepath.Join(cfg.ResolvePath(config.DefaultTestSourcePath), "app", "RawTest.java")
	if err := os.MkdirAll(filepath.Dir(test), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(test, []byte("package app;\nimport java.util.*;\nclass RawTest { List l; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diags := CompileTests(context.Background(), cfg, FindTestSources(cfg))
	want := javacdiag.CompileDiagnostic{Severity: "error", Message: "warnings found and -Werror specified"}
	if !slices.Contains(diags, want) || diags[0].Severity != "warning" {
		t.Errorf("diagnostics %+v, want the warning and %+v", diags, want)
	}
}

func TestRunArgsStructure(t *testing.T) {
	cfg := project(t)
	args := TestRunArgs(cfg, "/path/launcher.jar", "", nil, Selection{})
	if args[0] != "-jar" || args[1] != "/path/launcher.jar" || args[2] != "execute" {
		t.Errorf("prefix = %v", args[:3])
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--class-path") {
		t.Errorf("missing class-path flag: %v", args)
	}
	// --scan-class-path must be the last argument (matches the TS run.at(-1)).
	if args[len(args)-1] != "--scan-class-path" {
		t.Errorf("last arg = %q, want --scan-class-path", args[len(args)-1])
	}
	// the compiled test classes must be the first runtime classpath entry
	if !strings.Contains(args[4], TestClassesDir(cfg)) {
		t.Errorf("test classes not on the runtime classpath: %q", args[4])
	}
	// default outputFormat is "text": no report is written
	if strings.Contains(strings.Join(args, " "), "--reports-dir") {
		t.Errorf("text format must not write reports: %v", args)
	}
}

func TestRunArgsJunitReports(t *testing.T) {
	cfg := project(t)
	cfg.TestOptions.OutputFormat = "junit"
	args := TestRunArgs(cfg, "/path/launcher.jar", "", nil, Selection{})
	i := indexOf(args, "--reports-dir")
	if i < 0 || args[i+1] != cfg.ResolvePath(config.DefaultTestReportsDir) {
		t.Errorf("--reports-dir = %v, want %q", args, cfg.ResolvePath(config.DefaultTestReportsDir))
	}
	// --scan-class-path stays last
	if args[len(args)-1] != "--scan-class-path" {
		t.Errorf("last arg = %q, want --scan-class-path", args[len(args)-1])
	}

	cfg.TestOptions.ReportsDir = "./build/reports"
	custom := TestRunArgs(cfg, "/path/launcher.jar", "", nil, Selection{})
	i = indexOf(custom, "--reports-dir")
	if i < 0 || custom[i+1] != cfg.ResolvePath("./build/reports") {
		t.Errorf("custom --reports-dir = %v", custom)
	}
}

// Selection.ReportsDir writes the reports there, once, whatever
// testOptions.outputFormat says.
func TestRunArgsReportsDirOfTheRun(t *testing.T) {
	cfg := project(t)
	for _, format := range []string{"text", "junit"} {
		cfg.TestOptions.OutputFormat = format
		args := TestRunArgs(cfg, "/path/launcher.jar", "", nil, Selection{ReportsDir: "/tmp/run-reports"})
		i := indexOf(args, "--reports-dir")
		if i < 0 || args[i+1] != "/tmp/run-reports" || indexOf(args[i+1:], "--reports-dir") >= 0 {
			t.Errorf("%s: args = %v", format, args)
		}
	}
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

func TestRuntimeClassPathOrder(t *testing.T) {
	cfg := project(t)
	cp := TestRuntimeClassPath(cfg)
	if cp[0] != TestClassesDir(cfg) {
		t.Errorf("runtime cp[0] = %q, want test-classes dir", cp[0])
	}
	if cp[1] != MainClassesDir(cfg) {
		t.Errorf("runtime cp[1] = %q, want main classes dir", cp[1])
	}
}

func TestRunArgsCoverageAgent(t *testing.T) {
	cfg := project(t)
	args := TestRunArgs(cfg, "/path/launcher.jar", "/store/jacocoagent.jar", nil, Selection{})
	execFile := filepath.Join(cfg.ResolvePath(cfg.TestOptions.ReportsDir), "jacoco.exec")
	want := "-javaagent:/store/jacocoagent.jar=destfile=" + execFile
	if args[0] != want {
		t.Errorf("args[0] = %q, want %q", args[0], want)
	}
	if args[1] != "-jar" || args[2] != "/path/launcher.jar" {
		t.Errorf("after agent: %v", args[1:3])
	}
	if args[len(args)-1] != "--scan-class-path" {
		t.Errorf("last arg = %q", args[len(args)-1])
	}
	if plain := TestRunArgs(cfg, "/path/launcher.jar", "", nil, Selection{}); plain[0] != "-jar" {
		t.Errorf("no agent should start at -jar, got %q", plain[0])
	}
}

func TestJacocoAgentCoordinates(t *testing.T) {
	if jacocoAgent.Classifier != "runtime" {
		t.Errorf("classifier = %q, want runtime", jacocoAgent.Classifier)
	}
	path, ok := install.StorePathFor(jacocoAgent)
	if !ok || !strings.HasSuffix(path, "-runtime.jar") {
		t.Errorf("store path = %q ok=%v", path, ok)
	}
}

// JVM arguments go before -jar: the JaCoCo agent, then testOptions.jvmArgs,
// then the run's own (so a one-off -D overrides the configured one).
func TestRunArgsJvmArgs(t *testing.T) {
	cfg := project(t)
	cfg.TestOptions.JvmArgs = []string{"-Xmx1g", "-Dk=config"}
	args := TestRunArgs(cfg, "/l.jar", "/agent.jar", []string{"-Dk=run"}, Selection{})
	if got := args[1:indexOf(args, "-jar")]; !slices.Equal(got, []string{"-Xmx1g", "-Dk=config", "-Dk=run"}) || !strings.HasPrefix(args[0], "-javaagent:") {
		t.Errorf("args = %q", args)
	}
	if plain := TestRunArgs(project(t), "/l.jar", "", nil, Selection{}); plain[0] != "-jar" {
		t.Errorf("no JVM args should start at -jar, got %q", plain)
	}
}

func TestEnviron(t *testing.T) {
	if got := Environ(nil, map[string]string{}); got != nil {
		t.Errorf("nothing to add must inherit (nil), got %d entries", len(got))
	}
	t.Setenv("CAPPU_ENVIRON_KEPT", "inherited")
	got := Environ(map[string]string{"B": "config", "A": "config"}, map[string]string{"B": "request"})
	n := len(got)
	// the inherited environment first, then the layers in order: the last
	// assignment of a name is the one the child sees
	if !slices.Contains(got, "CAPPU_ENVIRON_KEPT=inherited") || !slices.Equal(got[n-3:], []string{"A=config", "B=config", "B=request"}) {
		t.Errorf("tail = %q", got[max(n-3, 0):])
	}
}

// The store never holds part of a tool jar: a download is written beside it
// and renamed into place, so a run that finds the jar there (another test run
// or debug session at the same time) reads all of it.
func TestToolJarsArriveWhole(t *testing.T) {
	repo := t.TempDir()
	tool := packages.NewCoordinates("org.example", "tool", "1.0")
	jar := bytes.Repeat([]byte("0123456789abcdef"), 1<<20) // 16 MiB
	if err := os.MkdirAll(filepath.Join(repo, "org/example/tool/1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "org/example/tool/1.0/tool-1.0.jar"), jar, 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(`{"packageSources": [{"url": "file://`+filepath.ToSlash(repo)+`"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	for round := range 5 {
		t.Setenv("CAPPU_PACKAGE_STORE", filepath.Join(t.TempDir(), "store"))
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				path, err := downloadTool(cfg, tool)
				if err != nil {
					t.Error(err)
					return
				}
				if got, _ := os.ReadFile(path); len(got) != len(jar) {
					t.Errorf("round %d: read %d bytes of the jar, want %d", round, len(got), len(jar))
				}
			}()
		}
		wg.Wait()
	}
}
