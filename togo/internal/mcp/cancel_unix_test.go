//go:build unix

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A cancellation that arrives while a call reloads cappu.json or refreshes the
// sources (issue #67). A named pipe in place of the file the call reads holds
// the call there until the test writes it, so the cancellation lands in that
// window every time.

// holdOnRead replaces path with a named pipe. opened waits until the server
// opens it for reading (the call is then inside its read); finish writes
// content and closes it, which lets the read return.
func holdOnRead(t *testing.T, path string) (opened func(), finish func(content string)) {
	t.Helper()
	_ = os.Remove(path)
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skipf("no named pipe: %v", err)
	}
	// A new mtime, so the server takes it for a changed file.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	writer := make(chan *os.File, 1)
	go func() {
		w, err := os.OpenFile(path, os.O_WRONLY, 0) // blocks until a reader opens it
		if err != nil {
			close(writer)
			return
		}
		writer <- w
	}()
	var w *os.File
	opened = func() {
		t.Helper()
		select {
		case w = <-writer:
		case <-time.After(10 * time.Second):
			// Open the reading end, so the goroutine above can finish.
			if r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
				defer func() { _ = r.Close() }()
			}
			t.Fatalf("the server never read %s", path)
		}
		if w == nil {
			t.Fatalf("cannot open %s for writing", path)
		}
	}
	finish = func(content string) {
		_, _ = w.WriteString(content)
		_ = w.Close()
	}
	return opened, finish
}

// A language tool cancelled while its call refreshes the sources does not run.
func TestMcpCancelledDuringRefreshDoesNotRun(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{"src/main/java/app/Foo.java": fooSource})
	server := NewServer(cfg)
	var runs atomic.Int32
	server.registry = append(server.registry, toolDef{name: "probe", inputSchema: map[string]any{}, usesProgram: true, handler: func(json.RawMessage) (any, error) {
		runs.Add(1)
		return map[string]any{}, nil
	}})
	c := serveMcpTestServer(t, server)

	slow := filepath.Join(dir, "src", "main", "java", "app", "Slow.java")
	opened, finish := holdOnRead(t, slow)
	call := c.send(t, "tools/call", map[string]any{"name": "probe", "arguments": map[string]any{}})
	opened()
	c.write(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": call}})
	c.request(t, "ping", nil) // the cancellation is in
	finish("package app;\nclass Slow {}\n")
	waitIdle(t, server)
	// Leave no pipe behind for a later refresh to read.
	_ = os.Remove(slow)
	c.request(t, "ping", nil)
	if _, answered := c.responses[call]; answered {
		t.Error("the cancelled call was answered")
	}
	if n := runs.Load(); n != 0 {
		t.Errorf("the probe ran %d times after its call was cancelled", n)
	}
}

// A project tool cancelled while its call reloads cappu.json does not start.
func TestMcpCancelledDuringReloadDoesNotStart(t *testing.T) {
	c, source, server := startBlockingServer(t)
	t.Cleanup(func() { close(source.release) })
	configPath := server.config.ConfigPath

	opened, finish := holdOnRead(t, configPath)
	call := c.send(t, "tools/call", searchPackagesCall(nil))
	opened()
	c.write(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": call}})
	c.request(t, "ping", nil) // the cancellation is in
	finish("{}")
	waitIdle(t, server)
	// Leave a plain file behind, or the next reload would read the pipe again.
	_ = os.Remove(configPath)
	if err := os.WriteFile(configPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.entered:
		t.Error("search_packages started after its call was cancelled")
	case <-time.After(100 * time.Millisecond):
	}
	c.request(t, "ping", nil)
	if _, answered := c.responses[call]; answered {
		t.Error("the cancelled call was answered")
	}
}
