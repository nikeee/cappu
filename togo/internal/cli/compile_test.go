package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
)

// javacProject writes files into a new project dir, makes it the working
// directory and loads its cappu.json; it skips without javac.
func javacProject(t *testing.T, files map[string]string) (string, *config.Config) {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, cfg
}

// A javac build that succeeds prints javac's warnings (here -Xlint:rawtypes,
// and an unlocated -Xlint:path one) the way it prints the experimental
// compiler's, and exits 0.
func TestCompilePrintsJavacWarnings(t *testing.T) {
	dir, cfg := javacProject(t, map[string]string{
		"cappu.json":               `{"compilerOptions": {"output": "classes", "javacOptions": ["-Xlint:rawtypes", "-Xlint:path", "-processorpath", "/nonexistent/p.jar"]}}`,
		"src/main/java/app/M.java": "package app;\nimport java.util.*;\npublic class M { List l; }\n",
	})
	code, _, stderr := runCaptured(t, func() int { return RunCompile(nil, nil, "", true, cfg) })
	want := filepath.Join(dir, "src/main/java/app/M.java") + ":3:"
	if code != 0 || !strings.Contains(stderr, want) || !strings.Contains(stderr, ": warning: [rawtypes] found raw type: List") ||
		!strings.Contains(stderr, "\nwarning: [path] bad path element \"/nonexistent/p.jar\"") {
		t.Errorf("exit %d, stderr %q, want the raw type warning at %s and the path warning", code, stderr, want)
	}
}

// With -Werror a warning fails `cappu compile`, which says why.
func TestCompileWerrorSaysWhy(t *testing.T) {
	_, cfg := javacProject(t, map[string]string{
		"cappu.json":               `{"compilerOptions": {"output": "classes", "javacOptions": ["-Xlint:rawtypes", "-Werror"]}}`,
		"src/main/java/app/M.java": "package app;\nimport java.util.*;\npublic class M { List l; }\n",
	})
	code, _, stderr := runCaptured(t, func() int { return RunCompile(nil, nil, "", true, cfg) })
	if code != 1 || !strings.Contains(stderr, "\nerror: warnings found and -Werror specified\n") {
		t.Errorf("exit %d, stderr %q, want exit 1 and the -Werror error", code, stderr)
	}
}

// The -Werror reason stays javac's line when the warning's caret is at
// column 0 (it used to read "error: ^ warnings found ...").
func TestCompileWerrorCaretAtColumnZero(t *testing.T) {
	_, cfg := javacProject(t, map[string]string{
		"cappu.json":               `{"compilerOptions": {"output": "classes", "javacOptions": ["-Xlint:serial", "-Werror"]}}`,
		"src/main/java/app/A.java": "package app;\nclass A implements java.io.Serializable {\n}\n",
	})
	code, _, stderr := runCaptured(t, func() int { return RunCompile(nil, nil, "", true, cfg) })
	if code != 1 || !strings.Contains(stderr, "\nerror: warnings found and -Werror specified\n") {
		t.Errorf("exit %d, stderr %q, want exit 1 and the -Werror error", code, stderr)
	}
}

// With -Werror a warning in a test source fails `cappu test` before any test
// runs (it used to run zero tests and exit 0).
func TestTestWerrorFailsTheTestCompile(t *testing.T) {
	_, cfg := javacProject(t, map[string]string{
		"cappu.json":                   `{"compilerOptions": {"javacOptions": ["-Xlint:rawtypes", "-Werror"]}}`,
		"src/main/java/app/M.java":     "package app;\npublic class M {}\n",
		"src/test/java/app/MTest.java": "package app;\nimport java.util.*;\nclass MTest { List l; }\n",
	})
	code, _, stderr := runCaptured(t, func() int { return RunTest(cfg, TestFlags{}) })
	if code != 1 || !strings.Contains(stderr, "\nerror: warnings found and -Werror specified\n") {
		t.Errorf("exit %d, stderr %q, want exit 1 and the -Werror error", code, stderr)
	}
}
