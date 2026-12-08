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

// `cappu dap --port` listens on the loopback interface only: whoever connects
// first gets a session that launches programs and evaluates expressions in
// them, without authentication, which must not be open to the network.
func TestDapPortListensOnLoopbackOnly(t *testing.T) {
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
	cmd := exec.Command(cappu(t), "dap", "-p", "0")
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
	if _, serr := fmt.Sscanf(line, "cappu dap listening on port %d", &port); err != nil || serr != nil {
		t.Fatalf("stderr %q (%v), want the port", line, err)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort(other.String(), strconv.Itoa(port)), 5*time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("cappu dap took a connection on %s", other)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		t.Fatalf("cappu dap takes no connection on 127.0.0.1: %v", err)
	}
	_ = conn.Close()
}
