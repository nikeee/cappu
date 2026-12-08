package dapserver

// Live tests of the stepping and stack trace parts of issue #63: step filters
// (JDK classes, synthetic methods), stackTrace paging and frame columns.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
)

const stepSource = `package app;
public class M {
  interface Fn<T> { void apply(T t); }
  static class Impl implements Fn<String> {
    public void apply(String s) {
      System.out.println(s);
    }
  }
  public static void main(String[] a) {
    Fn<String> fn = new Impl();
    Integer.parseInt("1");
    fn.apply("x");
    Runnable r = () -> {
      System.out.println("lambda");
    };
    r.run();
    System.out.println("done");
  }
}
`

// stepInto sends stepIn and returns where it stopped, as "name:line".
func (d *driver) stepInto(t *testing.T, threadID int) string {
	t.Helper()
	if resp := d.request(t, "stepIn", map[string]any{"threadId": threadID}); resp["success"] != true {
		t.Fatalf("stepIn failed: %v", resp)
	}
	_, top := d.stoppedTop(t)
	if top["reason"] != "step" {
		t.Fatalf("stop reason %v", top["reason"])
	}
	return fmt.Sprintf("%v:%v", top["name"], top["line"])
}

// startStepping launches stepSource with the given dapOptions and runs to the
// breakpoint on line 11, `Integer.parseInt("1");`. source is its file.
func startStepping(t *testing.T, dapOptions string) (d *driver, threadID int, source string) {
	t.Helper()
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               `{ "dapOptions": ` + dapOptions + ` }`,
		"src/main/java/app/M.java": stepSource,
	}, nil)
	source = filepath.Join(dir, "src", "main", "java", "app", "M.java")
	d.setBreakpoints(t, source, 11)
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	if top["name"] != "app.M.main" || int(top["line"].(float64)) != 11 {
		t.Fatalf("stopped at %v", top)
	}
	return d, threadID, source
}

