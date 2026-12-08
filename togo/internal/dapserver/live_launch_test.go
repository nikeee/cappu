package dapserver

// Live tests of issue #61: a launch builds and starts the program like `cappu
// run` does (annotation processors, main class detection), honours noDebug,
// and runs the program in a terminal of the client when asked to.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
)

// startFiles writes a project (paths relative to its root) to a temp dir and
// starts an in-process DAP session over pipes. init are the client's
// initialize arguments. It returns the driver and the project directory.
// Self-skips without a JDK.
func startFiles(t *testing.T, files map[string]string, init map[string]any) (*driver, string) {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	writeFiles(t, dir, files)
	return startSession(t, dir, init), dir
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// startSession starts a session on the project in dir and initializes it.
func startSession(t *testing.T, dir string, init map[string]any) *driver {
	t.Helper()
	return startSessionWith(t, dir, init, nil)
}

// startSessionWith is startSession for a session whose launch requests run
// launch (RunLaunch), nil for none.
func startSessionWith(t *testing.T, dir string, init map[string]any, launch *dap.LaunchArguments) *driver {
	t.Helper()
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _ = RunLaunch(cfg, inR, outW, launch) }()
	t.Cleanup(func() { _ = inW.Close() })
	d := newDriver(inW, outR)
	args := map[string]any{"adapterID": "cappu"}
	for k, v := range init {
		args[k] = v
	}
	if d.request(t, "initialize", args)["success"] != true {
		t.Fatal("initialize failed")
	}
	d.event(t, "initialized")
	return d
}

const processorSource = `
import java.io.Writer;
import java.util.Set;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.TypeElement;

@SupportedAnnotationTypes("*")
@SupportedSourceVersion(SourceVersion.RELEASE_21)
public class GenProcessor extends AbstractProcessor {
  private boolean done;
  @Override
  public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment env) {
    if (done) return false;
    done = true;
    try (Writer w = processingEnv.getFiler().createSourceFile("gen.Greeting").openWriter()) {
      w.write("package gen; public class Greeting { public static String text() { return \"generated!\"; } }");
    } catch (Exception e) {
      throw new RuntimeException(e);
    }
    return false;
  }
}
`

// genProcessorJar is the jar of processorSource, which generates gen.Greeting.
func genProcessorJar(t *testing.T) []byte {
	t.Helper()
	work := t.TempDir()
	src := filepath.Join(work, "GenProcessor.java")
	if err := os.WriteFile(src, []byte(processorSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("javac", "-proc:none", "-d", work, src).CombinedOutput(); err != nil {
		t.Fatalf("compile processor: %v\n%s", err, out)
	}
	classBytes, err := os.ReadFile(filepath.Join(work, "GenProcessor.class"))
	if err != nil {
		t.Fatal(err)
	}
	return compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "META-INF/services/javax.annotation.processing.Processor", Bytes: []byte("GenProcessor\n")},
		{Name: "GenProcessor.class", Bytes: classBytes},
	})
}

// sessionTree is the one path rel below a session's own build tree
// (.cappu/debug-build/<session>/rel) that exists.
func sessionTree(t *testing.T, dir string, rel ...string) string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(append([]string{dir, ".cappu", "debug-build", "*"}, rel...)...))
	if len(matches) != 1 {
		t.Fatalf("%v below the sessions' build trees, want one %s", matches, filepath.Join(rel...))
	}
	return matches[0]
}

// A project that only compiles with its annotation processor can be debugged:
// the debug build runs javac with the build's -processorpath and -s, which is
// in the session's own tree: no other build writes it (a build server's
// compile, another session's), and the session's build writes no other's.
// The tree goes when the session ends.
func TestDebugLaunchRunsAnnotationProcessors(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"cappu.json":                    `{}`,
		".cappu/lib/processors/gen.jar": string(genProcessorJar(t)),
		"src/main/java/app/M.java": `package app;
public class M {
  public static void main(String[] a) {
    System.out.println(gen.Greeting.text());
  }
}
`,
	})
	d := startSession(t, dir, nil)
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "generated!") {
		t.Fatalf("program output = %q", d.output())
	}
	sessionTree(t, dir, "generated-sources", "sources", "gen", "Greeting.java")
	if _, err := os.Stat(filepath.Join(dir, ".cappu", "generated-sources")); err == nil {
		t.Error("the debug build wrote the build's .cappu/generated-sources")
	}
	d.request(t, "disconnect", nil)
	_ = d.in.(io.Closer).Close()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		left, _ := os.ReadDir(filepath.Join(dir, ".cappu", "debug-build"))
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is left behind after the session", left[0].Name())
		}
	}
}

