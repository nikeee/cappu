package dapserver

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// within waits that long for an event and reports whether it came.
func (d *driver) within(event string, wait time.Duration) (map[string]any, bool) {
	is := func(m map[string]any) bool { return m["type"] == "event" && m["event"] == event }
	for i, m := range d.buf {
		if is(m) {
			d.buf = append(d.buf[:i], d.buf[i+1:]...)
			return m, true
		}
	}
	deadline := time.After(wait)
	for {
		select {
		case m := <-d.all:
			if is(m) {
				return m, true
			}
			d.buf = append(d.buf, m)
		case <-deadline:
			return nil, false
		}
	}
}

const twoStopsSource = `package app;

import java.util.List;
import java.util.concurrent.CyclicBarrier;

public class M {
  static class Late {
    static int v() {
      return 9;
    }
  }

  static int late() {
    return Late.v();
  }

  public static void main(String[] a) throws Exception {
    CyclicBarrier start = new CyclicBarrier(2);
    Runnable work = () -> {
      try {
        start.await();
      } catch (Exception e) {
        throw new IllegalStateException(e);
      }
      List<Integer> one = List.of(1);
      int sum = 0;
      for (int i = 0; i < 12; i++) {
        sum += i; // BREAK
      }
    };
    Thread one = new Thread(work);
    Thread two = new Thread(work);
    one.start();
    two.start();
    one.join();
    two.join();
    System.out.println("end");
  }
}
`

// Two threads loop over one plain breakpoint. While the client looks at the
// stop of one, a method that runs for it (the size() of a collection in the
// Locals, a call in a watch) lets the other thread's breakpoint event in. That
// one waits: the stop in effect keeps its frames, there is no second `stopped`
// before the client resumed, and one `continue` resumes the program. Every
// one of the 24 hits is a stop of its own.
func twoThreadsStop(t *testing.T, inspect func(d *driver, path string, top map[string]any)) {
	twoThreadsStopIn(t, twoStopsSource, func(d *driver, path string) {
		d.setBreakpoints(t, path, markerLine(t, twoStopsSource, "BREAK"))
	}, inspect)
}

// twoThreadsStopIn is twoThreadsStop with a program whose two threads stop
// 24 times in all where arm asks them to.
func twoThreadsStopIn(t *testing.T, source string, arm func(d *driver, path string), inspect func(d *driver, path string, top map[string]any)) {
	d, path := startProject(t, source)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	arm(d, path)
	d.request(t, "configurationDone", nil)
	stops := 0
	for {
		m := d.take(t, func(m map[string]any) bool {
			return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
		})
		if m["event"] == "terminated" {
			break
		}
		stops++
		threadID := int(m["body"].(map[string]any)["threadId"].(float64))
		frames, _ := d.frames(t, threadID, nil)
		top := frames[0]
		inspect(d, path, top)
		if m, ok := d.within("stopped", 50*time.Millisecond); ok {
			t.Fatalf("stop %d: a second stopped event before the client resumed: %v", stops, m["body"])
		}
		// The frame of the stop is still the client's.
		if resp := d.eval(t, top, "i >= 0 && sum >= 0", "watch"); resp["success"] != true || resp["body"].(map[string]any)["result"] != "true" {
			t.Fatalf("stop %d: the frame after the inspection: %v %v", stops, resp["message"], resp["body"])
		}
		if resp := d.request(t, "continue", map[string]any{"threadId": threadID}); resp["success"] != true {
			t.Fatalf("continue: %v", resp["message"])
		}
	}
	if stops != 24 || !strings.Contains(d.output(), "end") {
		t.Fatalf("stops = %d, want 24; output %q", stops, d.output())
	}
}

func TestDebugTwoThreadsStopVariablesLive(t *testing.T) {
	twoThreadsStop(t, func(d *driver, _ string, top map[string]any) {
		scopes, _ := d.scopeRefs(t, top)
		locals, _ := d.vars(t, scopes["Locals"], nil)
		if got := locals["one"]["value"]; got != "java.util.ImmutableCollections$List12 (size=1)" {
			t.Errorf("one = %v", got)
		}
	})
}

func TestDebugTwoThreadsStopEvaluateLive(t *testing.T) {
	twoThreadsStop(t, func(d *driver, _ string, top map[string]any) {
		d.evalResults(t, top, [][2]string{{"late() + one.size()", "10"}})
	})
}

func TestDebugTwoThreadsStopPlainLive(t *testing.T) {
	twoThreadsStop(t, func(*driver, string, map[string]any) {})
}

