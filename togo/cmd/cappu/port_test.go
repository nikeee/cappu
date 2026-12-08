package main

import (
	"bufio"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// `cappu dap --port` and `cappu lsp --port` listen on the loopback interface
// only: whoever connects first gets a session without authentication, which
// launches programs and evaluates expressions in them (dap) or reads the
// project at any rootUri it is given (lsp), and must not be open to the
// network.
func TestPortsListenOnLoopbackOnly(t *testing.T) {
	var other net.IP
	addrs, _ := net.InterfaceAddrs()
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			other = ipnet.IP
			break
		}
	}
	if other == nil {
		t.Skip("no IPv4 address besides loopback")
	}
	for _, command := range []string{"dap", "lsp"} {
		listensOnLoopbackOnly(t, command, other)
	}
}

// listensOnLoopbackOnly checks that `cappu <command> -p 0` refuses a
// connection on other, an address of this machine, and takes one on
// 127.0.0.1.
func listensOnLoopbackOnly(t *testing.T, command string, other net.IP) {
	t.Helper()
	cmd := exec.Command(cappu(t), command, "-p", "0")
	cmd.Dir = t.TempDir()
	cmd.Env = childEnv()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	line, err := bufio.NewReader(stderr).ReadString('\n')
	var port int
	if _, serr := fmt.Sscanf(line, "cappu "+command+" listening on port %d", &port); err != nil || serr != nil {
		t.Fatalf("stderr %q (%v), want the port", line, err)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort(other.String(), strconv.Itoa(port)), 5*time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("cappu %s took a connection on %s", command, other)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		t.Fatalf("cappu %s takes no connection on 127.0.0.1: %v", command, err)
	}
	_ = conn.Close()
}
