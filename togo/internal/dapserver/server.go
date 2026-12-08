// Package dapserver implements cappu's debug adapter: it bridges the Debug
// Adapter Protocol to JDWP, compiling and launching the project's main class
// under the JVM debugger and translating requests and events between the two.
package dapserver

// Start a Debug Adapter Protocol server: one DAP connection bound to one debug
// session, over stdio by default or any reader/writer pair (TCP from the CLI).
// Mirrors internal/lspserver/server.go. Port of src/services/dap/dapServer.ts.

import (
	"io"
	"os"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
)

// Run drives a DAP session over the given streams until the input closes. A
// program the client did not disconnect from by then ends as on a disconnect
// (a launched one ends, an attached one is detached from) instead of staying
// behind, possibly suspended, with nobody to debug it.
func Run(cfg *config.Config, reader io.Reader, writer io.Writer) error {
	return RunLaunch(cfg, reader, writer, nil)
}

// RunLaunch is Run for a session whose program was chosen before it began
// (cappu bsp's debugSession/start): a launch request runs launch, and of the
// client's own launch arguments only noDebug counts. A nil launch is Run.
func RunLaunch(cfg *config.Config, reader io.Reader, writer io.Writer, launch *dap.LaunchArguments) error {
	conn := dap.NewConn(reader, writer)
	s := NewSession(conn, sessionConfig(cfg))
	s.launch = launch
	err := conn.Run()
	s.mu.Lock()
	disconnected := s.disconnected
	s.mu.Unlock()
	if !disconnected {
		_, _ = s.end(false)
	}
	_ = os.RemoveAll(s.cfg.ResolvePath(s.cfg.DebugBuildDir))
	return err
}

// Serve starts the server over stdio.
func Serve(cfg *config.Config) error { return Run(cfg, os.Stdin, os.Stdout) }
