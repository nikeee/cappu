package dapserver

// Resolving and building the program cappu launches under the debugger: the
// launch-supplied, configured or detected main class. Sources are compiled
// with javac -g into a dedicated debug-build tree so the bytecode carries the
// LocalVariableTable that variable inspection needs. Port of
// src/services/dap/debuggee.ts.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/cli"
	"github.com/nikeee/cappu/internal/compile"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/javacdiag"
	"github.com/nikeee/cappu/internal/jdks"
	jtest "github.com/nikeee/cappu/internal/testing"
)

// debugBuild holds the debugger's build trees, one per session (sessionConfig).
const debugBuild = ".cappu/debug-build"

// debugBuildRoot is cfg's debug build tree: .cappu/debug-build unless
// cfg.DebugBuildDir says otherwise.
func debugBuildRoot(cfg *config.Config) string {
	if cfg.DebugBuildDir != "" {
		return cfg.DebugBuildDir
	}
	return debugBuild
}

func DebugClassesDir(cfg *config.Config) string {
	return cfg.ResolvePath(filepath.Join(debugBuildRoot(cfg), "classes"))
}

// sessionConfig is cfg with the debug build in a tree of the session's own,
// a directory it makes below .cappu/debug-build, the annotation processors'
// output of its builds too: a later session (another debugSession/start,
// another `cappu dap`) does not rebuild the classes this one's program runs
// from, and no other build (a build server's compile) writes where its
// builds write. A new directory, not a name of its own: another process's
// pid can be this one's (another PID namespace, a reused pid). The session
// removes the tree when it ends (Session.end). Without one (it could not be
// made) DebugBuildDir stays empty: the session builds in .cappu/debug-build,
// where the build fails on the same problem.
func sessionConfig(cfg *config.Config) *config.Config {
	c := *cfg
	root := cfg.ResolvePath(debugBuild)
	if os.MkdirAll(root, 0o755) != nil {
		return &c
	}
	tree, err := os.MkdirTemp(root, "session-")
	if err != nil {
		return &c
	}
	c.DebugBuildDir = tree
	c.GeneratedDir = filepath.Join(tree, "generated-sources")
	return &c
}

// CompileForDebug compiles the project's sources with the build's own javac
// arguments (compile.JavacArgs: annotation processors, -sourcepath), plus the
// debug information when debugInfo is set; with an error on failure. A run without
// debugging needs no local variable tables and compiles like `cappu run`.
func CompileForDebug(cfg *config.Config, debugInfo bool) []javacdiag.CompileDiagnostic {
	sources := build.SourceJavaFiles(cfg)
	if len(sources) == 0 {
		return []javacdiag.CompileDiagnostic{{Severity: "error", Message: "no sources under src/main/java to debug"}}
	}
	dir := DebugClassesDir(cfg)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return []javacdiag.CompileDiagnostic{{Severity: "error", Message: err.Error()}}
	}
	javac := jdks.ProvisionedJavac(cfg)
	if javac == "" {
		javac = cfg.CompilerOptions.Javac
	}
	var args []string
	if debugInfo {
		// Spelled out, not -g: this form wins over a -g:none or -g:lines among
		// javacOptions wherever it stands, which -g loses to.
		args = append(args, "-g:source,lines,vars")
	}
	args = append(args, compile.JavacArgs(cfg, dir)...)
	args = append(args, sources...)
	cmd := exec.Command(javac, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Always with an error: javac that fails over warnings (-Werror)
		// prints only those.
		return javacdiag.ParseJavacFailure(stderr.String(), fmt.Sprintf("javac failed: %s", err))
	}
	return nil
}

// DebuggeeClassPath is the runtime classpath: debug classes + dependency jars.
func DebuggeeClassPath(cfg *config.Config, extra []string) string {
	cp := append([]string{DebugClassesDir(cfg)}, build.RuntimeClassPath(cfg)...)
	cp = append(cp, extra...)
	return strings.Join(cp, string(os.PathListSeparator))
}

// DebuggeeVMArgs is the debuggee's JVM args: the project-wide defaults (-ea
// from dapOptions.enableAssertions, then runOptions.jvmArgs) first, then the
// launch request's own vmArgs, so a launch request can still override (a
// trailing -da disables assertions). A test launch has testOptions.jvmArgs in
// place of runOptions.jvmArgs, from TestRunArgs, before all of them.
func DebuggeeVMArgs(cfg *config.Config, args dap.LaunchArguments) []string {
	var out []string
	if cfg.DapOptions.EnableAssertions {
		out = append(out, "-ea")
	}
	if !args.Test {
		out = append(out, cfg.RunOptions.JvmArgs...)
	}
	return append(out, args.VMArgs...)
}

// DebuggeeEnv is the debuggee's extra environment: runOptions.env (for a test
// launch testOptions.env), the launch request's env over it.
func DebuggeeEnv(cfg *config.Config, args dap.LaunchArguments) map[string]string {
	base := cfg.RunOptions.Env
	if args.Test {
		base = cfg.TestOptions.Env
	}
	env := maps.Clone(base)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, args.Env)
	return env
}

