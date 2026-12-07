package main

import (
	"slices"
	"strings"
	"testing"
)

// `cappu run` starts the JVM with runOptions.jvmArgs, then the --jvm-arg
// values of the run, and with runOptions.env over the inherited environment
// (nikeee/cappu#87).
func TestRunPassesJvmArgsAndEnv(t *testing.T) {
	dir := junitProject(t, map[string]string{
		"src/main/java/app/Main.java": `package app;
public class Main {
  public static void main(String[] args) {
    System.out.println("args=" + String.join("|", args));
    System.out.println("config=" + System.getProperty("from.config") + " both=" + System.getProperty("both") + " cli=" + System.getProperty("from.cli"));
    System.out.println("env=" + System.getenv("CAPPU_T_CONFIG") + " over=" + System.getenv("CAPPU_T_OVER") + " shell=" + System.getenv("CAPPU_T_SHELL"));
  }
}
`,
		"cappu.json": `{ "runOptions": {
  "jvmArgs": ["-Dfrom.config=a b", "-Dboth=config"],
  "env": { "CAPPU_T_CONFIG": "c", "CAPPU_T_OVER": "config" }
} }`,
	})
	env := []string{"CAPPU_T_OVER=shell", "CAPPU_T_SHELL=s"}

	out, code := runCappu(t, dir, env, "run")
	if code != 0 || !strings.Contains(out, "args=\n") || !strings.Contains(out, "config=a b both=config cli=null\n") ||
		!strings.Contains(out, "env=c over=config shell=s\n") {
		t.Errorf("config only: exit %d\n%s", code, out)
	}

	// --jvm-arg comes after the configured arguments (the later -D wins), a
	// comma stays inside its value, and the program arguments are untouched
	out, code = runCappu(t, dir, env, "run", "--jvm-arg=-Dboth=cli", "--jvm-arg=-Dfrom.cli=x,y", "--", "one", "--jvm-arg=two")
	if code != 0 || !strings.Contains(out, "args=one|--jvm-arg=two\n") || !strings.Contains(out, "config=a b both=cli cli=x,y\n") {
		t.Errorf("--jvm-arg: exit %d\n%s", code, out)
	}

	// the value starts with a minus, so it needs the = form: kong says so
	out, code = runCappu(t, dir, env, "run", "--jvm-arg", "-Dboth=cli")
	if code != 2 || !strings.Contains(out, "--jvm-arg=") {
		t.Errorf("separate value: exit %d\n%s", code, out)
	}

	// an empty one (an unset shell variable) would be java's main class
	out, code = runCappu(t, dir, env, "run", "--jvm-arg=")
	if code != 2 || !strings.Contains(out, "cappu: --jvm-arg must not be empty") {
		t.Errorf("empty value: exit %d\n%s", code, out)
	}

	// after the first program argument everything belongs to the program
	out, code = runCappu(t, dir, env, "run", "one", "--jvm-arg=-Dboth=cli")
	if code != 0 || !strings.Contains(out, "args=one|--jvm-arg=-Dboth=cli\n") || !strings.Contains(out, "both=config") {
		t.Errorf("after a program argument: exit %d\n%s", code, out)
	}

	// a JVM argument the JVM rejects fails the run with java's own message
	out, code = runCappu(t, dir, env, "run", "--jvm-arg=--no-such-jvm-option")
	if code == 0 || !strings.Contains(out, "no-such-jvm-option") {
		t.Errorf("bad JVM argument: exit %d\n%s", code, out)
	}
}

// `cappu test` starts the test JVM with testOptions.jvmArgs, then --jvm-arg,
// and testOptions.env; runOptions do not leak into it (nikeee/cappu#87).
func TestTestPassesJvmArgsAndEnv(t *testing.T) {
	dir := junitProject(t, map[string]string{
		"src/test/java/EnvTest.java": `
import org.junit.jupiter.api.*;
class EnvTest {
  @Test void show() {
    System.out.println("RAN config=" + System.getProperty("from.config") + " both=" + System.getProperty("both")
        + " cli=" + System.getProperty("from.cli") + " run=" + System.getProperty("from.run")
        + " env=" + System.getenv("CAPPU_T_CONFIG") + " runenv=" + System.getenv("CAPPU_T_RUN"));
  }
}
`,
		"cappu.json": `{
  "runOptions": { "jvmArgs": ["-Dfrom.run=r"], "env": { "CAPPU_T_RUN": "r" } },
  "testOptions": { "jvmArgs": ["-Dfrom.config=c", "-Dboth=config"], "env": { "CAPPU_T_CONFIG": "e" }, "coverage": false }
}`,
	})
	out, code := runCappu(t, dir, nil, "test")
	if got := ranMarkers(out); code != 0 || !slices.Equal(got, []string{"config=c both=config cli=null run=null env=e runenv=null"}) {
		t.Errorf("config only: exit %d, ran %q\n%s", code, got, out)
	}
	out, code = runCappu(t, dir, nil, "test", "--jvm-arg=")
	if code != 2 || !strings.Contains(out, "cappu: --jvm-arg must not be empty") {
		t.Errorf("empty value: exit %d\n%s", code, out)
	}
	out, code = runCappu(t, dir, nil, "test", "--jvm-arg=-Dboth=cli", "--jvm-arg=-Dfrom.cli=x,y", "--class", "EnvTest")
	if got := ranMarkers(out); code != 0 || !slices.Equal(got, []string{"config=c both=cli cli=x,y run=null env=e runenv=null"}) {
		t.Errorf("--jvm-arg: exit %d, ran %q\n%s", code, got, out)
	}
}
