// Package bspserver is cappu's Build Server Protocol server (nikeee/cappu#48):
// it lets a BSP client (IntelliJ, Metals, ...) import the project as two build
// targets, main and test, and drive cappu's compile and JUnit run. It reuses the
// LSP JSON-RPC connection (internal/lsp); BSP is the same framing and envelope.
// Spec: https://build-server-protocol.github.io/docs/specification
package bspserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/cli"
	"github.com/nikeee/cappu/internal/compile"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lsp"
	"github.com/nikeee/cappu/internal/meta"
	"github.com/nikeee/cappu/internal/packages"
	"github.com/nikeee/cappu/internal/processors"
	"github.com/nikeee/cappu/internal/testing"
)

// BSPVersion is the protocol version the server (and connection file) speaks.
const BSPVersion = "2.2.0"

// ErrExitWithoutShutdown is returned by Run when the client sends build/exit
// before build/shutdown (BSP mirrors LSP: the process then exits 1).
var ErrExitWithoutShutdown = errors.New("exit without shutdown")

// BSP StatusCode values.
const (
	statusOK        = 1
	statusError     = 2
	statusCancelled = 3
)

type targetID struct {
	URI string `json:"uri"`
}

// Server is one BSP session over a project config.
type Server struct {
	cfg      *config.Config
	conn     *lsp.Conn
	shutdown bool
	// reported holds the files each target last published diagnostics for, so
	// a fixed file gets an empty reset instead of keeping stale errors.
	reported map[string]map[string]bool
	// mainWritten is what the last main compile wrote, for main-class detection.
	mainWritten []string
	// buildMu serializes compile / test / run / reload: they run off the read
	// loop (so `$/cancelRequest` and run/readStdin get through) but share the
	// output tree, cfg, reported, mainWritten and views.
	buildMu sync.Mutex
	// stateMu guards cfg and mainWritten for the requests answered on the read
	// loop, which hold it for reading (shared); a reload or a compile changes
	// them holding buildMu and stateMu.
	stateMu sync.RWMutex
	// views is what each target looked like after the start or the last reload
	// (targetViews), for telling which ones the next reload changes.
	views map[string]string
	// stdin holds the running programs' stdin by originId, for run/readStdin.
	stdinMu sync.Mutex
	stdin   map[string]io.Writer
	// noSources holds the packages no package source had a sources jar for,
	// so buildTarget/dependencySources asks for each once; a reload forgets them.
	sourcesMu sync.Mutex
	noSources map[packages.Coordinates]bool
	// tasks numbers the build/taskStart ids of the session (newTask).
	tasks atomic.Uint64
	// debug holds the debug sessions debugSession/start began.
	debug debugSessions
}

// Serve runs a session on stdio.
func Serve(cfg *config.Config) error { return Run(cfg, os.Stdin, os.Stdout) }

// Run runs a session on the given stream until build/exit or EOF.
func Run(cfg *config.Config, r io.Reader, w io.Writer) error {
	return newServer(cfg).run(r, w)
}

func newServer(cfg *config.Config) *Server {
	return &Server{cfg: cfg, reported: map[string]map[string]bool{}, stdin: map[string]io.Writer{}}
}

