package dapserver

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestParseHitCondition(t *testing.T) {
	for text, want := range map[string]hitTest{
		"":      {},
		"  ":    {},
		"5":     {"==", 5},
		" = 5 ": {"==", 5},
		"==5":   {"==", 5},
		"> 5":   {">", 5},
		">=5":   {">=", 5},
		"< 5":   {"<", 5},
		"<= 5":  {"<=", 5},
		"% 2":   {"%", 2},
	} {
		if got, err := parseHitCondition(text); err != nil || got != want {
			t.Errorf("%q: %+v, %v, want %+v", text, got, err, want)
		}
	}
	if got, err := parseHitCondition("2147483647"); err != nil || got != (hitTest{"==", 2147483647}) {
		t.Errorf("the largest count: %+v, %v", got, err)
	}
	// A JDWP count is an int: a larger one would wrap to a small count.
	for _, text := range []string{"2147483648", "4294967297", "> 99999999999999999999"} {
		if _, err := parseHitCondition(text); err == nil || !strings.Contains(err.Error(), "2147483647") {
			t.Errorf("%q: %v, want an error that names the largest count", text, err)
		}
	}
	for _, text := range []string{"abc", "5 5", "!= 5", "% 0", "0", "-1", "5.5", "i > 5"} {
		if _, err := parseHitCondition(text); err == nil {
			t.Errorf("%q: no error", text)
		}
	}
	passes := func(text string, hits ...int) {
		t.Helper()
		h, _ := parseHitCondition(text)
		var got []int
		for i := 1; i <= 6; i++ {
			if h.passes(i) {
				got = append(got, i)
			}
		}
		if !reflect.DeepEqual(got, hits) {
			t.Errorf("%q passes hits %v, want %v", text, got, hits)
		}
	}
	passes("", 1, 2, 3, 4, 5, 6)
	passes("3", 3)
	passes("> 4", 5, 6)
	passes(">= 4", 4, 5, 6)
	passes("< 3", 1, 2)
	passes("<= 2", 1, 2)
	passes("% 2", 2, 4, 6)
}