// ResolveMainClass picks the class to launch: the launch request's mainClass,
// else compilerOptions.mainClass, else, like `cappu run`, the one class of the
// debug build (which CompileForDebug wrote) that declares main. advice says
// where else the class can be named, for the error without one.
func ResolveMainClass(cfg *config.Config, args dap.LaunchArguments, advice string) (string, error) {
	configured := args.MainClass
	if configured == "" {
		configured = cfg.CompilerOptions.MainClass
	}
	var detected []string
	if configured == "" {
		dir := DebugClassesDir(cfg)
		var classes []string
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				classes = append(classes, path)
			}
			return nil
		})
		detected = cli.DetectMainClasses(classes, dir)
	}
	mainClass, reason := cli.SelectMainClass(detected, configured)
	if reason != "" {
		return "", errors.New(reason + " or " + advice)
	}
	return mainClass, nil
}

// DebugTestConfig is cfg with the test build in the test launch's own tree,
// test-build in the debug build tree, for DebuggeeTestArgs and the class path
// of the program it runs. Not `cappu test`'s: that one, the Run test lens and
// the build server wipe it while the debuggee runs from it. Below
// debug-build, which `cappu clean` removes. A test launch writes no JUnit
// reports, whatever testOptions.outputFormat says: the reportsDir is the one
// `cappu test` and the build server's buildTarget/test clear and read back,
// and the launch's results arrive as output.
func DebugTestConfig(cfg *config.Config) *config.Config {
	c := *cfg
	c.TestBuildDir = filepath.Join(debugBuildRoot(cfg), "test-build")
	c.TestOptions.OutputFormat = "text"
	return &c
}

// DebuggeeTestArgs builds what a test launch runs like `cappu test` does: the
// main classes (annotation processors and resources included), then the test
// classes, both with their local variables unless the launch runs without
// debugging, in cfg's test build tree (DebugTestConfig). It returns the java
// arguments, without the JDWP agent, that run the JUnit console launcher over
// the selected tests.
func DebuggeeTestArgs(cfg *config.Config, args dap.LaunchArguments) ([]string, error) {
	testSources := jtest.FindTestSources(cfg)
	if len(testSources) == 0 {
		return nil, errors.New("no tests found under ./src/test/java")
	}
	var debugInfo []string
	if !args.NoDebug {
		debugInfo = []string{"-g:source,lines,vars"}
	}
	if mainSources := build.SourceJavaFiles(cfg); len(mainSources) > 0 {
		main := compile.RunCompile(context.Background(), mainSources, compile.Options{
			OutDir:    jtest.MainClassesDir(cfg),
			Output:    "classes",
			DebugInfo: !args.NoDebug,
			Config:    cfg,
		})
		if !main.Success {
			return nil, buildFailure(main.Diagnostics)
		}
	}
	if diagnostics := jtest.CompileTests(context.Background(), cfg, testSources, debugInfo...); len(diagnostics) > 0 {
		return nil, buildFailure(diagnostics)
	}
	selection, err := testSelection(cfg, args)
	if err != nil {
		return nil, err
	}
	launcher, err := jtest.ConsoleLauncherJar(cfg)
	if err != nil {
		return nil, err
	}
	return jtest.TestRunArgs(cfg, launcher, "", DebuggeeVMArgs(cfg, args), selection), nil
}

// buildFailure is the error of a failed debug build: its first error.
func buildFailure(diagnostics []javacdiag.CompileDiagnostic) error {
	for _, d := range diagnostics {
		if d.Severity == "error" {
			return fmt.Errorf("debug build failed: %s", d.Message)
		}
	}
	return errors.New("debug build failed")
}

// testSelection is what a test launch runs: every test, the tests of
// testClass (a name or * pattern, as `cappu test --class` takes), or the
// method testMethod of those classes.
func testSelection(cfg *config.Config, args dap.LaunchArguments) (jtest.Selection, error) {
	var selection jtest.Selection
	if args.TestClass == "" {
		if args.TestMethod != "" {
			return selection, errors.New("testMethod needs testClass")
		}
		return selection, nil
	}
	classes := jtest.ResolveClasses(cfg, args.TestClass)
	if len(classes) == 0 {
		return selection, fmt.Errorf("testClass %s matches no test class under ./src/test/java", args.TestClass)
	}
	if args.TestMethod == "" {
		selection.Classes = classes
		return selection, nil
	}
	for _, class := range classes {
		if _, ok := jtest.MethodSelectors(cfg, class+"#"+args.TestMethod); ok {
			selection.Methods = append(selection.Methods, class+"#"+args.TestMethod)
		}
	}
	if len(selection.Methods) == 0 {
		return selection, fmt.Errorf("testMethod %s: %s has no such method", args.TestMethod, strings.Join(classes, ", "))
	}
	return selection, nil
}
