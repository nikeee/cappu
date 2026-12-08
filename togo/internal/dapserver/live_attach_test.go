package dapserver

// Live tests of the attach request of issue #62: the session connects to a
// JVM it did not start, and a disconnect leaves that JVM running unless it is
// asked to end it.

import (
	"bufio"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/packages"
	jtest "github.com/nikeee/cappu/internal/testing"
)

// external is a JVM started outside the adapter with the JDWP agent listening.
type external struct {
	cmd  *exec.Cmd
	port int

	mu     sync.Mutex
	stdout string
	ready  chan struct{} // closed when the program printed "ready"
	exited chan struct{} // closed when the process ended
}

func (e *external) output() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stdout
}

// waitExit waits for the process to end and returns its exit code.
func (e *external) waitExit(t *testing.T) int {
	t.Helper()
	select {
	case <-e.exited:
		return e.cmd.ProcessState.ExitCode()
	case <-time.After(30 * time.Second):
		t.Fatalf("the program did not end; output %q", e.output())
		return 0
	}
}

// startExternal compiles the project's sources with javac -g and runs
// mainClass under an agent that listens (server=y) with the given suspend.
func startExternal(t *testing.T, dir, mainClass, suspend string, classPath ...string) *external {
	t.Helper()
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "classes")
	cp := strings.Join(append([]string{out}, classPath...), string(os.PathListSeparator))
	javac := exec.Command("javac", "-g", "-d", out, "-cp", cp, "-sourcepath", filepath.Join(dir, "src", "main", "java"),
		filepath.Join(dir, "src", "main", "java", filepath.FromSlash(strings.ReplaceAll(mainClass, ".", "/"))+".java"))
	if b, err := javac.CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, b)
	}
	cmd := exec.Command(jtest.ResolveJava(cfg),
		"-agentlib:jdwp=transport=dt_socket,server=y,suspend="+suspend+",address=127.0.0.1:0",
		"-cp", cp, mainClass)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	e := &external{cmd: cmd, ready: make(chan struct{}), exited: make(chan struct{})}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-e.exited
	})
	r := bufio.NewReader(stdout)
	line, err := r.ReadString('\n')
	m := listeningRe.FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("no listening line from the agent: %q %v", line, err)
	}
	e.port, _ = strconv.Atoi(m[1])
	go func() {
		defer close(e.exited)
		readyClosed := false
		for {
			line, err := r.ReadString('\n')
			e.mu.Lock()
			e.stdout += line
			e.mu.Unlock()
			if strings.TrimSpace(line) == "ready" && !readyClosed {
				close(e.ready)
				readyClosed = true
			}
			if err != nil {
				break
			}
		}
		_ = cmd.Wait()
	}()
	return e
}

const attachSource = `package app;

public class M {
  public static void main(String[] a) {
    int n = 41;
    n++; // BREAK
    System.out.println("done " + n);
  }
}
`

// Attaching to a JVM that waits for a debugger (suspend=y) stops at a
// breakpoint set before the attach; a disconnect detaches, and the program
// runs to its end on its own.
func TestDebugAttachSuspendedLive(t *testing.T) {
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               `{}`,
		"src/main/java/app/M.java": attachSource,
	}, nil)
	vm := startExternal(t, dir, "app.M", "y")
	path := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	d.setBreakpoints(t, path, markerLine(t, attachSource, "BREAK"))
	if attach := d.request(t, "attach", map[string]any{"port": vm.port}); attach["success"] != true {
		t.Fatalf("attach failed: %v", attach["message"])
	}
	d.request(t, "configurationDone", nil)

	_, top := d.stoppedTop(t)
	source, _ := top["source"].(map[string]any)
	if top["reason"] != "breakpoint" || source["path"] != path || int(top["line"].(float64)) != markerLine(t, attachSource, "BREAK") {
		t.Fatalf("stop %v at %v line %v", top["reason"], source, top["line"])
	}
	d.evalResults(t, top, [][2]string{{"n", "41"}})

	if resp := d.request(t, "disconnect", nil); resp["success"] != true {
		t.Fatalf("disconnect failed: %v", resp["message"])
	}
	if code := vm.waitExit(t); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if !strings.Contains(vm.output(), "done 42") {
		t.Errorf("program output = %q", vm.output())
	}
}

const loopSource = `package app;

public class Loop {
  static volatile int ticks;

  public static void main(String[] a) throws Exception {
    System.out.println("ready");
    while (true) {
      ticks++; // TICK
      Thread.sleep(20);
    }
  }
}
`

