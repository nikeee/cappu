package dapserver

import (
	"strings"
	"testing"
)

const inspectSource = `package app;

import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.TreeSet;
import java.util.Vector;

public class M {
  enum Color {
    RED, GREEN { @Override String name2() { return "g"; } };
    final String name = "shadow";
    String name2() { return name; }
  }

  static class Base {
    protected int id = 7;
  }

  static class Hide extends Point {
    int x = 77;
    Hide() { super(1, "h"); }
  }

  static class MyList extends ArrayList<String> {
    int size = 99;
  }

  static class Point extends Base {
    static int created = 0;
    static String label = "pts";
    int x;
    long big = 1L << 40;
    String name;
    Point next;
    Point(int x, String name) { this.x = x; this.name = name; created++; }

    String describe(int scale) {
      int[] small = {1, 2, 3};
      int[] spare = {1};
      int[] large = new int[250];
      large[249] = 9;
      String[] words = {"a", null};
      int[][] grid = {{1}, {2, 3}};
      List<String> list = new ArrayList<>(List.of("p", "q", "r"));
      Map<String, Integer> map = new HashMap<>(Map.of("k", 1));
      Set<Integer> set = new HashSet<>(Set.of(1, 2));
      Set<Integer> sorted = new TreeSet<>(Set.of(1, 2, 3, 4));
      Integer boxed = 42;
      Character ch = 'c';
      Double dbl = 1.5;
      Color color = Color.GREEN;
      Color plain = Color.RED;
      Object nothing = null;
      boolean flag = false;
      char c = 'x';
      double d = 0.25;
      float f = 0.1f;
      byte b = -3;
      String text = "hi";
      Point hide = new Hide();
      MyList mine = new MyList();
      mine.add("e");
      List<Integer> fixed = List.of(1, 2, 3);
      Vector<String> vec = new Vector<>(List.of("v"));
      double whole = 1.0;
      double huge = Double.POSITIVE_INFINITY;
      char quote = '\'';
      char nul = 0;
      char half = "\uD83D\uDE00".charAt(0);
      double sci = 1.0e7;
      Map<Integer, Integer> head = new TreeMap<>(Map.of(1, 1, 2, 2, 3, 3)).headMap(2);
      String out = name + ":" + x * scale + ":" + text + ":" + flag + ":" + c + ":" + d + ":" + f + ":" + b; // BREAK
      return out + ":" + created + ":" + label + ":" + id + ":" + (next == null) + ":" + big + ":" + (spare == null);
    }
  }

  public static void main(String[] a) {
    Point p = new Point(3, "pt");
    System.out.println(p.describe(2));
  }
}
`

// vars reads the children of a variablesReference: by name, and their names in
// order.
func (d *driver) vars(t *testing.T, ref int, extra map[string]any) (map[string]map[string]any, []string) {
	t.Helper()
	args := map[string]any{"variablesReference": ref}
	for k, v := range extra {
		args[k] = v
	}
	resp := d.request(t, "variables", args)
	if resp["success"] != true {
		t.Fatalf("variables failed: %v", resp)
	}
	byName := map[string]map[string]any{}
	var order []string
	for _, v := range resp["body"].(map[string]any)["variables"].([]any) {
		vm := v.(map[string]any)
		byName[vm["name"].(string)] = vm
		order = append(order, vm["name"].(string))
	}
	return byName, order
}

func refOf(v map[string]any) int { return int(v["variablesReference"].(float64)) }

// scopeRefs returns the variablesReference of each scope of a frame by name,
// and the scope names in order.
func (d *driver) scopeRefs(t *testing.T, frame map[string]any) (map[string]int, []string) {
	t.Helper()
	resp := d.request(t, "scopes", map[string]any{"frameId": int(frame["id"].(float64))})
	refs := map[string]int{}
	var order []string
	for _, sc := range resp["body"].(map[string]any)["scopes"].([]any) {
		sm := sc.(map[string]any)
		refs[sm["name"].(string)] = refOf(sm)
		order = append(order, sm["name"].(string))
	}
	return refs, order
}

// setVar sets a variable and returns the value the adapter reports back; it
// fails the test when the request does.
func (d *driver) setVar(t *testing.T, ref int, name, value string) string {
	t.Helper()
	resp := d.request(t, "setVariable", map[string]any{"variablesReference": ref, "name": name, "value": value})
	if resp["success"] != true {
		t.Fatalf("setVariable %s = %s failed: %v", name, value, resp["message"])
	}
	return resp["body"].(map[string]any)["value"].(string)
}

