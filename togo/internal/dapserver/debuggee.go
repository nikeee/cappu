package dapserver

// Resolving and building the program cappu launches under the debugger: the
// launch-supplied, configured or detected main class. Sources are compiled
// with javac -g into a dedicated debug-build tree so the bytecode carries the
// LocalVariableTable that variable inspection needs. Port of
// src/services/dap/debuggee.ts.

import (
	"bytes"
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
)

const debugBuildClasses = ".cappu/debug-build/classes"

func DebugClassesDir(cfg *config.Config) string { return cfg.ResolvePath(debugBuildClasses) }

// CompileForDebug compiles the project's sources with the build's own javac
// arguments (compile.JavacArgs: annotation processors, -sourcepath), plus the
// debug information when debugInfo is set; non-empty on failure. A run without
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
		diagnostics := javacdiag.ParseJavacDiagnostics(stderr.String())
		if len(diagnostics) == 0 {
			diagnostics = []javacdiag.CompileDiagnostic{{Severity: "error", Message: fmt.Sprintf("javac failed: %s", err)}}
		}
		return diagnostics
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
// trailing -da disables assertions).
func DebuggeeVMArgs(cfg *config.Config, args dap.LaunchArguments) []string {
	var out []string
	if cfg.DapOptions.EnableAssertions {
		out = append(out, "-ea")
	}
	out = append(out, cfg.RunOptions.JvmArgs...)
	return append(out, args.VMArgs...)
}

// DebuggeeEnv is the debuggee's extra environment: runOptions.env, the launch
// request's env over it.
func DebuggeeEnv(cfg *config.Config, args dap.LaunchArguments) map[string]string {
	env := maps.Clone(cfg.RunOptions.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, args.Env)
	return env
}

// ResolveMainClass picks the class to launch: the launch request's mainClass,
// else compilerOptions.mainClass, else, like `cappu run`, the one class of the
// debug build (which CompileForDebug wrote) that declares main.
func ResolveMainClass(cfg *config.Config, args dap.LaunchArguments) (string, error) {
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
		return "", errors.New(reason + " or pass mainClass in the launch request")
	}
	return mainClass, nil
}
