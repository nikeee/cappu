package bspserver

// debugSession/start (issue #50): the client gets the address of cappu's
// debug adapter (dapserver), which serves one DAP session there whose launch
// runs the program the request names. The client's own launch request, as in
// Bloop's adapter, only starts the program (and says whether to debug it).
// Metals does not debug Java this way: it sends debugSession/start only to a
// server whose debugProvider names "scala" (or to sbt), otherwise it runs
// its own adapter from buildTarget/jvmRunEnvironment and jvmTestEnvironment.
// The address is a loopback port without authentication: its first
// connection gets the session, as with a JDWP port or Bloop's adapter.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/dapserver"
	"github.com/nikeee/cappu/internal/lsp"
)

// debugAcceptTimeout is how long the address debugSession/start answers with
// waits for the client to connect.
var debugAcceptTimeout = time.Minute

// debugSessionParams is debugSession/start's DebugSessionParams.
type debugSessionParams struct {
	Targets  []targetID      `json:"targets"`
	DataKind string          `json:"dataKind"`
	Data     json.RawMessage `json:"data"`
}

// debugSessions are the listeners and connections of the debug sessions
// debugSession/start began; they end with the server.
type debugSessions struct {
	mu    sync.Mutex
	ended bool
	open  map[io.Closer]bool
	wg    sync.WaitGroup
}

// add keeps c until done, or closes it and reports false once the server has
// ended.
func (d *debugSessions) add(c io.Closer) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended {
		_ = c.Close()
		return false
	}
	if d.open == nil {
		d.open = map[io.Closer]bool{}
	}
	d.open[c] = true
	return true
}

// done closes c and forgets it.
func (d *debugSessions) done(c io.Closer) {
	d.mu.Lock()
	delete(d.open, c)
	d.mu.Unlock()
	_ = c.Close()
}

// end closes every listener and connection and waits for the sessions to end:
// a closed connection ends its session as a disconnect would (dapserver.Run),
// a launched program ends, an attached one is detached from.
func (d *debugSessions) end() {
	d.mu.Lock()
	d.ended = true
	for c := range d.open {
		_ = c.Close()
	}
	d.mu.Unlock()
	d.wg.Wait()
}

// onDebugSessionStart listens on a loopback port and answers with its
// address. The first connection there is served one debug session, whose
// launch runs what debugLaunch makes of the request; then, or after
// debugAcceptTimeout without one, the port is closed.
func (s *Server) onDebugSessionStart(params json.RawMessage) (any, *lsp.ResponseError) {
	var p debugSessionParams
	_ = json.Unmarshal(params, &p)
	launch, rerr := s.debugLaunch(p)
	if rerr != nil {
		return nil, rerr
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, &lsp.ResponseError{Code: lsp.ErrRequestFailed, Message: err.Error()}
	}
	if !s.debug.add(listener) {
		return nil, &lsp.ResponseError{Code: lsp.ErrRequestFailed, Message: "the server is ending"}
	}
	cfg, deadline := s.cfg, time.Now().Add(debugAcceptTimeout)
	s.debug.wg.Add(1)
	go func() {
		defer s.debug.wg.Done()
		serveDebug(&s.debug, listener, deadline, cfg, launch)
	}()
	return map[string]any{"uri": "tcp://" + listener.Addr().String()}, nil
}

// serveDebug serves a debug session on the first connection to listener
// before deadline.
func serveDebug(d *debugSessions, listener net.Listener, deadline time.Time, cfg *config.Config, launch *dap.LaunchArguments) {
	_ = listener.(*net.TCPListener).SetDeadline(deadline)
	conn, err := listener.Accept()
	d.done(listener)
	if err != nil || !d.add(conn) {
		return
	}
	defer d.done(conn)
	_ = dapserver.RunLaunch(cfg, conn, conn, launch)
}

// debugLaunch is the launch the session of a debugSession/start request runs,
// in the project's directory as buildTarget/run, for one target:
//
//   - the main target: the main class buildTarget/run picks (the debug
//     adapter does that), or with "scala-main-class" data its class,
//     arguments, jvmOptions and environmentVariables;
//   - the test target: the JUnit tests, of one class with "scala-test-suites"
//     data, of one class or one of its methods with
//     "scala-test-suites-selection" (and its jvmOptions and
//     environmentVariables). More than one class or method is refused: the
//     adapter's test launch selects one.
//
// "scala-attach-remote" has none: the client's attach request says where the
// program runs.
func (s *Server) debugLaunch(p debugSessionParams) (*dap.LaunchArguments, *lsp.ResponseError) {
	invalid := func(format string, a ...any) (*dap.LaunchArguments, *lsp.ResponseError) {
		return nil, &lsp.ResponseError{Code: lsp.ErrInvalidParams, Message: fmt.Sprintf(format, a...)}
	}
	if len(p.Targets) != 1 {
		return invalid("debugSession/start debugs one target, not %d", len(p.Targets))
	}
	target := s.targetName(p.Targets[0])
	if target == "" {
		return invalid("%s is not a target of this server", p.Targets[0].URI)
	}
	launch := &dap.LaunchArguments{Test: target == "test", Cwd: s.cfg.BaseDir}
	switch p.DataKind {
	case "":
	case "scala-attach-remote":
		return nil, nil
	case "scala-main-class":
		if target != "main" {
			return invalid("scala-main-class data debugs the main target")
		}
		var data struct {
			Class     string   `json:"class"`
			Arguments []string `json:"arguments"`
		}
		_ = json.Unmarshal(p.Data, &data)
		launch.MainClass, launch.Args = data.Class, data.Arguments
		launch.VMArgs, launch.Env = jvmData(p.Data)
	case "scala-test-suites", "scala-test-suites-selection":
		if target != "test" {
			return invalid("%s data debugs the test target", p.DataKind)
		}
		var suites []struct {
			ClassName string   `json:"className"`
			Tests     []string `json:"tests"`
		}
		if p.DataKind == "scala-test-suites" {
			var classes []string
			_ = json.Unmarshal(p.Data, &classes)
			for _, class := range classes {
				suites = append(suites, struct {
					ClassName string   `json:"className"`
					Tests     []string `json:"tests"`
				}{ClassName: class})
			}
		} else {
			var data struct {
				Suites []struct {
					ClassName string   `json:"className"`
					Tests     []string `json:"tests"`
				} `json:"suites"`
			}
			_ = json.Unmarshal(p.Data, &data)
			suites = data.Suites
			launch.VMArgs, launch.Env = jvmData(p.Data)
		}
		if len(suites) > 1 || len(suites) == 1 && len(suites[0].Tests) > 1 {
			return invalid("a debug session runs the tests of one test class, or one of its methods")
		}
		if len(suites) == 1 {
			launch.TestClass = suites[0].ClassName
			if len(suites[0].Tests) == 1 {
				launch.TestMethod = suites[0].Tests[0]
			}
		}
	default:
		return invalid("debugSession/start does not take %q data", p.DataKind)
	}
	return launch, nil
}