// Stepping in does not enter the JDK's classes (the default step filters) or
// a synthetic method: the bridge method apply(Object) that javac writes for
// Fn<String> is passed through on the way in and on the way out. A lambda's
// body is a synthetic method too, and is user code: it is entered.
func TestStepInSkipsJDKAndSyntheticMethods(t *testing.T) {
	d, threadID, _ := startStepping(t, `{}`)
	want := []string{
		"app.M.main:12",          // not Integer.parseInt
		"app.M$Impl.apply:6",     // not the bridge on line 4
		"app.M$Impl.apply:7",     // not PrintStream.println
		"app.M.main:13",          // through the bridge, back in main
		"app.M.main:16",          // the lambda is created, not run
		"app.M.lambda$main$0:14", // r.run() enters the lambda's body
		"app.M.lambda$main$0:15", // then through the class the JVM made for the lambda
		"app.M.main:17",
	}
	for i, w := range want {
		if got := d.stepInto(t, threadID); got != w {
			t.Fatalf("step %d stopped at %s, want %s", i+1, got, w)
		}
	}
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

// dapOptions.stepFilters replaces the default list: an empty one lets a step
// enter the JDK, and a project's own class can be filtered.
func TestStepFiltersAreConfigurable(t *testing.T) {
	d, threadID, _ := startStepping(t, `{ "stepFilters": [] }`)
	if got := d.stepInto(t, threadID); !strings.HasPrefix(got, "java.lang.Integer.parseInt:") {
		t.Fatalf("without filters the step stopped at %s, want it in java.lang.Integer.parseInt", got)
	}
	d.request(t, "disconnect", nil)

	d, threadID, _ = startStepping(t, `{ "stepFilters": ["java.*", "javax.*", "jdk.*", "sun.*", "app.M$Impl"] }`)
	for i, w := range []string{"app.M.main:12", "app.M.main:13"} {
		if got := d.stepInto(t, threadID); got != w {
			t.Fatalf("step %d stopped at %s, want %s", i+1, got, w)
		}
	}
	d.request(t, "disconnect", nil)
}

// A breakpoint in a class the step filters name stops there all the same,
// after a continue and in a step into it, which then is over: the program
// runs on to its end.
func TestBreakpointInAFilteredClassHits(t *testing.T) {
	filters := `{ "stepFilters": ["java.*", "javax.*", "jdk.*", "sun.*", "app.M$Impl"] }`
	for _, step := range []bool{false, true} {
		d, threadID, source := startStepping(t, filters)
		d.setBreakpoints(t, source, 6) // in Impl.apply, instead of line 11
		if step {
			if got := d.stepInto(t, threadID); got != "app.M.main:12" {
				t.Fatalf("stepped to %s, want app.M.main:12", got)
			}
			d.request(t, "stepIn", map[string]any{"threadId": threadID})
		} else {
			d.request(t, "continue", map[string]any{"threadId": threadID})
		}
		_, top := d.stoppedTop(t)
		if got := fmt.Sprintf("%v:%v %v", top["name"], top["line"], top["reason"]); got != "app.M$Impl.apply:6 breakpoint" {
			t.Fatalf("step %v: stopped at %s, want app.M$Impl.apply:6 breakpoint", step, got)
		}
		d.setBreakpoints(t, source)
		d.runToEnd(t, threadID)
		d.request(t, "disconnect", nil)
	}
}

const sleepSource = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    System.out.println("start");
    Thread.sleep(3000);
    System.out.println("end");
  }
}
`

// A pause while a step over a long call runs ends that step: the program goes
// on to its end, not to a stop on the line after the call.
func TestPauseEndsTheStep(t *testing.T) {
	d, dir := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": sleepSource}, nil)
	d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), 5)
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	threadID, _ := d.stoppedTop(t)
	d.request(t, "next", map[string]any{"threadId": threadID})
	d.request(t, "pause", map[string]any{"threadId": threadID})
	if stop := d.event(t, "stopped")["body"].(map[string]any); stop["reason"] != "pause" {
		t.Fatalf("stopped for %v, want pause", stop["reason"])
	}
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

const deepSource = `package app;
public class M {
  static int down(int n) {
    if (n == 0) {
      return 0;
    }
    return down(n - 1) + 1;
  }
  public static void main(String[] a) {
    System.out.println(down(40));
  }
}
`

// frames asks for a page of the stack and returns the frames and totalFrames.
func (d *driver) frames(t *testing.T, threadID int, page map[string]any) ([]map[string]any, int) {
	t.Helper()
	args := map[string]any{"threadId": threadID}
	for k, v := range page {
		args[k] = v
	}
	resp := d.request(t, "stackTrace", args)
	if resp["success"] != true {
		t.Fatalf("stackTrace %v failed: %v", page, resp)
	}
	body := resp["body"].(map[string]any)
	var out []map[string]any
	for _, f := range body["stackFrames"].([]any) {
		out = append(out, f.(map[string]any))
	}
	return out, int(body["totalFrames"].(float64))
}

// stackTrace returns the frames startFrame and levels ask for, and reports the
// depth of the whole stack as totalFrames. A frame of a later page is as good
// as one of the first: its locals can be read.
func TestStackTracePaging(t *testing.T) {
	d, dir := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": deepSource}, nil)
	d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), 5)
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	threadID := int(d.event(t, "stopped")["body"].(map[string]any)["threadId"].(float64))

	// down(40) ... down(0), then main.
	const depth = 42
	for _, tc := range []struct {
		page  map[string]any
		count int
	}{
		{nil, depth},
		{map[string]any{"startFrame": 0, "levels": 0}, depth},
		{map[string]any{"levels": 5}, 5},
		{map[string]any{"startFrame": 10, "levels": 5}, 5},
		{map[string]any{"startFrame": 40, "levels": 20}, 2},
		{map[string]any{"startFrame": 41}, 1},
		{map[string]any{"startFrame": 42, "levels": 5}, 0},
		{map[string]any{"startFrame": 100}, 0},
		{map[string]any{"levels": 1 << 31}, depth},
		{map[string]any{"startFrame": 40, "levels": 1<<32 + 1}, 2},
	} {
		frames, total := d.frames(t, threadID, tc.page)
		if len(frames) != tc.count || total != depth {
			t.Errorf("stackTrace %v: %d frames, totalFrames %d, want %d and %d", tc.page, len(frames), total, tc.count, depth)
		}
	}

	frames, _ := d.frames(t, threadID, map[string]any{"startFrame": 10, "levels": 5})
	if len(frames) != 5 {
		t.Fatalf("got %d frames", len(frames))
	}
	// Frame i of the stack is down(i).
	for i, frame := range frames {
		if frame["name"] != "app.M.down" || int(frame["line"].(float64)) != 7 {
			t.Fatalf("frame %d = %v", 10+i, frame)
		}
		refs, _ := d.scopeRefs(t, frame)
		locals, _ := d.vars(t, refs["Locals"], nil)
		if want := fmt.Sprint(10 + i); locals["n"]["value"] != want {
			t.Fatalf("frame %d: n = %v, want %s", 10+i, locals["n"], want)
		}
	}
	last, _ := d.frames(t, threadID, map[string]any{"startFrame": 41})
	if last[0]["name"] != "app.M.main" {
		t.Fatalf("last frame = %v", last[0])
	}
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

// Lines and columns are the client's numbers, which start at 1 unless its
// initialize says they start at 0: a breakpoint's line both ways and a frame's
// line, whose column is the first one.
func TestClientLineAndColumnNumbers(t *testing.T) {
	for _, tc := range []struct {
		init   map[string]any
		line   float64 // `return 0;`, where n is 0 and the stack is the deepest
		column float64
	}{
		{nil, 5, 1},
		{map[string]any{"linesStartAt1": true, "columnsStartAt1": true}, 5, 1},
		{map[string]any{"columnsStartAt1": false}, 5, 0},
		{map[string]any{"linesStartAt1": false}, 4, 1},
		{map[string]any{"linesStartAt1": false, "columnsStartAt1": false}, 4, 0},
	} {
		d, dir := startFiles(t, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": deepSource}, tc.init)
		if bps := d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), int(tc.line)); bps[0]["line"] != tc.line {
			t.Errorf("initialize %v: unverified breakpoint %v, want line %v", tc.init, bps[0], tc.line)
		}
		if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
			t.Fatalf("launch failed: %v", launch["message"])
		}
		d.request(t, "configurationDone", nil)
		threadID, top := d.stoppedTop(t)
		_, total := d.frames(t, threadID, nil)
		if top["line"] != tc.line || top["column"] != tc.column || total != 42 {
			t.Errorf("initialize %v: stopped at line %v column %v with %d frames, want line %v column %v with 42", tc.init, top["line"], top["column"], total, tc.line, tc.column)
		}
		bp := d.event(t, "breakpoint")["body"].(map[string]any)["breakpoint"].(map[string]any)
		if bp["verified"] != true || bp["line"] != tc.line {
			t.Errorf("initialize %v: bound breakpoint %v, want line %v", tc.init, bp, tc.line)
		}
		d.runToEnd(t, threadID)
		d.request(t, "disconnect", nil)
	}
}

const lineLessLoop = `package lib;
public class Loop {
  public static void times(int n, Runnable r) {
    for (int i = 0; i < n; i++) {
      r.run();
    }
  }
}
`

const lineLessCaller = `package app;
public class M {
  public static void main(String[] a) {
    int[] count = {0};
    lib.Loop.times(200000, () -> {
      count[0]++;
    });
    System.out.println(count[0]);
  }
}
`

// A step that returns into code without line numbers (a callback called by a
// dependency compiled with -g:none) leaves that code in one go and goes on in
// the caller. JDWP ends a line step there after every bytecode instruction, so
// stepping on through it would take a round trip per instruction of the loop.
func TestStepLeavesCodeWithoutLineNumbers(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	work := t.TempDir()
	src := filepath.Join(work, "Loop.java")
	if err := os.WriteFile(src, []byte(lineLessLoop), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("javac", "-g:none", "-d", work, src).CombinedOutput(); err != nil {
		t.Fatalf("compile the dependency: %v\n%s", err, out)
	}
	class, err := os.ReadFile(filepath.Join(work, "lib", "Loop.class"))
	if err != nil {
		t.Fatal(err)
	}
	jar := compiler.WriteZip([]compiler.ZipEntryInput{{Name: "lib/Loop.class", Bytes: class}})
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"cappu.json":               `{ "compilerOptions": { "classPath": ["deps/loop.jar"] } }`,
		"deps/loop.jar":            string(jar),
		"src/main/java/app/M.java": lineLessCaller,
	})
	d := startSession(t, dir, nil)
	source := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	d.setBreakpoints(t, source, 6)
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	if top["name"] != "app.M.lambda$main$0" || int(top["line"].(float64)) != 6 {
		t.Fatalf("stopped at %v", top)
	}
	d.setBreakpoints(t, source) // the other iterations must not stop

	start := time.Now()
	for i, want := range []string{"app.M.lambda$main$0:7", "app.M.main:8"} {
		if resp := d.request(t, "next", map[string]any{"threadId": threadID}); resp["success"] != true {
			t.Fatalf("next failed: %v", resp)
		}
		_, top := d.stoppedTop(t)
		if got := fmt.Sprintf("%v:%v", top["name"], top["line"]); got != want {
			t.Fatalf("step %d stopped at %s, want %s", i+1, got, want)
		}
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("leaving the code without line numbers took %s", took)
	}
	d.runToEnd(t, threadID)
	if !strings.Contains(d.output(), "200000") {
		t.Fatalf("program output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}
