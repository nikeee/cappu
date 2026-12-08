//go:build unix

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/wire"
)

const signalMainSource = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    System.out.println("hi");
    if (a.length > 0) {
      java.nio.file.Files.writeString(java.nio.file.Path.of(a[0]), "" + ProcessHandle.current().pid());
      Thread.sleep(60_000);
    }
  }
}
`

// A client may end `cappu dap` with a signal instead of closing its stdin:
// VS Code's debug adapter sends SIGTERM after the disconnect is answered.
// The session's build tree below .cappu/debug-build is gone all the same.
func TestDapSignalLeavesNoBuildTree(t *testing.T) {
	if !hasJavac() {
		t.Skip("javac not on PATH")
	}
	dapSignal(t, true)
}

// SIGTERM, SIGINT or SIGHUP (the terminal closed) without a disconnect ends
// the session like the end of its input: the program it launched ends, its
// build tree goes, and `cappu dap` exits with 128 plus the signal's number,
// as a shell reports a process the signal ended.
func TestDapSignalEndsTheSession(t *testing.T) {
	if !hasJavac() {
		t.Skip("javac not on PATH")
	}
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		dapSignal(t, false, signal)
	}
}

// dapSignal runs a program in a `cappu dap` session and sends the adapter
// signal (SIGTERM without one): after the program ended and the disconnect
// was answered, or, without disconnect, while the program runs.
func dapSignal(t *testing.T, disconnect bool, signal ...syscall.Signal) {
	t.Helper()
	sig := syscall.SIGTERM
	if len(signal) > 0 {
		sig = signal[0]
	}
	dir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "pid")
	for name, content := range map[string]string{
		"cappu.json":               "{}",
		"src/main/java/app/M.java": signalMainSource,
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
	send := func(command string, args map[string]any) float64 {
		seq++
		body, _ := json.Marshal(map[string]any{"seq": seq, "type": "request", "command": command, "arguments": args})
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
	send("initialize", map[string]any{"adapterID": "cappu"})
	until(func(m map[string]any) bool { return m["event"] == "initialized" })
	pid := 0
	if disconnect {
		send("launch", map[string]any{})
		send("configurationDone", nil)
		until(func(m map[string]any) bool { return m["event"] == "terminated" })
		seq := send("disconnect", nil)
		until(func(m map[string]any) bool { return m["type"] == "response" && m["request_seq"] == seq })
	} else {
		send("launch", map[string]any{"args": []string{pidFile}})
		send("configurationDone", nil)
		for deadline := time.Now().Add(time.Minute); pid == 0; time.Sleep(50 * time.Millisecond) {
			if b, err := os.ReadFile(pidFile); err == nil {
				pid, _ = strconv.Atoi(string(b))
			}
			if time.Now().After(deadline) {
				t.Fatal("the program did not start")
			}
		}
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	_ = cmd.Process.Signal(sig)
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatalf("cappu dap still runs 20s after %v", sig)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, ".cappu", "debug-build")); len(left) != 0 {
		t.Errorf("%v: %s is left behind", sig, left[0].Name())
	}
	if pid != 0 && syscall.Kill(pid, 0) == nil {
		t.Errorf("%v: the program %d still runs", sig, pid)
	}
	if code := cmd.ProcessState.ExitCode(); code != 128+int(sig) {
		t.Errorf("%v: exit code %d, want %d", sig, code, 128+int(sig))
	}
}