func (s *Server) run(r io.Reader, w io.Writer) error {
	s.conn = lsp.NewConn(r, w)
	c := s.conn
	c.OnRequest("build/initialize", func(json.RawMessage) (any, *lsp.ResponseError) {
		return map[string]any{
			"displayName": "cappu",
			"version":     meta.Version,
			"bspVersion":  BSPVersion,
			"capabilities": map[string]any{
				"compileProvider":            map[string]any{"languageIds": []string{"java"}},
				"testProvider":               map[string]any{"languageIds": []string{"java"}},
				"runProvider":                map[string]any{"languageIds": []string{"java"}},
				"debugProvider":              map[string]any{"languageIds": []string{"java"}},
				"jvmRunEnvironmentProvider":  true,
				"jvmTestEnvironmentProvider": true,
				"canReload":                  true,
				"buildTargetChangedProvider": true,
				"resourcesProvider":          true,
				"outputPathsProvider":        true,
				"inverseSourcesProvider":     true,
				"dependencyModulesProvider":  true,
				"dependencySourcesProvider":  true,
			},
		}, nil
	})
	c.OnNotification("build/initialized", func(json.RawMessage) {})
	c.OnRequest("workspace/buildTargets", s.shared(func(json.RawMessage) (any, *lsp.ResponseError) {
		return map[string]any{"targets": s.buildTargets()}, nil
	}))
	c.OnRequestAsync("workspace/reload", s.serialized(s.onReload))
	c.OnRequest("buildTarget/sources", s.shared(s.onSources))
	c.OnRequest("buildTarget/javacOptions", s.shared(s.onJavacOptions))
	c.OnRequest("buildTarget/scalaTestClasses", s.shared(s.onTestClasses))
	c.OnRequest("buildTarget/jvmRunEnvironment", s.shared(s.onJvmRunEnvironment))
	c.OnRequest("buildTarget/jvmTestEnvironment", s.shared(s.onJvmTestEnvironment))
	c.OnRequest("buildTarget/resources", s.shared(s.onResources))
	c.OnRequest("buildTarget/outputPaths", s.shared(s.onOutputPaths))
	c.OnRequest("buildTarget/inverseSources", s.shared(s.onInverseSources))
	c.OnRequest("buildTarget/dependencyModules", s.shared(s.onDependencyModules))
	c.OnRequestAsync("buildTarget/dependencySources", s.onDependencySources)
	c.OnRequestAsync("buildTarget/cleanCache", s.serialized(s.onCleanCache))
	c.OnRequestAsync("buildTarget/compile", s.serialized(s.onCompile))
	c.OnRequestAsync("buildTarget/test", s.serialized(s.onTest))
	c.OnRequestAsync("buildTarget/run", s.serialized(s.onRun))
	c.OnRequest("debugSession/start", s.shared(s.onDebugSessionStart))
	c.OnNotification("run/readStdin", s.onReadStdin)
	c.OnRequest("build/shutdown", func(json.RawMessage) (any, *lsp.ResponseError) {
		s.shutdown = true
		return nil, nil
	})
	c.OnNotification("build/exit", func(json.RawMessage) {
		if s.shutdown {
			c.Stop(nil)
		} else {
			c.Stop(ErrExitWithoutShutdown)
		}
	})
	s.views = s.targetViews()
	err := c.Run()
	s.debug.end()
	return err
}

// serialized runs a build request under buildMu.
func (s *Server) serialized(h lsp.AsyncRequestHandler) lsp.AsyncRequestHandler {
	return func(ctx context.Context, params json.RawMessage) (any, *lsp.ResponseError) {
		s.buildMu.Lock()
		defer s.buildMu.Unlock()
		return h(ctx, params)
	}
}

// shared answers a request on the read loop holding stateMu for reading, so it
// sees cfg and mainWritten either before a reload or compile or after it.
func (s *Server) shared(h lsp.RequestHandler) lsp.RequestHandler {
	return func(params json.RawMessage) (any, *lsp.ResponseError) {
		s.stateMu.RLock()
		defer s.stateMu.RUnlock()
		return h(params)
	}
}

// The two targets are addressed by the project directory's URI plus ?id=.
func (s *Server) id(name string) targetID {
	return targetID{URI: pathToURI(s.cfg.BaseDir) + "?id=" + name}
}

func (s *Server) hasTests() bool {
	_, err := os.Stat(s.cfg.ResolvePath(config.DefaultTestSourcePath))
	return err == nil
}

func (s *Server) buildTargets() []map[string]any {
	jvm := jvmBuildTarget(s.cfg)
	target := func(name string, tags []string, deps []targetID, isTest bool) map[string]any {
		return map[string]any{
			"id":            s.id(name),
			"displayName":   name,
			"baseDirectory": pathToURI(s.cfg.BaseDir),
			"tags":          tags,
			"languageIds":   []string{"java"},
			"dependencies":  deps,
			"capabilities":  map[string]bool{"canCompile": true, "canTest": isTest, "canRun": !isTest, "canDebug": true},
			"dataKind":      "jvm",
			"data":          jvm,
		}
	}
	targets := []map[string]any{target("main", []string{}, []targetID{}, false)}
	if s.hasTests() {
		targets = append(targets, target("test", []string{"test"}, []targetID{s.id("main")}, true))
	}
	return targets
}

type targetsParams struct {
	Targets  []targetID `json:"targets"`
	OriginID string     `json:"originId,omitempty"`
}

