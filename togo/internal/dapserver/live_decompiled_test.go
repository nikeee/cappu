package dapserver

// Live test of issues #63 and #78: a frame in a class that cappu decompiles
// shows the line of the decompiled text, and breakpoints and steps go by the
// lines of that text.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/packages"
)

// The comment lines put the class's own lines apart from the decompiled
// text's, which has neither them nor the statement split over three lines.
const decompiledLibSource = `package lib;

// A comment, so that the lines of this file are not the decompiled text's.
//
//
//
//
//
//
//

import java.util.function.IntUnaryOperator;

public class Lib {
  public static int twice(int n) {
    int doubled = n * 2;
    int sum = add(doubled,
        mul(n,
            3),
        4);
    IntUnaryOperator op = x -> {
      int y = Lib$Gen.g(x) + 1000;
      return y;
    };
    Runnable r = new Runnable() {
      public void run() {
        System.out.println("run " + n);
      }
    };
    r.run();
    return op.applyAsInt(sum);
  }

  static int add(int a, int b, int c) {
    return a + b + c;
  }

  static int mul(int a, int b) {
    return a * b;
  }
}

// A top-level class whose name has a $, not a class nested in Lib.
class Lib$Gen {
  static int g(int x) {
    return x + 1;
  }
}
`

const decompiledMain = `package app;

public class M {
  public static void main(String[] a) {
    int r = lib.Lib.twice(21); // LIB
    System.out.println("done " + r);
  }
}
`

// textLine is the 1-based line of text that holds code, which must be one.
func textLine(t *testing.T, text, code string) int {
	t.Helper()
	at := 0
	for i, l := range strings.Split(text, "\n") {
		if strings.Contains(l, code) {
			if at != 0 {
				t.Fatalf("%q is on lines %d and %d of\n%s", code, at, i+1, text)
			}
			at = i + 1
		}
	}
	if at == 0 {
		t.Fatalf("%q is not in\n%s", code, text)
	}
	return at
}

