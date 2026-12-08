package dapserver

// Spawn the debuggee JVM with the JDWP agent listening, and report the port it
// chose. server=y,suspend=y,address=127.0.0.1:0 makes the JVM listen on an
// ephemeral loopback port and freeze before main runs; the agent prints the
// chosen port on stdout, which we parse so the session can attach. Because the
// VM is suspended, no program output follows until the caller resumes it, so
// consuming just this line off stdout loses nothing. Port of
// src/services/dap/launch.ts.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
)

const jdwpAgentArg = "-agentlib:jdwp=transport=dt_socket,server=y,suspend=y,address=127.0.0.1:0"

var listeningRe = regexp.MustCompile(`Listening for transport dt_socket at address:\s*(\d+)`)

// Launched is a started debuggee. Stdout continues past the consumed listening
// line (program output once resumed); Stderr is the raw stderr stream.
type Launched struct {
	Cmd    *exec.Cmd
	Stdout *bufio.Reader
	Stderr io.ReadCloser
	Port   int
}

// LaunchOptions are the caller-supplied launch-request knobs.
type LaunchOptions struct {
	VMArgs      []string
	ProgramArgs []string
	Env         map[string]string
	Cwd         string
}

// DebuggeeJavaArgs is the full java argument vector: the JDWP agent, then the
// caller's JVM args, then classpath and main class, then program args. Pure (no
// spawning) so the ordering is unit-testable. Port of debuggeeJavaArgs.
func DebuggeeJavaArgs(classPath, mainClass string, opts LaunchOptions) []string {
	return javaArgs(jdwpAgentArg, classPath, mainClass, opts)
}

// javaArgs is the java argument vector with the given JDWP agent argument
// first, or without one when agent is "".
func javaArgs(agent, classPath, mainClass string, opts LaunchOptions) []string {
	var args []string
	if agent != "" {
		args = append(args, agent)
	}
	args = append(args, opts.VMArgs...)
	args = append(args, "-cp", classPath, mainClass)
	return append(args, opts.ProgramArgs...)
}

// terminalAgentArg is the JDWP agent of a program the client starts in a
// terminal. Its output is not ours to read, so the adapter cannot learn a port
// the JVM picked: the adapter listens on port and the JVM connects to it
// (server=n). suspend is off for a run without debugging.
func terminalAgentArg(port int, suspend bool) string {
	s := "n"
	if suspend {
		s = "y"
	}
	return fmt.Sprintf("-agentlib:jdwp=transport=dt_socket,server=n,suspend=%s,address=127.0.0.1:%d", s, port)
}

// LaunchUnderJdwp starts java with the JDWP agent in front of args, the java
// arguments of the program (javaArgs without an agent).
func LaunchUnderJdwp(java string, args []string, opts LaunchOptions) (*Launched, error) {
	launched, err := startJava(java, append([]string{jdwpAgentArg}, args...), opts)
	if err != nil {
		return nil, err
	}
	for {
		line, err := launched.Stdout.ReadString('\n')
		if m := listeningRe.FindStringSubmatch(line); m != nil {
			launched.Port, _ = strconv.Atoi(m[1])
			return launched, nil
		}
		if err != nil {
			_ = launched.Cmd.Process.Kill()
			return nil, fmt.Errorf("debuggee exited before the JDWP agent listened: %w", err)
		}
	}
}

// LaunchPlain starts the program without the JDWP agent, for a run without
// debugging. Port stays 0.
func LaunchPlain(java string, args []string, opts LaunchOptions) (*Launched, error) {
	return startJava(java, args, opts)
}

// startJava starts java with its stdout and stderr piped.
func startJava(java string, args []string, opts LaunchOptions) (*Launched, error) {
	cmd := exec.Command(java, args...)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	if len(opts.Env) > 0 {
		env := os.Environ() // merge over the inherited environment
		for k, v := range opts.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Launched{Cmd: cmd, Stdout: bufio.NewReader(stdoutPipe), Stderr: stderrPipe}, nil
}
