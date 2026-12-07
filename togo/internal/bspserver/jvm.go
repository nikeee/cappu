package bspserver

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/cli"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lsp"
	"github.com/nikeee/cappu/internal/testing"
)

// jvmBuildTarget is the "jvm" data of both targets (nikeee/cappu#51), from
// which an IDE picks the project SDK: javaHome is the JDK the build runs java
// from (testing.ResolveJava, the provisioned JDK or the sibling of the javac
// it compiles with), javaVersion compilerOptions.release, else that JDK's
// version. A field that cannot be told is left out.
func jvmBuildTarget(cfg *config.Config) map[string]any {
	data := map[string]any{}
	if java, err := exec.LookPath(testing.ResolveJava(cfg)); err == nil {
		if real, err := filepath.EvalSymlinks(java); err == nil {
			java = real
		}
		home := filepath.Dir(filepath.Dir(java))
		data["javaHome"] = pathToURI(home)
		if version := jdkVersion(home); version != "" {
			data["javaVersion"] = version
		}
	}
	if cfg.CompilerOptions.Release != nil {
		data["javaVersion"] = strconv.Itoa(*cfg.CompilerOptions.Release)
	}
	return data
}

// jdkVersion is the feature version ("21", "1.8" before Java 9) in the
// JAVA_VERSION line of a JDK's release file, "" when there is none.
func jdkVersion(home string) string {
	text, err := os.ReadFile(filepath.Join(home, "release"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(text), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "JAVA_VERSION=")
		if !ok {
			continue
		}
		value = strings.Trim(value, `"`)
		major, rest, _ := strings.Cut(value, ".")
		major = leadingDigits(major)
		if minor := leadingDigits(rest); major == "1" && minor != "" {
			return "1." + minor
		}
		return major
	}
	return ""
}

func leadingDigits(s string) string {
	end := strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		return s
	}
	return s[:end]
}

// runClassPath is what buildTarget/run puts on java's -cp: the main classes,
// then the runtime classpath.
func runClassPath(cfg *config.Config) []string {
	return append([]string{testing.MainClassesDir(cfg)}, build.RuntimeClassPath(cfg)...)
}

// jvmEnvironment is one JvmEnvironmentItem. The environment variables are the
// ones cappu.json adds over the inherited environment.
func (s *Server) jvmEnvironment(id targetID, classPath, jvmOptions []string, env map[string]string) map[string]any {
	uris := make([]string, len(classPath))
	for i, p := range classPath {
		uris[i] = pathToURI(p)
	}
	return map[string]any{
		"target":               id,
		"classpath":            uris,
		"jvmOptions":           jvmOptions,
		"workingDirectory":     s.cfg.BaseDir,
		"environmentVariables": env,
	}
}

// onJvmRunEnvironment answers buildTarget/jvmRunEnvironment for main with what
// buildTarget/run starts the JVM with: runClassPath, runOptions.jvmArgs and
// env, the project directory. The main classes are compilerOptions.mainClass,
// else the classes declaring main that the session's last compile wrote (none
// before one).
func (s *Server) onJvmRunEnvironment(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		if s.targetName(id) != "main" {
			continue
		}
		classes := []string{s.cfg.CompilerOptions.MainClass}
		if classes[0] == "" {
			s.stateMu.Lock()
			classes = cli.DetectMainClasses(s.mainWritten, testing.MainClassesDir(s.cfg))
			s.stateMu.Unlock()
		}
		mainClasses := []map[string]any{}
		for _, class := range classes {
			mainClasses = append(mainClasses, map[string]any{"className": class, "arguments": []string{}})
		}
		item := s.jvmEnvironment(id, runClassPath(s.cfg), s.cfg.RunOptions.JvmArgs, s.cfg.RunOptions.Env)
		item["mainClasses"] = mainClasses
		items = append(items, item)
	}
	return map[string]any{"items": items}, nil
}

// onJvmTestEnvironment answers buildTarget/jvmTestEnvironment for test with
// what buildTarget/test runs the tests with: testing.TestRuntimeClassPath (the
// classpath the JUnit launcher gets; the launcher itself is cappu's runner,
// not the IDE's), testOptions.jvmArgs and env, the project directory. The
// JaCoCo agent testOptions.coverage attaches is left out: an IDE measures
// coverage with its own.
func (s *Server) onJvmTestEnvironment(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		if s.targetName(id) == "test" {
			items = append(items, s.jvmEnvironment(id, testing.TestRuntimeClassPath(s.cfg), s.cfg.TestOptions.JvmArgs, s.cfg.TestOptions.Env))
		}
	}
	return map[string]any{"items": items}, nil
}