// The client sends all breakpoints of a file again whenever one of them
// changes, and they get new requests: the hit that waits is one of a
// breakpoint that is still there, and stops.
func TestDebugTwoThreadsStopBreakpointsSetAgainLive(t *testing.T) {
	twoThreadsStop(t, func(d *driver, path string, top map[string]any) {
		d.evalResults(t, top, [][2]string{{"late() + one.size()", "10"}})
		d.setBreakpoints(t, path, markerLine(t, twoStopsSource, "BREAK"))
	})
}

const twoThrowsSource = `package app;

import java.util.List;
import java.util.concurrent.CyclicBarrier;

public class M {
  public static void main(String[] a) throws Exception {
    CyclicBarrier start = new CyclicBarrier(2);
    Runnable work = () -> {
      try {
        start.await();
      } catch (Exception e) {
        throw new IllegalStateException(e);
      }
      List<Integer> one = List.of(1);
      int sum = 0;
      for (int i = 0; i < 12; i++) {
        try {
          throw new IllegalArgumentException("x" + i);
        } catch (IllegalArgumentException e) {
          sum += i;
        }
      }
    };
    Thread one = new Thread(work);
    Thread two = new Thread(work);
    one.start();
    two.start();
    one.join();
    two.join();
    System.out.println("end");
  }
}
`

// The same for the exception filters, which the client sends again too.
func TestDebugTwoThreadsExceptionFiltersSetAgainLive(t *testing.T) {
	caught := map[string]any{"filters": []string{"caught"}}
	twoThreadsStopIn(t, twoThrowsSource, func(d *driver, _ string) {
		d.request(t, "setExceptionBreakpoints", caught)
	}, func(d *driver, _ string, top map[string]any) {
		d.evalResults(t, top, [][2]string{{"one.size()", "1"}})
		d.request(t, "setExceptionBreakpoints", caught)
	})
}

const stepBehindStopSource = `package app;

import java.util.concurrent.CyclicBarrier;

public class M {
  static void await(CyclicBarrier b) {
    try {
      b.await();
    } catch (Exception e) {
      throw new IllegalStateException(e);
    }
  }

  public static void main(String[] a) throws Exception {
    CyclicBarrier both = new CyclicBarrier(2);
    Runnable work = () -> {
      int sum = 0;
      await(both); // BREAK
      for (int i = 0; i < 5; i++) {
        sum += i;
      }
      System.out.println("sum " + sum);
    };
    Thread one = new Thread(work);
    Thread two = new Thread(work);
    one.start();
    two.start();
    one.join();
    two.join();
    System.out.println("end");
  }
}
`

// A step of one thread that another thread's stop came before (the step waits
// in the barrier for the other thread, which stops at the breakpoint first)
// gives way to the step the client asks for then: it does not stay behind and
// stop the program on every line.
func TestDebugStepAfterOtherThreadStopLive(t *testing.T) {
	d, path := startProject(t, stepBehindStopSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, markerLine(t, stepBehindStopSource, "BREAK"))
	d.request(t, "configurationDone", nil)
	first, _ := d.stoppedTop(t)
	d.request(t, "next", map[string]any{"threadId": first})
	body := d.event(t, "stopped")["body"].(map[string]any)
	other := int(body["threadId"].(float64))
	if body["reason"] != "breakpoint" || other == first {
		t.Fatalf("after the step of thread %d: %v", first, body)
	}
	d.setBreakpoints(t, path)
	d.request(t, "next", map[string]any{"threadId": other})
	stops := 0
	for {
		m := d.take(t, func(m map[string]any) bool {
			return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
		})
		if m["event"] == "terminated" {
			break
		}
		stops++
		body := m["body"].(map[string]any)
		threadID := int(body["threadId"].(float64))
		if stops > 1 || body["reason"] != "step" || threadID != other {
			t.Fatalf("stop %d after the second step: %v", stops, body)
		}
		d.request(t, "continue", map[string]any{"threadId": threadID})
	}
	if stops != 1 || !strings.Contains(d.output(), "end") {
		t.Fatalf("stops = %d, want 1; output %q", stops, d.output())
	}
}

const otherConditionSource = `package app;

import java.util.List;

public class M {
  static int checks;

  static boolean never(int i) {
    checks++;
    return i < 0;
  }

  public static void main(String[] a) throws Exception {
    Thread one = new Thread(() -> {
      int sum = 0;
      for (int i = 0; i < 12; i++) {
        sum += i; // BREAK
      }
    });
    Thread two = new Thread(() -> {
      int sum = 0;
      for (int i = 0; i < 600; i++) {
        sum += i; // NEVER
      }
    });
    one.start();
    two.start();
    one.join();
    two.join();
    System.out.println("end " + checks);
  }
}
`

