// Package testing implements `cappu test` (nikeee/cappu#16): compile
// src/test/java against the main classes plus the lib/test-classes, then run the
// JUnit Console Launcher over the result. Print-free; the CLI streams the JUnit
// run. Port of src/testing/.
package testing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/javacdiag"
	"github.com/nikeee/cappu/internal/jdks"
	"github.com/nikeee/cappu/internal/packages"
	"github.com/nikeee/cappu/internal/sources"
)

// testBuildRoot is derived build state under .cappu (gitignored via /.cappu/):
// .cappu/test-build unless cfg.TestBuildDir says otherwise.
func testBuildRoot(cfg *config.Config) string {
	if cfg.TestBuildDir != "" {
		return cfg.TestBuildDir
	}
	return ".cappu/test-build"
}

// MainClassesDir is where the project's main classes compile to for a test run.
func MainClassesDir(cfg *config.Config) string {
	return cfg.ResolvePath(filepath.Join(testBuildRoot(cfg), "classes"))
}

// TestClassesDir is where the compiled test classes go.
func TestClassesDir(cfg *config.Config) string {
	return cfg.ResolvePath(filepath.Join(testBuildRoot(cfg), "test-classes"))
}

// GeneratedTestSourcesDir is where the testAnnotationProcessor jars write
// their sources (javac's -s) during the test compile.
func GeneratedTestSourcesDir(cfg *config.Config) string {
	return cfg.ResolvePath(filepath.Join(testBuildRoot(cfg), "generated-sources"))
}

// FindTestSources lists all .java files under src/test/java.
func FindTestSources(cfg *config.Config) []string {
	return build.JavaFilesIn(cfg.ResolvePath(config.DefaultTestSourcePath))
}

// TestCompileClassPath is what test sources compile against: the main
// classes, the compile deps (compileOnly included), the runtimeOnly deps and
// the testImplementation deps (jar-expanded). The testRuntimeOnly deps are
// left out: only the run sees them.
func TestCompileClassPath(cfg *config.Config) []string {
	cp := []string{MainClassesDir(cfg)}
	cp = append(cp, build.CompileClassPath(cfg)...)
	cp = append(cp, build.ExpandJarDirs([]string{
		cfg.ResolvePath(config.DefaultRuntimeOnlyPath),
		cfg.ResolvePath(config.DefaultTestClassPath),
	})...)
	return cp
}

// TestRuntimeClassPath is the classpath the JUnit launcher runs with: the
// test classes, TestCompileClassPath, the testRuntimeOnly deps and the test
// resources.
func TestRuntimeClassPath(cfg *config.Config) []string {
	cp := []string{TestClassesDir(cfg)}
	cp = append(cp, TestCompileClassPath(cfg)...)
	cp = append(cp, build.ExpandJarDirs([]string{cfg.ResolvePath(config.DefaultTestRuntimeOnlyPath)})...)
	testResources := cfg.ResolvePath(config.DefaultTestResourcePath)
	if _, err := os.Stat(testResources); err == nil {
		cp = append(cp, testResources)
	}
	return cp
}

// testProcessorJars are the testAnnotationProcessor jars, sorted.
func testProcessorJars(cfg *config.Config) []string {
	jars, _ := filepath.Glob(filepath.Join(cfg.ResolvePath(config.DefaultTestProcessorPath), "*.jar"))
	return jars
}

// CompileTestsArgs builds the javac arguments for the test compile (the build
// server reports them as the test target's javac options). With
// testAnnotationProcessor jars installed they are the processor path, and the
// generated sources go to GeneratedTestSourcesDir. Port of compileTestsArgs.
func CompileTestsArgs(cfg *config.Config, sources []string) []string {
	args := []string{"-d", TestClassesDir(cfg), "-encoding", "UTF-8"}
	if cfg.CompilerOptions.Release != nil {
		args = append(args, "--release", strconv.Itoa(*cfg.CompilerOptions.Release))
	}
	if jars := testProcessorJars(cfg); len(jars) > 0 {
		args = append(args, "-processorpath", strings.Join(jars, string(os.PathListSeparator)), "-s", GeneratedTestSourcesDir(cfg))
	}
	args = append(args, "-cp", strings.Join(TestCompileClassPath(cfg), string(os.PathListSeparator)))
	args = append(args, cfg.CompilerOptions.JavacOptions...)
	return append(args, sources...)
}