func decode(params json.RawMessage) targetsParams {
	var p targetsParams
	_ = json.Unmarshal(params, &p)
	return p
}

// targetName maps a target id back to "main" / "test" ("" if not ours).
func (s *Server) targetName(id targetID) string {
	for _, name := range []string{"main", "test"} {
		if id == s.id(name) {
			return name
		}
	}
	return ""
}

type sourceRoot struct {
	dir       string
	generated bool
}

// sourceRoots are a target's source directories: for main the sourcePaths,
// then the annotation processors' output (generated), for test src/test/java,
// then the test annotation processors' output (generated).
func (s *Server) sourceRoots(name string) []sourceRoot {
	switch name {
	case "main":
		var roots []sourceRoot
		for _, d := range s.cfg.CompilerOptions.SourcePaths {
			roots = append(roots, sourceRoot{s.cfg.ResolvePath(d), false})
		}
		return append(roots, sourceRoot{processors.GeneratedSourcesDir(s.cfg), true})
	case "test":
		return []sourceRoot{{s.cfg.ResolvePath(config.DefaultTestSourcePath), false}, {testing.GeneratedTestSourcesDir(s.cfg), true}}
	}
	return nil
}

func (s *Server) onSources(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		roots := s.sourceRoots(s.targetName(id))
		if roots == nil {
			continue
		}
		sources := []map[string]any{}
		for _, root := range roots {
			// SourceItemKind 2 = directory
			sources = append(sources, map[string]any{"uri": pathToURI(root.dir) + "/", "kind": 2, "generated": root.generated})
		}
		items = append(items, map[string]any{"target": id, "sources": sources})
	}
	return map[string]any{"items": items}, nil
}

// onJavacOptions reports each target's javac run as the build makes it
// (compile.JavacArgs for main, testing.CompileTestsArgs for test): its -d is the
// class directory, its -cp the classpath, -sourcepath is left out
// (buildTarget/sources lists the roots), and the rest are the options,
// compilerOptions.javacOptions last and as written.
func (s *Server) onJavacOptions(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		var args []string
		switch s.targetName(id) {
		case "main":
			args = compile.JavacArgs(s.cfg, testing.MainClassesDir(s.cfg))
		case "test":
			args = testing.CompileTestsArgs(s.cfg, nil)
		default:
			continue
		}
		own := len(args) - len(s.cfg.CompilerOptions.JavacOptions)
		options, classpath, classDir := []string{}, []string{}, ""
		for i := 0; i < own; i++ {
			switch args[i] {
			case "-d":
				i++
				classDir = args[i]
			case "-cp":
				i++
				for _, p := range filepath.SplitList(args[i]) {
					classpath = append(classpath, pathToURI(p))
				}
			case "-sourcepath":
				i++
			default:
				options = append(options, args[i])
			}
		}
		options = append(options, args[own:]...)
		items = append(items, map[string]any{"target": id, "options": options, "classpath": classpath, "classDirectory": pathToURI(classDir)})
	}
	return map[string]any{"items": items}, nil
}

// testAnnotation matches the JUnit annotations that make a method a test
// (@Test, @ParameterizedTest, @RepeatedTest, @TestFactory, @TestTemplate).
var testAnnotation = regexp.MustCompile(`@\w*Test\w*`)

// onTestClasses answers buildTarget/scalaTestClasses, the request clients use
// to list a target's test classes (for Java targets too): the top-level
// classes of the src/test/java files that carry a test annotation. A text
// match, since the request must not wait for a compile: a class that only
// inherits its tests is missing, and a helper mentioning @Test is listed.
func (s *Server) onTestClasses(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		if s.targetName(id) != "test" {
			continue
		}
		root := s.cfg.ResolvePath(config.DefaultTestSourcePath)
		classes := []string{}
		for _, file := range testing.FindTestSources(s.cfg) {
			text, err := os.ReadFile(file)
			rel, relErr := filepath.Rel(root, file)
			if err != nil || relErr != nil || !testAnnotation.Match(text) {
				continue
			}
			classes = append(classes, strings.ReplaceAll(strings.TrimSuffix(rel, ".java"), string(filepath.Separator), "."))
		}
		items = append(items, map[string]any{"target": id, "framework": "JUnit", "classes": classes})
	}
	return map[string]any{"items": items}, nil
}

