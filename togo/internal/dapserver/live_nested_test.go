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

// startProject writes a one-file project (main class app.M in
// src/main/java/app/M.java) to a temp dir and starts an in-process DAP session
// over pipes. It returns the driver and the path of M.java. Self-skips without a
// JDK.
func startProject(t *testing.T, source string) (*driver, string) {
	t.Helper()
	return startProjectAt(t, "app/M.java", "app.M", source)
}

// startProjectAt is startProject for a source file at rel (below
// src/main/java) whose main class is mainClass.
func startProjectAt(t *testing.T, rel, mainClass, source string) (*driver, string) {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	work := t.TempDir()
	path := filepath.Join(work, "src", "main", "java", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cappuJSON := `{"compilerOptions": {"mainClass": "` + mainClass + `", "quiet": true}}`
	if err := os.WriteFile(filepath.Join(work, "cappu.json"), []byte(cappuJSON), 0o644); err != nil {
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
	d := newDriver(inW, outR)
	if d.request(t, "initialize", map[string]any{"adapterID": "cappu"})["success"] != true {
		t.Fatal("initialize failed")
	}
	d.event(t, "initialized")
	return d, path
}

// setBreakpoints sets line breakpoints on path and returns the response's
// breakpoints.
func (d *driver) setBreakpoints(t *testing.T, path string, lines ...int) []map[string]any {
	t.Helper()
	bps := make([]map[string]any, len(lines))
	for i, l := range lines {
		bps[i] = map[string]any{"line": l}
	}
	resp := d.request(t, "setBreakpoints", map[string]any{
		"source":      map[string]any{"path": path},
		"breakpoints": bps,
	})
	if resp["success"] != true {
		t.Fatalf("setBreakpoints failed: %v", resp)
	}
	var out []map[string]any
	for _, b := range resp["body"].(map[string]any)["breakpoints"].([]any) {
		out = append(out, b.(map[string]any))
	}
	return out
}

// stoppedTop waits for a stopped event and returns the thread id and the top
// stack frame.
func (d *driver) stoppedTop(t *testing.T) (int, map[string]any) {
	t.Helper()
	body := d.event(t, "stopped")["body"].(map[string]any)
	threadID := int(body["threadId"].(float64))
	stack := d.request(t, "stackTrace", map[string]any{"threadId": threadID})
	top := stack["body"].(map[string]any)["stackFrames"].([]any)[0].(map[string]any)
	top["reason"] = body["reason"]
	return threadID, top
}

// runToEnd continues threadID and fails the test when the program stops again
// instead of running to its end.
func (d *driver) runToEnd(t *testing.T, threadID int) {
	t.Helper()
	d.request(t, "continue", map[string]any{"threadId": threadID})
	m := d.take(t, func(m map[string]any) bool {
		return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
	})
	if m["event"] == "stopped" {
		stack := d.request(t, "stackTrace", map[string]any{"threadId": threadID})
		top := stack["body"].(map[string]any)["stackFrames"].([]any)[0].(map[string]any)
		t.Fatalf("unexpected stop at %v line %v", top["name"], top["line"])
	}
}

const nestedSource = `package app;

public class M {
  static class In {
    void f() {
      System.out.println("in");
    }
  }

  interface Greeter { void greet(); }

  public static void main(String[] a) {
    new In().f();
    Greeter g = new Greeter() {
      public void greet() {
        System.out.println("anon");
      }
    };
    g.greet();
    Runnable r = () -> {
      System.out.println("lambda");
    };
    r.run();
    class Local {
      void h() {
        System.out.println("local");
      }
    }
    new Local().h();
    Second.go();
  }
}

class Second {
  static void go() {
    System.out.println("second");
  }
}
`

// TestDebugNestedClassesLive is the live test of issue #57: breakpoints in a
// nested class, an anonymous class body, a lambda, a local class and a secondary
// top-level class of the same file are set before any class is loaded and must
// each stop in their own class on the requested line.
func TestDebugNestedClassesLive(t *testing.T) {
	d, path := startProject(t, nestedSource)
	// stopOnEntry puts a second ClassPrepare request on app.M next to the one
	// for the file: both events arrive in one composite, which is resumed once.
	if d.request(t, "launch", map[string]any{"stopOnEntry": true})["success"] != true {
		t.Fatal("launch failed")
	}
	for _, bp := range d.setBreakpoints(t, path, 6, 16, 21, 26, 36) {
		// Nothing is loaded yet: a breakpoint must stay where it was asked for
		// instead of being reported as verified on some other line.
		if bp["verified"] != false || int(bp["line"].(float64)) == 0 {
			t.Fatalf("breakpoint before class load: %v", bp)
		}
	}
	d.request(t, "configurationDone", nil)

	want := []struct {
		name string
		line int
	}{
		{"app.M.main", 13}, // the entry stop
		{"app.M$In.f", 6},
		{"app.M$1.greet", 16},
		{"app.M.lambda$main$0", 21},
		{"app.M$1Local.h", 26},
		{"app.Second.go", 36},
	}
	for _, w := range want {
		threadID, top := d.stoppedTop(t)
		if (top["reason"] == "entry") != (w.name == "app.M.main") || top["name"] != w.name || int(top["line"].(float64)) != w.line {
			t.Fatalf("stopped at %v line %v (%v), want %s line %d", top["name"], top["line"], top["reason"], w.name, w.line)
		}
		if src, _ := top["source"].(map[string]any); src == nil || src["path"] != path {
			t.Fatalf("frame %s source = %v, want %s", w.name, top["source"], path)
		}
		d.request(t, "continue", map[string]any{"threadId": threadID})
	}
	d.event(t, "terminated")
	if out := d.output(); !strings.Contains(out, "second") {
		t.Fatalf("program output = %q", out)
	}
	d.request(t, "disconnect", nil)
}

// TestDebugNestedClassIssueRepro is the exact repro of issue #57: the nested
// class and its method sit on line 3. The breakpoint used to be reported as
// verified on line 4 and stop in main.
func TestDebugNestedClassIssueRepro(t *testing.T) {
	d, path := startProject(t, `package app;
public class M {
  static class In { void f() { System.out.println("x"); } }
  public static void main(String[] a) { new In().f(); }
}
`)
	if d.request(t, "launch", map[string]any{"stopOnEntry": true})["success"] != true {
		t.Fatal("launch failed")
	}
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	if top["reason"] != "entry" {
		t.Fatalf("expected an entry stop, got %v", top)
	}

	// M is loaded, M$In is not: line 3 has no code in M and must not move to 4.
	bp := d.setBreakpoints(t, path, 3)[0]
	if bp["verified"] != false || int(bp["line"].(float64)) != 3 {
		t.Fatalf("breakpoint in an unloaded nested class: %v", bp)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})

	// Line 3 holds In's implicit constructor and f: both stop, both on line 3.
	var names []string
	for range 2 {
		var top map[string]any
		threadID, top = d.stoppedTop(t)
		if int(top["line"].(float64)) != 3 || !strings.HasPrefix(top["name"].(string), "app.M$In.") {
			t.Fatalf("stopped at %v line %v, want app.M$In on line 3", top["name"], top["line"])
		}
		names = append(names, top["name"].(string))
		d.request(t, "continue", map[string]any{"threadId": threadID})
	}
	if names[1] != "app.M$In.f" {
		t.Fatalf("stops = %v, want the second one in app.M$In.f", names)
	}
	d.event(t, "terminated")
	d.request(t, "disconnect", nil)
}

const scopesSource = `package app;

public class M {
  static int twice(int x) {

    int y = x * 2;
    // comment
    return y;
  }

  // between methods

  public static void main(String[] a) {
    Runnable r = new Runnable() {

      public void run() {
        System.out.println(twice(2));
      }

    };
    r.run();

    class Local {
      void h() {
        System.out.println("local");
      }
    }
    new Local().h();
    System.out.println("end");
  }
}
`

// TestDebugBreakpointStaysInMethod pins the second half of issue #57: a
// breakpoint on a line without code moves to a later line of the method that
// contains it, and is left unverified rather than moved into another method or
// class. Every class of the file is loaded when the breakpoints are set.
func TestDebugBreakpointStaysInMethod(t *testing.T) {
	d, path := startProject(t, scopesSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, 29)
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	if top["name"] != "app.M.main" || int(top["line"].(float64)) != 29 {
		t.Fatalf("stopped at %v line %v", top["name"], top["line"])
	}

	cases := []struct {
		line     int
		verified bool
		actual   int
	}{
		{4, true, 6},      // method header -> first statement of twice
		{5, true, 6},      // blank line in twice
		{7, true, 8},      // comment line in twice
		{10, false, 10},   // between methods: must not move into main
		{11, false, 11},   // comment between methods
		{15, false, 15},   // blank line in the anonymous class body: not into run()
		{16, true, 17},    // header of run() -> its first statement
		{19, false, 19},   // blank line after run(): not into main's r.run()
		{20, false, 20},   // end of the anonymous class body
		{22, true, 28},    // blank line in main: skips the local class, stays in main
		{23, true, 23},    // local class header: its implicit constructor, not h()
		{24, true, 25},    // header of h() -> its first statement
		{17, true, 17},    // exact
		{30, true, 30},    // closing brace of main: its return
		{32, false, 32},   // past the last line
		{100, false, 100}, // beyond the file
	}
	lines := make([]int, len(cases))
	for i, c := range cases {
		lines[i] = c.line
	}
	got := d.setBreakpoints(t, path, lines...)
	for i, c := range cases {
		if got[i]["verified"] != c.verified || int(got[i]["line"].(float64)) != c.actual {
			t.Errorf("breakpoint on line %d: %v, want verified=%v line=%d", c.line, got[i], c.verified, c.actual)
		}
	}
	// Clearing the file's breakpoints removes them from every class: the
	// program runs to its end without stopping on main's last line.
	d.setBreakpoints(t, path)
	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.event(t, "terminated")
	d.request(t, "disconnect", nil)
}

// TestDebugNestedClassDefaultPackage: the classes of a file in the default
// package bind too, a secondary top-level class included.
func TestDebugNestedClassDefaultPackage(t *testing.T) {
	d, path := startProjectAt(t, "M.java", "M", `public class M {
  interface Op { int apply(int x); }
  public static void main(String[] a) {
    Op op = new Op() {
      public int apply(int x) {
        return x + 1;
      }
    };
    System.out.println(op.apply(1));
    Second.go();
  }
}
class Second {
  static void go() {
    System.out.println("second");
  }
}
`)
	if d.request(t, "launch", map[string]any{"stopOnEntry": true})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, 6, 15)
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	if top["reason"] != "entry" || top["name"] != "M.main" || int(top["line"].(float64)) != 4 {
		t.Fatalf("entry stop %v", top)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	threadID, top = d.stoppedTop(t)
	if top["reason"] != "breakpoint" || top["name"] != "M$1.apply" || int(top["line"].(float64)) != 6 {
		t.Fatalf("stopped at %v", top)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	threadID, top = d.stoppedTop(t)
	if top["name"] != "Second.go" || int(top["line"].(float64)) != 15 {
		t.Fatalf("stopped at %v", top)
	}
	if src, _ := top["source"].(map[string]any); src == nil || src["path"] != path {
		t.Fatalf("frame source = %v, want %s", top["source"], path)
	}
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

// TestDebugMovedBreakpointStaysOutOfAnonymousClass: a breakpoint that moved to
// the next line of its method is one breakpoint on that line. The anonymous
// class created further down loads later and has code on another line that
// starts in the same method (its constructor, on the "new" line); it must not
// get a second, unreported breakpoint there.
func TestDebugMovedBreakpointStaysOutOfAnonymousClass(t *testing.T) {
	d, path := startProject(t, `package app;
public class M {
  public static void main(String[] a) {

    System.out.println("a");
    Runnable r = new Runnable() {
      public void run() { System.out.println("r"); }
    };
    r.run();
  }
}
`)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, 4)
	d.request(t, "configurationDone", nil)
	changed := d.event(t, "breakpoint")["body"].(map[string]any)["breakpoint"].(map[string]any)
	if changed["verified"] != true || int(changed["line"].(float64)) != 5 {
		t.Fatalf("breakpoint event %v, want verified on line 5", changed)
	}
	threadID, top := d.stoppedTop(t)
	if top["name"] != "app.M.main" || int(top["line"].(float64)) != 5 {
		t.Fatalf("stopped at %v line %v", top["name"], top["line"])
	}
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

// TestDebugLineOpeningAnonymousClassDoesNotMove: line 5 starts in main but its
// only code is the anonymous class's, which is not loaded when the breakpoint
// is set. It must wait for that class instead of moving to main's line 6.
func TestDebugLineOpeningAnonymousClassDoesNotMove(t *testing.T) {
	d, path := startProject(t, `package app;
public class M {
  public static void main(String[] a) {
    Object o = new Object(
    ) { public String toString() { return "x"; } };
    System.out.println(o);
  }
}
`)
	if d.request(t, "launch", map[string]any{"stopOnEntry": true})["success"] != true {
		t.Fatal("launch failed")
	}
	d.request(t, "configurationDone", nil)
	threadID, _ := d.stoppedTop(t)
	bp := d.setBreakpoints(t, path, 5)[0]
	if bp["verified"] != false || int(bp["line"].(float64)) != 5 {
		t.Fatalf("breakpoint %v, want unverified on line 5", bp)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	for _, want := range []string{"app.M$1.<init>", "app.M$1.toString"} {
		var top map[string]any
		threadID, top = d.stoppedTop(t)
		if top["name"] != want || int(top["line"].(float64)) != 5 {
			t.Fatalf("stopped at %v line %v, want %s line 5", top["name"], top["line"], want)
		}
		if want == "app.M$1.toString" {
			break
		}
		d.request(t, "continue", map[string]any{"threadId": threadID})
	}
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

// TestDebugMovedBreakpointStaysInItsMethod: a breakpoint that moves down lands
// in the method it is written in only. Line 5 starts in m but holds nothing
// except a local class; line 9 holds m's code and a whole anonymous class.
// Both classes are loaded when the breakpoints are set, so their line tables
// are candidates too. Two breakpoints that end up on one location stop once.
func TestDebugMovedBreakpointStaysInItsMethod(t *testing.T) {
	d, path := startProject(t, `package app;
public class M {
  interface Op { int apply(int v); }
  static int m(int y) {
    ; class Local { int g() { return 7; } }
    y += new Local().g();

    // comment
    Op op = new Op() { public int apply(int v) { return v + 1; } };
    return op.apply(y);
  }
  public static void main(String[] a) {
    m(1);
    System.out.println(m(2));
  }
}
`)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, 14)
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	if top["name"] != "app.M.main" || int(top["line"].(float64)) != 14 {
		t.Fatalf("stopped at %v line %v", top["name"], top["line"])
	}

	got := d.setBreakpoints(t, path, 4, 7, 8)
	for i, want := range []int{6, 9, 9} {
		if got[i]["verified"] != true || int(got[i]["line"].(float64)) != want {
			t.Errorf("breakpoint %d: %v, want verified on line %d", i, got[i], want)
		}
	}
	for _, want := range []int{6, 9} {
		d.request(t, "continue", map[string]any{"threadId": threadID})
		threadID, top = d.stoppedTop(t)
		if top["name"] != "app.M.m" || int(top["line"].(float64)) != want {
			t.Fatalf("stopped at %v line %v, want app.M.m line %d", top["name"], top["line"], want)
		}
	}
	// No second stop for the other breakpoint on line 9, and none in the
	// anonymous class's constructor or method on that line.
	d.runToEnd(t, threadID)
	d.request(t, "disconnect", nil)
}

// TestDebugMovedBreakpointPicksEnclosingMethod: the line a breakpoint moves to
// can also hold code of a method that passes for the enclosing one by name: a
// lambda in a lambda, the constructor of an anonymous class created in a
// constructor, a run() in a run(). It stops in the enclosing one only. Then a
// step that ends on a breakpoint is one stop, not two.
func TestDebugMovedBreakpointPicksEnclosingMethod(t *testing.T) {
	d, path := startProject(t, `package app;
public class M {
  static int s;
  M() {
    // line 5
    Object o = new Object() { int q = s++; };
  }
  static class T implements Runnable {
    public void run() {
      // line 10
      Runnable r = new Runnable() { public void run() { s++; } };
      r.run();
    }
  }
  public static void main(String[] a) {
    Runnable outer = () -> {
      // line 17
      Runnable inner = () -> s++;
      inner.run();
    };
    outer.run();
    new M();
    new T().run();
    System.out.println(s);
    System.out.println(s);
  }
}
`)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, 5, 10, 17, 24, 25)
	d.request(t, "configurationDone", nil)
	var threadID int
	for i, want := range []struct {
		name string
		line int
	}{
		{"app.M.lambda$main$", 18},
		{"app.M.<init>", 6},
		{"app.M$T.run", 11},
		{"app.M.main", 24},
	} {
		if i > 0 {
			d.request(t, "continue", map[string]any{"threadId": threadID})
		}
		var top map[string]any
		threadID, top = d.stoppedTop(t)
		if !strings.HasPrefix(top["name"].(string), want.name) || int(top["line"].(float64)) != want.line {
			t.Fatalf("stop %d at %v line %v, want %s line %d", i, top["name"], top["line"], want.name, want.line)
		}
	}
	d.request(t, "next", map[string]any{"threadId": threadID})
	_, top := d.stoppedTop(t)
	if top["name"] != "app.M.main" || int(top["line"].(float64)) != 25 {
		t.Fatalf("step ended at %v line %v", top["name"], top["line"])
	}
	d.runToEnd(t, threadID) // a second stopped event for line 25 fails here
	d.request(t, "disconnect", nil)
}