// TestDebugInspectLive is the live test of issue #58: this, expandable objects
// with inherited fields, paged arrays, the Statics scope, summaries and
// setVariable for locals and fields, all against a real JVM.
func TestDebugInspectLive(t *testing.T) {
	breakLine := 0
	for i, l := range strings.Split(inspectSource, "\n") {
		if strings.Contains(l, "// BREAK") {
			breakLine = i + 1
		}
	}
	d, path := startProject(t, inspectSource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, breakLine)
	d.request(t, "configurationDone", nil)
	threadID := int(d.event(t, "stopped")["body"].(map[string]any)["threadId"].(float64))
	frames := d.request(t, "stackTrace", map[string]any{"threadId": threadID})["body"].(map[string]any)["stackFrames"].([]any)
	top, caller := frames[0].(map[string]any), frames[1].(map[string]any)
	if top["name"] != "app.M$Point.describe" || caller["name"] != "app.M.main" {
		t.Fatalf("frames %v / %v", top["name"], caller["name"])
	}

	scopes, order := d.scopeRefs(t, top)
	if len(order) != 2 || order[0] != "Locals" || order[1] != "Statics" {
		t.Fatalf("scopes %v", order)
	}
	locals, localOrder := d.vars(t, scopes["Locals"], nil)
	// javac -g also records `this` as a local slot; it is listed once.
	if localOrder[0] != "this" || strings.Count(","+strings.Join(localOrder, ",")+",", ",this,") != 1 {
		t.Fatalf("locals %v, want this first and once", localOrder)
	}

	// Summaries, and what can be expanded.
	for name, want := range map[string]string{
		"scale":   "2",
		"small":   "int[3]",
		"large":   "int[250]",
		"words":   "java.lang.String[2]",
		"grid":    "int[2][]",
		"list":    "java.util.ArrayList (size=3)",
		"map":     "java.util.HashMap (size=1)",
		"set":     "java.util.HashSet (size=2)",
		"sorted":  "java.util.TreeSet (size=4)",
		"boxed":   "42",
		"ch":      "'c'",
		"dbl":     "1.5",
		"color":   "GREEN",
		"plain":   "RED",
		"nothing": "null",
		"flag":    "false",
		"c":       "'x'",
		"d":       "0.25",
		"f":       "0.1",
		"b":       "-3",
		"text":    `"hi"`,
		"mine":    "app.M$MyList (size=1)", // not its own field "size"
		"fixed":   "java.util.ImmutableCollections$ListN (size=3)",
		"vec":     "java.util.Vector (size=1)",
		"whole":   "1.0",
		"huge":    "Infinity",
		"quote":   `'\''`,
		"nul":     `'\u0000'`,
		"half":    `'\uD83D'`,
		"sci":     "1.0E7",
	} {
		if locals[name] == nil || locals[name]["value"] != want {
			t.Errorf("local %s = %v, want %s", name, locals[name], want)
		}
	}
	// A range view of a TreeMap keeps the whole map in a field: no size is
	// better than the wrong one.
	if v := locals["head"]["value"].(string); !strings.HasPrefix(v, "java.util.TreeMap$AscendingSubMap@") {
		t.Errorf("head = %v", v)
	}
	if v := locals["this"]; !strings.HasPrefix(v["value"].(string), "app.M$Point@") || v["type"] != "app.M$Point" || refOf(v) == 0 {
		t.Errorf("this = %v", v)
	}
	for _, name := range []string{"scale", "nothing", "text", "flag"} {
		if refOf(locals[name]) != 0 {
			t.Errorf("%s must not be expandable: %v", name, locals[name])
		}
	}
	for _, name := range []string{"small", "list", "color", "boxed"} {
		if refOf(locals[name]) == 0 {
			t.Errorf("%s must be expandable: %v", name, locals[name])
		}
	}
	if n, _ := locals["large"]["indexedVariables"].(float64); n != 250 {
		t.Errorf("large indexedVariables = %v", locals["large"]["indexedVariables"])
	}

	// this: declared fields first, then the inherited one; no statics.
	fields, fieldOrder := d.vars(t, refOf(locals["this"]), nil)
	if strings.Join(fieldOrder, ",") != "x,big,name,next,id" {
		t.Errorf("fields of this = %v", fieldOrder)
	}
	for name, want := range map[string]string{"x": "3", "big": "1099511627776", "name": `"pt"`, "next": "null", "id": "7"} {
		if fields[name]["value"] != want {
			t.Errorf("this.%s = %v, want %s", name, fields[name]["value"], want)
		}
	}

	// A field hidden by a subclass field of the same name is named with its
	// class, so both can be told apart and set.
	hideRef := refOf(locals["hide"])
	hidden, hiddenOrder := d.vars(t, hideRef, nil)
	if strings.Join(hiddenOrder, ",") != "x,x (app.M$Point),big,name,next,id" || hidden["x"]["value"] != "77" || hidden["x (app.M$Point)"]["value"] != "1" {
		t.Errorf("fields of hide = %v", hiddenOrder)
	}
	d.setVar(t, hideRef, "x (app.M$Point)", "5")
	d.setVar(t, hideRef, "x", "6")
	if hidden, _ := d.vars(t, hideRef, nil); hidden["x"]["value"] != "6" || hidden["x (app.M$Point)"]["value"] != "5" {
		t.Errorf("fields of hide after setVariable = %v / %v", hidden["x"], hidden["x (app.M$Point)"])
	}

	// Statics of the frame's class.
	statics, staticOrder := d.vars(t, scopes["Statics"], nil)
	if strings.Join(staticOrder, ",") != "created,label" || statics["created"]["value"] != "2" || statics["label"]["value"] != `"pts"` {
		t.Errorf("statics = %v", statics)
	}

	// Arrays: all elements, a page, a page past the end, object elements and a
	// nested array.
	small, smallOrder := d.vars(t, refOf(locals["small"]), nil)
	if strings.Join(smallOrder, ",") != "0,1,2" || small["0"]["value"] != "1" || small["2"]["value"] != "3" || small["1"]["type"] != "int" {
		t.Errorf("small = %v", small)
	}
	page, pageOrder := d.vars(t, refOf(locals["large"]), map[string]any{"filter": "indexed", "start": 240, "count": 10})
	if len(pageOrder) != 10 || pageOrder[0] != "240" || pageOrder[9] != "249" || page["249"]["value"] != "9" || page["248"]["value"] != "0" {
		t.Errorf("page 240..249 = %v", pageOrder)
	}
	if _, tail := d.vars(t, refOf(locals["large"]), map[string]any{"start": 245, "count": 100}); len(tail) != 5 || tail[4] != "249" {
		t.Errorf("page past the end = %v", tail)
	}
	if _, none := d.vars(t, refOf(locals["large"]), map[string]any{"start": 250, "count": 10}); len(none) != 0 {
		t.Errorf("page after the end = %v", none)
	}
	if _, all := d.vars(t, refOf(locals["large"]), nil); len(all) != 250 {
		t.Errorf("unpaged large has %d elements", len(all))
	}
	words, _ := d.vars(t, refOf(locals["words"]), nil)
	if words["0"]["value"] != `"a"` || words["1"]["value"] != "null" || words["0"]["type"] != "java.lang.String" {
		t.Errorf("words = %v", words)
	}
	grid, _ := d.vars(t, refOf(locals["grid"]), nil)
	if grid["1"]["value"] != "int[2]" {
		t.Errorf("grid[1] = %v", grid["1"])
	}
	if row, _ := d.vars(t, refOf(grid["1"]), nil); row["0"]["value"] != "2" || row["1"]["value"] != "3" {
		t.Errorf("grid[1] elements = %v", row)
	}

	// A library object expands to its fields too.
	if list, _ := d.vars(t, refOf(locals["list"]), nil); list["size"] == nil || list["size"]["value"] != "3" {
		t.Errorf("list fields = %v", list)
	}

	// The caller is a static frame: no this.
	callerScopes, _ := d.scopeRefs(t, caller)
	callerLocals, callerOrder := d.vars(t, callerScopes["Locals"], nil)
	if strings.Join(callerOrder, ",") != "a,p" || !strings.HasPrefix(callerLocals["p"]["value"].(string), "app.M$Point@") {
		t.Errorf("locals of main = %v", callerLocals)
	}
	if callerLocals["a"]["value"] != "java.lang.String[0]" {
		t.Errorf("a = %v", callerLocals["a"])
	}

	// setVariable: locals of every kind, instance fields (own and inherited)
	// and static fields. The adapter answers with the new value.
	thisRef := refOf(locals["this"])
	for _, set := range []struct {
		ref               int
		name, value, want string
	}{
		{scopes["Locals"], "scale", "5", "5"},
		{scopes["Locals"], "text", `"yo"`, `"yo"`},
		{scopes["Locals"], "flag", "true", "true"},
		{scopes["Locals"], "c", "'y'", "'y'"},
		{scopes["Locals"], "d", "1.5", "1.5"},
		{scopes["Locals"], "f", "2.5f", "2.5"},
		{scopes["Locals"], "b", "-128", "-128"},
		{scopes["Locals"], "spare", "null", "null"},
		{scopes["Locals"], "quote", `'\''`, `'\''`},
		{scopes["Locals"], "nul", `'\uD83D'`, `'\uD83D'`},
		{scopes["Locals"], "half", `'\0'`, `'\u0000'`},
		{scopes["Locals"], "sci", "1e-5", "1.0E-5"},
		{scopes["Locals"], "whole", "Infinity", "Infinity"},
		{scopes["Locals"], "nothing", `"an Object takes a string"`, `"an Object takes a string"`},
		{thisRef, "x", "10", "10"},
		{thisRef, "name", `"np"`, `"np"`},
		{thisRef, "big", "5L", "5"},
		{thisRef, "id", "8", "8"},
		{scopes["Statics"], "created", "9", "9"},
		{scopes["Statics"], "label", "null", "null"},
	} {
		if got := d.setVar(t, set.ref, set.name, set.value); got != set.want {
			t.Errorf("setVariable %s = %s answered %q, want %q", set.name, set.value, got, set.want)
		}
	}
	// Read back through the protocol, not just the response.
	if again, _ := d.vars(t, scopes["Locals"], nil); again["scale"]["value"] != "5" || again["text"]["value"] != `"yo"` || again["spare"]["value"] != "null" {
		t.Errorf("locals after setVariable = %v / %v / %v", again["scale"], again["text"], again["spare"])
	}
	if again, _ := d.vars(t, thisRef, nil); again["x"]["value"] != "10" || again["name"]["value"] != `"np"` || again["id"]["value"] != "8" {
		t.Errorf("fields after setVariable = %v", again)
	}

	// What cannot be set fails and changes nothing.
	for _, bad := range []struct {
		ref         int
		name, value string
	}{
		{scopes["Locals"], "scale", "abc"},
		{scopes["Locals"], "scale", "99999999999"},
		{scopes["Locals"], "b", "128"},
		{scopes["Locals"], "flag", "1"},
		{scopes["Locals"], "boxed", "7"},
		{scopes["Locals"], "words", `"x"`},
		{scopes["Locals"], "this", "null"},
		{scopes["Locals"], "nope", "1"},
		{thisRef, "nope", "1"},
		{thisRef, "next", `"a string is no Point"`},
		{refOf(locals["large"]), "0", "1"},
		{refOf(locals["boxed"]), "value", "6"},      // final, and shared by the Integer cache
		{refOf(locals["color"]), "name", `"other"`}, // final
		{123456, "x", "1"},
	} {
		resp := d.request(t, "setVariable", map[string]any{"variablesReference": bad.ref, "name": bad.name, "value": bad.value})
		if resp["success"] != false || resp["message"] == "" {
			t.Errorf("setVariable %s = %s must fail, got %v", bad.name, bad.value, resp)
		}
	}

	// References die with the stop: after a step the old ones name nothing,
	// not some object of the new stop.
	d.request(t, "next", map[string]any{"threadId": threadID})
	d.event(t, "stopped")
	newTop := d.request(t, "stackTrace", map[string]any{"threadId": threadID})["body"].(map[string]any)["stackFrames"].([]any)[0].(map[string]any)
	if int(newTop["id"].(float64)) == int(top["id"].(float64)) {
		t.Errorf("frame id %v was handed out again", newTop["id"])
	}
	newScopes, _ := d.scopeRefs(t, newTop)
	if newLocals, _ := d.vars(t, newScopes["Locals"], nil); newLocals["out"] == nil {
		t.Errorf("locals after the step = %v", newLocals)
	}
	if resp := d.request(t, "scopes", map[string]any{"frameId": int(top["id"].(float64))}); resp["success"] == true {
		if _, names := d.vars(t, refOf(resp["body"].(map[string]any)["scopes"].([]any)[0].(map[string]any)), nil); len(names) != 0 {
			t.Errorf("stale frame id still lists %v", names)
		}
	}
	for _, stale := range []int{scopes["Locals"], thisRef, refOf(locals["large"])} {
		if _, names := d.vars(t, stale, nil); len(names) != 0 {
			t.Errorf("stale variablesReference %d still lists %v", stale, names)
		}
	}
	if resp := d.request(t, "setVariable", map[string]any{"variablesReference": thisRef, "name": "x", "value": "1"}); resp["success"] != false {
		t.Errorf("setVariable on a stale variablesReference must fail: %v", resp)
	}

	// The program sees every assignment.
	d.runToEnd(t, threadID)
	want := "np:50:yo:true:y:1.5:2.5:-128:9:null:8:true:5:true"
	if !strings.Contains(d.output(), want) {
		t.Fatalf("program output = %q, want it to contain %q", d.output(), want)
	}
	d.request(t, "disconnect", nil)
}