const twoMains = `package app;
public class %s {
  public static void main(String[] a) {
    System.out.println("ran %s");
  }
}
`

// Without a mainClass in the launch request or in cappu.json the launch runs
// the one class that declares main, like `cappu run`.
func TestDebugLaunchDetectsTheMainClass(t *testing.T) {
	d, _ := startFiles(t, map[string]string{
		"cappu.json":                    `{}`,
		"src/main/java/app/Only.java":   fmt.Sprintf(twoMains, "Only", "Only"),
		"src/main/java/app/Helper.java": "package app;\nclass Helper { static void help() {} }\n",
	}, nil)
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "ran Only") {
		t.Fatalf("program output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}

// Several classes with a main and no mainClass anywhere: the launch fails and
// names them; a mainClass in the launch request picks one. In a session whose
// launch was chosen before it began, the launch request's mainClass does not
// count: the advice is to name the class where the launch was chosen, a
// build server's debugSession/start.
func TestDebugLaunchAmbiguousMainClass(t *testing.T) {
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               `{}`,
		"src/main/java/app/A.java": fmt.Sprintf(twoMains, "A", "A"),
		"src/main/java/app/B.java": fmt.Sprintf(twoMains, "B", "B"),
	}, nil)
	launch := d.request(t, "launch", map[string]any{})
	message, _ := launch["message"].(string)
	if launch["success"] != false || !strings.Contains(message, "app.A, app.B") || !strings.Contains(message, "mainClass in the launch request") {
		t.Fatalf("launch = %v", launch)
	}

	d = startSessionWith(t, dir, nil, &dap.LaunchArguments{})
	launch = d.request(t, "launch", map[string]any{"mainClass": "app.B"})
	message, _ = launch["message"].(string)
	if launch["success"] != false || !strings.Contains(message, "app.A, app.B") || !strings.Contains(message, "scala-main-class") || strings.Contains(message, "launch request") {
		t.Fatalf("preset launch = %v", launch)
	}

	d = startSession(t, dir, nil)
	if launch := d.request(t, "launch", map[string]any{"mainClass": "app.B"}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "ran B") {
		t.Fatalf("program output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}

// noDebug starts a plain java: no JDWP agent, no -g build, no stop on entry
// or on a breakpoint (which is answered unverified), and the output and the
// exit code are still reported.
func TestNoDebugLaunchRunsWithoutTheDebugger(t *testing.T) {
	d, dir := startFiles(t, map[string]string{
		"cappu.json": `{}`,
		"src/main/java/app/M.java": `package app;
public class M {
  public static void main(String[] a) {
    int local = a.length;
    System.out.println("args=" + java.lang.management.ManagementFactory.getRuntimeMXBean().getInputArguments());
    System.exit(3 + local);
  }
}
`,
	}, nil)
	source := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	bps := d.setBreakpoints(t, source, 5)
	if len(bps) != 1 || bps[0]["verified"] != false {
		t.Fatalf("breakpoints before launch: %v", bps)
	}
	launch := d.request(t, "launch", map[string]any{"noDebug": true, "stopOnEntry": true, "vmArgs": []string{"-Dcappu.t=1"}})
	if launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	if bps := d.setBreakpoints(t, source, 5); len(bps) != 1 || bps[0]["verified"] != false {
		t.Fatalf("breakpoints after launch: %v", bps)
	}
	d.request(t, "configurationDone", nil)
	m := d.take(t, func(m map[string]any) bool {
		return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "exited")
	})
	if m["event"] != "exited" || m["body"].(map[string]any)["exitCode"].(float64) != 3 {
		t.Fatalf("got %v", m)
	}
	d.event(t, "terminated")
	if out := d.output(); !strings.Contains(out, "args=[-Dcappu.t=1]") {
		t.Fatalf("JVM arguments = %q", out)
	}
	class, err := os.ReadFile(sessionTree(t, dir, "classes", "app", "M.class"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(class, []byte("LocalVariableTable")) {
		t.Error("a run without debugging was compiled with -g")
	}
	d.request(t, "disconnect", nil)
}

const sleeper = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    System.out.println("started");
    Thread.sleep(120000);
  }
}
`

// terminate ends a program that runs without debugging.
func TestNoDebugTerminateEndsTheProgram(t *testing.T) {
	d, _ := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": sleeper}, nil)
	if launch := d.request(t, "launch", map[string]any{"noDebug": true}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	d.take(t, func(m map[string]any) bool {
		return m["event"] == "output" && strings.Contains(m["body"].(map[string]any)["output"].(string), "started")
	})
	// There is no VM to ask: these answer, with nothing or with an error.
	if threads := d.request(t, "threads", nil); threads["success"] != true || len(threads["body"].(map[string]any)["threads"].([]any)) != 0 {
		t.Fatalf("threads = %v", threads)
	}
	for _, command := range []string{"stackTrace", "pause", "continue", "next"} {
		if resp := d.request(t, command, map[string]any{"threadId": 1}); resp["success"] != false {
			t.Fatalf("%s = %v", command, resp)
		}
	}
	if d.request(t, "terminate", nil)["success"] != true {
		t.Fatal("terminate failed")
	}
	d.event(t, "terminated")
}

// respond answers a reverse request of the adapter.
func (d *driver) respond(req map[string]any, success bool, message string) {
	d.seq++
	body, _ := json.Marshal(map[string]any{
		"seq": d.seq, "type": "response", "request_seq": req["seq"], "command": req["command"],
		"success": success, "message": message, "body": map[string]any{},
	})
	fmt.Fprintf(d.in, "Content-Length: %d\r\n\r\n%s", len(body), body)
}

// reverseRequest waits for the adapter's runInTerminal request and returns its
// arguments along with the request.
func (d *driver) reverseRequest(t *testing.T) (map[string]any, map[string]any) {
	t.Helper()
	req := d.take(t, func(m map[string]any) bool { return m["type"] == "request" })
	if req["command"] != "runInTerminal" {
		t.Fatalf("reverse request %v", req)
	}
	return req, req["arguments"].(map[string]any)
}

// terminal is the program a test started for a runInTerminal request, the way
// a client's terminal would: it is not the adapter's child, and it has a stdin.
type terminal struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout bytes.Buffer
	args   []string
	// request is the runInTerminal request's arguments.
	request map[string]any
}

// wait waits for the program to end and returns what it wrote.
func (term *terminal) wait(t *testing.T) string {
	t.Helper()
	done := make(chan struct{})
	go func() { _ = term.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = term.cmd.Process.Kill()
		t.Fatal("the program in the terminal did not end")
	}
	return term.stdout.String()
}

// runInTerminal plays the client's part of a launch into a terminal: it takes
// the reverse request, starts its command and answers it.
func (d *driver) runInTerminal(t *testing.T) *terminal {
	t.Helper()
	req, args := d.reverseRequest(t)
	term := &terminal{request: args}
	for _, a := range args["args"].([]any) {
		term.args = append(term.args, a.(string))
	}
	term.cmd = exec.Command(term.args[0], term.args[1:]...)
	term.cmd.Dir = args["cwd"].(string)
	term.cmd.Env = os.Environ()
	if env, ok := args["env"].(map[string]any); ok {
		for k, v := range env {
			term.cmd.Env = append(term.cmd.Env, k+"="+v.(string))
		}
	}
	term.cmd.Stdout = &term.stdout
	term.cmd.Stderr = &term.stdout
	var err error
	if term.stdin, err = term.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := term.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = term.cmd.Process.Kill() })
	d.respond(req, true, "")
	return term
}

// launchResponse waits for the response to the launch request sent as seq.
func (d *driver) launchResponse(t *testing.T, seq int) map[string]any {
	t.Helper()
	return d.take(t, func(m map[string]any) bool {
		return m["type"] == "response" && int(m["request_seq"].(float64)) == seq
	})
}

const echoSource = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    java.io.BufferedReader in = new java.io.BufferedReader(new java.io.InputStreamReader(System.in));
    String line = in.readLine();
    System.out.println("read=" + line + " env=" + System.getenv("CAPPU_T_TERM") + " arg=" + a[0]);
  }
}
`

var terminalClient = map[string]any{"supportsRunInTerminalRequest": true}

// console "integratedTerminal" with a client that can run in a terminal: the
// adapter asks the client to start the program, which then reads its stdin,
// and debugs it through the connection the JVM opens to the adapter.
func TestRunInTerminalDebugsAProgramThatReadsStdin(t *testing.T) {
	d, dir := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": echoSource}, terminalClient)
	source := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	d.setBreakpoints(t, source, 6)
	seq := d.send("launch", map[string]any{
		"console": "integratedTerminal", "cwd": dir, "args": []string{"one"},
		"env": map[string]string{"CAPPU_T_TERM": "x"},
	})
	term := d.runInTerminal(t)
	if term.request["kind"] != "integrated" || term.request["cwd"] != dir || term.request["title"] != "app.M" {
		t.Fatalf("runInTerminal arguments %v", term.request)
	}
	if launch := d.launchResponse(t, seq); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	if _, err := io.WriteString(term.stdin, "hello\n"); err != nil {
		t.Fatal(err)
	}

	threadID, top := d.stoppedTop(t)
	if top["reason"] != "breakpoint" || top["name"] != "app.M.main" || int(top["line"].(float64)) != 6 {
		t.Fatalf("stopped at %v", top)
	}
	refs, _ := d.scopeRefs(t, top)
	locals, _ := d.vars(t, refs["Locals"], nil)
	if locals["line"]["value"] != `"hello"` {
		t.Fatalf("line = %v", locals["line"])
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.event(t, "terminated")
	if out := term.wait(t); !strings.Contains(out, "read=hello env=x arg=one") {
		t.Fatalf("terminal output = %q", out)
	}
	if d.output() != "" {
		t.Fatalf("output events for a program in a terminal: %q", d.output())
	}
	d.request(t, "disconnect", nil)
}

// A run without debugging in a terminal: the program is not suspended, and
// the adapter still reports its end and can end it.
func TestRunInTerminalNoDebug(t *testing.T) {
	d, dir := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": echoSource}, terminalClient)
	seq := d.send("launch", map[string]any{"console": "externalTerminal", "noDebug": true, "stopOnEntry": true, "args": []string{"one"}})
	term := d.runInTerminal(t)
	if launch := d.launchResponse(t, seq); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	if !strings.Contains(strings.Join(term.args, " "), "suspend=n") {
		t.Fatalf("java arguments %v", term.args)
	}
	bps := d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), 6)
	if len(bps) != 1 || bps[0]["verified"] != false {
		t.Fatalf("breakpoints: %v", bps)
	}
	d.request(t, "configurationDone", nil)
	if _, err := io.WriteString(term.stdin, "hello\n"); err != nil {
		t.Fatal(err)
	}
	m := d.take(t, func(m map[string]any) bool {
		return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
	})
	if m["event"] != "terminated" {
		t.Fatalf("got %v", m)
	}
	if out := term.wait(t); !strings.Contains(out, "read=hello env=null arg=one") {
		t.Fatalf("terminal output = %q", out)
	}
	d.request(t, "disconnect", nil)
}

// disconnect ends a program that runs in a terminal, with and without
// debugging: it is not the adapter's child, so it is ended over JDWP.
func TestRunInTerminalDisconnectEndsTheProgram(t *testing.T) {
	for _, noDebug := range []bool{false, true} {
		d, _ := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": sleeper}, terminalClient)
		seq := d.send("launch", map[string]any{"console": "integratedTerminal", "noDebug": noDebug})
		term := d.runInTerminal(t)
		if launch := d.launchResponse(t, seq); launch["success"] != true {
			t.Fatalf("noDebug %v: launch failed: %v", noDebug, launch["message"])
		}
		d.request(t, "configurationDone", nil)
		if d.request(t, "disconnect", nil)["success"] != true {
			t.Fatalf("noDebug %v: disconnect failed", noDebug)
		}
		term.wait(t)
		d.event(t, "terminated")
	}
}

// A client that did not announce runInTerminal gets the piped launch, whatever
// console the launch request names.
func TestRunInTerminalFallsBackToPipes(t *testing.T) {
	d, _ := startFiles(t, map[string]string{
		"cappu.json":               `{}`,
		"src/main/java/app/A.java": fmt.Sprintf(twoMains, "A", "A"),
	}, nil)
	if launch := d.request(t, "launch", map[string]any{"console": "integratedTerminal"}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "ran A") {
		t.Fatalf("program output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}

// A launch into a terminal fails with a reason when the client refuses the
// terminal, when the client ends the session while the program is starting,
// and when the program never connects.
func TestRunInTerminalFailures(t *testing.T) {
	files := map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": sleeper}
	launch := map[string]any{"console": "integratedTerminal"}

	d, dir := startFiles(t, files, terminalClient)
	seq := d.send("launch", launch)
	req, _ := d.reverseRequest(t)
	d.respond(req, false, "no terminal here")
	resp := d.launchResponse(t, seq)
	if message, _ := resp["message"].(string); resp["success"] != false || !strings.Contains(message, "no terminal here") {
		t.Fatalf("refused: %v", resp)
	}

	d = startSession(t, dir, terminalClient)
	seq = d.send("launch", launch)
	req, _ = d.reverseRequest(t)
	d.respond(req, true, "")
	if d.request(t, "disconnect", nil)["success"] != true {
		t.Fatal("disconnect failed")
	}
	if resp := d.launchResponse(t, seq); resp["success"] != false {
		t.Fatalf("disconnected: %v", resp)
	}

	defer func(timeout time.Duration) { terminalConnectTimeout = timeout }(terminalConnectTimeout)
	terminalConnectTimeout = 200 * time.Millisecond
	d = startSession(t, dir, terminalClient)
	seq = d.send("launch", launch)
	req, _ = d.reverseRequest(t)
	d.respond(req, true, "")
	resp = d.launchResponse(t, seq)
	if message, _ := resp["message"].(string); resp["success"] != false || !strings.Contains(message, "did not connect") {
		t.Fatalf("never connected: %v", resp)
	}
}

// A disconnect while the client has not answered runInTerminal ends the
// launch: it is answered at once, not when the client gets around to it.
func TestRunInTerminalDisconnectBeforeTheClientAnswers(t *testing.T) {
	d, _ := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": sleeper}, terminalClient)
	seq := d.send("launch", map[string]any{"console": "integratedTerminal"})
	d.reverseRequest(t)
	if d.request(t, "disconnect", nil)["success"] != true {
		t.Fatal("disconnect failed")
	}
	start := time.Now()
	resp := d.launchResponse(t, seq)
	if message, _ := resp["message"].(string); resp["success"] != false || !strings.Contains(message, "disconnected") {
		t.Fatalf("launch = %v", resp)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the launch was answered after %s", took)
	}
}

// The client configures the session while the launch into a terminal is
// still waiting for it: breakpoints set then are bound once the program has
// connected, and the configurationDone sent then lets it run.
func TestRunInTerminalConfigurationWhileStarting(t *testing.T) {
	d, dir := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": echoSource}, terminalClient)
	seq := d.send("launch", map[string]any{"console": "integratedTerminal", "args": []string{"one"}})
	req, _ := d.reverseRequest(t)
	bps := d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), 6)
	if len(bps) != 1 || bps[0]["verified"] != false {
		t.Fatalf("breakpoints: %v", bps)
	}
	if d.request(t, "configurationDone", nil)["success"] != true {
		t.Fatal("configurationDone failed")
	}
	d.buf = append(d.buf, req)
	term := d.runInTerminal(t)
	if launch := d.launchResponse(t, seq); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	if _, err := io.WriteString(term.stdin, "hello\n"); err != nil {
		t.Fatal(err)
	}
	threadID, top := d.stoppedTop(t)
	if top["reason"] != "breakpoint" || int(top["line"].(float64)) != 6 {
		t.Fatalf("stopped at %v", top)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.event(t, "terminated")
	if out := term.wait(t); !strings.Contains(out, "read=hello") {
		t.Fatalf("terminal output = %q", out)
	}
	d.request(t, "disconnect", nil)
}