// Attaching to a JVM that is already running (suspend=n, so no start event
// comes) works with a configurationDone sent first, stops at a breakpoint in
// code that runs, and terminateDebuggee ends the program.
func TestDebugAttachRunningLive(t *testing.T) {
	d, dir := startFiles(t, map[string]string{
		"cappu.json":                  `{}`,
		"src/main/java/app/Loop.java": loopSource,
	}, nil)
	vm := startExternal(t, dir, "app.Loop", "n")
	select {
	case <-vm.ready:
	case <-time.After(30 * time.Second):
		t.Fatalf("the program did not start; output %q", vm.output())
	}
	path := filepath.Join(dir, "src", "main", "java", "app", "Loop.java")
	d.setBreakpoints(t, path, markerLine(t, loopSource, "TICK"))
	d.request(t, "configurationDone", nil)
	if attach := d.request(t, "attach", map[string]any{"hostName": "127.0.0.1", "port": vm.port}); attach["success"] != true {
		t.Fatalf("attach failed: %v", attach["message"])
	}

	_, top := d.stoppedTop(t)
	if top["reason"] != "breakpoint" || int(top["line"].(float64)) != markerLine(t, loopSource, "TICK") {
		t.Fatalf("stop %v at line %v", top["reason"], top["line"])
	}
	if ticks := d.evalOK(t, top, "ticks")["result"].(string); ticks == "" || ticks == "-1" {
		t.Errorf("ticks = %q", ticks)
	}

	if resp := d.request(t, "disconnect", map[string]any{"terminateDebuggee": true}); resp["success"] != true {
		t.Fatalf("disconnect failed: %v", resp["message"])
	}
	vm.waitExit(t)
	d.event(t, "terminated")
}

// An attach without a port, to a port nothing listens on, or to one that does
// not speak JDWP fails with what went wrong.
func TestAttachFailures(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"cappu.json": `{}`})
	defer func(timeout time.Duration) { attachTimeout = timeout }(attachTimeout)
	attachTimeout = 500 * time.Millisecond

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()
	silentPort := silent.Addr().(*net.TCPAddr).Port

	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "attach needs the port"},
		{map[string]any{"hostName": "127.0.0.1", "port": closedPort}, "could not attach to 127.0.0.1:" + strconv.Itoa(closedPort)},
		{map[string]any{"hostName": "127.0.0.1", "port": silentPort}, "could not attach to 127.0.0.1:" + strconv.Itoa(silentPort)},
	} {
		d := startSession(t, dir, nil)
		attach := d.request(t, "attach", c.args)
		if message, _ := attach["message"].(string); attach["success"] != false || !strings.Contains(message, c.want) {
			t.Errorf("attach %v: success %v message %q, want an error with %q", c.args, attach["success"], message, c.want)
		}
	}
}

// An attach waits up to attachTimeout for the connection and the handshake.
// A disconnect meanwhile ends that wait instead of queueing behind it.
func TestDisconnectCancelsAPendingAttach(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"cappu.json": `{}`})
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()

	d := startSession(t, dir, nil)
	attach := d.send("attach", map[string]any{"hostName": "127.0.0.1", "port": silent.Addr().(*net.TCPAddr).Port})
	start := time.Now()
	if disconnect := d.request(t, "disconnect", nil); disconnect["success"] != true {
		t.Fatalf("disconnect failed: %v", disconnect["message"])
	}
	response := d.take(t, func(m map[string]any) bool {
		return m["type"] == "response" && int(m["request_seq"].(float64)) == attach
	})
	if elapsed := time.Since(start); elapsed > attachTimeout/2 {
		t.Errorf("disconnect and attach answered after %v, the attach's wait is %v", elapsed, attachTimeout)
	}
	if message, _ := response["message"].(string); response["success"] != false || !strings.Contains(message, "disconnected") {
		t.Errorf("attach: success %v message %q, want it ended by the disconnect", response["success"], message)
	}
}

const attachEachSource = `package app;

import java.util.ArrayList;
import java.util.List;

public class Each {
  public static void main(String[] a) throws Exception {
    System.out.println("ready");
    while (true) {
      int n = lib.Lib.twice(2); // LIB
      new ArrayList<>(List.of(1)).forEach(x -> {
        System.out.println("each " + (x + n)); // EACH
      });
      Thread.sleep(20);
    }
  }
}
`

