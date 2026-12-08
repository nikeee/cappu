package dapserver

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/config"
)

// driver speaks DAP to an in-process session over pipes, correlating responses
// by request_seq and letting the test await named events.
type driver struct {
	in  io.Writer
	all chan map[string]any
	buf []map[string]any
	seq int

	outMu   sync.Mutex
	outText string // accumulated `output` event text, for asserting program stdout
}

func (d *driver) output() string {
	d.outMu.Lock()
	defer d.outMu.Unlock()
	return d.outText
}

func newDriver(in io.Writer, out io.Reader) *driver {
	d := &driver{in: in, all: make(chan map[string]any, 64)}
	go func() {
		br := bufio.NewReader(out)
		for {
			length := -1
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimRight(line, "\r\n")
				if line == "" {
					break
				}
				if n, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(n), "Content-Length") {
					length, _ = strconv.Atoi(strings.TrimSpace(v))
				}
			}
			body := make([]byte, length)
			if _, err := io.ReadFull(br, body); err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(body, &m) == nil {
				if m["event"] == "output" {
					if b, ok := m["body"].(map[string]any); ok {
						if s, ok := b["output"].(string); ok {
							d.outMu.Lock()
							d.outText += s
							d.outMu.Unlock()
						}
					}
				}
				d.all <- m
			}
		}
	}()
	return d
}

func (d *driver) send(cmd string, args any) int {
	d.seq++
	msg := map[string]any{"seq": d.seq, "type": "request", "command": cmd}
	if args != nil {
		msg["arguments"] = args
	}
	body, _ := json.Marshal(msg)
	fmt.Fprintf(d.in, "Content-Length: %d\r\n\r\n%s", len(body), body)
	return d.seq
}

func (d *driver) take(t *testing.T, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	for i, m := range d.buf {
		if pred(m) {
			d.buf = append(d.buf[:i], d.buf[i+1:]...)
			return m
		}
	}
	for {
		select {
		case m := <-d.all:
			if pred(m) {
				return m
			}
			d.buf = append(d.buf, m)
		case <-time.After(30 * time.Second):
			for _, m := range d.buf {
				t.Logf("buffered: %v", m)
			}
			t.Fatal("timeout waiting for DAP message")
		}
	}
}

func (d *driver) request(t *testing.T, cmd string, args any) map[string]any {
	t.Logf("-> request %s", cmd)
	seq := d.send(cmd, args)
	return d.take(t, func(m map[string]any) bool {
		return m["type"] == "response" && int(m["request_seq"].(float64)) == seq
	})
}

func (d *driver) event(t *testing.T, name string) map[string]any {
	t.Logf("-> waitEvent %s", name)
	return d.take(t, func(m map[string]any) bool { return m["type"] == "event" && m["event"] == name })
}

// localsAt reads the Locals of the top frame of threadID as a name->value map,
// asserting the frame is line 8 of example.App.main.
func (d *driver) localsAt(t *testing.T, threadID int) map[string]string {
	t.Helper()
	stack := d.request(t, "stackTrace", map[string]any{"threadId": threadID})
	top := stack["body"].(map[string]any)["stackFrames"].([]any)[0].(map[string]any)
	if int(top["line"].(float64)) != 8 {
		t.Fatalf("top frame line %v", top["line"])
	}
	if top["name"] != "example.App.main" {
		t.Fatalf("top frame name %v", top["name"])
	}
	scopes := d.request(t, "scopes", map[string]any{"frameId": int(top["id"].(float64))})
	ref := int(scopes["body"].(map[string]any)["scopes"].([]any)[0].(map[string]any)["variablesReference"].(float64))
	vars := d.request(t, "variables", map[string]any{"variablesReference": ref})
	byName := map[string]string{}
	for _, v := range vars["body"].(map[string]any)["variables"].([]any) {
		vm := v.(map[string]any)
		byName[vm["name"].(string)] = vm["value"].(string)
	}
	return byName
}

