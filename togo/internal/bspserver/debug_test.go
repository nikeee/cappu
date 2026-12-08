package bspserver

// Tests of debugSession/start (issue #50): the debug adapter a BSP client gets
// the address of, and the program its launch runs.

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	jtest "github.com/nikeee/cappu/internal/testing"
	"github.com/nikeee/cappu/internal/wire"
)

// The server says it debugs Java, and both targets can be debugged.
func TestDebugIsAdvertised(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M {}")
	write(t, filepath.Join(dir, "src/test/java/app/MTest.java"), "package app; class MTest {}")
	c := start(t, dir)
	var init struct {
		Capabilities struct {
			DebugProvider struct {
				LanguageIDs []string `json:"languageIds"`
			} `json:"debugProvider"`
		} `json:"capabilities"`
	}
	res, _ := c.call("build/initialize", map[string]any{})
	_ = json.Unmarshal(res, &init)
	if got := init.Capabilities.DebugProvider.LanguageIDs; len(got) != 1 || got[0] != "java" {
		t.Errorf("debugProvider languageIds %v, want [java]", got)
	}
	var targets struct {
		Targets []struct {
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"targets"`
	}
	res, _ = c.call("workspace/buildTargets", nil)
	_ = json.Unmarshal(res, &targets)
	if len(targets.Targets) != 2 || !targets.Targets[0].Capabilities["canDebug"] || !targets.Targets[1].Capabilities["canDebug"] {
		t.Errorf("targets %s, want both with canDebug", res)
	}
}

// debugLaunch maps the request's target and data to the launch the session
// runs: the main target a main class (the one buildTarget/run picks without
// data), the test target the JUnit tests, of one class or method when the
// data selects them. scala-attach-remote has none: the client attaches.
func TestDebugLaunch(t *testing.T) {
	cfg, err := config.Load("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(cfg)
	main, test := []targetID{s.id("main")}, []targetID{s.id("test")}
	for _, c := range []struct {
		name     string
		targets  []targetID
		dataKind string
		data     string
		want     *dap.LaunchArguments
		err      string
	}{
		{"main", main, "", "", &dap.LaunchArguments{}, ""},
		{"test", test, "", "", &dap.LaunchArguments{Test: true}, ""},
		{"main class", main, "scala-main-class", `{"class": "app.M", "arguments": ["a", "b"], "jvmOptions": ["-Dk=v"], "environmentVariables": ["E=1", "bad"]}`,
			&dap.LaunchArguments{MainClass: "app.M", Args: []string{"a", "b"}, VMArgs: []string{"-Dk=v"}, Env: map[string]string{"E": "1"}}, ""},
		{"suite", test, "scala-test-suites", `["app.MTest"]`, &dap.LaunchArguments{Test: true, TestClass: "app.MTest"}, ""},
		{"no suites", test, "scala-test-suites", `[]`, &dap.LaunchArguments{Test: true}, ""},
		{"selected class", test, "scala-test-suites-selection", `{"suites": [{"className": "app.MTest", "tests": []}], "jvmOptions": [], "environmentVariables": []}`,
			&dap.LaunchArguments{Test: true, TestClass: "app.MTest", VMArgs: []string{}, Env: map[string]string{}}, ""},
		{"selected method", test, "scala-test-suites-selection", `{"suites": [{"className": "app.MTest", "tests": ["adds"]}], "jvmOptions": ["-Dk=v"], "environmentVariables": ["E=1"]}`,
			&dap.LaunchArguments{Test: true, TestClass: "app.MTest", TestMethod: "adds", VMArgs: []string{"-Dk=v"}, Env: map[string]string{"E": "1"}}, ""},
		{"attach", main, "scala-attach-remote", `{}`, nil, ""},
		{"attach from test", test, "scala-attach-remote", `{}`, nil, ""},
		{"no target", nil, "", "", nil, "one target"},
		{"two targets", append(main, test...), "", "", nil, "one target"},
		{"unknown target", []targetID{{URI: "file:///elsewhere?id=main"}}, "", "", nil, "not a target of this server"},
		{"main class of test", test, "scala-main-class", `{"class": "app.M"}`, nil, "the main target"},
		{"suites of main", main, "scala-test-suites", `["app.MTest"]`, nil, "the test target"},
		{"two suites", test, "scala-test-suites", `["app.ATest", "app.BTest"]`, nil, "one test class"},
		{"two selected suites", test, "scala-test-suites-selection", `{"suites": [{"className": "app.ATest", "tests": []}, {"className": "app.BTest", "tests": []}]}`, nil, "one test class"},
		{"two methods", test, "scala-test-suites-selection", `{"suites": [{"className": "app.MTest", "tests": ["a", "b"]}]}`, nil, "one test class"},
		{"unknown kind", main, "scala-main-classes", `{}`, nil, "scala-main-classes"},
	} {
		if c.want != nil {
			c.want.Cwd = cfg.BaseDir // as buildTarget/run
		}
		got, rerr := s.debugLaunch(debugSessionParams{Targets: c.targets, DataKind: c.dataKind, Data: json.RawMessage(c.data)})
		switch {
		case c.err != "" && (rerr == nil || rerr.Code != -32602 || !strings.Contains(rerr.Message, c.err)):
			t.Errorf("%s: error %v, want invalid params saying %q", c.name, rerr, c.err)
		case c.err == "" && rerr != nil:
			t.Errorf("%s: %v", c.name, rerr.Message)
		case c.err == "" && !reflect.DeepEqual(got, c.want):
			t.Errorf("%s: launch %+v, want %+v", c.name, got, c.want)
		}
	}
}

// dapClient speaks DAP to the address debugSession/start answered with.
type dapClient struct {
	t      *testing.T
	conn   net.Conn
	framer *wire.Framer
	seq    int
	msgs   chan map[string]any
	held   []map[string]any // events read while waiting for something else
	output string
}

// startDebugSession sends debugSession/start and connects to the address in
// its answer, which must be a loopback tcp:// URI.
func startDebugSession(t *testing.T, c *client, params map[string]any) *dapClient {
	t.Helper()
	res, _ := c.call("debugSession/start", params)
	var address struct {
		URI string `json:"uri"`
	}
	_ = json.Unmarshal(res, &address)
	host, ok := strings.CutPrefix(address.URI, "tcp://127.0.0.1:")
	if !ok {
		t.Fatalf("debugSession/start answered %s, want a tcp://127.0.0.1: URI", res)
	}
	conn, err := net.Dial("tcp", "127.0.0.1:"+host)
	if err != nil {
		t.Fatal(err)
	}
	d := &dapClient{t: t, conn: conn, framer: wire.NewFramer(conn, conn), msgs: make(chan map[string]any, 256)}
	go func() {
		defer close(d.msgs)
		for {
			body, err := d.framer.Read()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(body, &m) == nil {
				d.msgs <- m
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return d
}

// next returns the next message for which want holds, keeping the events it
// passes over for a later wait.
func (d *dapClient) next(want func(map[string]any) bool) map[string]any {
	d.t.Helper()
	for i, m := range d.held {
		if want(m) {
			d.held = append(d.held[:i], d.held[i+1:]...)
			return m
		}
	}
	for {
		select {
		case m, ok := <-d.msgs:
			if !ok {
				d.t.Fatal("the debug adapter closed the connection")
			}
			if m["event"] == "output" {
				d.output += m["body"].(map[string]any)["output"].(string)
			}
			if want(m) {
				return m
			}
			d.held = append(d.held, m)
		case <-time.After(time.Minute):
			d.t.Fatal("no message from the debug adapter for a minute")
		}
	}
}

func (d *dapClient) request(command string, args any) map[string]any {
	d.t.Helper()
	d.seq++
	seq := d.seq
	body, _ := json.Marshal(map[string]any{"seq": seq, "type": "request", "command": command, "arguments": args})
	if err := d.framer.Write(body); err != nil {
		d.t.Fatal(err)
	}
	resp := d.next(func(m map[string]any) bool { return m["type"] == "response" && m["request_seq"] == float64(seq) })
	if resp["success"] != true {
		d.t.Fatalf("%s failed: %v", command, resp["message"])
	}
	return resp
}

func (d *dapClient) event(name string) map[string]any {
	d.t.Helper()
	return d.next(func(m map[string]any) bool { return m["type"] == "event" && m["event"] == name })
}

// stoppedAt waits for a stopped event and returns its thread and the name and
// line of the top frame.
func (d *dapClient) stoppedAt() (thread any, name string, line int) {
	d.t.Helper()
	stopped := d.event("stopped")["body"].(map[string]any)
	stack := d.request("stackTrace", map[string]any{"threadId": stopped["threadId"]})
	top := stack["body"].(map[string]any)["stackFrames"].([]any)[0].(map[string]any)
	return stopped["threadId"], top["name"].(string), int(top["line"].(float64))
}

// lineOf is the 1-based line of the first line of source that contains marker.
func lineOf(t *testing.T, source, marker string) int {
	t.Helper()
	for i, line := range strings.Split(source, "\n") {
		if strings.Contains(line, marker) {
			return i + 1
		}
	}
	t.Fatalf("no %q in the source", marker)
	return 0
}

const debugMainSource = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    if (a.length > 2) {
      java.nio.file.Files.writeString(java.nio.file.Path.of(a[2]), "" + ProcessHandle.current().pid());
    }
    String got = a[0] + a[1] + System.getProperty("k") + System.getenv("E");
    System.out.println("DIR " + System.getProperty("user.dir"));
    System.out.println("GOT " + got); // STOP
  }
}
`

// A client starts a debug session on the main target, connects to its address
// and gets the adapter's initialized event; the launch it sends runs the main
// class, arguments, JVM options and environment of the request's data in the
// project's directory (as buildTarget/run does), stops at a breakpoint and
// runs to its end.
func TestDebugSessionLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "src/main/java/app/M.java")
	write(t, path, debugMainSource)
	write(t, filepath.Join(dir, "src/main/java/app/Other.java"), "package app; public class Other { public static void main(String[] a) { System.out.println(\"OTHER\"); } }")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	d := startDebugSession(t, c, map[string]any{
		"targets":  []targetID{{URI: pathToURI(dir) + "?id=main"}},
		"dataKind": "scala-main-class",
		"data":     map[string]any{"class": "app.M", "arguments": []string{"x", "y"}, "jvmOptions": []string{"-Dk=v"}, "environmentVariables": []string{"E=1"}},
	})
	d.request("initialize", map[string]any{"adapterID": "cappu"})
	d.event("initialized")
	d.request("setBreakpoints", map[string]any{"source": map[string]any{"path": path}, "breakpoints": []map[string]any{{"line": lineOf(t, debugMainSource, "STOP")}}})
	d.request("launch", map[string]any{"mainClass": "app.Other"})
	d.request("configurationDone", nil)
	thread, name, line := d.stoppedAt()
	if name != "app.M.main" || line != lineOf(t, debugMainSource, "STOP") {
		t.Fatalf("stopped in %s at line %d, want the breakpoint in app.M.main", name, line)
	}
	d.request("continue", map[string]any{"threadId": thread})
	exited := d.event("exited")["body"].(map[string]any)
	d.event("terminated")
	if exited["exitCode"] != float64(0) || !strings.Contains(d.output, "GOT xyv1") || strings.Contains(d.output, "OTHER") {
		t.Errorf("exit code %v, output %q, want 0 and GOT xyv1", exited["exitCode"], d.output)
	}
	if real, _ := filepath.EvalSymlinks(dir); !strings.Contains(d.output, "DIR "+real) {
		t.Errorf("output %q, want the program run in %s", d.output, real)
	}
	d.request("disconnect", nil)
}

const debugCalcSource = `package app;
public class Calc {
  static int add(int a, int b) {
    return a + b;
  }
}
`

const debugCalcTestSource = `package app;

import org.junit.jupiter.api.Test;
import static org.junit.jupiter.api.Assertions.assertEquals;

class CalcTest {
  @Test
  void adds() {
    System.out.println("RAN adds"); // TEST
    assertEquals(5, Calc.add(2, 3));
  }

  @Test
  void fails() {
    System.out.println("RAN fails");
    assertEquals(1, Calc.add(1, 1));
  }
}
`

// A debug session on the test target runs the JUnit tests the data selects
// under the debugger: one method of one class here, which stops at a
// breakpoint and passes. The tests compile without `cappu install`: the
// console launcher, which bundles the Jupiter API, stands in for the
// installed test jars.
func TestDebugSessionTestTargetLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := jtest.ConsoleLauncherJar(cfg)
	if err != nil {
		t.Skipf("could not fetch the console launcher: %v", err)
	}
	jar, err := os.ReadFile(launcher)
	if err != nil {
		t.Fatal(err)
	}
	testPath := filepath.Join(dir, "src/test/java/app/CalcTest.java")
	write(t, filepath.Join(dir, "src/main/java/app/Calc.java"), debugCalcSource)
	write(t, testPath, debugCalcTestSource)
	write(t, filepath.Join(dir, ".cappu/lib/test-classes/junit.jar"), string(jar))
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	d := startDebugSession(t, c, map[string]any{
		"targets":  []targetID{{URI: pathToURI(dir) + "?id=test"}},
		"dataKind": "scala-test-suites-selection",
		"data":     map[string]any{"suites": []map[string]any{{"className": "app.CalcTest", "tests": []string{"adds"}}}, "jvmOptions": []string{}, "environmentVariables": []string{}},
	})
	d.request("initialize", map[string]any{"adapterID": "cappu"})
	d.event("initialized")
	d.request("setBreakpoints", map[string]any{"source": map[string]any{"path": testPath}, "breakpoints": []map[string]any{{"line": lineOf(t, debugCalcTestSource, "TEST")}}})
	d.request("launch", map[string]any{})
	d.request("configurationDone", nil)
	thread, name, line := d.stoppedAt()
	if name != "app.CalcTest.adds" || line != lineOf(t, debugCalcTestSource, "TEST") {
		t.Fatalf("stopped in %s at line %d, want the breakpoint in app.CalcTest.adds", name, line)
	}
	d.request("continue", map[string]any{"threadId": thread})
	exited := d.event("exited")["body"].(map[string]any)
	d.event("terminated")
	if exited["exitCode"] != float64(0) || !strings.Contains(d.output, "RAN adds") || strings.Contains(d.output, "RAN fails") {
		t.Errorf("exit code %v, output %q, want 0 and only the adds test", exited["exitCode"], d.output)
	}
	d.request("disconnect", nil)
}