// An attached VM on this machine has its own class path looked in for the
// source of a library frame (a jar the project does not have), and the JDK the
// adapter starts java from, the VM's own here, serves the JDK's.
func TestDebugAttachSourcesLive(t *testing.T) {
	d, dir := startFiles(t, map[string]string{
		"cappu.json":                  `{}`,
		"src/main/java/app/Each.java": attachEachSource,
	}, nil)
	lib := filepath.Join(t.TempDir(), "lib.jar")
	if err := os.WriteFile(lib, libraryJar(t, "lib/Lib", libSource), 0o644); err != nil {
		t.Fatal(err)
	}
	vm := startExternal(t, dir, "app.Each", "n", lib)
	select {
	case <-vm.ready:
	case <-time.After(30 * time.Second):
		t.Fatalf("the VM did not start: %q", vm.output())
	}
	if attach := d.request(t, "attach", map[string]any{"port": vm.port}); attach["success"] != true {
		t.Fatalf("attach failed: %v", attach["message"])
	}
	path := filepath.Join(dir, "src", "main", "java", "app", "Each.java")
	d.setBreakpoints(t, path, markerLine(t, attachEachSource, "LIB"))
	d.request(t, "configurationDone", nil)

	threadID, _ := d.stoppedTop(t)
	d.setBreakpoints(t, path, markerLine(t, attachEachSource, "EACH"))
	source, text := d.stepIntoSource(t, threadID, "lib.Lib.twice")
	if source["origin"] != "decompiled" || !strings.Contains(text, "twice(") {
		t.Errorf("Lib source %v with text %q, want the class from the VM's class path decompiled", source, text)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	threadID, _ = d.stoppedTop(t)
	stack := d.request(t, "stackTrace", map[string]any{"threadId": threadID})
	var jdkFrame map[string]any
	for _, f := range stack["body"].(map[string]any)["stackFrames"].([]any) {
		if frame := f.(map[string]any); strings.HasPrefix(frame["name"].(string), "java.util.ArrayList.forEach") {
			jdkFrame = frame
		}
	}
	if jdkFrame == nil {
		t.Fatal("no ArrayList.forEach frame below the lambda")
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if home := (&Session{cfg: cfg}).jdkHome(); fileExists(filepath.Join(home, "lib", "src.zip")) || compiler.NewJdkImage(home) != nil {
		source, _ := jdkFrame["source"].(map[string]any)
		if text := d.sourceText(t, source); !strings.Contains(text, "package java.util;") {
			t.Errorf("JDK frame %v: source text %q", jdkFrame["name"], text)
		}
	}
	d.request(t, "disconnect", map[string]any{"terminateDebuggee": true})
}

const attachLibCallSource = `package lib;

public class Lib {
  public static void call(Runnable r) {
    r.run();
  }
}
`

const attachCallerSource = `package app;

public class Caller {
  public static void main(String[] a) throws Exception {
    lib.Lib.call(() -> {});
    System.out.println("ready");
    while (true) {
      lib.Lib.call(() -> {
        System.out.print(""); // CB
      });
      Thread.sleep(20);
    }
  }
}
`

// A loopback port can lead to a VM whose class path is not on this machine (a
// container behind a forwarded port, an ssh tunnel), or the VM can run the
// dependencies from a jar of its own (a fat jar). Either way the project's
// installed jar, which has a sources jar, gives the library frame its source.
func TestDebugAttachProjectJarsStandInLive(t *testing.T) {
	for _, c := range []struct {
		name    string
		foreign bool
	}{{"class path elsewhere", true}, {"fat jar", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
			d, dir := startFiles(t, map[string]string{
				"cappu.json":                    `{}`,
				"src/main/java/app/Caller.java": attachCallerSource,
				"cappu-lock.json": `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "lib", "version": "1.0" }, "source": "maven-central", "sha256": "" }
] }`,
			}, nil)
			jar := libraryJar(t, "lib/Lib", attachLibCallSource)
			writeFiles(t, dir, map[string]string{".cappu/lib/classes/lib-1.0.jar": string(jar)})
			sources, _ := install.StorePathFor(packages.NewCoordinates("com.example", "lib", "1.0").WithClassifier("sources"))
			writeFiles(t, filepath.Dir(sources), map[string]string{filepath.Base(sources): string(compiler.WriteZip([]compiler.ZipEntryInput{{Name: "lib/Lib.java", Bytes: []byte(attachLibCallSource)}}))})
			vmJar := filepath.Join(t.TempDir(), "app", "lib", "app-all.jar")
			writeFiles(t, filepath.Dir(vmJar), map[string]string{filepath.Base(vmJar): string(jar)})
			vm := startExternal(t, dir, "app.Caller", "n", vmJar)
			select {
			case <-vm.ready:
			case <-time.After(30 * time.Second):
				t.Fatalf("the VM did not start: %q", vm.output())
			}
			if c.foreign {
				// Lib is loaded: the path is the container's from now on, not ours.
				if err := os.Remove(vmJar); err != nil {
					t.Fatal(err)
				}
			}
			if attach := d.request(t, "attach", map[string]any{"port": vm.port}); attach["success"] != true {
				t.Fatalf("attach failed: %v", attach["message"])
			}
			path := filepath.Join(dir, "src", "main", "java", "app", "Caller.java")
			d.setBreakpoints(t, path, markerLine(t, attachCallerSource, "CB"))
			d.request(t, "configurationDone", nil)
			threadID, _ := d.stoppedTop(t)
			d.setBreakpoints(t, path)
			stack := d.request(t, "stackTrace", map[string]any{"threadId": threadID})
			var libFrame map[string]any
			for _, f := range stack["body"].(map[string]any)["stackFrames"].([]any) {
				if frame := f.(map[string]any); frame["name"] == "lib.Lib.call" {
					libFrame = frame
				}
			}
			if libFrame == nil {
				t.Fatal("no lib.Lib.call frame below the callback")
			}
			source, _ := libFrame["source"].(map[string]any)
			if source == nil {
				t.Fatalf("lib.Lib.call has no source")
			}
			if text := d.sourceText(t, source); text != attachLibCallSource {
				t.Errorf("lib.Lib.call source %v with text %q, want the sources jar's", source, text)
			}
			d.request(t, "disconnect", map[string]any{"terminateDebuggee": true})
		})
	}
}
