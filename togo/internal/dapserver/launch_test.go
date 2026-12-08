package dapserver

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/javacdiag"
)

func TestDebuggeeVMArgs(t *testing.T) {
	on := &config.Config{DapOptions: config.DapOptions{EnableAssertions: true}}
	off := &config.Config{}
	if got := DebuggeeVMArgs(on, dap.LaunchArguments{VMArgs: []string{"-Xmx32m"}}); !slices.Equal(got, []string{"-ea", "-Xmx32m"}) {
		t.Fatalf("enabled: %v", got)
	}
	if got := DebuggeeVMArgs(on, dap.LaunchArguments{}); !slices.Equal(got, []string{"-ea"}) {
		t.Fatalf("enabled, no vmArgs: %v", got)
	}
	if got := DebuggeeVMArgs(off, dap.LaunchArguments{VMArgs: []string{"-Xmx32m"}}); !slices.Equal(got, []string{"-Xmx32m"}) {
		t.Fatalf("disabled: %v", got)
	}
	// runOptions.jvmArgs sit between the two: project-wide, yet a launch
	// request still has the last word (nikeee/cappu#87).
	run := &config.Config{DapOptions: config.DapOptions{EnableAssertions: true}, RunOptions: config.RunOptions{JvmArgs: []string{"-Xmx1g", "-Dk=config"}}}
	if got := DebuggeeVMArgs(run, dap.LaunchArguments{VMArgs: []string{"-Dk=launch"}}); !slices.Equal(got, []string{"-ea", "-Xmx1g", "-Dk=config", "-Dk=launch"}) {
		t.Fatalf("runOptions.jvmArgs: %v", got)
	}
	// The project -ea precedes launch vmArgs so a launch -da overrides it.
	if got := DebuggeeVMArgs(on, dap.LaunchArguments{VMArgs: []string{"-da"}}); !slices.Equal(got, []string{"-ea", "-da"}) {
		t.Fatalf("override: %v", got)
	}
}

// runOptions.env reaches the debuggee, a launch request's env over it.
func TestDebuggeeEnv(t *testing.T) {
	cfg := &config.Config{RunOptions: config.RunOptions{Env: map[string]string{"A": "config", "B": "config"}}}
	got := DebuggeeEnv(cfg, dap.LaunchArguments{Env: map[string]string{"B": "launch", "C": "launch"}})
	if want := map[string]string{"A": "config", "B": "launch", "C": "launch"}; !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := DebuggeeEnv(&config.Config{}, dap.LaunchArguments{}); len(got) != 0 {
		t.Fatalf("nothing configured: %v", got)
	}
	if cfg.RunOptions.Env["B"] != "config" {
		t.Fatal("the config's map must not be written to")
	}
}

// compilerOptions.javacOptions reach the debug compile: -parameters makes javac
// write the MethodParameters attribute.
func TestCompileForDebugPassesJavacOptions(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "main", "java", "M.java")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("class M { void m(int count) {} }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(`{ "compilerOptions": { "javacOptions": ["-parameters"] } }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if diags := CompileForDebug(cfg, true); len(diags) != 0 {
		t.Fatalf("diagnostics: %+v", diags)
	}
	bs, _ := os.ReadFile(filepath.Join(DebugClassesDir(cfg), "M.class"))
	if !bytes.Contains(bs, []byte("MethodParameters")) {
		t.Error("-parameters did not reach javac: no MethodParameters attribute")
	}
}