// CompileTests compiles src/test/java. The returned diagnostics hold an error
// when the compile failed (also when javac failed over warnings, -Werror),
// and only javac's warnings when it passed, so callers fail on an error. The
// test-classes dir is wiped first so a since-deleted test cannot still be
// discovered by --scan-class-path, and so is the generated test sources dir.
// The end of ctx kills javac, and whatever it wrote is removed with the dirs.
// javacArgs go before the build's own (the debugger's -g:source,lines,vars).
// Port of compileTests.
func CompileTests(ctx context.Context, cfg *config.Config, testSources []string, javacArgs ...string) []javacdiag.CompileDiagnostic {
	dir, generated := TestClassesDir(cfg), GeneratedTestSourcesDir(cfg)
	_ = os.RemoveAll(dir)
	_ = os.RemoveAll(generated)
	_ = os.MkdirAll(dir, 0o755)
	if len(testProcessorJars(cfg)) > 0 {
		_ = os.MkdirAll(generated, 0o755) // javac does not create -s
	}
	javac := build.Javac(cfg)
	cmd := exec.CommandContext(ctx, javac, slices.Concat(javacArgs, CompileTestsArgs(cfg, testSources))...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second // a wrapper's child may hold stderr past the kill
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // javac exited 0, a child it left behind held stderr
	}
	if ctx.Err() != nil {
		_ = os.RemoveAll(dir)
		_ = os.RemoveAll(generated)
		return []javacdiag.CompileDiagnostic{{Severity: "error", Message: "test compile cancelled"}}
	}
	if err == nil {
		return javacdiag.ParseJavacWarnings(stderr.String())
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return []javacdiag.CompileDiagnostic{{Severity: "error",
			Message: fmt.Sprintf("compiling tests needs javac: '%s' could not run (%s)", javac, err)}}
	}
	s := strings.TrimSpace(stderr.String())
	if len(s) > 400 {
		s = s[len(s)-400:]
	}
	return javacdiag.ParseJavacFailure(stderr.String(), "test compilation failed: "+s)
}

// consoleLauncher is the pinned JUnit Platform Console Launcher: a TOOL, never a
// project dependency, so it never appears in cappu.json or the lockfile.
var consoleLauncher = packages.NewCoordinates("org.junit.platform", "junit-platform-console-standalone", "1.12.2")

// jacocoAgent is the JaCoCo runtime agent, attached via -javaagent when
// testOptions.coverage is on. Also a TOOL. The "runtime" classifier is the
// ready-to-use jacocoagent.jar (the plain artifact only nests it as a resource).
var jacocoAgent = packages.NewCoordinates("org.jacoco", "org.jacoco.agent", "0.8.12").WithClassifier("runtime")

// downloadTool fetches a tool jar into the global store on first use.
func downloadTool(cfg *config.Config, coordinates packages.Coordinates) (string, error) {
	path, ok := install.StorePathFor(coordinates)
	if !ok {
		return "", fmt.Errorf("unreachable: tool coordinates are store-safe")
	}
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	for _, source := range sources.Configured(cfg) {
		bytes, err := source.GetArtifact(coordinates)
		if err != nil {
			return "", err
		}
		if bytes == nil {
			continue
		}
		// Through a file beside it: another run that finds the jar there
		// reads all of it.
		if err := install.WriteStoreFile(path, bytes); err != nil {
			return "", err
		}
		return path, nil
	}
	return "", fmt.Errorf("could not download %s from any package source", coordinates.String())
}

// ConsoleLauncherJar returns the launcher jar's path in the global store,
// downloading it there on first use.
func ConsoleLauncherJar(cfg *config.Config) (string, error) {
	return downloadTool(cfg, consoleLauncher)
}

// JacocoAgentJar returns the JaCoCo agent jar's store path, downloading it on
// first use.
func JacocoAgentJar(cfg *config.Config) (string, error) {
	return downloadTool(cfg, jacocoAgent)
}

// Selection narrows a test run to classes, methods and tags (nikeee/cappu#86,
// and BSP's buildTarget/test selection, #53). The zero value runs every test.
type Selection struct {
	// Classes are fully qualified class names (--select-class).
	Classes []string
	// Methods are "<fully qualified class>#<method>" (--select-method).
	Methods []string
	// IncludeTags / ExcludeTags are JUnit tags or tag expressions.
	IncludeTags []string
	ExcludeTags []string
	// FailFast stops the run at the first failure (see PrepareFailFast).
	FailFast bool
	// ReportsDir, when set, is where the run writes its junit-XML reports,
	// whatever testOptions.outputFormat says (the build server reads them
	// back, see ReadReports).
	ReportsDir string
}

