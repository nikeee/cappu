package dapserver

import (
	"strings"
	"testing"
)

const summarySource = `package app;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collection;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;

public class M {
  static int sizeCalls = 0;

  static class Counting extends ArrayDeque<String> {
    @Override public int size() {
      sizeCalls++;
      return 99;
    }
  }

  public static void main(String[] a) {
    ArrayDeque<String> deque = new ArrayDeque<>(List.of("a", "b"));
    Map<String, Integer> concurrent = new ConcurrentHashMap<>(Map.of("k", 1, "l", 2, "m", 3));
    List<Integer> one = List.of(1);
    Set<Integer> two = Set.of(1, 2);
    Map<Integer, Integer> single = Map.of(1, 1);
    List<String> empty = Collections.emptyList();
    List<Integer> fixed = Arrays.asList(1, 2, 3, 4);
    List<String> cow = new CopyOnWriteArrayList<>(List.of("x"));
    Set<String> keys = new HashMap<>(Map.of("p", 1, "q", 2)).keySet();
    Collection<Integer> values = new HashMap<>(Map.of("p", 1)).values();
    Counting counting = new Counting();
    List<String> wrapped = Collections.unmodifiableList(new ArrayList<>(List.of("w")));
    Object[] box = {deque};
    int local = 5;
    System.out.println("calls=" + sizeCalls + local); // BREAK
  }
}
`

// The summaries of issue #58 that need the collection's size() to run: only
// for JDK classes whose size() takes no lock and calls no code of the
// program, and never for a hover. The frame is as readable afterwards as
// before.
func TestDebugCollectionSizeLive(t *testing.T) {
	d, path := startProject(t, summarySource)
	if d.request(t, "launch", map[string]any{})["success"] != true {
		t.Fatal("launch failed")
	}
	d.setBreakpoints(t, path, markerLine(t, summarySource, "BREAK"))
	d.request(t, "configurationDone", nil)
	threadID, top := d.stoppedTop(t)
	scopes, _ := d.scopeRefs(t, top)

	for round := range 2 { // the second read works on frames the first one's calls left stale
		locals, _ := d.vars(t, scopes["Locals"], nil)
		for name, want := range map[string]string{
			"deque":      "java.util.ArrayDeque (size=2)",
			"concurrent": "java.util.concurrent.ConcurrentHashMap (size=3)",
			"one":        "java.util.ImmutableCollections$List12 (size=1)",
			"two":        "java.util.ImmutableCollections$Set12 (size=2)",
			"single":     "java.util.ImmutableCollections$Map1 (size=1)",
			"empty":      "java.util.Collections$EmptyList (size=0)",
			"fixed":      "java.util.Arrays$ArrayList (size=4)",
			"cow":        "java.util.concurrent.CopyOnWriteArrayList (size=1)",
			"keys":       "java.util.HashMap$KeySet (size=2)",
			"values":     "java.util.HashMap$Values (size=1)",
			"local":      "5",
		} {
			if got := locals[name]["value"]; got != want {
				t.Errorf("round %d: %s = %v, want %s", round, name, got, want)
			}
		}
		// A class of the program that overrides size(), and a wrapper whose
		// size() calls whatever it wraps: no code runs for them.
		for name, prefix := range map[string]string{
			"counting": "app.M$Counting@",
			"wrapped":  "java.util.Collections$UnmodifiableRandomAccessList@",
		} {
			if got := locals[name]["value"].(string); !strings.HasPrefix(got, prefix) {
				t.Errorf("round %d: %s = %s, want %s...", round, name, got, prefix)
			}
		}
	}
	// What an expanded value holds is summarized the same way.
	locals, _ := d.vars(t, scopes["Locals"], nil)
	if box, _ := d.vars(t, refOf(locals["box"]), nil); box["0"]["value"] != "java.util.ArrayDeque (size=2)" {
		t.Errorf("box[0] = %v", box["0"]["value"])
	}
	statics, _ := d.vars(t, scopes["Statics"], nil)
	if statics["sizeCalls"]["value"] != "0" {
		t.Fatalf("size() of the program's class ran: sizeCalls = %v", statics["sizeCalls"]["value"])
	}
	// A hover runs no code, a watch does.
	if got := d.eval(t, top, "deque", "hover")["body"].(map[string]any)["result"].(string); !strings.HasPrefix(got, "java.util.ArrayDeque@") {
		t.Errorf("hover on deque = %s", got)
	}
	if got := d.evalOK(t, top, "deque")["result"]; got != "java.util.ArrayDeque (size=2)" {
		t.Errorf("watch on deque = %v", got)
	}
	if got := d.setVar(t, scopes["Locals"], "local", "6"); got != "6" {
		t.Fatalf("setVariable local = %s", got)
	}

	d.runToEnd(t, threadID)
	if !strings.Contains(d.output(), "calls=06") {
		t.Fatalf("program output = %q", d.output())
	}
}