func TestLogSegments(t *testing.T) {
	for message, want := range map[string][]logSegment{
		"plain":                {{"plain", false}},
		"":                     nil,
		"i={i}":                {{"i=", false}, {"i", true}},
		"{a}{b} end":           {{"a", true}, {"b", true}, {" end", false}},
		"{ a + b }":            {{" a + b ", true}},
		"n={new int[]{1}[0]}!": {{"n=", false}, {"new int[]{1}[0]", true}, {"!", false}},
		"empty {} and { }":     {{"empty {} and { }", false}},
		"open {i":              {{"open {i", false}},
		"{i} open {":           {{"i", true}, {" open {", false}},
		"close } {i}":          {{"close } ", false}, {"i", true}},
		// Braces in string and char literals are no braces of the message.
		`a={s.equals("}")}`:   {{"a=", false}, {`s.equals("}")`, true}},
		`b={f("{", '}')} end`: {{"b=", false}, {`f("{", '}')`, true}, {" end", false}},
		`{"\"}" + '\''}`:      {{`"\"}" + '\''`, true}},
		`{"never closed}`:     {{`{"never closed}`, false}},
		// A backslash makes a brace text.
		`c=\{i\} {i}`: {{"c={i} ", false}, {"i", true}},
		`\{{i}\}`:     {{"{", false}, {"i", true}, {"}", false}},
		`a\b \n`:      {{`a\b \n`, false}},
		// Two backslashes are one, which leaves a brace after them its meaning.
		`d=\\{i}`:  {{`d=\`, false}, {"i", true}},
		`e=\\\{i}`: {{`e=\{i}`, false}},
		`C:\\dir`:  {{`C:\dir`, false}},
	} {
		if got := logSegments(message); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v, want %+v", message, got, want)
		}
	}
}

func TestMatchesClassPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"java.*", "java.lang.String", true},
		{"java.*", "javax.swing.JFrame", false},
		{"*.Generated", "app.Generated", true},
		{"*.Generated", "app.GeneratedX", false},
		{"app.M", "app.M", true},
		{"app.M", "app.M$In", false},
	} {
		if got := matchesClassPattern(tc.pattern, tc.name); got != tc.want {
			t.Errorf("%s ~ %s = %v", tc.pattern, tc.name, got)
		}
	}
}

const conditionSource = `package app;

public class M {
  static int calls = 0;

  static boolean accept(int i) {
    calls++;
    return i == 3;
  }

  public static void main(String[] a) {
    int sum = 0;
    String text = "hi";
    for (int i = 0; i < 6; i++) {
      sum += i; // COND
    }
    for (int i = 0; i < 6; i++) {
      sum += i; // CALL
    }
    for (int i = 0; i < 6; i++) {
      sum += i; // HIT
    }
    for (int i = 0; i < 6; i++) {
      sum += i; // MOD
    }
    for (int i = 0; i < 6; i++) {
      sum += i; // GE
    }
    for (int i = 0; i < 6; i++) {
      sum += i; // BOTH
    }
    for (int i = 0; i < 3; i++) {
      sum += i; // LOG
    }
    for (int i = 0; i < 2; i++) {
      sum += i; // LOGIF
    }
    sum += 1; // BROKEN
    System.out.println("sum=" + sum);
  }
}
`

// setSourceBreakpoints sets breakpoints given as SourceBreakpoint objects and
// returns the response's breakpoints.
func (d *driver) setSourceBreakpoints(t *testing.T, path string, bps []map[string]any) []map[string]any {
	t.Helper()
	resp := d.request(t, "setBreakpoints", map[string]any{"source": map[string]any{"path": path}, "breakpoints": bps})
	if resp["success"] != true {
		t.Fatalf("setBreakpoints failed: %v", resp)
	}
	var out []map[string]any
	for _, b := range resp["body"].(map[string]any)["breakpoints"].([]any) {
		out = append(out, b.(map[string]any))
	}
	return out
}

// TestDebugConditionalBreakpointsLive is the live test of the conditions, hit
// counts and logpoints of issue #60. The loops run one after the other on one
// thread, so the stops come in a fixed order.
func TestDebugConditionalBreakpointsLive(t *testing.T) {
	d, path := startProject(t, conditionSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	line := func(marker string) int { return markerLine(t, conditionSource, marker) }
	set := d.setSourceBreakpoints(t, path, []map[string]any{
		{"line": line("COND"), "condition": "i == 3"},
		{"line": line("CALL"), "condition": "accept(i) // runs in the program"},
		{"line": line("HIT"), "hitCondition": "4"},
		{"line": line("MOD"), "hitCondition": "% 2"},
		{"line": line("GE"), "hitCondition": ">= 5"},
		{"line": line("BOTH"), "condition": "i % 2 == 0", "hitCondition": "2"},
		{"line": line("LOG"), "logMessage": "i={i} twice={i * 2} text={text} {text.length()} {nope} {}"},
		{"line": line("LOGIF"), "logMessage": "only {i}", "condition": "i == 1"},
		{"line": line("BROKEN"), "condition": "nope > 1"},
		{"line": line("COND") + 1, "condition": "i =="},
		{"line": line("COND") + 2, "hitCondition": "often"},
	})
	for i, wantMessage := range map[int]string{9: "condition: not a Java expression", 10: `hit condition "often"`} {
		if set[i]["verified"] != false || !strings.Contains(set[i]["message"].(string), wantMessage) {
			t.Errorf("breakpoint %d: %v, want unverified with %q", i, set[i], wantMessage)
		}
	}
	d.request(t, "configurationDone", nil)

	// Each stop: the line it is on and the value of i there.
	want := []struct {
		marker string
		i      string
	}{
		{"COND", "3"},
		{"CALL", "3"},
		{"HIT", "3"},                             // the fourth hit
		{"MOD", "1"}, {"MOD", "3"}, {"MOD", "5"}, // every second hit
		{"GE", "4"}, {"GE", "5"},
		{"BOTH", "2"}, // the second hit at which the condition holds
		{"BROKEN", ""},
	}
	threadID := 0
	for n, w := range want {
		var top map[string]any
		threadID, top = d.stoppedTop(t)
		if got := int(top["line"].(float64)); got != line(w.marker) || top["reason"] != "breakpoint" {
			t.Fatalf("stop %d at line %d (%v), want %s (line %d)", n, got, top["reason"], w.marker, line(w.marker))
		}
		if w.i != "" {
			d.evalResults(t, top, [][2]string{{"i", w.i}})
		}
		if w.marker == "HIT" {
			// The condition of CALL ran once per hit, in the program.
			d.evalResults(t, top, [][2]string{{"calls", "6"}})
		}
		if n < len(want)-1 {
			d.request(t, "continue", map[string]any{"threadId": threadID})
		}
	}
	d.runToEnd(t, threadID)
	out := d.output()
	for _, wantLine := range []string{
		"i=0 twice=0 text=hi 2 {nope: cannot resolve nope} {}\n",
		"i=1 twice=2 text=hi 2 {nope: cannot resolve nope} {}\n",
		"i=2 twice=4 text=hi 2 {nope: cannot resolve nope} {}\n",
		"only 1\n",
		`breakpoint condition "nope > 1" at line ` + strconv.Itoa(line("BROKEN")) + ": cannot resolve nope\n",
		"sum=95\n",
	} {
		if !strings.Contains(out, wantLine) {
			t.Errorf("output lacks %q:\n%s", wantLine, out)
		}
	}
	if strings.Contains(out, "only 0") || strings.Count(out, "twice=") != 3 {
		t.Errorf("logpoints printed too much:\n%s", out)
	}
}

const raceSource = `package app;

import java.util.concurrent.CyclicBarrier;
import java.util.concurrent.atomic.AtomicInteger;

public class M {
  static final AtomicInteger checks = new AtomicInteger();

  static boolean never(int i) {
    checks.incrementAndGet();
    return i < 0;
  }

  public static void main(String[] a) throws Exception {
    CyclicBarrier start = new CyclicBarrier(2);
    Runnable work = () -> {
      try {
        start.await();
      } catch (Exception e) {
        throw new IllegalStateException(e);
      }
      int sum = 0;
      for (int i = 0; i < 40; i++) {
        sum += i; // BREAK
      }
    };
    Thread one = new Thread(work);
    Thread two = new Thread(work);
    one.start();
    two.start();
    one.join();
    two.join();
    System.out.println("checks=" + checks.get());
  }
}
`

// Two threads run into one conditional breakpoint at the same time. Each hit
// suspends the whole VM, so a thread whose condition is evaluated can be
// suspended twice; its condition's method still has to run. Whatever the
// interleaving, the condition is evaluated 80 times, never holds, and nothing
// stops or times out.
func TestDebugConditionalBreakpointTwoThreadsLive(t *testing.T) {
	d, path := startProject(t, raceSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setSourceBreakpoints(t, path, []map[string]any{
		{"line": markerLine(t, raceSource, "BREAK"), "condition": "never(i)"},
	})
	d.request(t, "configurationDone", nil)
	m := d.take(t, func(m map[string]any) bool {
		return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
	})
	if m["event"] == "stopped" {
		t.Fatalf("stopped: %v\n%s", m["body"], d.output())
	}
	if out := d.output(); !strings.Contains(out, "checks=80") || strings.Contains(out, "breakpoint condition") {
		t.Fatalf("program output = %q", out)
	}
}

const exceptionSource = `package app;

public class M {
  static int parse(String s) {
    try {
      return Integer.parseInt(s);
    } catch (NumberFormatException e) {
      return -1;
    }
  }

  static void thrower(int i) {
    if (i == 2) {
      throw new IllegalStateException("bad " + i); // THROW
    }
  }

  static int ok() {
    try {
      throw new IllegalArgumentException("inner");
    } catch (IllegalArgumentException e) {
      return 1;
    }
  }

  public static void main(String[] a) {
    System.out.println(parse("x"));
    thrower(1);
    thrower(2);
  }
}
`

// exceptionStop waits for a stop at an exception and returns the thread, the
// stopped event's body and the exceptionInfo.
func (d *driver) exceptionStop(t *testing.T) (int, map[string]any, map[string]any) {
	t.Helper()
	body := d.event(t, "stopped")["body"].(map[string]any)
	if body["reason"] != "exception" {
		t.Fatalf("stop reason %v", body)
	}
	threadID := int(body["threadId"].(float64))
	info := d.request(t, "exceptionInfo", map[string]any{"threadId": threadID})
	if info["success"] != true {
		t.Fatalf("exceptionInfo failed: %v", info["message"])
	}
	return threadID, body, info["body"].(map[string]any)
}

// The "uncaught" filter, set before the launch: the exception the program
// catches is passed over, the one that ends it stops where it is thrown, with
// its type, message and stack.
func TestDebugUncaughtExceptionLive(t *testing.T) {
	d, path := startProject(t, exceptionSource)
	if resp := d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{"uncaught"}}); resp["success"] != true {
		t.Fatalf("setExceptionBreakpoints failed: %v", resp)
	}
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	// A plain breakpoint elsewhere: at it, the thread is at no exception.
	d.setBreakpoints(t, path, markerLine(t, exceptionSource, "THROW")-1)
	d.request(t, "configurationDone", nil)
	threadID, _ := d.stoppedTop(t)
	if resp := d.request(t, "exceptionInfo", map[string]any{"threadId": threadID}); resp["success"] != false {
		t.Fatalf("exceptionInfo at a breakpoint: %v", resp)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.stoppedTop(t) // thrower(2)
	d.request(t, "continue", map[string]any{"threadId": threadID})

	threadID, body, info := d.exceptionStop(t)
	if body["description"] != "Paused on java.lang.IllegalStateException" || body["text"] != "bad 2" {
		t.Errorf("stopped %v", body)
	}
	details := info["details"].(map[string]any)
	if info["exceptionId"] != "java.lang.IllegalStateException" || info["description"] != "bad 2" || info["breakMode"] != "unhandled" ||
		details["typeName"] != "IllegalStateException" || details["fullTypeName"] != "java.lang.IllegalStateException" || details["message"] != "bad 2" {
		t.Errorf("exceptionInfo %v", info)
	}
	throwLine := markerLine(t, exceptionSource, "THROW")
	wantStack := "java.lang.IllegalStateException: bad 2\n\tat app.M.thrower(M.java:" + strconv.Itoa(throwLine) + ")\n\tat app.M.main(M.java:"
	if stack := details["stackTrace"].(string); !strings.HasPrefix(stack, wantStack) {
		t.Errorf("stack trace %q, want it to start with %q", stack, wantStack)
	}
	frames, _ := d.frames(t, threadID, nil)
	if frames[0]["name"] != "app.M.thrower" || int(frames[0]["line"].(float64)) != throwLine {
		t.Errorf("top frame %v", frames[0])
	}
	// The thread stopped at an event: its frame evaluates, calls included, and
	// an exception a called method throws and catches is no stop.
	d.evalResults(t, frames[0], [][2]string{{"i", "2"}, {"parse(\"7\") + ok()", "8"}})

	d.runToEnd(t, threadID)
	if out := d.output(); !strings.Contains(out, "-1\n") || !strings.Contains(out, "IllegalStateException: bad 2") {
		t.Fatalf("program output = %q", out)
	}
}

// Both filters, set while the program is suspended at its start: the first
// stop is the exception the program catches, thrown inside the JDK. The
// exceptions the JDK throws and catches itself while it starts are passed
// over. Clearing the filters then lets the uncaught one end the program.
func TestDebugCaughtExceptionLive(t *testing.T) {
	d, _ := startProject(t, exceptionSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{"caught", "uncaught"}})
	d.request(t, "configurationDone", nil)

	threadID, body, info := d.exceptionStop(t)
	if body["description"] != "Paused on java.lang.NumberFormatException" || info["breakMode"] != "always" {
		t.Fatalf("stopped %v, exceptionInfo %v", body, info)
	}
	if stack := info["details"].(map[string]any)["stackTrace"].(string); !strings.Contains(stack, "\tat java.lang.Integer.parseInt(Integer.java:") ||
		!strings.Contains(stack, "\tat app.M.parse(M.java:6)\n\tat app.M.main(M.java:") {
		t.Errorf("stack trace %q", stack)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})

	threadID, body, info = d.exceptionStop(t)
	if body["text"] != "bad 2" || info["breakMode"] != "unhandled" {
		t.Fatalf("stopped %v, exceptionInfo %v", body, info)
	}
	// An exception that a method called for an evaluation throws and catches
	// is no stop.
	frames, _ := d.frames(t, threadID, nil)
	d.evalResults(t, frames[0], [][2]string{{"ok()", "1"}})
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{}})
	d.runToEnd(t, threadID)
}

const executorSource = `package app;

import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;

public class M {
  public static void main(String[] a) throws Exception {
    ExecutorService ex = Executors.newSingleThreadExecutor();
    Future<?> f = ex.submit(() -> {
      throw new IllegalStateException("in task"); // THROW
    });
    try {
      f.get();
    } catch (Exception e) {
      System.out.println("got " + e.getCause().getMessage());
    }
    ex.shutdown();
  }
}
`

// The "caught" filter passes over what the JDK throws and catches itself, not
// an exception of the program that the JDK catches: a task's exception, which
// the executor keeps for Future.get.
func TestDebugCaughtByTheJDKLive(t *testing.T) {
	d, _ := startProject(t, executorSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{"caught"}})
	d.request(t, "configurationDone", nil)

	threadID, body, info := d.exceptionStop(t)
	if body["description"] != "Paused on java.lang.IllegalStateException" || body["text"] != "in task" || info["breakMode"] != "always" {
		t.Fatalf("stopped %v, exceptionInfo %v", body, info)
	}
	frames, _ := d.frames(t, threadID, nil)
	if int(frames[0]["line"].(float64)) != markerLine(t, executorSource, "THROW") {
		t.Fatalf("top frame %v", frames[0])
	}
	// Future.get throws the ExecutionException in the JDK; main catches it.
	d.request(t, "continue", map[string]any{"threadId": threadID})
	threadID, body, _ = d.exceptionStop(t)
	if body["description"] != "Paused on java.util.concurrent.ExecutionException" {
		t.Fatalf("stopped %v", body)
	}
	d.runToEnd(t, threadID)
	if !strings.Contains(d.output(), "got in task") {
		t.Fatalf("program output = %q", d.output())
	}
}

const unverifiedSource = `package app;

public class M {
  static int field;

  static class Later {
    static int v() {
      return 1; // LATER
    }
  }

  public static void main(String[] a) {
    int x = 1; // MAIN
    System.out.println(x + Later.v());
  }
}
`

// An unverified breakpoint says why: before the launch, while its class is
// not loaded, and when the loaded class has no code on its line.
func TestDebugUnverifiedBreakpointMessagesLive(t *testing.T) {
	d, path := startProject(t, unverifiedSource)
	line := func(marker string) int { return markerLine(t, unverifiedSource, marker) }
	const fieldLine = 4 // `static int field;`: no code, in no method
	messages := func(bps []map[string]any) []string {
		var out []string
		for _, b := range bps {
			if b["verified"] != false {
				t.Fatalf("verified: %v", b)
			}
			out = append(out, b["message"].(string))
		}
		return out
	}
	before := messages(d.setBreakpoints(t, path, line("MAIN")))
	if !strings.Contains(before[0], "not running") {
		t.Errorf("before the launch: %q", before[0])
	}
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	set := d.setBreakpoints(t, path, line("MAIN"), fieldLine, line("LATER"))
	for i, m := range messages(set) {
		if !strings.Contains(m, "not loaded yet") {
			t.Errorf("breakpoint %d while nothing is loaded: %q", i, m)
		}
	}
	d.request(t, "configurationDone", nil)

	// M loads: MAIN binds, and the other lines turn out to have no code in it.
	changed := map[int]map[string]any{}
	for len(changed) < 3 {
		b := d.event(t, "breakpoint")["body"].(map[string]any)["breakpoint"].(map[string]any)
		changed[int(b["line"].(float64))] = b
	}
	if b := changed[line("MAIN")]; b["verified"] != true || b["message"] != nil {
		t.Errorf("MAIN after M loaded: %v", b)
	}
	for _, l := range []int{fieldLine, line("LATER")} {
		if b := changed[l]; b["verified"] != false || !strings.Contains(b["message"].(string), "no executable code on this line in the classes loaded so far") {
			t.Errorf("line %d after M loaded: %v", l, b)
		}
	}
	threadID, _ := d.stoppedTop(t)
	d.request(t, "continue", map[string]any{"threadId": threadID})
	// Later loads when main calls it.
	if b := d.event(t, "breakpoint")["body"].(map[string]any)["breakpoint"].(map[string]any); b["verified"] != true || int(b["line"].(float64)) != line("LATER") {
		t.Errorf("LATER after it loaded: %v", b)
	}
	threadID, _ = d.stoppedTop(t)
	d.runToEnd(t, threadID)
}