// ResolveClasses maps a class name as typed on the command line to the fully
// qualified names of the compiled test classes it means: every class whose
// fully qualified or simple name matches the name, in which `*` is a wildcard.
// Nested classes (Outer$Inner) only match a name that has a `$` itself: they
// run with their outer class otherwise. Empty when nothing matches.
func ResolveClasses(cfg *config.Config, name string) []string {
	pattern, err := regexp.Compile("^" + strings.ReplaceAll(regexp.QuoteMeta(name), `\*`, ".*") + "$")
	if err != nil {
		return nil
	}
	dir := TestClassesDir(cfg)
	var classes []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".class") {
			return nil
		}
		if strings.Contains(d.Name(), "$") && !strings.Contains(name, "$") {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		fqn := strings.ReplaceAll(strings.TrimSuffix(rel, ".class"), string(filepath.Separator), ".")
		if pattern.MatchString(fqn) || pattern.MatchString(fqn[strings.LastIndex(fqn, ".")+1:]) {
			classes = append(classes, fqn)
		}
		return nil
	})
	return classes
}

// readClass reads the compiled class of a fully qualified name from the test
// classes, else the main classes.
func readClass(cfg *config.Config, class string) ([]byte, error) {
	file := filepath.FromSlash(strings.ReplaceAll(class, ".", "/")) + ".class"
	b, err := os.ReadFile(filepath.Join(TestClassesDir(cfg), file))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(MainClassesDir(cfg), file))
	}
	return b, err
}

// MethodSelectors turns "<class>#<method>" into the launcher's method
// selectors. The launcher takes a bare name for a method without parameters
// only, so the parameter types are read from the compiled classes: the class
// itself, its superclasses and its interfaces, one selector per overload. ok
// is false when that hierarchy provably has no method of the name. Where that
// cannot be told (a class of it is not in the project's build tree) the
// method is passed through as written, and so is one that already names its
// parameter types.
func MethodSelectors(cfg *config.Config, method string) (selectors []string, ok bool) {
	class, rest, found := strings.Cut(method, "#")
	if !found {
		return []string{method}, true
	}
	name, _, explicit := strings.Cut(rest, "(")
	complete := true // every class of the hierarchy could be read
	seen := map[string]bool{}
	for pending := []string{class}; len(pending) > 0; pending = pending[1:] {
		// the JDK's own types declare no tests
		if seen[pending[0]] || strings.HasPrefix(pending[0], "java.") || strings.HasPrefix(pending[0], "javax.") {
			continue
		}
		seen[pending[0]] = true
		b, err := readClass(cfg, pending[0])
		if err != nil {
			complete = false
			continue
		}
		overloads, supertypes, err := compiler.ClassMethodParameterTypes(b, name)
		if err != nil {
			complete = false
			continue
		}
		for _, params := range overloads {
			// an override repeats its supertype's signature
			if selector := class + "#" + name + "(" + strings.Join(params, ",") + ")"; !slices.Contains(selectors, selector) {
				selectors = append(selectors, selector)
			}
		}
		pending = append(pending, supertypes...)
	}
	switch {
	case len(selectors) == 0 && complete:
		return nil, false
	case len(selectors) == 0 || explicit:
		return []string{method}, true
	}
	return selectors, true
}

// failFastListener is the TestExecutionListener --fail-fast puts on the test
// classpath: the pinned launcher has no fail-fast switch of its own, so the
// listener ends the JVM at the first failed test or container. System.exit
// (not halt) so shutdown hooks such as the JaCoCo agent's dump still run.
const failFastListener = `import org.junit.platform.engine.TestExecutionResult;
import org.junit.platform.engine.support.descriptor.MethodSource;
import org.junit.platform.launcher.TestExecutionListener;
import org.junit.platform.launcher.TestIdentifier;

public class CappuFailFastListener implements TestExecutionListener {
  @Override
  public void executionFinished(TestIdentifier id, TestExecutionResult result) {
    if (result.getStatus() != TestExecutionResult.Status.FAILED) {
      return;
    }
    String where = id.getSource()
        .filter(source -> source instanceof MethodSource)
        .map(source -> ((MethodSource) source).getClassName() + "#")
        .orElse("") + id.getDisplayName();
    System.out.flush();
    System.err.println("cappu: " + where + " failed, stopping (--fail-fast)");
    result.getThrowable().ifPresent(Throwable::printStackTrace);
    System.exit(1);
  }
}
`

// failFastDir holds the compiled fail-fast listener and its service entry.
func failFastDir(cfg *config.Config) string {
	return cfg.ResolvePath(filepath.Join(testBuildRoot(cfg), "fail-fast"))
}

