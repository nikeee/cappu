package dapserver

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/jdwp"
)

// fakeVM is a JDWP peer that answers every command with an empty reply (ID
// sizes: all 8, the commands in replies with theirs) and records the commands
// it got as {command set, command}.
type fakeVM struct {
	mu       sync.Mutex
	commands [][2]byte
	replies  map[[2]byte][]byte
}

// reply sets the reply to a command.
func (vm *fakeVM) reply(set, cmd byte, data []byte) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if vm.replies == nil {
		vm.replies = map[[2]byte][]byte{}
	}
	vm.replies[[2]byte{set, cmd}] = data
}

func (vm *fakeVM) count(set, cmd byte) int {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	n := 0
	for _, c := range vm.commands {
		if c == [2]byte{set, cmd} {
			n++
		}
	}
	return n
}

// waitFor waits until the VM got n commands of a kind.
func (vm *fakeVM) waitFor(t *testing.T, set, cmd byte, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for vm.count(set, cmd) != n {
		if time.Now().After(deadline) {
			t.Fatalf("command %d.%d seen %d times, want %d", set, cmd, vm.count(set, cmd), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (vm *fakeVM) serve(conn net.Conn) {
	handshake := make([]byte, len(jdwp.Handshake))
	if _, err := io.ReadFull(conn, handshake); err != nil {
		return
	}
	_, _ = conn.Write(handshake)
	header := make([]byte, jdwp.HeaderLen)
	for {
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(header)-jdwp.HeaderLen)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		set, cmd := header[9], header[10]
		var data []byte
		if set == jdwp.CSVirtualMachine && cmd == jdwp.VMIDSizes {
			data = make([]byte, 20)
			for i := range 5 {
				binary.BigEndian.PutUint32(data[i*4:], 8)
			}
		} else {
			vm.mu.Lock()
			vm.commands = append(vm.commands, [2]byte{set, cmd})
			data = vm.replies[[2]byte{set, cmd}]
			vm.mu.Unlock()
		}
		reply := make([]byte, jdwp.HeaderLen+len(data))
		binary.BigEndian.PutUint32(reply, uint32(len(reply)))
		copy(reply[4:8], header[4:8])
		reply[8] = jdwp.FlagReply
		copy(reply[jdwp.HeaderLen:], data)
		_, _ = conn.Write(reply)
	}
}

// attachedSession is a session attached to a fake VM, as after a launch.
func attachedSession(t *testing.T) (*Session, *fakeVM) {
	t.Helper()
	ours, theirs := net.Pipe()
	t.Cleanup(func() { _ = ours.Close(); _ = theirs.Close() })
	vm := &fakeVM{}
	go vm.serve(theirs)
	client, err := jdwp.Attach(ours)
	if err != nil {
		t.Fatal(err)
	}
	s := NewSession(dap.NewConn(&io.PipeReader{}, io.Discard), &config.Config{})
	s.client = client
	return s, vm
}

// A disconnect ends a launched program, and leaves one the session attached
// to running (VirtualMachine.Dispose) unless terminateDebuggee is set. The
// terminate request ends the program either way.
func TestDisconnectDetachesFromAnAttachedVM(t *testing.T) {
	const dispose, exit = 6, 10 // VirtualMachine.Dispose, VirtualMachine.Exit
	for _, c := range []struct {
		name     string
		attached bool
		command  string
		args     string
		want     byte
	}{
		{"launched", false, "disconnect", `{}`, exit},
		{"attached", true, "disconnect", `{}`, dispose},
		{"attached, terminateDebuggee false", true, "disconnect", `{"terminateDebuggee":false}`, dispose},
		{"attached, terminateDebuggee", true, "disconnect", `{"terminateDebuggee":true}`, exit},
		{"attached, terminate", true, "terminate", `{}`, exit},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, vm := attachedSession(t)
			s.attached = c.attached
			handler := s.onDisconnect
			if c.command == "terminate" {
				handler = s.onTerminate
			}
			if _, err := handler(json.RawMessage(c.args)); err != nil {
				t.Fatal(err)
			}
			if vm.count(jdwp.CSVirtualMachine, c.want) != 1 || vm.count(jdwp.CSVirtualMachine, dispose)+vm.count(jdwp.CSVirtualMachine, exit) != 1 {
				t.Errorf("Dispose sent %d times, Exit %d times", vm.count(jdwp.CSVirtualMachine, dispose), vm.count(jdwp.CSVirtualMachine, exit))
			}
		})
	}
}

// The VM suspends itself with its start event, some time after the handshake,
// and a resume before that is lost: a configurationDone that comes first is
// held back until the event, one that comes after resumes at once.
func TestResumeWaitsForTheVMStartEvent(t *testing.T) {
	const resume = 9 // VirtualMachine.Resume

	s, vm := attachedSession(t)
	if _, err := s.onConfigurationDone(nil); err != nil {
		t.Fatal(err)
	}
	// A command after it, so a resume sent too early would have arrived by now.
	s.mu.Lock()
	_ = jdwp.VMSuspendCmd(s.client)
	if n := vm.count(jdwp.CSVirtualMachine, resume); n != 0 {
		t.Fatalf("resumed %d times before the VM started", n)
	}
	s.handleJdwpEvent(jdwp.Composite{Events: []jdwp.Event{{Kind: jdwp.EKVMStart}}})
	s.mu.Unlock()
	vm.waitFor(t, jdwp.CSVirtualMachine, resume, 1)

	s, vm = attachedSession(t)
	s.mu.Lock()
	s.handleJdwpEvent(jdwp.Composite{Events: []jdwp.Event{{Kind: jdwp.EKVMStart}}})
	_ = jdwp.VMSuspendCmd(s.client)
	if n := vm.count(jdwp.CSVirtualMachine, resume); n != 0 {
		t.Fatalf("resumed %d times before configurationDone", n)
	}
	s.mu.Unlock()
	if _, err := s.onConfigurationDone(nil); err != nil {
		t.Fatal(err)
	}
	vm.waitFor(t, jdwp.CSVirtualMachine, resume, 1)
}

// fakeVMListener serves a fakeVM on a loopback port, for attach requests.
func fakeVMListener(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
			go (&fakeVM{}).serve(conn)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// A session debugs one program: a second launch or attach would leave the
// first one's connection behind. A failed one leaves nothing.
func TestSecondLaunchOrAttachIsRefused(t *testing.T) {
	d := startSession(t, t.TempDir(), nil)
	if response := d.request(t, "launch", map[string]any{}); response["success"] != false {
		t.Fatal("a launch without sources succeeded")
	}
	attach := map[string]any{"hostName": "127.0.0.1", "port": fakeVMListener(t)}
	if response := d.request(t, "attach", attach); response["success"] != true {
		t.Fatalf("attach failed: %v", response["message"])
	}
	for _, command := range []string{"attach", "launch"} {
		response := d.request(t, command, attach)
		if message, _ := response["message"].(string); response["success"] != false || !strings.Contains(message, "already") {
			t.Errorf("%s after an attach: success %v message %q, want it refused", command, response["success"], message)
		}
	}
}

// syncBuffer is a bytes.Buffer for a dap.Conn to write to from its goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A launch that fails leaves the session as it was: nothing of it carries
// over to the launch or attach the client tries next, and the session goes
// on. Here the JDWP connection fails: the fake JDK's java announces a port
// nobody listens on.
func TestFailedLaunchLeavesNothing(t *testing.T) {
	javac, err := exec.LookPath("javac")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs javac and a shell")
	}
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	jdk := t.TempDir()
	writeFiles(t, jdk, map[string]string{
		"bin/javac": "#!/bin/sh\nexec '" + javac + "' \"$@\"\n",
		"bin/java":  fmt.Sprintf("#!/bin/sh\necho 'Listening for transport dt_socket at address: %d'\nexec sleep 30\n", port),
	})
	for _, name := range []string{"javac", "java"} {
		if err := os.Chmod(filepath.Join(jdk, "bin", name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"cappu.json":               fmt.Sprintf(`{ "compilerOptions": { "javac": %q } }`, filepath.Join(jdk, "bin", "javac")),
		"src/main/java/app/M.java": "package app;\npublic class M { public static void main(String[] a) {} }\n",
	})
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	s := NewSession(dap.NewConn(&io.PipeReader{}, out), cfg)
	if _, err := s.onLaunch(json.RawMessage(`{"stopOnEntry": true}`)); err == nil {
		t.Fatal("the launch succeeded")
	}
	s.mu.Lock()
	if s.started || s.classPath != nil || s.stopOnEntry || s.mainSignature != "" || s.cmd != nil {
		t.Errorf("after a failed launch: started %v classPath %v stopOnEntry %v mainSignature %q cmd %v",
			s.started, s.classPath, s.stopOnEntry, s.mainSignature, s.cmd)
	}
	s.mu.Unlock()
	time.Sleep(500 * time.Millisecond) // what an ended debuggee sends comes at once
	if text := out.String(); strings.Contains(text, `"terminated"`) || strings.Contains(text, `"exited"`) {
		t.Errorf("a failed launch ended the session: %s", text)
	}
}

// A connection an attach waited for that comes after the disconnect is
// detached from, or ends the VM when the disconnect asked for that
// (terminateDebuggee, terminate).
func TestLateAttachFollowsTheDisconnect(t *testing.T) {
	const dispose, exit = 6, 10 // VirtualMachine.Dispose, VirtualMachine.Exit
	for _, terminate := range []bool{false, true} {
		s, _ := attachedSession(t)
		ours, theirs := net.Pipe()
		t.Cleanup(func() { _ = ours.Close(); _ = theirs.Close() })
		vm := &fakeVM{}
		go vm.serve(theirs)
		late, err := jdwp.Attach(ours)
		if err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		s.cancelAttach = func() {}
		s.mu.Unlock()
		if _, err := s.end(terminate); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		err = s.attachLanded(late, nil, "localhost", "localhost:5005")
		s.mu.Unlock()
		if !errors.Is(err, errDisconnected) {
			t.Errorf("terminate %v: %v, want errDisconnected", terminate, err)
		}
		want, other := byte(dispose), byte(exit)
		if terminate {
			want, other = exit, dispose
		}
		vm.waitFor(t, jdwp.CSVirtualMachine, want, 1)
		if vm.count(jdwp.CSVirtualMachine, other) != 0 {
			t.Errorf("terminate %v: command %d sent too", terminate, other)
		}
	}
}