// While the client looks at a stop, nothing of the program runs but what it
// calls: the breakpoint event of another thread that a call lets in waits,
// its condition too, until the client resumes. (Evaluated during the stop,
// such a condition also let the collector have what the client's
// evaluations made.)
func TestDebugOtherConditionWaitsForTheStopLive(t *testing.T) {
	d, path := startProject(t, otherConditionSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setSourceBreakpoints(t, path, []map[string]any{
		{"line": markerLine(t, otherConditionSource, "BREAK")},
		{"line": markerLine(t, otherConditionSource, "NEVER"), "condition": "never(i)"},
	})
	d.request(t, "configurationDone", nil)
	stops := 0
	for {
		m := d.take(t, func(m map[string]any) bool {
			return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
		})
		if m["event"] == "terminated" {
			break
		}
		stops++
		threadID := int(m["body"].(map[string]any)["threadId"].(float64))
		frames, _ := d.frames(t, threadID, nil)
		checks := d.evalOK(t, frames[0], "checks")["result"]
		list := d.evalOK(t, frames[0], "List.of(i, sum)")
		// Time for the events the call let in.
		if m, ok := d.within("stopped", 50*time.Millisecond); ok {
			t.Fatalf("stop %d: a second stopped event before the client resumed: %v", stops, m["body"])
		}
		d.evalResults(t, frames[0], [][2]string{{"checks", checks.(string)}})
		if elements, _ := d.vars(t, refOf(list), nil); len(elements) != 2 {
			t.Fatalf("stop %d: the result of the evaluation has %v", stops, elements)
		}
		d.request(t, "continue", map[string]any{"threadId": threadID})
	}
	if stops != 12 || !strings.Contains(d.output(), "end 600") || strings.Contains(d.output(), "breakpoint condition") {
		t.Fatalf("stops = %d, want 12; output %q", stops, d.output())
	}
}

// A pause while the program is stopped is a second suspension of the VM; one
// continue still resumes it.
func TestDebugPauseWhileStoppedLive(t *testing.T) {
	d, path := startProject(t, twoStopsSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, markerLine(t, twoStopsSource, "BREAK"))
	d.request(t, "configurationDone", nil)
	threadID, _ := d.stoppedTop(t)
	d.setBreakpoints(t, path)
	d.request(t, "pause", map[string]any{"threadId": threadID})
	d.event(t, "stopped")
	d.runToEnd(t, threadID)
}

const slowSource = `package app;

public class M {
  static boolean slow(int i) {
    try {
      Thread.sleep(1200);
    } catch (InterruptedException e) {
    }
    return false;
  }

  static String slowText() {
    slow(0);
    return "t";
  }

  public static void main(String[] a) throws Exception {
    int i = 1;
    i += 1; // COND
    i += 1; // LOG
    System.out.println("after " + i);
  }
}
`

// A condition whose call does not return in time cannot be evaluated, so the
// breakpoint stops. The call returns later: the thread stays stopped where
// the breakpoint is, until the client resumes.
func TestDebugConditionTimeoutStaysStoppedLive(t *testing.T) {
	invokeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { invokeTimeout = 5 * time.Second })
	d, path := startProject(t, slowSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setSourceBreakpoints(t, path, []map[string]any{
		{"line": markerLine(t, slowSource, "COND"), "condition": "slow(i)"},
	})
	d.request(t, "configurationDone", nil)
	body := d.event(t, "stopped")["body"].(map[string]any)
	threadID := int(body["threadId"].(float64))
	if _, ok := d.within("terminated", 2*time.Second); ok || strings.Contains(d.output(), "after") {
		t.Fatalf("the program went on without a continue; output %q", d.output())
	}
	// The call has returned by now: the frame is readable again.
	frames, _ := d.frames(t, threadID, nil)
	if int(frames[0]["line"].(float64)) != markerLine(t, slowSource, "COND") {
		t.Fatalf("top frame %v", frames[0])
	}
	d.evalResults(t, frames[0], [][2]string{{"i", "1"}})
	d.runToEnd(t, threadID)
	if out := d.output(); !strings.Contains(out, "did not return within 300ms") || !strings.Contains(out, "after 3") {
		t.Fatalf("program output = %q", out)
	}
}

// A logpoint whose expression does not return in time prints why and does not
// stop: the program goes on when the call returns, and ends.
func TestDebugLogpointTimeoutGoesOnLive(t *testing.T) {
	invokeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { invokeTimeout = 5 * time.Second })
	d, path := startProject(t, slowSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setSourceBreakpoints(t, path, []map[string]any{
		{"line": markerLine(t, slowSource, "LOG"), "logMessage": "v={slowText()}"},
	})
	d.request(t, "configurationDone", nil)
	if _, ok := d.within("terminated", 8*time.Second); !ok {
		t.Fatalf("the program never ended; output %q", d.output())
	}
	if out := d.output(); !strings.Contains(out, "v={slowText(): the call did not return within 300ms") || !strings.Contains(out, "after 3") {
		t.Fatalf("program output = %q", out)
	}
}

// A step of a thread that still runs a call given up on is refused: the
// thread is not where the client sees it, and the step would be lost. Once
// the call returned, it steps.
func TestDebugStepWhileCallRunsLive(t *testing.T) {
	invokeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { invokeTimeout = 5 * time.Second })
	d, path := startProject(t, slowSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setSourceBreakpoints(t, path, []map[string]any{
		{"line": markerLine(t, slowSource, "COND"), "condition": "slow(i)"},
	})
	d.request(t, "configurationDone", nil)
	body := d.event(t, "stopped")["body"].(map[string]any)
	threadID := int(body["threadId"].(float64))
	resp := d.request(t, "next", map[string]any{"threadId": threadID})
	if resp["success"] != false || !strings.Contains(fmt.Sprint(resp["message"]), "has not returned yet") {
		t.Fatalf("next while the call runs: %v %v", resp["success"], resp["message"])
	}
	if _, ok := d.within("terminated", 1500*time.Millisecond); ok {
		t.Fatalf("the program went on; output %q", d.output())
	}
	if resp := d.request(t, "next", map[string]any{"threadId": threadID}); resp["success"] != true {
		t.Fatalf("next after the call returned: %v", resp["message"])
	}
	_, top := d.stoppedTop(t)
	if int(top["line"].(float64)) != markerLine(t, slowSource, "LOG") {
		t.Fatalf("the step ended at %v", top)
	}
	d.runToEnd(t, threadID)
}

const calledThenHeldSource = `package app;

import java.util.concurrent.CyclicBarrier;

public class M {
  static int count;

  static synchronized void bump() {
    count++;
  }

  static int slowCall() {
    try {
      Thread.sleep(800);
    } catch (InterruptedException e) {
    }
    return 1;
  }

  public static void main(String[] a) throws Exception {
    CyclicBarrier step = new CyclicBarrier(2);
    Runnable work = () -> {
      for (int i = 0; i < 4; i++) {
        try {
          step.await();
        } catch (Exception e) {
          throw new IllegalStateException(e);
        }
        int s = i; // BREAK
        bump();
      }
    };
    Thread one = new Thread(work);
    Thread two = new Thread(work);
    one.start();
    two.start();
    one.join();
    two.join();
    System.out.println("end " + count);
  }
}
`

// A call on one thread is given up on while the other thread's hit waits;
// after the continue, that hit stops. The thread of the call stays suspended
// during that stop once its call returned.
func TestDebugCallGivenUpOnThenOtherStopLive(t *testing.T) {
	invokeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { invokeTimeout = 5 * time.Second })
	d, path := startProject(t, calledThenHeldSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, markerLine(t, calledThenHeldSource, "BREAK"))
	d.request(t, "configurationDone", nil)
	stopOrEnd := func(m map[string]any) bool {
		return m["type"] == "event" && (m["event"] == "stopped" || m["event"] == "terminated")
	}
	for {
		m := d.take(t, stopOrEnd)
		if m["event"] == "terminated" {
			break
		}
		called := int(m["body"].(map[string]any)["threadId"].(float64))
		frames, _ := d.frames(t, called, nil)
		if resp := d.eval(t, frames[0], "slowCall()", "watch"); resp["success"] != false {
			t.Fatalf("slowCall() returned in time: %v", resp["body"])
		}
		d.request(t, "continue", map[string]any{"threadId": called})
		m, ok := d.within("stopped", 200*time.Millisecond)
		if !ok {
			continue
		}
		other := int(m["body"].(map[string]any)["threadId"].(float64))
		if other == called {
			d.buf = append(d.buf, m) // the next round
			continue
		}
		frames, _ = d.frames(t, other, nil)
		before := d.evalOK(t, frames[0], "count")["result"]
		// The call returns meanwhile.
		time.Sleep(time.Second)
		if after := d.evalOK(t, frames[0], "count")["result"]; after != before {
			t.Fatalf("the thread of the call ran during the stop of the other one: count %v, then %v", before, after)
		}
		d.request(t, "continue", map[string]any{"threadId": other})
	}
	if !strings.Contains(d.output(), "end 8") {
		t.Fatalf("output %q", d.output())
	}
}