// PrepareFailFast compiles the fail-fast listener against the launcher jar and
// registers it as a service, so TestRunArgs can put it on the test classpath
// for a Selection with FailFast set. The listener ends the JVM before the
// launcher writes its XML reports, so an earlier run's are removed: a failed
// run must not sit next to a green report.
func PrepareFailFast(cfg *config.Config, launcherJar string) error {
	if cfg.TestOptions.OutputFormat == "junit" {
		stale, _ := filepath.Glob(filepath.Join(cfg.ResolvePath(cfg.TestOptions.ReportsDir), "TEST-*.xml"))
		for _, report := range stale {
			_ = os.Remove(report)
		}
	}
	dir := failFastDir(cfg)
	services := filepath.Join(dir, "META-INF", "services")
	if err := os.MkdirAll(services, 0o755); err != nil {
		return err
	}
	source := filepath.Join(dir, "CappuFailFastListener.java")
	if err := os.WriteFile(source, []byte(failFastListener), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(services, "org.junit.platform.launcher.TestExecutionListener"),
		[]byte("CappuFailFastListener\n"), 0o644); err != nil {
		return err
	}
	out, err := exec.Command(build.Javac(cfg), "-cp", launcherJar, "-d", dir, "-encoding", "UTF-8", source).CombinedOutput()
	if err != nil {
		return fmt.Errorf("compiling the fail-fast listener failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// TestRunArgs are the java arguments running the launcher over the tests. When
// agentJar is non-empty (testOptions.coverage on), a -javaagent JVM arg is
// prepended before -jar so JaCoCo writes jacoco.exec into ReportsDir. Then
// come testOptions.jvmArgs and jvmArgs, the JVM arguments of this one run.
// Without selected classes or methods the whole test tree is scanned.
func TestRunArgs(cfg *config.Config, launcherJar, agentJar string, jvmArgs []string, selection Selection) []string {
	var args []string
	if agentJar != "" {
		execFile := filepath.Join(cfg.ResolvePath(cfg.TestOptions.ReportsDir), "jacoco.exec")
		args = append(args, "-javaagent:"+agentJar+"=destfile="+execFile)
	}
	args = append(args, cfg.TestOptions.JvmArgs...)
	args = append(args, jvmArgs...)
	classPath := TestRuntimeClassPath(cfg)
	if selection.FailFast {
		classPath = append(classPath, failFastDir(cfg))
	}
	args = append(args,
		"-jar", launcherJar, "execute",
		"--class-path", strings.Join(classPath, string(os.PathListSeparator)),
	)
	reportsDir := selection.ReportsDir
	if reportsDir == "" && cfg.TestOptions.OutputFormat == "junit" {
		reportsDir = cfg.ResolvePath(cfg.TestOptions.ReportsDir)
	}
	if reportsDir != "" {
		args = append(args, "--reports-dir", reportsDir)
	}
	for _, tag := range selection.IncludeTags {
		args = append(args, "--include-tag", tag)
	}
	for _, tag := range selection.ExcludeTags {
		args = append(args, "--exclude-tag", tag)
	}
	for _, class := range selection.Classes {
		args = append(args, "--select-class", class)
	}
	for _, method := range selection.Methods {
		selectors, ok := MethodSelectors(cfg, method)
		if !ok {
			selectors = []string{method} // the launcher reports the missing method
		}
		for _, selector := range selectors {
			args = append(args, "--select-method", selector)
		}
	}
	if len(selection.Classes) == 0 && len(selection.Methods) == 0 {
		args = append(args, "--scan-class-path")
	}
	return args
}

// Environ is the environment of a child JVM: this process's, then each layer
// of extra variables in order (cappu.json's env, then a request's), a later
// assignment of a name winning. nil, which inherits, when no layer adds any.
func Environ(layers ...map[string]string) []string {
	var extra []string
	for _, layer := range layers {
		for _, name := range slices.Sorted(maps.Keys(layer)) {
			extra = append(extra, name+"="+layer[name])
		}
	}
	if len(extra) == 0 {
		return nil
	}
	return append(os.Environ(), extra...)
}

// ResolveJava is the java launcher tests run under: the provisioned JDK's, else
// the sibling of the resolved javac (so a PATH skew between javac and java
// cannot cause UnsupportedClassVersionError), else plain "java". A bare javac
// name is looked up on PATH and symlink-resolved first, matching the TS
// resolveJava, so e.g. a /usr/bin/javac that points at JDK 25 picks that JDK's
// java rather than a different default `java` on PATH.
func ResolveJava(cfg *config.Config) string {
	if java := jdks.ProvisionedJava(cfg); java != "" {
		return java
	}
	javac := build.Javac(cfg)
	path := javac
	if !strings.ContainsAny(javac, `/\`) {
		if p, err := exec.LookPath(javac); err == nil {
			path = p
		}
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	name := "java"
	if runtime.GOOS == "windows" {
		name = "java.exe"
	}
	sibling := filepath.Join(filepath.Dir(path), name)
	// Executable bit checked like the TS accessSync(X_OK): a non-executable
	// sibling falls back to PATH instead of failing the exec later.
	if info, err := os.Stat(sibling); err == nil && info.Mode()&0o111 != 0 {
		return sibling
	}
	return "java"
}