// A client that never connects finds the port closed once the wait is over.
func TestDebugSessionNobodyConnects(t *testing.T) {
	old := debugAcceptTimeout
	debugAcceptTimeout = 100 * time.Millisecond
	t.Cleanup(func() { debugAcceptTimeout = old })
	dir := t.TempDir()
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	res, _ := c.call("debugSession/start", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}})
	var address struct {
		URI string `json:"uri"`
	}
	_ = json.Unmarshal(res, &address)
	host, ok := strings.CutPrefix(address.URI, "tcp://")
	if !ok {
		t.Fatalf("debugSession/start answered %s, want a tcp:// URI", res)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		conn, err := net.Dial("tcp", host)
		if err != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("%s still takes connections", host)
		}
	}
}

// The end of the server ends its debug sessions and their programs: a
// program stopped at a breakpoint does not stay behind.
func TestServerEndEndsDebugSessionsLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	if runtime.GOOS == "windows" {
		t.Skip("signal 0 does not probe a process on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "src/main/java/app/M.java")
	write(t, path, debugMainSource)
	pidFile := filepath.Join(t.TempDir(), "pid")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	d := startDebugSession(t, c, map[string]any{
		"targets":  []targetID{{URI: pathToURI(dir) + "?id=main"}},
		"dataKind": "scala-main-class",
		"data":     map[string]any{"class": "app.M", "arguments": []string{"x", "y", pidFile}, "jvmOptions": []string{}},
	})
	d.request("initialize", map[string]any{"adapterID": "cappu"})
	d.event("initialized")
	d.request("setBreakpoints", map[string]any{"source": map[string]any{"path": path}, "breakpoints": []map[string]any{{"line": lineOf(t, debugMainSource, "STOP")}}})
	d.request("launch", map[string]any{})
	d.request("configurationDone", nil)
	d.stoppedAt()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(string(b))
	alive := func() bool {
		p, err := os.FindProcess(pid)
		return err == nil && p.Signal(syscall.Signal(0)) == nil
	}
	if !alive() {
		t.Fatalf("the program %d is not running at the breakpoint", pid)
	}
	c.call("build/shutdown", nil)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "build/exit"})
	select {
	case err := <-c.done:
		if err != nil {
			t.Fatalf("exit after shutdown: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the server did not end")
	}
	for deadline := time.Now().Add(10 * time.Second); alive(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the program %d still runs after the server ended", pid)
		}
	}
}

