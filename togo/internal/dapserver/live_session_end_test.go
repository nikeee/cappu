package dapserver

// Live tests of what cappu bsp's debugSession/start (issue #50) needs of a
// session: a launch chosen before the session began, and a session whose
// connection closes without a disconnect ending its program.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/dap"
)

const presetSource = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    java.nio.file.Files.writeString(java.nio.file.Path.of(a[0]), "" + ProcessHandle.current().pid());
    String got = a[1] + System.getProperty("k") + System.getenv("E");
    System.out.println("GOT " + got); // STOP
  }
}
`

const otherMainSource = `package app;
public class Other {
  public static void main(String[] a) {
    System.out.println("OTHER");
  }
}
`

// A session started with a launch runs that launch whatever the client's
// launch request says, of which only noDebug counts: the program, its
// arguments, JVM options and environment were chosen before the session
// began (a build server's debugSession/start).
func TestPresetLaunchLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	for _, noDebug := range []bool{false, true} {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"cappu.json":                   `{}`,
			"src/main/java/app/M.java":     presetSource,
			"src/main/java/app/Other.java": otherMainSource,
		})
		pidFile := filepath.Join(t.TempDir(), "pid")
		d := startSessionWith(t, dir, nil, &dap.LaunchArguments{
			MainClass: "app.M",
			Args:      []string{pidFile, "x"},
			VMArgs:    []string{"-Dk=v"},
			Env:       map[string]string{"E": "1"},
		})
		path := filepath.Join(dir, "src", "main", "java", "app", "M.java")
		d.setBreakpoints(t, path, markerLine(t, presetSource, "STOP"))
		launch := d.request(t, "launch", map[string]any{"mainClass": "app.Other", "args": []string{"no"}, "stopOnEntry": true, "noDebug": noDebug})
		if launch["success"] != true {
			t.Fatalf("noDebug %v: launch failed: %v", noDebug, launch["message"])
		}
		d.request(t, "configurationDone", nil)
		if !noDebug {
			threadID, top := d.stoppedTop(t)
			if top["reason"] != "breakpoint" || top["name"] != "app.M.main" {
				t.Fatalf("stopped for %v in %v, want the breakpoint in app.M.main", top["reason"], top["name"])
			}
			d.request(t, "continue", map[string]any{"threadId": threadID})
		}
		if code := d.exitCode(t); code != 0 {
			t.Errorf("noDebug %v: exit code %d", noDebug, code)
		}
		d.event(t, "terminated")
		if out := d.output(); !strings.Contains(out, "GOT xv1") || strings.Contains(out, "OTHER") {
			t.Errorf("noDebug %v: output %q, want the preset program's GOT xv1", noDebug, out)
		}
		d.request(t, "disconnect", nil)
	}
}

// alive reports whether the process pid exists.
func alive(pid int) bool {
	p, err := os.FindProcess(pid)
	return err == nil && p.Signal(syscall.Signal(0)) == nil
}

// A client that goes away without a disconnect (its connection closes) does
// not leave the program behind, suspended at a breakpoint: it ends as on a
// disconnect.
func TestClosedConnectionEndsTheProgramLive(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	if runtime.GOOS == "windows" {
		t.Skip("signal 0 does not probe a process on Windows")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"cappu.json": `{}`, "src/main/java/app/M.java": presetSource})
	pidFile := filepath.Join(t.TempDir(), "pid")
	d := startSession(t, dir, nil)
	d.setBreakpoints(t, filepath.Join(dir, "src", "main", "java", "app", "M.java"), markerLine(t, presetSource, "STOP"))
	if launch := d.request(t, "launch", map[string]any{"args": []string{pidFile, "x"}}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	d.stoppedTop(t)
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(string(b))
	if !alive(pid) {
		t.Fatalf("the program %d is not running at the breakpoint", pid)
	}
	_ = d.in.(interface{ Close() error }).Close()
	for deadline := time.Now().Add(10 * time.Second); alive(pid); {
		if time.Now().After(deadline) {
			t.Fatalf("the program %d still runs after the connection closed", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

const parentSource = `package app;
public class M {
  public static void main(String[] a) throws Exception {
    String java = System.getProperty("java.home") + "/bin/java";
    new ProcessBuilder(java, "-cp", System.getProperty("java.class.path"), "app.Child", a[0]).inheritIO().start();
    System.out.println("started");
    while (true) Thread.sleep(100);
  }
}
`

const childSource = `package app;
public class Child {
  public static void main(String[] a) throws Exception {
    java.nio.file.Files.writeString(java.nio.file.Path.of(a[0]), "" + ProcessHandle.current().pid());
    Thread.sleep(60_000);
  }
}
`

// A process the program started with its own output (inheritIO) keeps the
// output pipes open after the program is killed: the disconnect does not wait
// for it, a client gives up after two seconds (VS Code), and the program's
// build tree goes.
func TestDisconnectDoesNotWaitForTheProgramsChildLive(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	d, dir := startFiles(t, map[string]string{
		"cappu.json":                   `{}`,
		"src/main/java/app/M.java":     parentSource,
		"src/main/java/app/Child.java": childSource,
	}, nil)
	if launch := d.request(t, "launch", map[string]any{"mainClass": "app.M", "args": []string{pidFile}}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil && len(b) > 0 {
			if pid, err := strconv.Atoi(string(b)); err == nil {
				t.Cleanup(func() {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill()
					}
				})
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child did not start")
		}
	}
	start := time.Now()
	d.request(t, "disconnect", nil)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the disconnect was answered after %v", took)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, ".cappu", "debug-build")); len(left) != 0 {
		t.Errorf("%s is left behind after the disconnect", left[0].Name())
	}
}