// javacOptions reach the debug build, and a -g:none or -g:lines among them
// must not take the local variable and line tables the debugger needs.
func TestCompileForDebugKeepsDebugInfo(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	for _, option := range []string{"-g:none", "-g:lines", "-g"} {
		dir := t.TempDir()
		src := filepath.Join(dir, "src", "main", "java", "M.java")
		if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, []byte("class M { int m(int count) { int next = count + 1; return next; } }"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(`{ "compilerOptions": { "javacOptions": ["`+option+`"] } }`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load("", dir)
		if err != nil {
			t.Fatal(err)
		}
		if diags := CompileForDebug(cfg, true); len(diags) != 0 {
			t.Fatalf("%s: diagnostics: %+v", option, diags)
		}
		bs, _ := os.ReadFile(filepath.Join(DebugClassesDir(cfg), "M.class"))
		for _, table := range []string{"LocalVariableTable", "LineNumberTable", "SourceFile"} {
			if !bytes.Contains(bs, []byte(table)) {
				t.Errorf("javacOptions %s: the debug build has no %s", option, table)
			}
		}
	}
}

// javac that fails over a warning (-Werror) writes no class: the debug build
// has an error then, not only the warning javac printed (nikeee/cappu#52).
func TestCompileForDebugFailsOverWarningsWithWerror(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("package app;\nimport java.util.*;\npublic class M { List l; public static void main(String[] a) {} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(`{ "compilerOptions": { "javacOptions": ["-Xlint:rawtypes", "-Werror"] } }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	diags := CompileForDebug(cfg, true)
	if !slices.ContainsFunc(diags, func(d javacdiag.CompileDiagnostic) bool { return d.Severity == "error" }) {
		t.Fatalf("diagnostics without an error: %+v", diags)
	}
}

func TestJavaArgsOrdering(t *testing.T) {
	got := javaArgs("/cp", "example.App", LaunchOptions{
		VMArgs:      []string{"-Xmx64m", "-Dk=v"},
		ProgramArgs: []string{"a", "b"},
	})
	want := []string{"-Xmx64m", "-Dk=v", "-cp", "/cp", "example.App", "a", "b"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestJavaArgsMinimal(t *testing.T) {
	got := javaArgs("/cp", "M", LaunchOptions{})
	want := []string{"-cp", "/cp", "M"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestJavaArgsVMArgsBeforeMainClass(t *testing.T) {
	got := javaArgs("/cp", "M", LaunchOptions{VMArgs: []string{"-ea"}, ProgramArgs: []string{"-ea"}})
	// Both literally "-ea": the JVM flag precedes the main class, the program
	// arg (the last element) follows it.
	if slices.Index(got, "-ea") >= slices.Index(got, "M") {
		t.Fatalf("vm arg not before main class: %v", got)
	}
	if got[len(got)-1] != "-ea" {
		t.Fatalf("program arg not after main class: %v", got)
	}
}

// A session's build tree is a directory it makes, below .cappu/debug-build:
// one that is there already (another process's, whose pid may be this one's
// in another PID namespace, or reused) is not taken over, so the end of one
// session never removes the tree another one runs from.
func TestSessionTreesAreNew(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{BaseDir: dir}
	for n := 1; n <= 1000; n++ {
		writeFiles(t, filepath.Join(dir, ".cappu", "debug-build", fmt.Sprintf("session-%d-%d", os.Getpid(), n)), map[string]string{"other": ""})
	}
	first, second := sessionConfig(cfg).DebugBuildDir, sessionConfig(cfg).DebugBuildDir
	for _, tree := range []string{first, second} {
		entries, err := os.ReadDir(cfg.ResolvePath(tree))
		if err != nil || len(entries) != 0 {
			t.Errorf("tree %s: %v %v, want a new empty directory", tree, entries, err)
		}
	}
	if first == second {
		t.Errorf("two sessions share %s", first)
	}
}

// When no tree can be made (here .cappu/debug-build is a file), the session
// builds where a build then fails on the same problem, and its end removes
// nothing: not the project, as removing an empty tree path would.
func TestSessionWithoutATreeRemovesNothing(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{".cappu/debug-build": "", "src/main/java/app/M.java": "package app; class M {}"})
	cfg := &config.Config{BaseDir: dir}
	if got := sessionConfig(cfg).DebugBuildDir; got != "" {
		t.Errorf("tree %s below a file", got)
	}
	if err := RunLaunch(cfg, bytes.NewReader(nil), io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{".cappu/debug-build", "src/main/java/app/M.java"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Errorf("the session's end removed %s: %v", file, err)
		}
	}
}