// A dependency without a sources jar shows its decompiled class: its frames
// are at the lines of that text, a breakpoint set in the text binds to the
// code each of its lines shows (in the method around it, in a lambda, in an
// anonymous class once that loads), and a step goes on to the next line of
// the text, not to the next line of the class's own source.
func TestDebugDecompiledLinesLive(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir()) // no sources jar
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               `{}`,
		"src/main/java/app/M.java": decompiledMain,
		"cappu-lock.json": `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "lib", "version": "1.0" }, "source": "maven-central", "sha256": "" }
] }`,
	}, nil)
	writeFiles(t, dir, map[string]string{".cappu/lib/classes/lib-1.0.jar": string(libraryJar(t, "lib/Lib", decompiledLibSource))})
	d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), markerLine(t, decompiledMain, "LIB"))
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)

	threadID, _ := d.stoppedTop(t)
	d.request(t, "stepIn", map[string]any{"threadId": threadID})
	_, top := d.stoppedTop(t)
	source, _ := top["source"].(map[string]any)
	if top["name"] != "lib.Lib.twice" || source["origin"] != "decompiled" {
		t.Fatalf("stepped into %v with source %v, want lib.Lib.twice decompiled", top["name"], source)
	}
	text := d.sourceText(t, source)
	line := func(code string) int { return textLine(t, text, code) }
	at := func(top map[string]any, frame string, want int) {
		t.Helper()
		if top["name"] != frame || int(top["line"].(float64)) != want {
			t.Errorf("at %v line %v, want %s line %d of\n%s", top["name"], top["line"], frame, want, text)
		}
	}
	at(top, "lib.Lib.twice", line("int doubled = n * 2;"))

	// The three lines of the call are one in the text: one step over them.
	d.request(t, "next", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	at(top, "lib.Lib.twice", line("int sum = add("))
	d.request(t, "next", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	at(top, "lib.Lib.twice", line("IntUnaryOperator op"))

	header, closing := line("public static int twice(int n)"), line("return op.applyAsInt(sum);")+1
	if strings.TrimSpace(strings.Split(text, "\n")[closing-1]) != "}" {
		t.Fatalf("line %d is not the end of twice in\n%s", closing, text)
	}
	resp := d.request(t, "setBreakpoints", map[string]any{"source": source, "breakpoints": []map[string]any{
		{"line": header}, {"line": line("Runnable r")}, {"line": line(`"run " + n`)},
		{"line": line("+ 1000;")}, {"line": line("return op.applyAsInt(sum);")}, {"line": closing},
	}})
	if resp["success"] != true {
		t.Fatalf("setBreakpoints by sourceReference failed: %v", resp)
	}
	bps := resp["body"].(map[string]any)["breakpoints"].([]any)
	if len(bps) != 6 {
		t.Fatalf("breakpoints %v, want 6", bps)
	}
	for i, want := range []struct {
		verified bool
		line     int
		message  string
	}{
		{true, line("int doubled = n * 2;"), ""}, // the header has no code: the first statement has
		{true, line("Runnable r"), ""},
		{false, line(`"run " + n`), "no executable code on this line in the classes loaded so far"}, // Lib$1 is not loaded yet
		{true, line("+ 1000;"), ""},
		{true, line("return op.applyAsInt(sum);"), ""},
		{false, closing, "no executable code on this line"},
	} {
		b := bps[i].(map[string]any)
		message, _ := b["message"].(string)
		if b["verified"] != want.verified || int(b["line"].(float64)) != want.line || !strings.Contains(message, want.message) || (want.message == "") != (message == "") {
			t.Errorf("breakpoint %d: %v, want verified %v at line %d with message %q", i, b, want.verified, want.line, want.message)
		}
	}

	// The line that creates the anonymous class holds code of twice and of the
	// class's constructor, which binds when the class loads.
	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	at(top, "lib.Lib.twice", line("Runnable r"))
	d.request(t, "continue", map[string]any{"threadId": threadID})
	inRun := d.take(t, func(m map[string]any) bool {
		body, _ := m["body"].(map[string]any)
		b, _ := body["breakpoint"].(map[string]any)
		return m["event"] == "breakpoint" && b["id"] == bps[2].(map[string]any)["id"]
	})["body"].(map[string]any)["breakpoint"].(map[string]any)
	if inRun["verified"] != true || int(inRun["line"].(float64)) != line(`"run " + n`) {
		t.Errorf("the breakpoint in run after Lib$1 loaded: %v", inRun)
	}
	_, top = d.stoppedTop(t)
	at(top, "lib.Lib$1.<init>", line("Runnable r"))
	if top["source"].(map[string]any)["sourceReference"] != source["sourceReference"] {
		t.Errorf("Lib$1's source %v, want Lib's %v", top["source"], source)
	}
	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	at(top, "lib.Lib$1.run", line(`"run " + n`))
	frames, _ := d.frames(t, threadID, nil)
	at(frames[1], "lib.Lib.twice", line("r.run();"))
	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	at(top, "lib.Lib.twice", line("return op.applyAsInt(sum);"))
	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	// javac numbers a lambda's method within the class (21) or the method (25).
	if name, _ := top["name"].(string); !strings.HasPrefix(name, "lib.Lib.lambda$twice$") || int(top["line"].(float64)) != line("+ 1000;") {
		t.Errorf("at %v line %v, want the lambda of twice at line %d of\n%s", top["name"], top["line"], line("+ 1000;"), text)
	}

	// Lib$Gen is a class of its own, whatever its name says.
	d.request(t, "stepIn", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	gen, _ := top["source"].(map[string]any)
	if top["name"] != "lib.Lib$Gen.g" || gen["sourceReference"] == source["sourceReference"] {
		t.Fatalf("stepped into %v with source %v, want lib.Lib$Gen.g with a source of its own", top["name"], gen)
	}
	genText := d.sourceText(t, gen)
	if !strings.Contains(genText, "class Lib$Gen") || int(top["line"].(float64)) != textLine(t, genText, "return x + 1;") {
		t.Errorf("Lib$Gen.g at line %v of\n%s", top["line"], genText)
	}
	d.runToEnd(t, threadID)
	if out := d.output(); !strings.Contains(out, "run 21") || !strings.Contains(out, "done 1110") {
		t.Errorf("output = %q", out)
	}
	d.request(t, "disconnect", nil)
}

const flowSource = `package lib;

public class Flow {
  public static int run(int n) {
    int acc = n * 2;
    acc += 3;
    return acc;
  }
}
`

// Another version of Flow, with other lines: line 6 has other code, and it
// returns on line 8, not 7.
const otherFlowSource = `package lib;

public class Flow {
  public static int run(int n) {
    int acc = n * 2000 + n;
    try { throw new IllegalStateException(); } catch (IllegalStateException e) { acc += 3; }

    return acc;
  }
}
`

const loadersMain = `package app;

import java.net.URL;
import java.net.URLClassLoader;

public class M {
  public static void main(String[] a) throws Exception {
    int r = lib.Flow.run(7); // LIB
    for (String jar : a) {
      URLClassLoader other = new URLClassLoader(new URL[] {new java.io.File(jar).toURI().toURL()}, null);
      r += (int) other.loadClass("lib.Flow").getMethod("run", int.class).invoke(null, 7);
    }
    System.out.println("done " + r);
  }
}
`

// A class of the same name from another class loader is the decompiled one
// only when it has its code: a breakpoint in the text binds in a copy of the
// class, not in another version of it, whose frames show no text.
func TestDebugDecompiledOtherLoadersLive(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               `{}`,
		"src/main/java/app/M.java": loadersMain,
		"cappu-lock.json": `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "flow", "version": "1.0" }, "source": "maven-central", "sha256": "" }
] }`,
	}, nil)
	flow := string(libraryJar(t, "lib/Flow", flowSource))
	writeFiles(t, dir, map[string]string{
		".cappu/lib/classes/flow-1.0.jar": flow,
		"other/same.jar":                  flow,
		"other/v2.jar":                    string(libraryJar(t, "lib/Flow", otherFlowSource)),
	})
	d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), markerLine(t, loadersMain, "LIB"))
	launch := d.request(t, "launch", map[string]any{"args": []string{filepath.Join(dir, "other", "same.jar"), filepath.Join(dir, "other", "v2.jar")}})
	if launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)

	threadID, _ := d.stoppedTop(t)
	d.request(t, "stepIn", map[string]any{"threadId": threadID})
	_, top := d.stoppedTop(t)
	source, _ := top["source"].(map[string]any)
	if top["name"] != "lib.Flow.run" || source["origin"] != "decompiled" {
		t.Fatalf("stepped into %v with source %v, want lib.Flow.run decompiled", top["name"], source)
	}
	text := d.sourceText(t, source)
	line := textLine(t, text, "acc += 3;")
	resp := d.request(t, "setBreakpoints", map[string]any{"source": source, "breakpoints": []map[string]any{{"line": line}}})
	if b := resp["body"].(map[string]any)["breakpoints"].([]any)[0].(map[string]any); b["verified"] != true {
		t.Fatalf("breakpoint at line %d: %v", line, b)
	}
	for _, loader := range []string{"the class path's", "same.jar's"} {
		d.request(t, "continue", map[string]any{"threadId": threadID})
		_, top = d.stoppedTop(t)
		if top["name"] != "lib.Flow.run" || int(top["line"].(float64)) != line || top["source"].(map[string]any)["sourceReference"] != source["sourceReference"] {
			t.Errorf("in %s Flow: at %v line %v of %v, want lib.Flow.run line %d of %v", loader, top["name"], top["line"], top["source"], line, source)
		}
	}
	// v2.jar's Flow does not stop at the breakpoint: it throws first.
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{"caught"}})
	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	if top["reason"] != "exception" || top["name"] != "lib.Flow.run" || top["source"] != nil {
		t.Errorf("in v2.jar's Flow: %v at %v with source %v, want an exception in lib.Flow.run without a source", top["reason"], top["name"], top["source"])
	}
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{}})
	d.runToEnd(t, threadID)
	if out := d.output(); !strings.Contains(out, "done 14044") {
		t.Errorf("output = %q", out)
	}
	d.request(t, "disconnect", nil)
}