// compileTargets builds the requested targets in dependency order (main before
// test, main at most once) and publishes their diagnostics, each compile in a
// compile-task. Main compiles into the tree `cappu test` compiles tests
// against, so a test build reuses it. The end of ctx kills javac: the main
// classes stay as they were, the test classes are gone (a test compile starts
// by wiping them), and nothing is published, so the diagnostics of the last
// finished compile stay.
func (s *Server) compileTargets(ctx context.Context, p targetsParams) bool {
	want := map[string]bool{}
	for _, id := range p.Targets {
		want[s.targetName(id)] = true
	}
	cancelled := func() bool { return ctx.Err() != nil }
	if want["main"] || want["test"] {
		finish := s.startCompile("main", p.OriginID, cancelled)
		var diags []compile.CompileDiagnostic
		var written []string
		ok := true
		if sources := build.SourceJavaFiles(s.cfg); len(sources) > 0 {
			result := compile.RunCompile(ctx, sources, compile.Options{OutDir: testing.MainClassesDir(s.cfg), Output: "classes", Config: s.cfg})
			if ctx.Err() != nil {
				finish(false, nil)
				return false
			}
			for _, w := range result.Warnings {
				s.log(p.OriginID, 2, w)
			}
			diags, ok, written = result.Diagnostics, result.Success, result.Written
		}
		if ok { // a failed compile leaves the class dir, and so its main classes, as they were
			s.stateMu.Lock()
			s.mainWritten = written
			s.stateMu.Unlock()
		}
		s.publish("main", p.OriginID, diags)
		finish(ok, diags)
		if !ok {
			return false
		}
	}
	if want["test"] {
		finish := s.startCompile("test", p.OriginID, cancelled)
		diags := testing.CompileTests(ctx, s.cfg, testing.FindTestSources(s.cfg))
		if ctx.Err() != nil {
			finish(false, nil)
			return false
		}
		s.publish("test", p.OriginID, diags)
		ok := !slices.ContainsFunc(diags, func(d compile.CompileDiagnostic) bool { return d.Severity == "error" })
		finish(ok, diags)
		return ok
	}
	return true
}

// status is a build request's StatusCode; cancelled wins over the outcome.
func status(ctx context.Context, ok bool) int {
	switch {
	case ctx.Err() != nil:
		return statusCancelled
	case ok:
		return statusOK
	}
	return statusError
}

// onCompile compiles the requested targets; a cancel kills javac and answers
// StatusCode 3.
func (s *Server) onCompile(ctx context.Context, params json.RawMessage) (any, *lsp.ResponseError) {
	p := decode(params)
	return map[string]any{"originId": p.OriginID, "statusCode": status(ctx, s.compileTargets(ctx, p))}, nil
}

// testParams is buildTarget/test's TestParams beyond the targets: the
// selection an IDE sends when one class or method is run from the gutter, and
// the environment of the run.
type testParams struct {
	DataKind             string            `json:"dataKind"`
	Data                 json.RawMessage   `json:"data"`
	EnvironmentVariables map[string]string `json:"environmentVariables"`
}

// jvmData reads the JVM arguments and environment ("NAME=value" strings) the
// scala-* data kinds of a test or run request carry beside their own fields.
func jvmData(data json.RawMessage) (jvmOptions []string, env map[string]string) {
	var d struct {
		JvmOptions           []string `json:"jvmOptions"`
		EnvironmentVariables []string `json:"environmentVariables"`
	}
	_ = json.Unmarshal(data, &d)
	env = map[string]string{}
	for _, assignment := range d.EnvironmentVariables {
		if name, value, ok := strings.Cut(assignment, "="); ok && name != "" {
			env[name] = value
		}
	}
	return d.JvmOptions, env
}

