package dapserver

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
)

// A launch starts the debuggee with runOptions.jvmArgs and env, the launch
// request's vmArgs after and its env over them (nikeee/cappu#87).
func TestLaunchPassesRunOptions(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	files := map[string]string{
		"cappu.json": `{ "compilerOptions": { "mainClass": "app.M" }, "runOptions": {
  "jvmArgs": ["-Dfrom.config=c", "-Dboth=config"], "env": { "CAPPU_T_CONFIG": "e", "CAPPU_T_BOTH": "config" } } }`,
		"src/main/java/app/M.java": `package app; public class M {
  public static void main(String[] a) {
    System.out.println("config=" + System.getProperty("from.config") + " both=" + System.getProperty("both")
        + " env=" + System.getenv("CAPPU_T_CONFIG") + " bothenv=" + System.getenv("CAPPU_T_BOTH")); } }`,
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	run := func(launch map[string]any) string {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		go func() { _ = Run(cfg, inR, outW) }()
		defer func() { _ = inW.Close() }()
		d := newDriver(inW, outR)
		if d.request(t, "initialize", map[string]any{"adapterID": "cappu"})["success"] != true {
			t.Fatal("initialize failed")
		}
		d.event(t, "initialized")
		if d.request(t, "launch", launch)["success"] != true {
			t.Fatal("launch failed")
		}
		d.request(t, "configurationDone", nil)
		d.event(t, "terminated")
		d.request(t, "disconnect", nil)
		return d.output()
	}
	if out := run(map[string]any{}); !strings.Contains(out, "config=c both=config env=e bothenv=config") {
		t.Errorf("config only: %q", out)
	}
	out := run(map[string]any{"vmArgs": []string{"-Dboth=launch"}, "env": map[string]string{"CAPPU_T_BOTH": "launch"}})
	if !strings.Contains(out, "config=c both=launch env=e bothenv=launch") {
		t.Errorf("launch over config: %q", out)
	}
}