const apartMainSource = `package app;
public class S {
  public static void main(String[] a) throws Exception {
    System.out.println("start"); // STOP
    System.out.println("SAYS " + new Later().say());
  }
}
`

func laterSource(word string) string {
	return "package app;\npublic class Later { String say() { return \"" + word + "\"; } }\n"
}

// Each debug session builds in a tree of its own: a session started after an
// edit does not rebuild the classes an earlier one runs from, which prints
// what it was built from. The trees go with the sessions.
func TestDebugSessionsBuildApartLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "src/main/java/app/S.java")
	write(t, path, apartMainSource)
	write(t, filepath.Join(dir, "src/main/java/app/Later.java"), laterSource("OLD"))
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	open := func() *dapClient {
		d := startDebugSession(t, c, map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}})
		d.request("initialize", map[string]any{"adapterID": "cappu"})
		d.event("initialized")
		d.request("setBreakpoints", map[string]any{"source": map[string]any{"path": path}, "breakpoints": []map[string]any{{"line": lineOf(t, apartMainSource, "STOP")}}})
		d.request("launch", map[string]any{})
		d.request("configurationDone", nil)
		return d
	}
	first := open()
	thread1, _, _ := first.stoppedAt()
	write(t, filepath.Join(dir, "src/main/java/app/Later.java"), laterSource("NEW"))
	second := open()
	thread2, _, _ := second.stoppedAt()
	for _, s := range []struct {
		d      *dapClient
		thread any
		want   string
	}{{first, thread1, "SAYS OLD"}, {second, thread2, "SAYS NEW"}} {
		s.d.request("continue", map[string]any{"threadId": s.thread})
		s.d.event("terminated")
		if !strings.Contains(s.d.output, s.want) {
			t.Errorf("output %q, want %s", s.d.output, s.want)
		}
	}
	c.call("build/shutdown", nil)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "build/exit"})
	<-c.done
	if left, _ := os.ReadDir(filepath.Join(dir, ".cappu", "debug-build")); len(left) != 0 {
		t.Errorf("%s is left behind after the sessions", left[0].Name())
	}
}

