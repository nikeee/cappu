package dapserver

import (
	"strings"
	"testing"
	"time"
)

const evaluateSource = `package app;

import java.util.ArrayList;
import java.util.List;

public class M {
  static int counter = 10;
  static final String LABEL = "lbl";

  static class Late {
    static int v() {
      return 9; // LATE
    }
  }

  static class Customer {
    String name;
    Customer(String name) { this.name = name; }
    String greet(String who) { return "hi " + who + " from " + name; }
  }

  static class Base {
    int level = 1;
  }

  static class Order extends Base {
    Customer customer;
    int[] amounts = {5, 7, 11};
    List<String> items = new ArrayList<>(List.of("a", "b"));
    private int secret = 42;
    int level = 2;

    Order(Customer customer) { this.customer = customer; }

    int total() {
      int t = 0;
      for (int a : amounts) t += a; // TOTAL
      return t;
    }
    int scaled(int f) { return total() * f; }
    long scaled(long f) { return -f; }
    String describe(Object o) { return "obj:" + o; }
    void touch() { counter++; }
    int fail() { throw new IllegalStateException("boom"); }
    int late() { return Late.v(); }
    int collect() {
      int t = total();
      System.gc();
      return t;
    }
    static int twice(int x) { return 2 * x; }

    int viaAnonymous(int base) {
      Object probe = new Object() {
        @Override public String toString() {
          return "p" + base + secret; // ANON
        }
      };
      return probe.toString().length();
    }

    int run(int scale) {
      Order order = this;
      Base asBase = this;
      Integer boxed = 7;
      String text = "hi";
      String none = null;
      double ratio = 0.5;
      char c = 'x';
      boolean flag = true;
      Runnable r = () -> {
        int inner = scale + secret;
        System.out.println(inner); // LAMBDA
      };
      r.run();
      return scale + boxed; // BREAK
    }
  }

  public static void main(String[] a) {
    Order o = new Order(new Customer("ann"));
    System.out.println(o.viaAnonymous(4));
    System.out.println(o.run(3));
    System.out.println("counter=" + counter);
  }
}
`

// markerLine is the 1-based line of the source that holds the marker comment.
func markerLine(t *testing.T, source, marker string) int {
	t.Helper()
	for i, l := range strings.Split(source, "\n") {
		if strings.Contains(l, "// "+marker) {
			return i + 1
		}
	}
	t.Fatalf("no marker %s", marker)
	return 0
}

// eval evaluates an expression in a frame and returns the response.
func (d *driver) eval(t *testing.T, frame map[string]any, expression, context string) map[string]any {
	t.Helper()
	return d.request(t, "evaluate", map[string]any{
		"expression": expression, "frameId": int(frame["id"].(float64)), "context": context,
	})
}

// evalOK returns the result of an expression that has to evaluate.
func (d *driver) evalOK(t *testing.T, frame map[string]any, expression string) map[string]any {
	t.Helper()
	resp := d.eval(t, frame, expression, "watch")
	if resp["success"] != true {
		t.Fatalf("evaluate %s failed: %v", expression, resp["message"])
	}
	return resp["body"].(map[string]any)
}

// evalResults checks the result text of each expression.
func (d *driver) evalResults(t *testing.T, frame map[string]any, want [][2]string) {
	t.Helper()
	for _, w := range want {
		if got := d.evalOK(t, frame, w[0])["result"]; got != w[1] {
			t.Errorf("%s = %v, want %s", w[0], got, w[1])
		}
	}
}

// evalErrors checks that each expression fails with a message holding the text.
func (d *driver) evalErrors(t *testing.T, frame map[string]any, context string, want [][2]string) {
	t.Helper()
	for _, w := range want {
		resp := d.eval(t, frame, w[0], context)
		message, _ := resp["message"].(string)
		if resp["success"] != false || !strings.Contains(message, w[1]) {
			t.Errorf("%s: success %v message %q, want an error with %q", w[0], resp["success"], message, w[1])
		}
	}
}