// TestDebugAppLive drives a full DAP session against a real JVM: threads, a
// breakpoint hit on each loop iteration with the expected local values,
// stepping, then continue-to-completion with output and termination.
// Self-skips without a JDK.
func TestDebugAppLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	work := filepath.Join(t.TempDir(), "debug-app")
	src := filepath.Join("..", "..", "..", "examples", "debug-app")
	if err := os.CopyFS(work, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", work)
	if err != nil {
		t.Fatal(err)
	}
	appJava := filepath.Join(work, "src", "main", "java", "example", "App.java")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _ = Run(cfg, inR, outW) }()
	defer func() { _ = inW.Close() }()
	d := newDriver(inW, outR)

	initialize := d.request(t, "initialize", map[string]any{"adapterID": "cappu"})
	if initialize["success"] != true {
		t.Fatal("initialize failed")
	}
	capabilities := initialize["body"].(map[string]any)
	for _, name := range []string{
		"supportsSetVariable", "supportsEvaluateForHovers", "supportsConditionalBreakpoints",
		"supportsHitConditionalBreakpoints", "supportsLogPoints", "supportsExceptionInfoRequest",
	} {
		if capabilities[name] != true {
			t.Fatalf("capability %s missing: %v", name, capabilities)
		}
	}
	// The client offers these as exception breakpoints; "uncaught" is on by default.
	filters := capabilities["exceptionBreakpointFilters"].([]any)
	if len(filters) != 2 || filters[0].(map[string]any)["filter"] != "caught" || filters[0].(map[string]any)["default"] != nil ||
		filters[1].(map[string]any)["filter"] != "uncaught" || filters[1].(map[string]any)["default"] != true {
		t.Fatalf("exception filters %v", filters)
	}
	d.event(t, "initialized")
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.request(t, "setBreakpoints", map[string]any{
		"source":      map[string]any{"path": appJava},
		"breakpoints": []map[string]any{{"line": 8}},
	})
	d.request(t, "configurationDone", nil)

	// Breakpoint on line 8 (`sum += squared;`) is hit once per loop iteration,
	// BEFORE the add runs: (i, squared, sum) = (1,1,0), (2,4,1), (3,9,5).
	expected := []map[string]string{
		{"i": "1", "squared": "1", "sum": "0"},
		{"i": "2", "squared": "4", "sum": "1"},
		{"i": "3", "squared": "9", "sum": "5"},
	}
	threadID := -1
	for hit, want := range expected {
		stopped := d.event(t, "stopped")
		body := stopped["body"].(map[string]any)
		if body["reason"] != "breakpoint" {
			t.Fatalf("hit %d: stop reason %v", hit, body["reason"])
		}
		threadID = int(body["threadId"].(float64))

		if hit == 0 {
			threads := d.request(t, "threads", map[string]any{})
			hasMain := false
			for _, th := range threads["body"].(map[string]any)["threads"].([]any) {
				if th.(map[string]any)["name"] == "main" {
					hasMain = true
				}
			}
			if !hasMain {
				t.Fatal("no thread named main")
			}
		}

		byName := d.localsAt(t, threadID)
		for k, v := range want {
			if byName[k] != v {
				t.Fatalf("hit %d local %s = %q, want %q", hit, k, byName[k], v)
			}
		}
		// The main(String[] args) parameter is an array local; it renders as its
		// type with the length in it.
		if hit == 0 && byName["args"] != "java.lang.String[0]" {
			t.Fatalf("args local = %q", byName["args"])
		}

		if hit < len(expected)-1 {
			d.request(t, "continue", map[string]any{"threadId": threadID})
		}
	}

	// From the last hit, step over one line and confirm another stop, then run
	// to completion.
	d.request(t, "next", map[string]any{"threadId": threadID})
	if d.event(t, "stopped")["body"].(map[string]any)["reason"] != "step" {
		t.Fatal("expected a step stop")
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.event(t, "terminated")
	// sum = 1 + 4 + 9 = 14, printed by the program before it exits.
	if !strings.Contains(d.output(), "sum=14") {
		t.Fatalf("program output = %q", d.output())
	}

	d.request(t, "disconnect", nil)
}

// startDebugApp copies examples/debug-app to a temp dir and starts an in-process
// DAP session over pipes, returning a driver. Self-skips without a JDK.
func startDebugApp(t *testing.T) *driver {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	work := filepath.Join(t.TempDir(), "debug-app")
	if err := os.CopyFS(work, os.DirFS(filepath.Join("..", "..", "..", "examples", "debug-app"))); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", work)
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _ = Run(cfg, inR, outW) }()
	t.Cleanup(func() { _ = inW.Close() })
	return newDriver(inW, outR)
}

// TestDebugAppStopOnEntry launches with no breakpoints; the debugger stops on
// the first line of main, then runs to completion. The -D vm arg proves the JVM
// accepts caller JVM flags (the program still runs).
func TestDebugAppStopOnEntry(t *testing.T) {
	d := startDebugApp(t)
	if d.request(t, "initialize", map[string]any{"adapterID": "cappu"})["success"] != true {
		t.Fatal("initialize failed")
	}
	d.event(t, "initialized")
	launch := d.request(t, "launch", map[string]any{
		"stopOnEntry": true,
		"vmArgs":      []string{"-Dcappu.dap=on"},
	})
	if launch["success"] != true {
		t.Fatal("launch failed")
	}
	d.request(t, "configurationDone", nil)

	stopped := d.event(t, "stopped")
	if stopped["body"].(map[string]any)["reason"] != "entry" {
		t.Fatalf("stop reason %v", stopped["body"])
	}
	threadID := int(stopped["body"].(map[string]any)["threadId"].(float64))
	top := d.request(t, "stackTrace", map[string]any{"threadId": threadID})["body"].(map[string]any)["stackFrames"].([]any)[0].(map[string]any)
	if top["name"] != "example.App.main" || int(top["line"].(float64)) != 5 {
		t.Fatalf("entry frame %+v", top) // line 5: `int sum = 0;`
	}

	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "sum=14") {
		t.Fatalf("program output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}

// A client that has nothing to configure may send configurationDone before
// launch. The debuggee starts suspended, so the launch has to resume it, or
// the program never runs.
func TestDebugAppConfigurationDoneBeforeLaunch(t *testing.T) {
	d := startDebugApp(t)
	if d.request(t, "initialize", map[string]any{"adapterID": "cappu"})["success"] != true {
		t.Fatal("initialize failed")
	}
	d.event(t, "initialized")
	d.request(t, "configurationDone", nil)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "sum=14") {
		t.Fatalf("program output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}