const agentMain = `package app;

public class M {
  public static void main(String[] a) {
    System.out.println("done " + lib.Flaky.run(7));
  }
}
`

const flakySource = `package lib;

public class Flaky {
  public static int run(int n) {
    int acc = n * 2;
    try { throw new IllegalStateException(); } catch (IllegalStateException e) { acc += 5; }
    acc += 3;
    return acc;
  }
}
`

// A class that a java agent instruments (JaCoCo's here, when the package
// store has it) has other code than its class file but the same lines: its
// frames show the decompiled text, and a breakpoint in the text binds in it.
func TestDebugDecompiledUnderAnAgentLive(t *testing.T) {
	agent, _ := install.StorePathFor(packages.NewCoordinates("org.jacoco", "org.jacoco.agent", "0.8.12").WithClassifier("runtime"))
	if !fileExists(agent) {
		t.Skip("the package store has no JaCoCo 0.8.12 agent")
	}
	project, err := config.Load("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	release, _ := os.ReadFile(filepath.Join((&Session{cfg: project}).jdkHome(), "release"))
	if m := javaVersionRe.FindSubmatch(release); m == nil || javaMajor(string(m[1])) > 23 {
		t.Skip("JaCoCo 0.8.12 reads the class files of Java 23 at most")
	}
	cfg, err := json.Marshal(map[string]any{"runOptions": map[string]any{"jvmArgs": []string{"-javaagent:" + agent + "=destfile=" + filepath.Join(t.TempDir(), "jacoco.exec")}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               string(cfg),
		"src/main/java/app/M.java": agentMain,
		"cappu-lock.json": `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "flaky", "version": "1.0" }, "source": "maven-central", "sha256": "" }
] }`,
	}, nil)
	writeFiles(t, dir, map[string]string{".cappu/lib/classes/flaky-1.0.jar": string(libraryJar(t, "lib/Flaky", flakySource))})
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{"caught"}})
	launch := d.request(t, "launch", map[string]any{})
	if launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)

	threadID, top := d.stoppedTop(t)
	source, _ := top["source"].(map[string]any)
	if top["reason"] != "exception" || top["name"] != "lib.Flaky.run" || source["origin"] != "decompiled" {
		t.Fatalf("%v in %v with source %v, want an exception in lib.Flaky.run, decompiled", top["reason"], top["name"], source)
	}
	text := d.sourceText(t, source)
	line := textLine(t, text, "acc += 3;")
	resp := d.request(t, "setBreakpoints", map[string]any{"source": source, "breakpoints": []map[string]any{{"line": line}}})
	if b := resp["body"].(map[string]any)["breakpoints"].([]any)[0].(map[string]any); b["verified"] != true {
		t.Fatalf("breakpoint at line %d: %v", line, b)
	}
	d.request(t, "setExceptionBreakpoints", map[string]any{"filters": []string{}})
	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	if top["reason"] != "breakpoint" || top["name"] != "lib.Flaky.run" || int(top["line"].(float64)) != line {
		t.Errorf("%v at %v line %v, want the breakpoint in lib.Flaky.run line %d", top["reason"], top["name"], top["line"], line)
	}
	d.runToEnd(t, threadID)
	if out := d.output(); !strings.Contains(out, "done 22") {
		t.Errorf("output = %q", out)
	}
	d.request(t, "disconnect", nil)
}

// javaMajor is the major version of a Java version: 21 for "21.0.5", 25 for
// "25-ea".
func javaMajor(version string) int {
	major, _, _ := strings.Cut(javaVersion(version), ".")
	n, _ := strconv.Atoi(major)
	return n
}
