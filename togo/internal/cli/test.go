package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/compile"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/testing"
)

// TestFlags are the command-line flags of `cappu test` (nikeee/cappu#86).
type TestFlags struct {
	// Classes are --class values: fully qualified, simple names or * patterns.
	Classes []string
	// Methods are --method values: "<class>#<method>", the class as in Classes.
	Methods []string
	// IncludeTags / ExcludeTags are JUnit tags or tag expressions.
	IncludeTags []string
	ExcludeTags []string
	// FailFast stops the run at the first failing test.
	FailFast bool
	// JvmArgs are --jvm-arg values: JVM arguments for this run, after
	// testOptions.jvmArgs (nikeee/cappu#87).
	JvmArgs []string
}

// selection resolves the flags against the compiled test classes; the error
// names the first --class / --method that matches nothing. A --method whose
// class is a pattern selects the method in the matching classes that have it.
func (f TestFlags) selection(cfg *config.Config) (testing.Selection, error) {
	selection := testing.Selection{IncludeTags: f.IncludeTags, ExcludeTags: f.ExcludeTags, FailFast: f.FailFast}
	for _, name := range f.Classes {
		classes := testing.ResolveClasses(cfg, name)
		if len(classes) == 0 {
			return selection, fmt.Errorf("--class %s matches no test class under ./src/test/java", name)
		}
		selection.Classes = append(selection.Classes, classes...)
	}
	for _, method := range f.Methods {
		class, name, _ := strings.Cut(method, "#")
		classes := testing.ResolveClasses(cfg, class)
		if len(classes) == 0 {
			return selection, fmt.Errorf("--method %s matches no test class under ./src/test/java", method)
		}
		before := len(selection.Methods)
		for _, c := range classes {
			if _, ok := testing.MethodSelectors(cfg, c+"#"+name); ok {
				selection.Methods = append(selection.Methods, c+"#"+name)
			}
		}
		if len(selection.Methods) == before {
			return selection, fmt.Errorf("--method %s: %s has no such method", method, strings.Join(classes, ", "))
		}
	}
	return selection, nil
}

// RunTest handles `cappu test`: build main + test classes, then stream a JUnit
// Platform Console Launcher run. Exits with the launcher's code. Port of
// src/cli/test.ts.
func RunTest(cfg *config.Config, flags TestFlags) int {
	if slices.Contains(flags.JvmArgs, "") {
		fmt.Fprintln(os.Stderr, "cappu: --jvm-arg must not be empty")
		return 2
	}
	for _, method := range flags.Methods {
		if class, name, ok := strings.Cut(method, "#"); !ok || class == "" || name == "" {
			fmt.Fprintf(os.Stderr, "cappu: --method needs <class>#<method>, got '%s'\n", method)
			return 2
		}
	}
	testSources := testing.FindTestSources(cfg)
	if len(testSources) == 0 {
		fmt.Fprintln(os.Stderr, "cappu: no tests found under ./src/test/java")
		return 1
	}

	// 1. main classes (annotation processors and resources included), into the
	// derived .cappu/test-build/classes tree
	if mainSources := build.SourceJavaFiles(cfg); len(mainSources) > 0 {
		main := compile.RunCompile(context.Background(), mainSources, compile.Options{
			OutDir: testing.MainClassesDir(cfg),
			Output: "classes",
			Config: cfg,
		})
		for _, w := range main.Warnings {
			fmt.Fprintf(os.Stderr, "warning: %s\n", w)
			emitAnnotation("warning", w, AnnotationLocation{})
		}
		renderDiagnostics(main.Diagnostics) // errors, or the warnings of a build that passed
		if !main.Success {
			return 1
		}
	}

	// 2. test classes against main + .cappu/lib/classes + .cappu/lib/test-classes
	if diagnostics := testing.CompileTests(context.Background(), cfg, testSources); len(diagnostics) > 0 {
		renderDiagnostics(diagnostics)
		for _, d := range diagnostics {
			if d.Severity == "error" {
				return 1
			}
		}
	}

	// 3. the JUnit run, streamed (the launcher's exit code is ours). With
	// coverage on, also fetch the JaCoCo agent and attach it (writes jacoco.exec
	// into reportsDir).
	launcher, err := testing.ConsoleLauncherJar(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
		return 1
	}
	agent := ""
	if cfg.TestOptions.Coverage {
		agent, err = testing.JacocoAgentJar(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
			return 1
		}
		// the JaCoCo agent opens destfile but does not create parent dirs
		if err := os.MkdirAll(cfg.ResolvePath(cfg.TestOptions.ReportsDir), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
			return 1
		}
	}
	selection, err := flags.selection(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
		return 2
	}
	if selection.FailFast {
		if err := testing.PrepareFailFast(cfg, launcher); err != nil {
			fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
			return 1
		}
	}
	cmd := exec.Command(testing.ResolveJava(cfg), testing.TestRunArgs(cfg, launcher, agent, flags.JvmArgs, selection)...)
	cmd.Env = testing.Environ(cfg.TestOptions.Env)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if code := exit.ExitCode(); code >= 0 {
				return code
			}
			return 1 // signal-killed: TS's `status ?? 1`, not Go's -1 (=255)
		}
		fmt.Fprintf(os.Stderr, "cappu: could not run java: %s\n", err)
		return 1
	}
	return 0
}