// selection maps the TestParams data to the classes and methods to run:
// "scala-test" lists whole classes per target, "scala-test-suites-selection"
// suites with optional test names (clients send both for Java targets too).
// Any other kind, or an empty selection, runs the whole test tree.
func (p testParams) selection() testing.Selection {
	var selection testing.Selection
	switch p.DataKind {
	case "scala-test":
		var data struct {
			TestClasses []struct {
				Classes []string `json:"classes"`
			} `json:"testClasses"`
		}
		_ = json.Unmarshal(p.Data, &data)
		for _, item := range data.TestClasses {
			selection.Classes = append(selection.Classes, item.Classes...)
		}
	case "scala-test-suites-selection":
		var data struct {
			Suites []struct {
				ClassName string   `json:"className"`
				Tests     []string `json:"tests"`
			} `json:"suites"`
		}
		_ = json.Unmarshal(p.Data, &data)
		for _, suite := range data.Suites {
			if suite.ClassName == "" {
				continue
			}
			if len(suite.Tests) == 0 {
				selection.Classes = append(selection.Classes, suite.ClassName)
			}
			for _, test := range suite.Tests {
				selection.Methods = append(selection.Methods, suite.ClassName+"#"+test)
			}
		}
	}
	return selection
}

// onTest compiles main + test and runs the JUnit launcher, its output streamed
// as build/logMessage: over the classes and methods the TestParams data
// selects (see testParams.selection), else over the whole test tree. With
// testOptions.coverage on, the JaCoCo agent is attached like `cappu test` does.
// The JVM gets testOptions.jvmArgs and env, then the request's own
// (environmentVariables, and the data's jvmOptions / environmentVariables),
// and runs in the project directory. The run is a test-task; after it the
// launcher's junit-XML reports become a test-start / test-finish per class
// and test and the closing test-report (#52). The reports go to the
// configured reportsDir with outputFormat "junit", whose earlier TEST-*.xml
// are removed first (an engine no longer on the classpath would leave its
// old results behind), else to a temporary directory. A cancelled run is
// killed before the launcher writes them, so its test-task finishes
// cancelled with no report.
func (s *Server) onTest(ctx context.Context, params json.RawMessage) (any, *lsp.ResponseError) {
	p := decode(params)
	var selected testParams
	_ = json.Unmarshal(params, &selected)
	result := func(ok bool) (any, *lsp.ResponseError) {
		return map[string]any{"originId": p.OriginID, "statusCode": status(ctx, ok)}, nil
	}
	isTest := false
	for _, id := range p.Targets {
		isTest = isTest || s.targetName(id) == "test"
	}
	if !isTest {
		return result(true) // main has no tests
	}
	if !s.compileTargets(ctx, targetsParams{Targets: []targetID{s.id("test")}, OriginID: p.OriginID}) || ctx.Err() != nil {
		return result(false)
	}
	launcher, err := testing.ConsoleLauncherJar(s.cfg)
	agent := ""
	if err == nil && s.cfg.TestOptions.Coverage {
		if agent, err = testing.JacocoAgentJar(s.cfg); err == nil {
			// the JaCoCo agent opens destfile but does not create parent dirs
			err = os.MkdirAll(s.cfg.ResolvePath(s.cfg.TestOptions.ReportsDir), 0o755)
		}
	}
	if err != nil {
		s.log(p.OriginID, 1, err.Error())
		return result(false)
	}
	out := newLineWriter(func(line string) { s.log(p.OriginID, 4, line) })
	var jvmOptions []string
	var dataEnv map[string]string
	if selected.DataKind == "scala-test" || selected.DataKind == "scala-test-suites-selection" {
		jvmOptions, dataEnv = jvmData(selected.Data)
	}
	selection := selected.selection()
	reportsDir := s.cfg.ResolvePath(s.cfg.TestOptions.ReportsDir)
	if s.cfg.TestOptions.OutputFormat == "junit" {
		stale, _ := filepath.Glob(filepath.Join(reportsDir, "TEST-*.xml"))
		for _, report := range stale {
			_ = os.Remove(report)
		}
	} else {
		if reportsDir, err = os.MkdirTemp("", "cappu-bsp-reports-"); err != nil {
			s.log(p.OriginID, 1, err.Error())
			return result(false)
		}
		defer func() { _ = os.RemoveAll(reportsDir) }()
		selection.ReportsDir = reportsDir
	}
	cmd := exec.CommandContext(ctx, testing.ResolveJava(s.cfg), testing.TestRunArgs(s.cfg, launcher, agent, jvmOptions, selection)...)
	cmd.Dir = s.cfg.BaseDir
	cmd.Env = testing.Environ(s.cfg.TestOptions.Env, selected.EnvironmentVariables, dataEnv)
	cmd.Stdout, cmd.Stderr = out, out
	task, started := s.newTask(), time.Now()
	s.taskStart(task, p.OriginID, "testing test", "test-task", map[string]any{"target": s.id("test")})
	err = cmd.Run()
	out.flush()
	// One status for the task and the answer, so a cancel that lands while the
	// reports are read cannot answer 3 after a test-report.
	code := status(ctx, s.exited(p.OriginID, err))
	if code == statusCancelled {
		s.taskFinish(task, p.OriginID, "testing test cancelled", statusCancelled, "", nil)
		return result(false)
	}
	cases, err := testing.ReadReports(reportsDir)
	if err != nil {
		s.log(p.OriginID, 2, "reading the test reports: "+err.Error())
	}
	report := s.reportTests(task, p.OriginID, cases)
	report["target"], report["time"] = s.id("test"), time.Since(started).Milliseconds()
	s.taskFinish(task, p.OriginID, "tested test", code, "test-report", report)
	return map[string]any{"originId": p.OriginID, "statusCode": code}, nil
}