// TestDebugEvaluateLive is the live test of issue #59: names, field paths,
// array elements, statics, operators and method calls evaluated against a
// real JVM, in the frames of a method, a lambda and an anonymous class.
func TestDebugEvaluateLive(t *testing.T) {
	d, path := startProject(t, evaluateSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path,
		markerLine(t, evaluateSource, "ANON"), markerLine(t, evaluateSource, "LAMBDA"),
		markerLine(t, evaluateSource, "BREAK"), markerLine(t, evaluateSource, "TOTAL"),
		markerLine(t, evaluateSource, "LATE"))
	d.request(t, "configurationDone", nil)

	// An anonymous class: the local it captured, a field of the enclosing
	// instance and a static of the outermost class.
	threadID, top := d.stoppedTop(t)
	d.evalResults(t, top, [][2]string{{"base", "4"}, {"secret", "42"}, {"counter", "10"}, {"base + secret", "46"}})
	d.request(t, "continue", map[string]any{"threadId": threadID})

	// A lambda: its own local, a captured local and a field of `this`.
	threadID, top = d.stoppedTop(t)
	d.evalResults(t, top, [][2]string{{"inner", "45"}, {"scale", "3"}, {"secret", "42"}, {"this.secret", "42"}})
	d.request(t, "continue", map[string]any{"threadId": threadID})

	d.event(t, "stopped")
	frames, _ := d.frames(t, threadID, nil)
	top, caller := frames[0], frames[1]
	if top["name"] != "app.M$Order.run" || caller["name"] != "app.M.main" {
		t.Fatalf("frames %v / %v", top["name"], caller["name"])
	}
	// The scope is asked for before any method runs: its frame has to survive
	// the invocations below.
	scopes, _ := d.scopeRefs(t, top)

	// Names, field paths, arrays and statics: no code runs for these.
	d.evalResults(t, top, [][2]string{
		{"scale", "3"},
		{"this.amounts", "int[3]"},
		{"order.customer.name", `"ann"`},
		{"amounts[2]", "11"},
		{"amounts.length", "3"},
		{"amounts[scale - 1]", "11"},
		{"secret", "42"},
		{"counter", "10"},
		{"M.counter", "10"},
		{"app.M.counter", "10"},
		{"LABEL", `"lbl"`},
		{"Integer.MAX_VALUE", "2147483647"},
		{"java.lang.Long.MIN_VALUE", "-9223372036854775808"},
		{"none", "null"},
		{"c", "'x'"},
		// A hidden field is the one of the declared type, like in Java.
		{"level", "2"},
		{"order.level", "2"},
		{"asBase.level", "1"},
		{"((Order) asBase).level", "2"},
	})
	// Operators.
	d.evalResults(t, top, [][2]string{
		{"scale + 1", "4"},
		{"scale * 2 > 5 && flag", "true"},
		{"scale < 0 || !flag", "false"},
		{"boxed == 7", "true"},
		{"boxed + 1", "8"},
		{"text + scale", `"hi3"`},
		{`"n=" + order.customer.name + c + ratio + none`, `"n=annx0.5null"`},
		{"ratio * 2", "1.0"},
		{"(long) scale", "3"},
		{"(int) 3.9", "3"},
		{"(byte) 200", "-56"},
		{`scale > 2 ? "big" : "small"`, `"big"`},
		{"order instanceof Order", "true"},
		{"order instanceof Base", "true"},
		{"text instanceof CharSequence", "true"},
		{"none instanceof String", "false"},
		{"none == null", "true"},
		{"order == this", "true"},
		{"order != this", "false"},
		{"-scale", "-3"},
		{"~scale", "-4"},
		{"7 % 3", "1"},
		{"7 / 2", "3"},
		{"7 / 2.0", "3.5"},
		{"1 << 33", "2"},
		{"1L << 33", "8589934592"},
		{"-16 >>> 28", "15"},
		{"2147483647 + 1", "-2147483648"},
		{"0x10 | 1", "17"},
		{"'a' + 1", "98"},
		{"1.5f", "1.5"},
		{"flag ^ true", "false"},
	})
	// A result that is an object or an array expands like in the variables view.
	amounts := d.evalOK(t, top, "amounts")
	if amounts["type"] != "int[]" || amounts["indexedVariables"] != float64(3) || refOf(amounts) == 0 {
		t.Fatalf("amounts %v", amounts)
	}
	if elements, _ := d.vars(t, refOf(amounts), nil); elements["1"]["value"] != "7" {
		t.Fatalf("amounts elements %v", elements)
	}
	customer := d.evalOK(t, top, "order.customer")
	if customer["type"] != "app.M$Customer" || refOf(customer) == 0 {
		t.Fatalf("customer %v", customer)
	}
	if fields, _ := d.vars(t, refOf(customer), nil); fields["name"]["value"] != `"ann"` {
		t.Fatalf("customer fields %v", fields)
	}
	if scale := d.evalOK(t, top, "scale"); scale["type"] != "int" || refOf(scale) != 0 {
		t.Fatalf("scale %v", scale)
	}

	// A hover runs no code.
	d.evalErrors(t, top, "hover", [][2]string{
		{"total()", "not called for a hover"},
		{"items.size()", "not called for a hover"},
		{`"" + order`, "not called for a hover"},
	})
	if resp := d.eval(t, top, "order.customer.name", "hover"); resp["success"] != true {
		t.Fatalf("hover on a field path failed: %v", resp["message"])
	}

	// Method calls. The breakpoint in total() does not stop the evaluation.
	d.evalResults(t, top, [][2]string{
		{"total()", "23"},
		{"order.total()", "23"},
		{"scaled(2)", "46"},
		{"scaled(2L)", "-2"},
		{"scaled(boxed)", "161"},
		{"items.size()", "2"},
		{"items.get(1)", `"b"`},
		{`items.contains("a")`, "true"},
		{`customer.greet("bob")`, `"hi bob from ann"`},
		{"customer.name.toUpperCase()", `"ANN"`},
		{"text.length() + 1", "3"},
		{"Order.twice(4)", "8"},
		{"twice(scale)", "6"},
		{"describe(5)", `"obj:5"`},
		{"describe(null)", `"obj:null"`},
		{`describe("s")`, `"obj:s"`},
		{"Integer.valueOf(3)", "3"},
		{"Math.max(scale, 9)", "9"},
		// A static method of an interface the source file imports.
		{"List.of(text).size()", "1"},
		{"total() // a comment", "23"},
		{`"" + customer.name.length() + items`, `"3[a, b]"`},
		{"items.isEmpty() ? 1 : items.get(0).length()", "1"},
		// A class the method loads suspends the VM while the debugger waits.
		{"late()", "9"},
		// A string made for the expression is used after the called method
		// passed a breakpoint and ran a collection. (HotSpot does not collect
		// it here even unpinned, so this does not prove the pinning.)
		{`"lit" + collect()`, `"lit23"`},
		{`customer.greet("b" + collect()).length()`, "15"},
		{"touch()", "void"},
		{"counter", "11"},
	})
	if list := d.evalOK(t, top, "items.subList(0, 1)"); refOf(list) == 0 || !strings.HasPrefix(list["type"].(string), "java.util.") {
		t.Fatalf("subList %v", list)
	}
	d.evalErrors(t, top, "repl", [][2]string{
		{"fail()", "java.lang.IllegalStateException: boom"},
		{"none.length()", "on null"},
		{"none.value", "of null"},
		{"amounts[3]", "ArrayIndexOutOfBoundsException"},
		{"1 / 0", "/ by zero"},
		{"nope", "cannot resolve nope"},
		{"nope.x.y", "cannot resolve nope.x.y"},
		{"nope.x()", "cannot resolve nope"},
		{"order.nope", "has no field nope"},
		{"order.nope()", "has no method nope"},
		{"scaled(text)", "takes these arguments"},
		{"scale +", "not a Java expression"},
		{"1; int x = 2", "not a Java expression"},
		{"", "empty expression"},
		{"scale = 5", "does not evaluate"},
		{"scale++", "does not evaluate"},
		{"new Object()", "does not evaluate"},
		{"Order", "is a type"},
		{"(String) order", "ClassCastException"},
		{"scale && flag", "not a boolean"},
		{"text - 1", "cannot be applied"},
	})
	// The program is where it was: the frames from before the calls still
	// read and write, and the caller's frame evaluates too.
	locals, _ := d.vars(t, scopes["Locals"], nil)
	if locals["scale"]["value"] != "3" || locals["text"]["value"] != `"hi"` {
		t.Fatalf("locals after the calls %v", locals)
	}
	if got := d.setVar(t, scopes["Locals"], "scale", "5"); got != "5" {
		t.Fatalf("setVariable scale = %s", got)
	}
	d.evalResults(t, top, [][2]string{{"scale", "5"}})
	d.evalResults(t, caller, [][2]string{{"a.length", "0"}, {"o.total()", "23"}, {"o.customer.name", `"ann"`}})
	if resp := d.request(t, "evaluate", map[string]any{"expression": "scale"}); resp["success"] != false {
		t.Fatal("evaluate without a frame succeeded")
	}
	// The class that late() loaded got its breakpoint while the call ran.
	late := markerLine(t, evaluateSource, "LATE")
	d.take(t, func(m map[string]any) bool {
		if m["type"] != "event" || m["event"] != "breakpoint" {
			return false
		}
		b := m["body"].(map[string]any)["breakpoint"].(map[string]any)
		return int(b["line"].(float64)) == late && b["verified"] == true
	})

	d.runToEnd(t, threadID)
	// run(5) + 7, and the counter that touch() moved.
	if out := d.output(); !strings.Contains(out, "12\n") || !strings.Contains(out, "counter=11") {
		t.Fatalf("program output = %q", out)
	}
}

