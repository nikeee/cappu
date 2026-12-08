package dapserver

// Live tests of the test launch of issue #62: `"test": true` runs the JUnit
// console launcher under the debugger, over the tests `cappu test` would run.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/config"
	jtest "github.com/nikeee/cappu/internal/testing"
)

const calcSource = `package app;

public class Calc {
  public static int add(int a, int b) {
    int sum = a + b; // MAIN
    return sum;
  }
}
`

const calcTestSource = `package app;

import org.junit.jupiter.api.Test;
import static org.junit.jupiter.api.Assertions.assertEquals;

class CalcTest {
  @Test
  void adds() {
    int expected = 5;
    System.out.println("RAN adds"); // TEST
    assertEquals(expected, Calc.add(2, 3));
  }

  @Test
  void fails() {
    System.out.println("RAN fails");
    assertEquals(1, Calc.add(1, 1));
  }
}
`

const otherTestSource = `package app;

import org.junit.jupiter.api.Test;

class OtherTest {
  @Test
  void other() {
    System.out.println("RAN other");
  }
}
`

// startJunitProject writes a project with main and test sources and starts a
// session on it. The tests compile without `cappu install`: the console
// launcher, which bundles the Jupiter API, stands in for the installed test
// jars. Self-skips without a JDK or the launcher.
func startJunitProject(t *testing.T) (d *driver, dir string) {
	t.Helper()
	d, dir = startFiles(t, map[string]string{
		"cappu.json":                       `{}`,
		"src/main/java/app/Calc.java":      calcSource,
		"src/test/java/app/CalcTest.java":  calcTestSource,
		"src/test/java/app/OtherTest.java": otherTestSource,
	}, nil)
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := jtest.ConsoleLauncherJar(cfg)
	if err != nil {
		t.Skipf("could not fetch the console launcher: %v", err)
	}
	jar, err := os.ReadFile(launcher)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{".cappu/lib/test-classes/junit.jar": string(jar)})
	return d, dir
}

// exitCode waits for the exited event and returns its exit code.
func (d *driver) exitCode(t *testing.T) int {
	t.Helper()
	return int(d.event(t, "exited")["body"].(map[string]any)["exitCode"].(float64))
}

// A test launch stops at breakpoints in the test method and in the main code
// it calls, both compiled with their local variables, and runs only the
// selected method.
func TestDebugTestLaunchLive(t *testing.T) {
	d, dir := startJunitProject(t)
	testPath := filepath.Join(dir, "src", "test", "java", "app", "CalcTest.java")
	mainPath := filepath.Join(dir, "src", "main", "java", "app", "Calc.java")
	d.setBreakpoints(t, testPath, markerLine(t, calcTestSource, "TEST"))
	d.setBreakpoints(t, mainPath, markerLine(t, calcSource, "MAIN"))
	launch := d.request(t, "launch", map[string]any{"test": true, "testClass": "CalcTest", "testMethod": "adds"})
	if launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)

	threadID, top := d.stoppedTop(t)
	source, _ := top["source"].(map[string]any)
	if top["reason"] != "breakpoint" || source["path"] != testPath || int(top["line"].(float64)) != markerLine(t, calcTestSource, "TEST") {
		t.Fatalf("first stop %v at %v line %v, want the test method", top["reason"], source, top["line"])
	}
	d.evalResults(t, top, [][2]string{{"expected", "5"}})

	d.request(t, "continue", map[string]any{"threadId": threadID})
	_, top = d.stoppedTop(t)
	source, _ = top["source"].(map[string]any)
	if source["path"] != mainPath || int(top["line"].(float64)) != markerLine(t, calcSource, "MAIN") {
		t.Fatalf("second stop at %v line %v, want Calc.add", source, top["line"])
	}
	d.evalResults(t, top, [][2]string{{"a + b", "5"}})

	d.runToEnd(t, threadID)
	if code := d.exitCode(t); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	out := d.output()
	if !strings.Contains(out, "RAN adds") || strings.Contains(out, "RAN fails") || strings.Contains(out, "RAN other") {
		t.Errorf("output = %q, want only the adds test to run", out)
	}
	d.request(t, "disconnect", nil)
}

// A test launch exits with the launcher's exit code: 1 when a test fails. A
// testClass alone runs every test of the class, and noDebug runs them without
// the debugger. It builds in a tree of its own: `cappu test`, the Run test
// lens and the build server wipe theirs while the debuggee runs.
func TestDebugTestLaunchExitCodeLive(t *testing.T) {
	d, dir := startJunitProject(t)
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(jtest.TestClassesDir(cfg), "marker")
	writeFiles(t, dir, map[string]string{strings.TrimPrefix(marker, dir+string(filepath.Separator)): "cappu test's"})
	launch := d.request(t, "launch", map[string]any{"test": true, "testClass": "app.CalcTest", "noDebug": true})
	if launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	if code := d.exitCode(t); code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	d.event(t, "terminated")
	out := d.output()
	if !strings.Contains(out, "RAN adds") || !strings.Contains(out, "RAN fails") || strings.Contains(out, "RAN other") {
		t.Errorf("output = %q, want both tests of CalcTest only", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the test launch built in cappu test's tree: %v", err)
	}
	d.request(t, "disconnect", nil)
}

// A selection that matches nothing fails the launch with what is wrong, like
// `cappu test --class` / `--method` does.
func TestDebugTestLaunchSelectionErrors(t *testing.T) {
	d, _ := startJunitProject(t)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"testMethod": "adds"}, "testMethod needs testClass"},
		{map[string]any{"testClass": "Nope"}, "testClass Nope matches no test class under ./src/test/java"},
		{map[string]any{"testClass": "CalcTest", "testMethod": "nope"}, "testMethod nope: app.CalcTest has no such method"},
	} {
		c.args["test"] = true
		launch := d.request(t, "launch", c.args)
		if message, _ := launch["message"].(string); launch["success"] != false || !strings.Contains(message, c.want) {
			t.Errorf("launch %v: success %v message %q, want an error with %q", c.args, launch["success"], message, c.want)
		}
	}
	d.request(t, "disconnect", nil)

	d, _ = startProject(t, "package app;\npublic class M { public static void main(String[] a) {} }\n")
	launch := d.request(t, "launch", map[string]any{"test": true})
	if message, _ := launch["message"].(string); launch["success"] != false || !strings.Contains(message, "no tests found under ./src/test/java") {
		t.Errorf("launch without tests: success %v message %q", launch["success"], message)
	}
	d.request(t, "disconnect", nil)
}
