package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	buildmeta "github.com/nikeee/cappu/internal/meta"
)

// `cappu mcp` end to end: the built binary driven over stdio with
// newline-delimited JSON-RPC, the way an MCP client talks to it (issue #67).
// Nothing here reaches the network: the one package source is a local HTTP
// server that answers no request until the test ends, which makes a slow call.

// lockedBuffer is a bytes.Buffer that exec may write while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// mcpSession is one `cappu mcp` process and what it has sent so far.
type mcpSession struct {
	stdin io.WriteCloser
	// queue holds what the reader took off stdout and read has not yet, eof
	// that stdout is done; arrived wakes read after either. The reader never
	// waits for the test, so it always gets to cmd.Wait.
	mu      sync.Mutex
	queue   []map[string]any
	eof     bool
	arrived chan struct{}
	exited  chan struct{} // closed once the process is gone
	exitErr error
	stderr  *lockedBuffer
	id      int
	// responses read while waiting for another one, by id, and every
	// notification, in order.
	responses     map[int]map[string]any
	notifications []map[string]any
}

func startMcpSession(t *testing.T, dir string, env []string) *mcpSession {
	t.Helper()
	cmd := exec.Command(cappu(t), "mcp")
	cmd.Dir = dir
	cmd.Env = childEnv(env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	s := &mcpSession{
		stdin:     stdin,
		arrived:   make(chan struct{}, 1),
		exited:    make(chan struct{}),
		stderr:    &lockedBuffer{},
		responses: map[int]map[string]any{},
	}
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wake := func() {
		select {
		case s.arrived <- struct{}{}:
		default: // already pending
		}
	}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			var msg map[string]any
			if json.Unmarshal(scanner.Bytes(), &msg) == nil {
				s.mu.Lock()
				s.queue = append(s.queue, msg)
				s.mu.Unlock()
				wake()
			}
		}
		s.mu.Lock()
		s.eof = true
		s.mu.Unlock()
		wake()
		s.exitErr = cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-s.exited:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-s.exited
		}
	})
	return s
}

func (s *mcpSession) write(t *testing.T, msg map[string]any) {
	t.Helper()
	msg["jsonrpc"] = "2.0"
	body, _ := json.Marshal(msg)
	if _, err := s.stdin.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
}

// send writes a request and returns its id without waiting for the response.
func (s *mcpSession) send(t *testing.T, method string, params any) int {
	t.Helper()
	s.id++
	msg := map[string]any{"id": s.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	s.write(t, msg)
	return s.id
}

// read takes the next message: a response goes to responses, a notification
// to notifications. It reports false at EOF.
func (s *mcpSession) read(t *testing.T) bool {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			msg := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			if id, isResponse := msg["id"].(float64); isResponse {
				s.responses[int(id)] = msg
			} else {
				s.notifications = append(s.notifications, msg)
			}
			return true
		}
		eof := s.eof
		s.mu.Unlock()
		if eof {
			return false
		}
		select {
		case <-s.arrived:
		case <-timeout:
			t.Fatalf("the server sent nothing for 30s; stderr:\n%s", s.stderr)
		}
	}
}

func (s *mcpSession) await(t *testing.T, id int) map[string]any {
	t.Helper()
	for s.responses[id] == nil {
		if !s.read(t) {
			t.Fatalf("the server closed stdout before answering %d; stderr:\n%s", id, s.stderr)
		}
	}
	resp := s.responses[id]
	delete(s.responses, id)
	return resp
}

func (s *mcpSession) request(t *testing.T, method string, params any) map[string]any {
	t.Helper()
	resp := s.await(t, s.send(t, method, params))
	if resp["error"] != nil {
		t.Fatalf("%s: %v", method, resp["error"])
	}
	return resp["result"].(map[string]any)
}

// initialize opens the session on the given protocol version and returns the
// initialize result.
func (s *mcpSession) initialize(t *testing.T, version string) map[string]any {
	t.Helper()
	result := s.request(t, "initialize", map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "cappu-test", "version": "0"},
	})
	s.write(t, map[string]any{"method": "notifications/initialized"})
	return result
}

func (s *mcpSession) tools(t *testing.T) map[string]map[string]any {
	t.Helper()
	tools := map[string]map[string]any{}
	for _, tool := range s.request(t, "tools/list", nil)["tools"].([]any) {
		entry := tool.(map[string]any)
		tools[entry["name"].(string)] = entry
	}
	return tools
}

func (s *mcpSession) call(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	result := s.request(t, "tools/call", map[string]any{"name": name, "arguments": args})
	if result["isError"] == true {
		t.Fatalf("%s(%v) failed: %v", name, args, result)
	}
	return result
}

func resultText(result map[string]any) string {
	return result["content"].([]any)[0].(map[string]any)["text"].(string)
}