const evaluateLockSource = `package app;

import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

public class M {
  static final Object lock = new Object();
  static final CountDownLatch held = new CountDownLatch(1);

  static int locked() {
    synchronized (lock) {
      return 1;
    }
  }

  public static void main(String[] a) throws Exception {
    Thread holder = new Thread(() -> {
      synchronized (lock) {
        held.countDown();
        try {
          new CountDownLatch(1).await(300, TimeUnit.MILLISECONDS);
        } catch (InterruptedException e) {
        }
      }
    });
    holder.start();
    held.await();
    int x = 1; // BREAK
    holder.join();
    System.out.println("done " + locked());
  }
}
`

// A method that needs a lock held by a suspended thread never returns. The
// evaluation gives up after the timeout, further calls on the thread are
// refused, and when the client resumes the program the call returns and the
// thread goes on: the program ends.
func TestDebugEvaluateTimeoutLive(t *testing.T) {
	invokeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { invokeTimeout = 5 * time.Second })
	d, path := startProject(t, evaluateLockSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, markerLine(t, evaluateLockSource, "BREAK"))
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)

	d.evalErrors(t, top, "repl", [][2]string{
		{"locked()", "did not return within 500ms"},
		{"locked()", "has not returned yet"},
	})
	d.runToEnd(t, threadID)
	if !strings.Contains(d.output(), "done 1") {
		t.Fatalf("program output = %q", d.output())
	}
}

