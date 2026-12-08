//go:build unix

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/wire"
)

// A client may end `cappu dap` with a signal instead of closing its stdin:
// VS Code's debug adapter sends SIGTERM after the disconnect is answered.
// The session's build tree below .cappu/debug-build is gone all the same.
func TestDapSignalLeavesNoBuildTree(t *testing.T) {
	if !hasJavac() {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"cappu.json":               "{}",
		"src/main/java/app/M.java": "package app;\npublic class M { public static void main(String[] a) { System.out.println(\"hi\"); } }\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(cappu(t), "dap")
	cmd.Dir = dir
	cmd.Env = childEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	messages := make(chan map[string]any, 64)
	framer := wire.NewFramer(stdout, stdin)
	go func() {
		defer close(messages)
		for {
			body, err := framer.Read()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(body, &m) == nil {
				messages <- m
			}
		}
	}()
	seq := 0
	send := func(command string) float64 {
		seq++
		body, _ := json.Marshal(map[string]any{"seq": seq, "type": "request", "command": command, "arguments": map[string]any{"adapterID": "cappu"}})
		if err := framer.Write(body); err != nil {
			t.Fatal(err)
		}
		return float64(seq)
	}
	until := func(want func(map[string]any) bool) {
		t.Helper()
		for {
			select {
			case m, ok := <-messages:
				if !ok {
					t.Fatal("cappu dap closed its output")
				}
				if want(m) {
					return
				}
			case <-time.After(time.Minute):
				t.Fatal("no message from cappu dap for a minute")
			}
		}
	}
	send("initialize")
	until(func(m map[string]any) bool { return m["event"] == "initialized" })
	send("launch")
	send("configurationDone")
	until(func(m map[string]any) bool { return m["event"] == "terminated" })
	disconnect := send("disconnect")
	until(func(m map[string]any) bool { return m["type"] == "response" && m["request_seq"] == disconnect })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatal("cappu dap still runs 20s after SIGTERM")
	}
	if left, _ := os.ReadDir(filepath.Join(dir, ".cappu", "debug-build")); len(left) != 0 {
		t.Errorf("%s is left behind", left[0].Name())
	}
}