type runParams struct {
	Target               targetID          `json:"target"`
	OriginID             string            `json:"originId,omitempty"`
	Arguments            []string          `json:"arguments"`
	EnvironmentVariables map[string]string `json:"environmentVariables"`
	DataKind             string            `json:"dataKind"`
	Data                 json.RawMessage   `json:"data"`
}

// onRun compiles main and runs its main class (compilerOptions.mainClass, or
// the single class declaring main) with the request's arguments, streaming the
// program's output as run/printStdout / run/printStderr and feeding it
// run/readStdin. The JVM gets runOptions.jvmArgs and env, then the request's
// own: environmentVariables, and of "scala-main-class" data the jvmOptions and
// environmentVariables (its class and arguments are not read). Cancelling the
// request kills the program.
func (s *Server) onRun(ctx context.Context, params json.RawMessage) (any, *lsp.ResponseError) {
	var p runParams
	_ = json.Unmarshal(params, &p)
	if s.targetName(p.Target) != "main" {
		return nil, &lsp.ResponseError{Code: lsp.ErrInvalidParams, Message: "only the main target can run"}
	}
	result := func(ok bool) (any, *lsp.ResponseError) {
		return map[string]any{"originId": p.OriginID, "statusCode": status(ctx, ok)}, nil
	}
	if !s.compileTargets(ctx, targetsParams{Targets: []targetID{p.Target}, OriginID: p.OriginID}) || ctx.Err() != nil {
		return result(false)
	}
	outDir := testing.MainClassesDir(s.cfg)
	mainClass, reason := cli.SelectMainClass(cli.DetectMainClasses(s.mainWritten, outDir), s.cfg.CompilerOptions.MainClass)
	if reason != "" {
		s.log(p.OriginID, 1, reason)
		return result(false)
	}
	classPath := runClassPath(s.cfg)
	var jvmOptions []string
	var dataEnv map[string]string
	if p.DataKind == "scala-main-class" {
		jvmOptions, dataEnv = jvmData(p.Data)
	}
	args := append([]string{}, s.cfg.RunOptions.JvmArgs...)
	args = append(args, jvmOptions...)
	args = append(args, "-cp", strings.Join(classPath, string(os.PathListSeparator)), mainClass)
	args = append(args, p.Arguments...)
	printer := func(method string) *lineWriter {
		return newLineWriter(func(line string) {
			_ = s.conn.Notify(method, map[string]any{"originId": p.OriginID, "message": line + "\n"})
		})
	}
	stdout, stderr := printer("run/printStdout"), printer("run/printStderr")
	cmd := exec.CommandContext(ctx, testing.ResolveJava(s.cfg), args...)
	cmd.Dir = s.cfg.BaseDir
	cmd.Env = testing.Environ(s.cfg.RunOptions.Env, p.EnvironmentVariables, dataEnv)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	stdin, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		s.stdinMu.Lock()
		s.stdin[p.OriginID] = stdin
		s.stdinMu.Unlock()
		err = cmd.Wait()
		s.stdinMu.Lock()
		delete(s.stdin, p.OriginID)
		s.stdinMu.Unlock()
	}
	stdout.flush()
	stderr.flush()
	return result(s.exited(p.OriginID, err))
}