const evaluateOverloadSource = `package app;

import java.util.ArrayList;
import java.util.List;

public class M {
  static class P {
    String name = "ann";
  }

  static class Box<T> {
    T value;
    Box(T v) { value = v; }
    T get() { return value; }
  }

  static class Bounded<T extends P> {
    T value;
    Bounded(T v) { value = v; }
  }

  static class Q extends P {
    int extra = 5;
  }

  static class A {
    A with(long x) { return this; }
    Object get(Number n) { return "A"; }
  }

  static class B extends A {
    @Override B with(long x) { return this; }
    @Override String get(Number n) { return "B"; }
  }

  static class Base {
    int x = 1;
    private int helper() { return 10; }
  }

  static class Sub extends Base {
    int x = 2;
  }

  static String show(Object o) { return "object"; }
  static String show(String s) { return "string"; }
  static String num(long l) { return "long"; }
  static String num(int i) { return "int"; }
  static String wide(double d) { return "double"; }
  static String wide(long l) { return "long"; }
  static String text(Object o) { return "object"; }
  static String text(CharSequence c) { return "chars"; }
  static String pair(int a, long b) { return "int,long"; }
  static String pair(long a, int b) { return "long,int"; }

  int outerField = 7;
  int outerMethod() { return 70; }
  static int outerStatic() { return 700; }
  int instanceOnly() { return 1; }
  int helper() { return 20; }

  class Inner extends Base {
    int innerMethod() { return 1; }
    int go() {
      return outerField + innerMethod(); // INNER
    }
  }

  static class Nested {
    static int run() {
      return 3; // NESTED
    }
  }

  public static void main(String[] a) {
    List<P> list = new ArrayList<>(List.of(new P()));
    Box<P> box = new Box<>(new P());
    Bounded<Q> bounded = new Bounded<>(new Q());
    StringBuilder sb = new StringBuilder();
    Object obj = List.of(1);
    short sh = 2;
    B b = new B();
    A asA = b;
    Box<Base> hidden = new Box<>(new Sub());
    Box<PSub> notHidden = new Box<>(new PSub());
    Box<HBase> skipsPrivate = new Box<>(new HLeaf());
    System.out.println(new M().new Inner().go() + Nested.run());
    System.out.println(list.size() + box.get().name + bounded.value.extra + sb + obj + sh + asA + hidden.value.x + notHidden.value.y + skipsPrivate.value.y); // BREAK
  }
}

class PBase {
  private int y = 1;
}

class PSub extends PBase {
  int y = 2;
}

class HBase {
  int y = 2;
}

class HMid extends HBase {
  private int y = 1;
}

class HLeaf extends HMid {}
`