// A debug session on the test target writes no JUnit reports, whatever
// testOptions.outputFormat says: the project's reportsDir is the one
// buildTarget/test empties before its run and reads back after it, and
// nobody reads the reports of a debug run, whose results arrive as output.
func TestDebugTestSessionWritesNoReportsLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{"testOptions": {"outputFormat": "junit"}}`)
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := jtest.ConsoleLauncherJar(cfg)
	if err != nil {
		t.Skipf("could not fetch the console launcher: %v", err)
	}
	jar, err := os.ReadFile(launcher)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "src/main/java/app/Calc.java"), debugCalcSource)
	write(t, filepath.Join(dir, "src/test/java/app/CalcTest.java"), debugCalcTestSource)
	write(t, filepath.Join(dir, ".cappu/lib/test-classes/junit.jar"), string(jar))
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	d := startDebugSession(t, c, map[string]any{
		"targets":  []targetID{{URI: pathToURI(dir) + "?id=test"}},
		"dataKind": "scala-test-suites",
		"data":     []string{"app.CalcTest"},
	})
	d.request("initialize", map[string]any{"adapterID": "cappu"})
	d.event("initialized")
	d.request("launch", map[string]any{})
	d.request("configurationDone", nil)
	d.event("terminated")
	d.request("disconnect", nil)
	if !strings.Contains(d.output, "RAN adds") {
		t.Fatalf("output %q, want the tests run", d.output)
	}
	if reports, _ := filepath.Glob(filepath.Join(cfg.ResolvePath(cfg.TestOptions.ReportsDir), "TEST-*.xml")); len(reports) != 0 {
		t.Errorf("the debug run wrote %v into the project's reportsDir", reports)
	}
}