// onReadStdin writes run/readStdin's value to the stdin of the program its
// originId started (dropped if that program is not running).
func (s *Server) onReadStdin(params json.RawMessage) {
	var p struct {
		OriginID string `json:"originId"`
		Value    string `json:"value"`
	}
	_ = json.Unmarshal(params, &p)
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if w, ok := s.stdin[p.OriginID]; ok {
		_, _ = io.WriteString(w, p.Value)
	}
}

// exited reports a child's outcome: success, a non-zero exit, or a failure to
// start it at all (logged).
func (s *Server) exited(originID string, err error) bool {
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		s.log(originID, 1, "could not run java: "+err.Error())
	}
	return false
}

// lineWriter hands each complete line written to it to emit; flush sends a
// trailing partial line. exec calls Write from one goroutine per writer.
type lineWriter struct {
	emit func(string)
	buf  []byte
}

func newLineWriter(emit func(string)) *lineWriter { return &lineWriter{emit: emit} }

func (w *lineWriter) Write(b []byte) (int, error) {
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.emit(strings.TrimSuffix(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.emit(string(w.buf))
		w.buf = nil
	}
}

// log sends build/logMessage (type 1 error, 2 warning, 3 info, 4 log).
func (s *Server) log(originID string, typ int, message string) {
	_ = s.conn.Notify("build/logMessage", map[string]any{"type": typ, "message": message, "originId": originID})
}

// publish sends one build/publishDiagnostics per file with diagnostics (reset:
// true replaces the previous set), plus an empty reset for every file the
// target reported last time but not now. Located-less diagnostics go to the log.
// The range is the token the diagnostic points at (diagnosticRange), read from
// the file as it is now.
func (s *Server) publish(target, originID string, diags []compile.CompileDiagnostic) {
	byFile := map[string][]lsp.Diagnostic{}
	texts := map[string][]byte{} // nil: unreadable
	for _, d := range diags {
		severity := 1
		if d.Severity == "warning" {
			severity = 2
		}
		if d.File == "" {
			s.log(originID, severity, d.Message)
			continue
		}
		file, err := filepath.Abs(d.File)
		if err != nil {
			file = d.File
		}
		text, known := texts[file]
		if !known {
			text, _ = os.ReadFile(file)
			texts[file] = text
		}
		pos := lsp.Position{Line: max(d.Line-1, 0), Character: max(d.Column-1, 0)}
		rng := lsp.Range{Start: pos, End: pos} // javac's position, when the file cannot be read
		if text != nil {
			rng = diagnosticRange(string(text), d.Line, d.Column)
		}
		byFile[file] = append(byFile[file], lsp.Diagnostic{
			Range: rng, Severity: severity, Code: d.Code, Source: "cappu", Message: d.Message,
		})
	}
	previous := s.reported[target]
	s.reported[target] = map[string]bool{}
	for file := range previous {
		if _, ok := byFile[file]; !ok {
			byFile[file] = []lsp.Diagnostic{}
		}
	}
	for file, ds := range byFile {
		if len(ds) > 0 {
			s.reported[target][file] = true
		}
		_ = s.conn.Notify("build/publishDiagnostics", map[string]any{
			"textDocument": map[string]string{"uri": pathToURI(file)},
			"buildTarget":  s.id(target),
			"originId":     originID,
			"diagnostics":  ds,
			"reset":        true,
		})
	}
}

// ConnectionFile is the BSP discovery file (.bsp/cappu.json) clients scan the
// workspace for; argv starts this binary's `bsp` subcommand.
func ConnectionFile(executable string) ([]byte, error) {
	return json.MarshalIndent(map[string]any{
		"name":       "cappu",
		"version":    meta.Version,
		"bspVersion": BSPVersion,
		"languages":  []string{"java"},
		"argv":       []string{executable, "bsp"},
	}, "", "  ")
}

// WriteConnectionFile writes .bsp/cappu.json beside cappu.json, pointing at
// this binary, and returns its path (`cappu bsp --install`).
func WriteConnectionFile(cfg *config.Config) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	data, err := ConnectionFile(exe)
	if err != nil {
		return "", err
	}
	path := cfg.ResolvePath(filepath.Join(".bsp", "cappu.json"))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, append(data, '\n'), 0o644)
}

// pathToURI converts an absolute filesystem path to a file:// URI (same
// encoding as the language server's).
func pathToURI(path string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	return strings.TrimSuffix(u.String(), "/")
}