// What javac does with generics and overloads, the evaluator does too: a
// field of a value whose declared type is an erased type variable, the
// overload that fits the arguments best, and an unqualified call of a method
// of an enclosing class.
func TestDebugEvaluateOverloadsAndGenericsLive(t *testing.T) {
	d, path := startProject(t, evaluateOverloadSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path,
		markerLine(t, evaluateOverloadSource, "INNER"), markerLine(t, evaluateOverloadSource, "NESTED"),
		markerLine(t, evaluateOverloadSource, "BREAK"))
	d.request(t, "configurationDone", nil)

	// An inner class: methods of its own and of the enclosing instance, like
	// the enclosing instance's fields.
	threadID, top := d.stoppedTop(t)
	d.evalResults(t, top, [][2]string{
		{"outerField", "7"},
		{"outerMethod()", "70"},
		{"outerStatic()", "700"},
		{"innerMethod()", "1"},
		{"outerField + outerMethod()", "77"},
		// Base.helper is private: Inner does not inherit it.
		{"helper()", "20"},
	})
	d.request(t, "continue", map[string]any{"threadId": threadID})

	// A static nested class: the enclosing class's static methods.
	threadID, top = d.stoppedTop(t)
	d.evalResults(t, top, [][2]string{{"outerStatic()", "700"}, {"run()", "3"}})
	d.evalErrors(t, top, "repl", [][2]string{{"outerMethod()", "app.M.outerMethod() is not static"}})
	d.request(t, "continue", map[string]any{"threadId": threadID})

	threadID, top = d.stoppedTop(t)
	d.evalResults(t, top, [][2]string{
		// Erased: get() returns an Object and value is one, but they hold a P.
		{"list.get(0).name", `"ann"`},
		{"box.value.name", `"ann"`},
		{"box.get().name", `"ann"`},
		{"box.get().name.length()", "3"},
		{"bounded.value.extra", "5"},
		{"bounded.value.name", `"ann"`},
		// Overloads, whatever order they are declared in.
		{`show("x")`, `"string"`},
		{"show(null)", `"string"`},
		{"show(list)", `"object"`},
		{"num(1)", `"int"`},
		{"num(1L)", `"long"`},
		{"wide(1)", `"long"`},
		{"wide(1.5)", `"double"`},
		{`text("s")`, `"chars"`},
		{"text(box)", `"object"`},
		{"pair(1, 2L)", `"int,long"`},
		// An override with a covariant return type, and the bridge method
		// javac makes for it, are one method.
		{"sb.append(obj).toString()", `"[1]"`},
		{"sb.append(sh).toString()", `"[1]2"`},
		{"b.with(1) == b", "true"},
		{"asA.with(sh) == b", "true"},
		{"b.get(1.5)", `"B"`},
		{"((Base) hidden.value).x", "1"},
		// A private field of a superclass is not inherited: nothing is hidden.
		{"notHidden.value.y", "2"},
		// ... and is not the field read either: javac reads HBase's y.
		{"skipsPrivate.value.y", "2"},
	})
	d.evalErrors(t, top, "repl", [][2]string{
		{"pair(1, 2)", "ambiguous"},
		{"instanceOnly()", "app.M.instanceOnly() is not static"},
		{"list.get(0).nope", "app.M$P has no field nope"},
		// Which x javac reads depends on the type argument, which is erased.
		{"hidden.value.x", "app.M$Sub hides field x of app.M$Base"},
	})
	d.runToEnd(t, threadID)
}