func TestMcpServerOverStdio(t *testing.T) {
	requests := make(chan string, 16)
	release := make(chan struct{})
	repository := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(repository.Close)
	t.Cleanup(func() { close(release) })

	dir := t.TempDir()
	foo := filepath.Join(dir, "src", "main", "java", "app", "Foo.java")
	if err := os.MkdirAll(filepath.Dir(foo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foo, []byte("package app;\n\npublic class Foo {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Keep the package store and every cache out of the user's.
	env := []string{"XDG_CACHE_HOME=" + t.TempDir(), "CAPPU_PACKAGE_STORE=" + t.TempDir()}

	// A client on the first protocol revision, in a project without cappu.json.
	old := startMcpSession(t, dir, env)
	result := old.initialize(t, "2024-11-05")
	if result["protocolVersion"] != "2024-11-05" {
		t.Errorf("protocolVersion = %v, want the one asked for", result["protocolVersion"])
	}
	if info, _ := result["serverInfo"].(map[string]any); info["version"] != buildmeta.Version {
		t.Errorf("serverInfo = %v, want version %s", info, buildmeta.Version)
	}
	if tools, _ := result["capabilities"].(map[string]any)["tools"].(map[string]any); tools["listChanged"] != true {
		t.Errorf("capabilities = %v, want tools.listChanged", result["capabilities"])
	}
	tools := old.tools(t)
	if tools["latest_version"] != nil || tools["search_symbols"] == nil {
		t.Fatalf("tools without a cappu.json: %v", tools)
	}
	for name, tool := range tools {
		annotations, _ := tool["annotations"].(map[string]any)
		if annotations["readOnlyHint"] != true || annotations["destructiveHint"] != false || annotations["idempotentHint"] != true || annotations["openWorldHint"] != false {
			t.Errorf("%s annotations = %v", name, annotations)
		}
		if tool["outputSchema"] != nil {
			t.Errorf("%s has an outputSchema on 2024-11-05", name)
		}
	}
	found := old.call(t, "search_symbols", map[string]any{"query": "app.Foo"})
	if !strings.Contains(resultText(found), `"app.Foo"`) || found["structuredContent"] != nil {
		t.Errorf("search_symbols = %v, want app.Foo as text alone", found)
	}

	// cappu.json appears while the server runs (`cappu init`): the next call
	// loads it and the client is told that the tools changed.
	config := `{"packageSources": ["` + repository.URL + `"]}`
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	old.call(t, "search_symbols", map[string]any{"query": "app.Foo"})
	if len(old.notifications) != 1 || old.notifications[0]["method"] != "notifications/tools/list_changed" {
		t.Fatalf("notifications = %v, want one tools/list_changed", old.notifications)
	}
	tools = old.tools(t)
	if tool := tools["latest_version"]; tool == nil || tool["annotations"].(map[string]any)["openWorldHint"] != true {
		t.Fatalf("latest_version after cappu.json appeared = %v", tool)
	}

	// A slow call (the repository does not answer), cancelled: no response,
	// and the server goes on serving.
	old.notifications = nil
	slow := old.send(t, "tools/call", map[string]any{
		"name":      "latest_version",
		"arguments": map[string]any{"coord": "org.acme:lib"},
		"_meta":     map[string]any{"progressToken": "slow"},
	})
	select {
	case path := <-requests:
		if path != "/org/acme/lib/maven-metadata.xml" {
			t.Errorf("the repository was asked for %s", path)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("latest_version never reached the repository; stderr:\n%s", old.stderr)
	}
	// The progress report is written from its own goroutine and dropped once
	// the call is cancelled: wait for it before cancelling.
	for len(old.notifications) == 0 {
		if !old.read(t) {
			t.Fatalf("the server closed stdout before reporting progress; stderr:\n%s", old.stderr)
		}
	}
	old.write(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": slow, "reason": "test"}})
	old.request(t, "ping", nil)
	if len(old.notifications) == 0 || old.notifications[0]["method"] != "notifications/progress" ||
		old.notifications[0]["params"].(map[string]any)["progressToken"] != "slow" {
		t.Errorf("notifications = %v, want the progress of the slow call", old.notifications)
	}
	found = old.call(t, "search_symbols", map[string]any{"query": "app.Foo"})
	if !strings.Contains(resultText(found), `"app.Foo"`) {
		t.Errorf("search_symbols after the cancellation = %v", found)
	}
	// At EOF the server exits without waiting for the repository, and it has
	// not answered the cancelled call.
	_ = old.stdin.Close()
	select {
	case <-old.exited:
		if old.exitErr != nil {
			t.Errorf("cappu mcp exited with %v; stderr:\n%s", old.exitErr, old.stderr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cappu mcp did not exit at EOF while the cancelled call waits for the repository")
	}
	for old.read(t) {
	}
	if resp, answered := old.responses[slow]; answered {
		t.Errorf("the cancelled call was answered: %v", resp)
	}

	// A client on 2025-06-18 gets an outputSchema for every tool and the
	// result as structuredContent next to the text.
	current := startMcpSession(t, dir, env)
	if result := current.initialize(t, "2025-06-18"); result["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want 2025-06-18", result["protocolVersion"])
	}
	tools = current.tools(t)
	if tools["latest_version"] == nil {
		t.Error("the project tools are missing with a cappu.json at start")
	}
	for name, tool := range tools {
		if schema, _ := tool["outputSchema"].(map[string]any); schema["type"] != "object" {
			t.Errorf("%s outputSchema = %v", name, tool["outputSchema"])
		}
	}
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"search_symbols", map[string]any{"query": "app.Foo"}},
		{"format", map[string]any{"file": foo}},
	} {
		result := current.call(t, call.name, call.args)
		structured, _ := result["structuredContent"].(map[string]any)
		var fromText map[string]any
		if err := json.Unmarshal([]byte(resultText(result)), &fromText); err != nil || structured == nil || !reflect.DeepEqual(structured, fromText) {
			t.Errorf("%s = %v, want structuredContent equal to the text", call.name, result)
		}
	}
}
