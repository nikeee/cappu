package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
)

// A javac build that succeeds prints javac's warnings (here -Xlint:rawtypes)
// the way it prints the experimental compiler's, and exits 0.
func TestCompilePrintsJavacWarnings(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	for name, text := range map[string]string{
		"cappu.json":               `{"compilerOptions": {"output": "classes", "javacOptions": ["-Xlint:rawtypes"]}}`,
		"src/main/java/app/M.java": "package app;\nimport java.util.*;\npublic class M { List l; }\n",
	} {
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
	code, _, stderr := runCaptured(t, func() int { return RunCompile(nil, nil, "", true, cfg) })
	want := filepath.Join(dir, "src/main/java/app/M.java") + ":3:"
	if code != 0 || !strings.Contains(stderr, want) || !strings.Contains(stderr, ": warning: [rawtypes] found raw type: List") {
		t.Errorf("exit %d, stderr %q, want the raw type warning at %s", code, stderr, want)
	}
}
