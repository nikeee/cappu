package dapserver

// The DAP<->JDWP bridge: one debug session per `cappu dap` connection. It
// answers DAP requests by driving a jdwp.Client and turns JDWP events into DAP
// events. v1 scope: launch, breakpoints (with line->codeIndex mapping and
// ClassPrepare deferral), continue, stepping, and the variables view
// (variables.go). The VM is driven all-threads-at-once (breakpoints suspend
// all).
//
// DAP requests run on the connection's read goroutine; JDWP events run on a
// dedicated goroutine fed by a buffered channel. A single mutex serializes both
// against the shared session state, matching the single-threaded TS reference.
// Port of src/services/dap/debugSession.ts.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/jdwp"
	"github.com/nikeee/cappu/internal/processors"
	jtest "github.com/nikeee/cappu/internal/testing"
)

// frameHandle names a frame of a suspended thread. JDWP's frameID dies when
// the thread runs, which it does for a method invocation: depth finds the
// frame again and gen says which invocation the frameID is from (freshFrame).
type frameHandle struct {
	threadID uint64
	frameID  uint64
	location jdwp.Location
	depth    int
	gen      int
}

type requestedBp struct {
	line   int32 // as requested by the client
	actual int32 // the line it bound to: line, or a later one of the same method
	id     int
	bound  bool

	// See breakpoints.go. hits counts the hits a hit condition counts.
	condition  string
	hit        hitTest
	hits       int
	logMessage string
	invalid    string // why it is not set: a condition or hit condition that cannot be read
}

// sourceBreakpoints are the breakpoints of one source file. A file compiles to
// several classes (nested, anonymous and local ones, secondary top-level
// types); each is bound when it is loaded. The breakpoints of a decompiled
// text (library) are in its lines, which the classes it was decompiled from
// map theirs to.
type sourceBreakpoints struct {
	path       string
	pkg        string // package of the file, "" for the default package
	library    *librarySource
	requested  []*requestedBp
	requestIDs []int32
	boundTo    map[uint64]bool // classes the breakpoints were already bound in
	scopes     *sourceScopes   // parsed on first use, see sourceScopes
}

// sourceScopes parses the file on first use; nil when it cannot be read.
func (e *sourceBreakpoints) sourceScopes() *sourceScopes {
	if e.scopes == nil && e.library != nil {
		e.scopes = parseSourceScopes(e.library.content)
	}
	if e.scopes == nil {
		data, err := os.ReadFile(e.path)
		if err != nil {
			return nil
		}
		e.scopes = parseSourceScopes(string(data))
	}
	return e.scopes
}

// Session is a single DAP debug session.
type Session struct {
	conn *dap.Conn
	cfg  *config.Config
	mu   sync.Mutex

	client *jdwp.Client
	cmd    *exec.Cmd

	// runInTerminal: the client can start the program in a terminal. A program
	// started there is not in cmd. terminal is the listener it connects to
	// while the launch waits for it; control is its JDWP connection when it
	// runs without debugging (client stays nil then, so nothing is bound or
	// inspected); disconnected tells a launch still waiting that the client
	// has ended the session.
	runInTerminal bool
	terminal      net.Listener
	control       *jdwp.Client
	disconnected  bool
	// launch is what a launch request runs when the program was chosen before
	// the session began (RunLaunch), nil otherwise.
	launch *dap.LaunchArguments
	// tree is the session's build tree (sessionConfig), which its end
	// removes; empty for none. cmdDone is closed once cmd has exited;
	// cmdOutput are the read ends of its stdout and stderr pipes.
	tree      string
	cmdDone   chan struct{}
	cmdOutput []io.Closer
	// attached is set for a VM the session attached to instead of starting
	// it: a disconnect leaves it running unless asked to end it. attachLocal
	// is set when that VM runs on this machine, so its paths are ours.
	attached    bool
	attachLocal bool
	// started is set by the session's launch or attach request: there is one
	// per session, another would leave the first one's connection behind. A
	// failed one leaves nothing and clears it.
	// cancelAttach ends the wait of an attach for its VM; terminateAttach
	// tells a connection that comes anyway that the disconnect asked to end
	// the VM.
	started         bool
	cancelAttach    context.CancelFunc
	terminateAttach bool

	threadDap  map[uint64]int
	threadJdwp map[int]uint64
	nextThread int

	frames      map[int]frameHandle
	nextFrameID int
	varNodes    map[int]varNode
	nextVarRef  int

	breakpoints   map[string]*sourceBreakpoints
	classPrepared map[string]bool
	bpByRequest   map[int32]*requestedBp
	bpLocations   map[int32]jdwp.Location
	nextBpID      int
	stepRequestID int32
	hasStep       bool
	stepThread    uint64 // the thread of the step in effect
	// stepDepth is the depth of the step the client asked for, for a step that
	// has to go on from a synthetic method. stepFrom is where it began in a
	// decompiled text.
	stepDepth int32
	stepFrom  textStep
	// firstLine and firstColumn are the client's numbers for a source's first
	// line and a line's first column (initialize's linesStartAt1 and
	// columnsStartAt1); the JVM's lines start at 1.
	firstLine, firstColumn int

	// stopOnEntry: a one-shot breakpoint on main()'s first line; its requestID
	// is matched in the breakpoint event to report reason "entry".
	stopOnEntry bool
	// configurationDone is set when the client finished configuring before
	// the launch.
	configurationDone bool
	// vmStarted is set by the VM's start event, which suspends it; resumeAtStart
	// asks for the resume that could not be sent before that.
	vmStarted      bool
	resumeAtStart  bool
	mainSignature  string
	entryRequestID int32
	hasEntry       bool

	// Method invocation (invoke.go). eventThreads are the threads an event
	// suspended, the only ones a method can be invoked on. invoking are the
	// threads running an invocation that is waited for, timedOut the ones
	// whose invocation was given up on and has not returned yet. frameGen
	// counts a thread's invocations (see frameHandle). pinned are the objects
	// kept from the collector until the next resume.
	eventThreads map[uint64]bool
	invoking     map[uint64]int
	timedOut     map[uint64]bool
	frameGen     map[uint64]int
	pinned       []uint64
	// held counts the suspensions of the whole VM that are in effect: one of
	// each event that suspended it and was not answered with a resume yet, and
	// of each pause. With one for each composite still queued that suspended
	// the VM, it is what every thread's suspend count should be.
	held int
	// inStop is set from a `stopped` event until the response to the continue
	// or step that ends the stop is written. Meanwhile the composites that
	// suspended the VM wait in the queue (waiting), except the ones of methods
	// invoked for the debugger: the client looks at the program as it was
	// stopped, and a second stop would take the first one's frames away.
	inStop bool
	// summaryThread is the thread a value's summary may run a method on
	// (invokedSize) while a request renders values; 0 when it must not, as
	// for a hover.
	summaryThread uint64
	chains        map[chainType][]chainType

	// Exception breakpoints (breakpoints.go): the filters the client chose,
	// the VM's request for them, and the exception each thread is stopped at.
	breakOnCaught       bool
	breakOnUncaught     bool
	exceptionRequestID  int32
	hasExceptionRequest bool
	exceptions          map[uint64]exceptionStop

	// The sources of frames outside the project (sources.go): the class path
	// the program runs with and the jar of each class in it, the classes of
	// the jars read so far, the reference of each class (0 for one without a
	// source) and the source of each reference, the JDK's src.zip entries and
	// its jmods.
	classPath        []string
	classJars        map[string][]classJar
	jarClasses       map[string]compiler.Siblings
	sourceRefByClass map[uint64]int
	sourceRefs       []*librarySource
	textClasses      map[uint64]bool // isTextClass
	jdkSources       map[string]string
	jdkClassFiles    compiler.Siblings

	// sourcesByName indexes the files of the source roots by file name, for
	// a class whose file is not in its package's directory.
	sourcesByName map[string][]string

	sigCache     map[uint64]string
	methodsCache map[uint64][]jdwp.MethodInfo
	sourceFiles  map[uint64]string
	fieldsCache  map[uint64][]jdwp.FieldInfo
	lineTables   map[[2]uint64][]jdwp.LineTableEntry
	superCache   map[uint64]uint64

	// JDWP events are queued (unbounded) and drained by processEvents under mu.
	// An unbounded queue is required: the JDWP read goroutine delivers events,
	// and if it could block on a full channel while a request handler holds mu
	// awaiting a JDWP reply, the reply (delivered by that same read goroutine)
	// would never arrive - a deadlock. Enqueue never blocks.
	// evNotify wakes a method invocation that waits under mu: the events its
	// method causes (a class it loads) have to be handled for it to return.
	// waiting is the number of composites at the head of the queue that wait
	// for the stop to end (inStop).
	evMu     sync.Mutex
	evCond   *sync.Cond
	evQueue  [][]byte
	evClosed bool
	evNotify chan struct{}
	waiting  int
}

func NewSession(conn *dap.Conn, cfg *config.Config) *Session {
	s := &Session{
		conn:             conn,
		cfg:              cfg,
		threadDap:        map[uint64]int{},
		threadJdwp:       map[int]uint64{},
		nextThread:       1,
		frames:           map[int]frameHandle{},
		nextFrameID:      1,
		varNodes:         map[int]varNode{},
		nextVarRef:       1,
		breakpoints:      map[string]*sourceBreakpoints{},
		classPrepared:    map[string]bool{},
		bpByRequest:      map[int32]*requestedBp{},
		bpLocations:      map[int32]jdwp.Location{},
		exceptions:       map[uint64]exceptionStop{},
		sourceRefByClass: map[uint64]int{},
		textClasses:      map[uint64]bool{},
		nextBpID:         1,
		firstLine:        1,
		firstColumn:      1,
		eventThreads:     map[uint64]bool{},
		invoking:         map[uint64]int{},
		timedOut:         map[uint64]bool{},
		frameGen:         map[uint64]int{},
		chains:           map[chainType][]chainType{},
		evNotify:         make(chan struct{}, 1),
		sigCache:         map[uint64]string{},
		methodsCache:     map[uint64][]jdwp.MethodInfo{},
		sourceFiles:      map[uint64]string{},
		fieldsCache:      map[uint64][]jdwp.FieldInfo{},
		lineTables:       map[[2]uint64][]jdwp.LineTableEntry{},
		superCache:       map[uint64]uint64{},
	}
	s.evCond = sync.NewCond(&s.evMu)
	conn.OnRequest("initialize", s.onInitialize)
	conn.OnRequest("launch", s.onLaunch)
	conn.OnRequest("attach", s.onAttach)
	conn.OnRequest("setBreakpoints", s.onSetBreakpoints)
	conn.OnRequest("setExceptionBreakpoints", s.onSetExceptionBreakpoints)
	conn.OnRequest("exceptionInfo", s.onExceptionInfo)
	conn.OnRequest("configurationDone", s.onConfigurationDone)
	conn.OnRequest("threads", s.onThreads)
	conn.OnRequest("stackTrace", s.onStackTrace)
	conn.OnRequest("source", s.onSource)
	conn.OnRequest("scopes", s.onScopes)
	conn.OnRequest("variables", s.onVariables)
	conn.OnRequest("setVariable", s.onSetVariable)
	conn.OnRequest("evaluate", s.onEvaluate)
	conn.OnRequest("continue", s.onContinue)
	conn.OnRequest("next", func(r json.RawMessage) (any, error) { return s.onStep(r, jdwp.StepDepthOver) })
	conn.OnRequest("stepIn", func(r json.RawMessage) (any, error) { return s.onStep(r, jdwp.StepDepthIn) })
	conn.OnRequest("stepOut", func(r json.RawMessage) (any, error) { return s.onStep(r, jdwp.StepDepthOut) })
	conn.OnRequest("pause", s.onPause)
	conn.OnRequest("disconnect", s.onDisconnect)
	conn.OnRequest("terminate", s.onTerminate)
	return s
}

func (s *Session) onInitialize(raw json.RawMessage) (any, error) {
	var args dap.InitializeArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	s.runInTerminal = args.SupportsRunInTerminalRequest
	if args.LinesStartAt1 != nil && !*args.LinesStartAt1 {
		s.firstLine = 0
	}
	if args.ColumnsStartAt1 != nil && !*args.ColumnsStartAt1 {
		s.firstColumn = 0
	}
	s.mu.Unlock()
	// The initialized event must follow the initialize response: a client that
	// sees it first configures the session before it knows the capabilities.
	s.conn.AfterResponse(func() { s.conn.SendEvent("initialized", nil) })
	return dap.Capabilities{
		SupportsConfigurationDoneRequest:  true,
		SupportsTerminateRequest:          true,
		SupportTerminateDebuggee:          true,
		SupportsSetVariable:               true,
		SupportsEvaluateForHovers:         true,
		SupportsConditionalBreakpoints:    true,
		SupportsHitConditionalBreakpoints: true,
		SupportsLogPoints:                 true,
		SupportsExceptionInfoRequest:      true,
		ExceptionBreakpointFilters:        exceptionFilters,
	}, nil
}

// terminalKinds maps the launch request's console to the kind of terminal the
// client is asked for. Every other console is the adapter's own pipes.
var terminalKinds = map[string]string{"integratedTerminal": "integrated", "externalTerminal": "external"}

func (s *Session) onLaunch(raw json.RawMessage) (_ any, err error) {
	var args dap.LaunchArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.launch != nil {
		// The program was chosen before the session began: the client's launch
		// starts it, with the debugger or without.
		noDebug := args.NoDebug
		args = *s.launch
		args.NoDebug = noDebug
	}
	if err := s.claimProgram(); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.unclaim() // nothing runs: the client may launch again
		}
	}()

	opts := LaunchOptions{
		VMArgs:      DebuggeeVMArgs(s.cfg, args),
		ProgramArgs: args.Args,
		Env:         DebuggeeEnv(s.cfg, args),
		Cwd:         args.Cwd,
	}
	// program is the java arguments without the JDWP agent. A test launch runs
	// the JUnit console launcher, whose main is not the program's: there is
	// no main class to stop on entry in.
	var program []string
	var mainClass string
	title := "tests"
	if args.Test {
		testCfg := DebugTestConfig(s.cfg)
		if program, err = DebuggeeTestArgs(testCfg, args); err != nil {
			return nil, err
		}
		s.classPath = jtest.TestRuntimeClassPath(testCfg)
	} else {
		for _, d := range CompileForDebug(s.cfg, !args.NoDebug) {
			if d.Severity == "error" {
				return nil, fmt.Errorf("debug build failed: %s", d.Message)
			}
		}
		advice := "pass mainClass in the launch request"
		if s.launch != nil { // whose mainClass does not count
			advice = "name it in debugSession/start's scala-main-class data"
		}
		if mainClass, err = ResolveMainClass(s.cfg, args, advice); err != nil {
			return nil, err
		}
		classPath := DebuggeeClassPath(s.cfg, args.ClassPath)
		s.classPath = filepath.SplitList(classPath)
		program = javaArgs(classPath, mainClass, opts)
		title = mainClass
		// A run without debugging stops nowhere, on entry neither.
		s.stopOnEntry = args.StopOnEntry && !args.NoDebug
		s.mainSignature = "L" + strings.ReplaceAll(mainClass, ".", "/") + ";"
	}
	java := jtest.ResolveJava(s.cfg)

	if kind := terminalKinds[args.Console]; kind != "" && s.runInTerminal {
		return s.launchInTerminal(kind, args.NoDebug, java, program, title, mainClass, opts)
	}
	var launched *Launched
	if args.NoDebug {
		launched, err = LaunchPlain(java, program, opts)
	} else {
		launched, err = LaunchUnderJdwp(java, program, opts)
	}
	if err != nil {
		return nil, err
	}
	// Connected before anything waits for the JVM: a failed connection ends
	// the launch, not the session.
	var client *jdwp.Client
	if !args.NoDebug {
		if client, err = jdwp.Connect("127.0.0.1", launched.Port); err != nil {
			// The JVM is running (and suspended); kill it so a failed launch
			// does not leak a frozen process.
			_ = launched.Cmd.Process.Kill()
			_ = launched.Cmd.Wait()
			return nil, err
		}
	}
	s.cmd = launched.Cmd
	done := make(chan struct{})
	s.cmdDone = done
	s.cmdOutput = []io.Closer{launched.stdoutPipe, launched.Stderr}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.pumpOutput(launched.Stdout, "stdout") }()
	go func() { defer wg.Done(); s.pumpOutput(launched.Stderr, "stderr") }()
	go func() {
		wg.Wait()
		_ = launched.Cmd.Wait()
		close(done)
		s.conn.SendEvent("exited", dap.ExitedEventBody{ExitCode: launched.Cmd.ProcessState.ExitCode()})
		s.conn.SendEvent("terminated", nil)
	}()
	if client != nil {
		s.attach(client, mainClass)
	}
	return struct{}{}, nil
}

// terminalConnectTimeout is how long a program started in a terminal has to
// connect to the adapter.
var terminalConnectTimeout = 60 * time.Second

// launchInTerminal has the client start the program in one of its terminals
// (runInTerminal), which gives it a stdin and a TTY. The program is then not
// our child: its output stays in the terminal, and the adapter's only handle
// on it is the JDWP connection the JVM opens to the listener here. Its end is
// the end of the program (no exit code comes with it), and disconnect ends
// the program through it. That is why a run without debugging gets the agent
// too, unsuspended and with no events requested. The launch is answered
// later, once the program is connected: the client's response to the reverse
// request is read by the goroutine this handler runs on. program are the java
// arguments without the agent, title names the terminal and mainClass is ""
// for a test launch. Caller holds s.mu.
func (s *Session) launchInTerminal(kind string, noDebug bool, java string, program []string, title, mainClass string, opts LaunchOptions) (any, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	cwd := opts.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd() // what a piped launch runs in
	}
	agent := terminalAgentArg(listener.Addr().(*net.TCPAddr).Port, !noDebug)
	request := dap.RunInTerminalArguments{
		Kind:  kind,
		Title: title,
		Cwd:   cwd,
		Args:  append([]string{java, agent}, program...),
		Env:   opts.Env,
	}
	s.terminal = listener
	respond := s.conn.RespondLater()
	go func() {
		if err := s.attachTerminal(listener, request, noDebug, mainClass); err != nil {
			s.mu.Lock()
			s.unclaim()
			s.mu.Unlock()
			respond(nil, err)
			return
		}
		respond(struct{}{}, nil)
	}()
	return nil, nil
}

// errDisconnected fails a launch into a terminal that the client ended.
var errDisconnected = errors.New("disconnected while the program was starting")

// attachTerminal sends the runInTerminal request and waits for the program to
// connect. It runs without s.mu, so the client's requests are served while it
// waits; a disconnect closes the listener and ends the wait.
func (s *Session) attachTerminal(listener net.Listener, request dap.RunInTerminalArguments, noDebug bool, mainClass string) error {
	defer func() { _ = listener.Close() }()
	if _, err := s.conn.SendRequest("runInTerminal", request); err != nil {
		if errors.Is(err, errDisconnected) {
			return err
		}
		return fmt.Errorf("the client could not start the program in a terminal: %w", err)
	}
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(terminalConnectTimeout))
	conn, err := listener.Accept()
	if err != nil {
		s.mu.Lock()
		disconnected := s.disconnected
		s.mu.Unlock()
		if disconnected {
			return errDisconnected
		}
		return fmt.Errorf("the program started in the terminal did not connect to the debugger: %w", err)
	}
	// Anything on this machine can connect to the port: it has to speak JDWP
	// in time too.
	_ = conn.SetDeadline(time.Now().Add(terminalConnectTimeout))
	client, err := jdwp.Attach(conn)
	if err != nil {
		_ = conn.Close()
		return err
	}
	_ = conn.SetDeadline(time.Time{})

	s.mu.Lock()
	defer s.mu.Unlock()
	s.terminal = nil
	if s.disconnected {
		_ = jdwp.VMExitCmd(client, 0)
		client.Close()
		return errDisconnected
	}
	go func() {
		<-client.Done()
		s.conn.SendEvent("terminated", nil)
	}()
	if noDebug {
		s.control = client
		return nil
	}
	s.attach(client, mainClass)
	return nil
}

// attachTimeout is how long an attach request waits for the connection and
// for the JDWP handshake.
var attachTimeout = 10 * time.Second

// onAttach connects to the JDWP agent of a JVM the adapter did not start
// (-agentlib:jdwp=transport=dt_socket,server=y): nothing is built, and the
// connection's end is the session's. A VM that waits for a debugger
// (suspend=y) sends its start event and runs once the client is done
// configuring, like a launched one. One that runs already (suspend=n) sends
// none: the resume that waits for it never comes, and none is needed.
func (s *Session) onAttach(raw json.RawMessage) (any, error) {
	var args dap.AttachArguments
	_ = json.Unmarshal(raw, &args)
	if args.Port == 0 {
		return nil, errors.New("attach needs the port of the JVM's JDWP agent")
	}
	s.mu.Lock()
	err := s.claimProgram()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	host := args.HostName
	if host == "" {
		host = "localhost"
	}
	address := net.JoinHostPort(host, strconv.Itoa(args.Port))
	// The wait for the VM is not the request loop's: a disconnect meanwhile
	// cancels it.
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancelAttach = cancel
	s.mu.Unlock()
	respond := s.conn.RespondLater()
	go func() {
		defer cancel()
		client, err := dialJdwp(ctx, address)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.attachLanded(client, err, host, address); err != nil {
			respond(nil, err)
			return
		}
		respond(struct{}{}, nil)
	}()
	return nil, nil
}

// attachLanded takes over the connection an attach waited for, or the error
// it got. A disconnect meanwhile ends a connection that came anyway. Caller
// holds s.mu.
func (s *Session) attachLanded(client *jdwp.Client, err error, host, address string) error {
	s.cancelAttach = nil
	if s.disconnected {
		if err == nil {
			if s.terminateAttach {
				_ = jdwp.VMExitCmd(client, 0)
			} else {
				_ = jdwp.VMDisposeCmd(client)
			}
			client.Close()
		}
		return errDisconnected
	}
	if err != nil {
		s.unclaim()
		return fmt.Errorf("could not attach to %s: %w", address, err)
	}
	s.attached = true
	s.attachLocal = host == "localhost" || net.ParseIP(host).IsLoopback()
	go func() {
		<-client.Done()
		s.conn.SendEvent("terminated", nil)
	}()
	s.attach(client, "")
	return nil
}

// claimProgram takes the session's one launch or attach. Caller holds s.mu.
func (s *Session) claimProgram() error {
	if s.started {
		return errors.New("this session already has a launch or attach: start another session for another program")
	}
	s.started = true
	return nil
}

// unclaim undoes a launch or attach that failed: the next one starts from
// scratch (an attach reads the VM's class path, a launch of another main class
// stops on entry in its own). Caller holds s.mu.
func (s *Session) unclaim() {
	s.started = false
	s.classPath, s.classJars, s.jarClasses = nil, nil, nil
	s.stopOnEntry, s.mainSignature = false, ""
	s.cmd, s.terminal = nil, nil
}

// dialJdwp connects to a JDWP agent and does the handshake, each within
// attachTimeout: whatever listens on the port has to speak JDWP in time too.
// The end of ctx ends either.
func dialJdwp(ctx context.Context, address string) (*jdwp.Client, error) {
	conn, err := (&net.Dialer{Timeout: attachTimeout}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(attachTimeout))
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	client, err := jdwp.Attach(conn)
	if !stop() && err == nil {
		client.Close()
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return client, nil
}

// attach takes over the connection to a VM that is suspended at its start,
// or, for an attach request, to one that may run already. Caller holds s.mu.
func (s *Session) attach(client *jdwp.Client, mainClass string) {
	client.OnEvent(s.enqueueEvent)
	s.client = client
	go s.processEvents()

	// The VM started suspended; bind breakpoints set before the client connected.
	for _, entry := range s.breakpoints {
		s.bindSource(entry)
	}
	s.armExceptions()

	// stopOnEntry: arm a one-shot breakpoint on main(). The class may already be
	// loaded; if not, a ClassPrepare arms it when it loads.
	if s.stopOnEntry {
		if classes, _ := jdwp.ClassesBySignature(client, s.mainSignature); len(classes) > 0 {
			s.setEntryBreakpoint(s.mainSignature)
		} else {
			s.ensureClassPrepare(jdwp.ModClassMatch, mainClass)
		}
	}
	if s.configurationDone {
		s.resumeConfigured()
	}
}

// resumeConfigured lets the debuggee run once the client is done configuring.
// The VM suspends itself with its start event, some time after the handshake:
// a resume sent before that is lost, and the program would never run. Caller
// holds s.mu.
func (s *Session) resumeConfigured() {
	if !s.vmStarted {
		s.resumeAtStart = true
		return
	}
	_ = s.resumeVM()
}

func (s *Session) onConfigurationDone(json.RawMessage) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		s.resumeConfigured()
	} else {
		// Sent before launch: the launch resumes the VM it starts suspended.
		s.configurationDone = true
	}
	return struct{}{}, nil
}

func (s *Session) onSetBreakpoints(raw json.RawMessage) (any, error) {
	var args dap.SetBreakpointsArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()

	requested := args.Breakpoints
	if len(requested) == 0 {
		for _, l := range args.Lines {
			requested = append(requested, dap.SourceBreakpoint{Line: l})
		}
	}
	// A source without breakpoints answers one unverified for each requested.
	none := func(format string, a ...any) (any, error) {
		out := make([]dap.Breakpoint, len(requested))
		for i, b := range requested {
			out[i] = dap.Breakpoint{Line: b.Line, Message: fmt.Sprintf(format, a...)}
		}
		return dap.SetBreakpointsResponseBody{Breakpoints: out}, nil
	}
	key := args.Source.Path
	entry := &sourceBreakpoints{path: key, boundTo: map[uint64]bool{}}
	switch ref := args.Source.SourceReference; {
	case key != "":
		entry.pkg = packageOfSource(key)
	case ref <= 0:
		return none("the source has neither a path nor a reference")
	case ref > len(s.sourceRefs):
		return none("no source has the reference %d", ref)
	case s.sourceRefs[ref-1].class == nil:
		return none("cappu sets no breakpoints in a library's sources, only in a class it decompiled")
	case args.Source.Name != "" && args.Source.Name != s.sourceRefs[ref-1].name:
		return none("the reference %d is %s, not %s", ref, s.sourceRefs[ref-1].name, args.Source.Name)
	default:
		// A decompiled text, which the client has from a frame's source.
		key, entry.library = fmt.Sprintf("sourceReference %d", ref), s.sourceRefs[ref-1]
		_ = entry.library.load()
	}

	if prev, ok := s.breakpoints[key]; ok && s.client != nil {
		for _, requestID := range prev.requestIDs {
			_ = jdwp.EventRequestClear(s.client, jdwp.EKBreakpoint, requestID)
			delete(s.bpByRequest, requestID)
			delete(s.bpLocations, requestID)
		}
	}

	for _, b := range requested {
		line := int32(b.Line + 1 - s.firstLine)
		bp := &requestedBp{line: line, actual: line, id: s.nextBpID}
		bp.configure(b)
		entry.requested = append(entry.requested, bp)
		s.nextBpID++
	}
	s.breakpoints[key] = entry

	if s.client != nil {
		s.bindSource(entry)
	}
	out := make([]dap.Breakpoint, len(entry.requested))
	for i, r := range entry.requested {
		out[i] = s.dapBreakpoint(entry, r)
	}
	return dap.SetBreakpointsResponseBody{Breakpoints: out}, nil
}

// ensureClassPrepare registers a ClassPrepare request once, so we get notified
// (and can bind/arm) when a matching class loads. kind is ModClassMatch with a
// class name pattern (a fully-qualified name, or one with a leading or trailing
// "*") or ModSourceNameMatch with a source file name. It reports whether the VM
// took the request.
func (s *Session) ensureClassPrepare(kind byte, pattern string) bool {
	key := pattern
	if kind == jdwp.ModSourceNameMatch {
		key = "source:" + pattern
	}
	if ok, done := s.classPrepared[key]; done {
		return ok
	}
	_, err := jdwp.EventRequestSet(s.client, jdwp.EKClassPrepare, jdwp.SuspendAll,
		[]jdwp.Modifier{{Kind: kind, Pattern: pattern}})
	s.classPrepared[key] = err == nil
	return err == nil
}

// classRef names a loaded class.
type classRef struct {
	refTypeTag byte
	typeID     uint64
}

// bindSource binds the file's breakpoints in every loaded class compiled from
// it, and asks for a ClassPrepare for the ones that load later. Caller holds
// s.mu.
func (s *Session) bindSource(entry *sourceBreakpoints) {
	if len(entry.requested) == 0 {
		return
	}
	if entry.library != nil {
		// The classes the text shows code of, by name: the ones it was
		// decompiled from.
		var classes []classRef
		for _, name := range entry.library.classes() {
			s.ensureClassPrepare(jdwp.ModClassMatch, strings.ReplaceAll(name, "/", "."))
			loaded, _ := jdwp.ClassesBySignature(s.client, "L"+name+";")
			for _, c := range loaded {
				if c.Status&jdwp.ClassStatusPrepared != 0 {
					classes = append(classes, classRef{refTypeTag: c.RefTypeTag, typeID: c.TypeID})
				}
			}
		}
		s.bindClasses(entry, classes)
		return
	}
	// The request comes first: a class that loads after AllClasses answered is
	// then still reported (boundTo keeps one seen by both from binding twice).
	// The source name covers every class of the file, a secondary top-level
	// class included, whose name is unrelated to the file's.
	name := filepath.Base(entry.path)
	if !s.ensureClassPrepare(jdwp.ModSourceNameMatch, name) {
		// A VM without source name filters (canUseSourceNameFilters): watch the
		// file's own type and the classes nested in it by name.
		fqcn := strings.TrimSuffix(name, ".java")
		if entry.pkg != "" {
			fqcn = entry.pkg + "." + fqcn
		}
		s.ensureClassPrepare(jdwp.ModClassMatch, fqcn)
		s.ensureClassPrepare(jdwp.ModClassMatch, fqcn+"$*")
	}
	loaded, err := jdwp.AllClasses(s.client)
	if err != nil {
		return
	}
	var classes []classRef
	for _, c := range loaded {
		// An unprepared class has no methods yet; its ClassPrepare follows.
		if c.Status&jdwp.ClassStatusPrepared != 0 && s.compiledFrom(entry, c.TypeID, c.Signature) {
			classes = append(classes, classRef{refTypeTag: c.RefTypeTag, typeID: c.TypeID})
		}
	}
	s.bindClasses(entry, classes)
}

// compiledFrom reports whether a loaded class was compiled from the entry's
// source file: it is in the file's package and names the file in its SourceFile
// attribute. For a decompiled text: the text shows code of it.
func (s *Session) compiledFrom(entry *sourceBreakpoints, classID uint64, signature string) bool {
	if !strings.HasPrefix(signature, "L") {
		return false // an array type
	}
	if entry.library != nil {
		return slices.Contains(entry.library.classes(), strings.TrimSuffix(signature[1:], ";"))
	}
	pkg := ""
	if i := strings.LastIndex(signature, "/"); i >= 0 {
		pkg = strings.ReplaceAll(signature[1:i], "/", ".")
	}
	return pkg == entry.pkg && s.sourceFile(classID) == filepath.Base(entry.path)
}

// classLines are the line tables of a class's methods.
type classLines struct {
	classRef
	methods []MethodLines
}

// target is a code location to put a breakpoint on.
type target struct {
	classRef
	loc ResolvedLocation
}

// movedTarget finds where a breakpoint on a line without code goes: the next
// line with code of the method the line is written in, in that method. Several
// methods can pass for it by line and name (a lambda in a lambda, a
// constructor and the one of an anonymous class created in it); the enclosing
// one is the one whose code spans the most lines.
func (s *Session) movedTarget(entry *sourceBreakpoints, line int32, classes []classLines) (best target, ok bool) {
	scopes := entry.sourceScopes()
	if scopes == nil {
		return target{}, false
	}
	var next int32
	owned := make([][]MethodLines, len(classes))
	for i, c := range classes {
		for _, m := range c.methods {
			if scopes.compilesTo(line, m.Name) {
				owned[i] = append(owned[i], m)
			}
		}
		n, found := NextLine(owned[i], line, func(l int32) bool { return scopes.sameMethod(line, l) })
		if found && (!ok || n < next) {
			next, ok = n, true
		}
	}
	if !ok {
		return target{}, false
	}
	bestSpan := int32(-1)
	for i, c := range classes {
		for _, m := range owned[i] {
			locs := LocationsOnLine([]MethodLines{m}, next)
			if span := lineSpan(m); len(locs) == 1 && span > bestSpan {
				best, bestSpan = target{c.classRef, locs[0]}, span
			}
		}
	}
	return best, true
}

// bindClasses sets the file's breakpoints in classes that were not bound yet.
// A breakpoint binds on its line in every method with code there. One whose
// line has no code moves once, to the next line of the method it is written in
// (movedTarget), and then has that one location. In a decompiled text, a
// method's lines are the ones of the text its own lines are on. Caller holds
// s.mu.
func (s *Session) bindClasses(entry *sourceBreakpoints, classes []classRef) {
	var fresh []classLines
	for _, c := range classes {
		if entry.boundTo[c.typeID] || entry.library != nil && !s.isTextClass(entry.library, c.typeID) {
			continue // bound, or another class of the name than the text's
		}
		entry.boundTo[c.typeID] = true
		cl := classLines{classRef: c}
		for _, m := range s.classMethods(c.typeID) {
			lt, err := jdwp.MethodLineTableCmd(s.client, c.typeID, m.MethodID)
			if err != nil {
				continue
			}
			if entry.library != nil {
				if m.ModBits&jdwp.ModBitBridge != 0 {
					continue // its line is the class's, no statement's
				}
				lt.Lines = textLines(entry.library.lines[s.methodKey(jdwp.Location{ClassID: c.typeID, MethodID: m.MethodID})], lt.Lines)
			}
			cl.methods = append(cl.methods, MethodLines{MethodID: m.MethodID, Name: m.Name, Lines: lt.Lines})
		}
		fresh = append(fresh, cl)
	}
	for _, bp := range entry.requested {
		if bp.invalid != "" || (bp.bound && bp.actual != bp.line) {
			continue // not to be set, or it moved: it has its one location
		}
		var targets []target
		for _, c := range fresh {
			for _, loc := range LocationsOnLine(c.methods, bp.line) {
				targets = append(targets, target{c.classRef, loc})
			}
		}
		if len(targets) == 0 && !bp.bound {
			if t, ok := s.movedTarget(entry, bp.line, fresh); ok {
				targets = []target{t}
			}
		}
		for _, t := range targets {
			location := jdwp.Location{TypeTag: t.refTypeTag, ClassID: t.typeID, MethodID: t.loc.MethodID, Index: t.loc.Index}
			modifiers := []jdwp.Modifier{{Kind: jdwp.ModLocationOnly, Location: location}}
			if bp.countedByVM() {
				modifiers = append(modifiers, jdwp.Modifier{Kind: jdwp.ModCount, Count: int32(bp.hit.n)})
			}
			requestID, err := jdwp.EventRequestSet(s.client, jdwp.EKBreakpoint, jdwp.SuspendAll, modifiers)
			if err != nil {
				continue
			}
			entry.requestIDs = append(entry.requestIDs, requestID)
			s.bpByRequest[requestID] = bp
			s.bpLocations[requestID] = location
			if !bp.bound {
				bp.bound = true
				bp.actual = t.loc.Line
			}
		}
	}
}

// setEntryBreakpoint arms a one-shot breakpoint at main()'s first line (a
// Count:1 modifier makes it self-clearing). The breakpoint event reports
// reason "entry". Caller holds s.mu.
func (s *Session) setEntryBreakpoint(signature string) {
	if s.hasEntry {
		return
	}
	classes, err := jdwp.ClassesBySignature(s.client, signature)
	if err != nil || len(classes) == 0 {
		return
	}
	classID := classes[0].TypeID
	var mainID uint64
	found := false
	for _, m := range s.classMethods(classID) {
		if m.Name == "main" {
			mainID = m.MethodID
			found = true
			break
		}
	}
	if !found {
		return
	}
	var index uint64
	if lt, err := jdwp.MethodLineTableCmd(s.client, classID, mainID); err == nil && len(lt.Lines) > 0 {
		index = lt.Lines[0].LineCodeIndex
		for _, e := range lt.Lines {
			if e.LineCodeIndex < index {
				index = e.LineCodeIndex
			}
		}
	}
	rid, err := jdwp.EventRequestSet(s.client, jdwp.EKBreakpoint, jdwp.SuspendAll, []jdwp.Modifier{
		{Kind: jdwp.ModLocationOnly, Location: jdwp.Location{TypeTag: jdwp.TypeTagClass, ClassID: classID, MethodID: mainID, Index: index}},
		{Kind: jdwp.ModCount, Count: 1}, // one-shot
	})
	if err != nil {
		return
	}
	s.entryRequestID = rid
	s.hasEntry = true
}

func (s *Session) onThreads(json.RawMessage) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return dap.ThreadsResponseBody{Threads: []dap.Thread{}}, nil
	}
	ids, err := jdwp.AllThreads(s.client)
	if err != nil {
		return nil, err
	}
	threads := make([]dap.Thread, 0, len(ids))
	for _, jid := range ids {
		name, _ := jdwp.ThreadName(s.client, jid)
		threads = append(threads, dap.Thread{ID: s.threadDapID(jid), Name: name})
	}
	return dap.ThreadsResponseBody{Threads: threads}, nil
}

func (s *Session) onStackTrace(raw json.RawMessage) (any, error) {
	var args dap.StackTraceArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	body, frames, libraries, err := s.stackFrames(args)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// A frame in a decompiled text shows the text's line. The texts are read
	// at once and without the lock: one takes up to a second to decompile.
	var texts []*librarySource
	for _, library := range libraries {
		if library != nil && !slices.Contains(texts, library) {
			texts = append(texts, library)
		}
	}
	loadTexts(texts)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, library := range libraries {
		if library != nil && s.client != nil {
			body.StackFrames[i].Line = s.clientLine(s.textLine(library, frames[i].Location))
		}
	}
	return body, nil
}

// stackFrames are the frames a stackTrace request asks for, with the
// decompiled text each is in (nil for none), whose line its Line is not yet.
// Caller holds s.mu.
func (s *Session) stackFrames(args dap.StackTraceArguments) (dap.StackTraceResponseBody, []jdwp.Frame, []*librarySource, error) {
	jid, ok := s.threadJdwp[args.ThreadID]
	if !ok || s.client == nil {
		return dap.StackTraceResponseBody{}, nil, nil, fmt.Errorf("unknown thread %d", args.ThreadID)
	}
	// Only the frames asked for are fetched, so a deep stack costs what the
	// client shows of it. JDWP rejects a range that reaches past the stack.
	total, err := jdwp.ThreadFrameCount(s.client, jid)
	if err != nil {
		return dap.StackTraceResponseBody{}, nil, nil, err
	}
	start := int32(min(max(args.StartFrame, 0), int(total)))
	length := total - start
	if args.Levels > 0 && args.Levels < int(length) {
		length = int32(args.Levels)
	}
	var frames []jdwp.Frame
	if length > 0 {
		if frames, err = jdwp.ThreadFrames(s.client, jid, start, length); err != nil {
			return dap.StackTraceResponseBody{}, nil, nil, err
		}
	}
	out := make([]dap.StackFrame, 0, len(frames))
	libraries := make([]*librarySource, len(frames))
	for i, f := range frames {
		id := s.nextFrameID
		s.nextFrameID++
		s.frames[id] = frameHandle{threadID: jid, frameID: f.FrameID, location: f.Location, depth: int(start) + i, gen: s.frameGen[jid]}
		fqcn := SignatureToType(s.classSignature(f.Location.ClassID))
		methodName := s.methodName(f.Location.ClassID, f.Location.MethodID)
		var src *dap.Source
		src, libraries[i] = s.frameSource(f.Location.ClassID, fqcn)
		out = append(out, dap.StackFrame{
			ID:     id,
			Name:   fqcn + "." + methodName,
			Source: src,
			Line:   s.clientLine(s.lineForLocation(f.Location)),
			Column: s.firstColumn,
		})
	}
	return dap.StackTraceResponseBody{StackFrames: out, TotalFrames: int(total)}, frames, libraries, nil
}

func (s *Session) onScopes(raw json.RawMessage) (any, error) {
	var args dap.ScopesArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	scopes := []dap.Scope{{
		Name:               "Locals",
		VariablesReference: s.newVarRef(varNode{kind: varLocals, frameID: args.FrameID}),
		Expensive:          false,
	}}
	if frame, ok := s.frames[args.FrameID]; ok && s.client != nil && len(s.staticFields(frame.location.ClassID)) > 0 {
		scopes = append(scopes, dap.Scope{
			Name:               "Statics",
			VariablesReference: s.newVarRef(varNode{kind: varStatics, frameID: args.FrameID}),
			Expensive:          false,
		})
	}
	return dap.ScopesResponseBody{Scopes: scopes}, nil
}

func (s *Session) onVariables(raw json.RawMessage) (any, error) {
	var args dap.VariablesArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	node, ok := s.varNodes[args.VariablesReference]
	if !ok || s.client == nil {
		return dap.VariablesResponseBody{Variables: []dap.Variable{}}, nil
	}
	var vars []dap.Variable
	var err error
	s.summaryThread = node.threadID
	defer func() { s.summaryThread = 0 }()
	switch node.kind {
	case varLocals, varStatics:
		frame, ok := s.frame(node.frameID)
		if !ok {
			return dap.VariablesResponseBody{Variables: []dap.Variable{}}, nil
		}
		s.summaryThread = frame.threadID
		if node.kind == varLocals {
			vars, err = s.localVariables(frame)
		} else {
			vars, err = s.staticVariables(frame)
		}
	case varObject:
		vars, err = s.objectVariables(node.objectID)
	case varArray:
		vars, err = s.arrayVariables(node.objectID, args.Start, args.Count)
	}
	if err != nil {
		return nil, err
	}
	return dap.VariablesResponseBody{Variables: vars}, nil
}

func (s *Session) onSetVariable(raw json.RawMessage) (any, error) {
	var args dap.SetVariableArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errNotLaunched
	}
	node, ok := s.varNodes[args.VariablesReference]
	if !ok {
		return nil, fmt.Errorf("unknown variablesReference %d", args.VariablesReference)
	}
	v, err := s.setVariable(node, args.Name, args.Value)
	if err != nil {
		return nil, err
	}
	return dap.SetVariableResponseBody{
		Value:              v.Value,
		Type:               v.Type,
		VariablesReference: v.VariablesReference,
		IndexedVariables:   v.IndexedVariables,
	}, nil
}

// errNotLaunched is returned when a request that drives the VM arrives before a
// successful launch (mirrors the TS jdwp() guard that throws "not launched").
var errNotLaunched = errors.New("not launched")

// Resume is whole-VM (breakpoints suspend all threads).
func (s *Session) onContinue(json.RawMessage) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errNotLaunched
	}
	s.clearStopState()
	if err := s.release(); err != nil {
		return nil, err
	}
	return dap.ContinueResponseBody{AllThreadsContinued: true}, nil
}

// release resumes the program from the stop and every pause in effect, and
// lets the events that waited for the stop to end be handled once the
// response is written: a `stopped` event of one of them must not overtake it.
// Caller holds s.mu.
func (s *Session) release() error {
	s.conn.AfterResponse(s.endStop)
	for s.held > 0 {
		if err := s.resumeVM(); err != nil {
			return err
		}
	}
	return nil
}

// endStop hands the composites that waited for the stop to processEvents.
func (s *Session) endStop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inStop = false
	s.evMu.Lock()
	s.waiting = 0
	s.evMu.Unlock()
	s.evCond.Signal()
}

func (s *Session) onStep(raw json.RawMessage, depth int32) (any, error) {
	var args dap.ThreadArgument
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errNotLaunched
	}
	jid, ok := s.threadJdwp[args.ThreadID]
	if !ok {
		return nil, fmt.Errorf("unknown thread %d", args.ThreadID)
	}
	if s.timedOut[jid] {
		// It runs that call, not the line the client sees: a step would end
		// in the call, where it is passed over, and be lost.
		return nil, errStillRunning
	}
	if err := s.requestStep(jid, depth); err != nil {
		return nil, err
	}
	s.stepDepth = depth
	s.stepFrom = s.textStepAt(jid, depth)
	s.clearStopState()
	if err := s.release(); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// requestStep asks for the end of a line step of the thread. The step does not
// stop in the classes of dapOptions.stepFilters (the JDK's by default): the VM
// runs through them, into the project's code they call or back out. Caller
// holds s.mu.
func (s *Session) requestStep(threadID uint64, depth int32) error {
	modifiers := []jdwp.Modifier{{Kind: jdwp.ModStep, ThreadID: threadID, StepSize: jdwp.StepSizeLine, StepDepth: depth}}
	for _, pattern := range s.cfg.DapOptions.StepFilters {
		modifiers = append(modifiers, jdwp.Modifier{Kind: jdwp.ModClassExclude, Pattern: pattern})
	}
	// One step at a time: the step of a thread that another thread's stop
	// came before is given up, or it would stop the program on every line.
	s.clearStep()
	requestID, err := jdwp.EventRequestSet(s.client, jdwp.EKSingleStep, jdwp.SuspendAll, modifiers)
	if err != nil {
		return err
	}
	s.stepRequestID = requestID
	s.hasStep = true
	s.stepThread = threadID
	return nil
}

// clearStep removes the step request in effect. Caller holds s.mu.
func (s *Session) clearStep() {
	if s.hasStep {
		_ = jdwp.EventRequestClear(s.client, jdwp.EKSingleStep, s.stepRequestID)
		s.hasStep = false
	}
}

// continueStep asks for another step when JDWP ended one at loc where there
// is no source to show, and reports whether it did. JDWP has no filter for
// the two kinds of such code:
//
//   - Code without line numbers (a dependency compiled with -g:none, the class
//     the JVM spins for a lambda), which a step gets into by returning. JDWP
//     ends a line step there after every bytecode instruction, so the frame is
//     left with one step out. That ends where a return ends any step: at the
//     instruction after the call.
//   - A synthetic method with lines (a bridge method, an accessor): the same
//     step again runs through it. A lambda's body is compiled to a synthetic
//     method too, and is the user's code.
//
// And it goes on on the line of a decompiled text it began on (textStep).
// Caller holds s.mu.
func (s *Session) continueStep(thread uint64, loc jdwp.Location) bool {
	switch {
	case s.lineForLocation(loc) == 0:
		return s.requestStep(thread, jdwp.StepDepthOut) == nil
	case s.isSynthetic(loc), s.onTextLine(thread, loc):
		return s.requestStep(thread, s.stepDepth) == nil
	}
	return false
}

// textStep is where a line step in a decompiled frame began: the frame (its
// method, the depth of the thread's stack) and the line of the text. The text
// can show several lines of the class's own source on one (a statement it
// writes on one line, code it does not show), which JDWP steps through one
// at a time. Zero for any other step.
type textStep struct {
	thread            uint64
	frames            int32
	classID, methodID uint64
	library           *librarySource
	line              int32
}

// textStepAt is the textStep of a step of the thread at depth; a step out
// ends in another frame. Caller holds s.mu.
func (s *Session) textStepAt(thread uint64, depth int32) textStep {
	if depth == jdwp.StepDepthOut {
		return textStep{}
	}
	frame, err := s.topFrame(thread)
	if err != nil {
		return textStep{}
	}
	loc := frame.location
	_, library := s.frameSource(loc.ClassID, SignatureToType(s.classSignature(loc.ClassID)))
	if library == nil || library.load() != nil {
		return textStep{}
	}
	frames, err := jdwp.ThreadFrameCount(s.client, thread)
	if err != nil {
		return textStep{}
	}
	return textStep{thread, frames, loc.ClassID, loc.MethodID, library, s.textLine(library, loc)}
}

// onTextLine reports whether a step of the thread that JDWP ended at loc is
// still in the frame and on the line of the decompiled text it began on.
// Caller holds s.mu.
func (s *Session) onTextLine(thread uint64, loc jdwp.Location) bool {
	from := s.stepFrom
	if from.line == 0 || thread != from.thread || loc.ClassID != from.classID || loc.MethodID != from.methodID {
		return false
	}
	frames, err := jdwp.ThreadFrameCount(s.client, thread)
	return err == nil && frames == from.frames && s.textLine(from.library, loc) == from.line
}

// isSynthetic reports whether loc is in a synthetic method other than a
// lambda's body.
func (s *Session) isSynthetic(loc jdwp.Location) bool {
	for _, m := range s.classMethods(loc.ClassID) {
		if m.MethodID == loc.MethodID {
			return m.ModBits&jdwp.ModBitSynthetic != 0 && !strings.HasPrefix(m.Name, "lambda$")
		}
	}
	return false
}

func (s *Session) onPause(raw json.RawMessage) (any, error) {
	var args dap.ThreadArgument
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errNotLaunched
	}
	if err := jdwp.VMSuspendCmd(s.client); err != nil {
		return nil, err
	}
	s.held++
	s.inStop = true
	s.clearStep() // the stepping thread stops too, which ends its step
	s.conn.SendEvent("stopped", dap.StoppedEventBody{Reason: "pause", ThreadID: args.ThreadID, AllThreadsStopped: true})
	return struct{}{}, nil
}

func (s *Session) onDisconnect(raw json.RawMessage) (any, error) {
	var args dap.DisconnectArguments
	_ = json.Unmarshal(raw, &args)
	return s.end(args.TerminateDebuggee)
}

func (s *Session) onTerminate(json.RawMessage) (any, error) { return s.end(true) }

// end ends the session and the program with it. A program the session
// attached to goes on running, detached (VirtualMachine.Dispose: its event
// requests are cleared and its threads resumed), unless terminate is set. A
// launched one always ends: its output is the adapter's pipes. Then the
// session's build tree goes, before the disconnect is answered: a client
// may end the adapter right after (VS Code sends SIGTERM, or taskkill /F on
// Windows), and the tree must outlive the program, which Windows does not
// let go of files it runs from.
func (s *Session) end(terminate bool) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disconnected = true
	if s.cancelAttach != nil {
		s.terminateAttach = terminate
		s.cancelAttach()
	}
	if s.terminal != nil {
		// A launch into a terminal is still waiting: for the client's answer to
		// runInTerminal, which may never come, or for the program, which then
		// finds nothing to connect to and exits.
		s.conn.CancelRequests(errDisconnected)
		_ = s.terminal.Close()
	}
	for _, client := range []*jdwp.Client{s.client, s.control} {
		if client != nil {
			if s.attached && !terminate {
				_ = jdwp.VMDisposeCmd(client)
			} else {
				_ = jdwp.VMExitCmd(client, 0)
			}
			client.Close()
		}
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		// A process the program started with its output (inheritIO) holds
		// the pipes open: closed here, the pumps end, and the wait for the
		// program behind them ends once it is gone.
		for _, pipe := range s.cmdOutput {
			_ = pipe.Close()
		}
		select {
		case <-s.cmdDone:
		case <-time.After(programEndTimeout):
		}
	}
	if s.tree != "" {
		_ = os.RemoveAll(s.tree)
		s.tree = ""
	}
	s.stopEvents() // let the processEvents goroutine exit instead of leaking
	return struct{}{}, nil
}

// programEndTimeout bounds the wait of end for a killed program to be gone.
var programEndTimeout = 10 * time.Second

// enqueueEvent is the JDWP event callback; it runs on the JDWP read goroutine
// and must never block (see the evQueue comment), so it only appends.
func (s *Session) enqueueEvent(data []byte) {
	s.evMu.Lock()
	s.evQueue = append(s.evQueue, data)
	s.evMu.Unlock()
	s.evCond.Signal()
	select {
	case s.evNotify <- struct{}{}:
	default:
	}
}

// stopEvents wakes processEvents so it can exit (called on disconnect).
func (s *Session) stopEvents() {
	s.evMu.Lock()
	s.evClosed = true
	s.evMu.Unlock()
	s.evCond.Signal()
}

func (s *Session) processEvents() {
	for {
		s.evMu.Lock()
		for len(s.evQueue) <= s.waiting && !s.evClosed {
			s.evCond.Wait()
		}
		if len(s.evQueue) <= s.waiting && s.evClosed {
			s.evMu.Unlock()
			return
		}
		s.evMu.Unlock()

		// The events are taken off the queue under mu: a method invocation that
		// waits under it handles the ones its method causes itself.
		s.mu.Lock()
		s.drainEvents()
		s.mu.Unlock()
	}
}

// drainEvents handles the queued events, but while a stop is in effect, the
// ones that suspended the VM wait for its end (inStop). Caller holds s.mu.
func (s *Session) drainEvents() {
	s.handleQueued(&s.waiting, func(comp jdwp.Composite) bool {
		return s.inStop && !s.ofInvocation(comp)
	})
}

// handleQueued handles the queued composites from index *next on, but one
// that wait holds back stays queued, and *next moves past it. Only the holder
// of s.mu takes events off the queue, so *next keeps its meaning; it is
// changed under s.evMu. wait runs without s.evMu: the JDWP read goroutine
// takes it to queue an event, and must not block while a command waits for
// its reply. Caller holds s.mu.
func (s *Session) handleQueued(next *int, wait func(jdwp.Composite) bool) {
	for {
		s.evMu.Lock()
		if len(s.evQueue) <= *next {
			s.evMu.Unlock()
			return
		}
		data := s.evQueue[*next]
		s.evMu.Unlock()
		// A malformed event must not panic this goroutine and kill event
		// handling; the byte-reader codec panics on a truncated packet. Only
		// the decode is guarded (like the TS build) so a real bug in the
		// dispatch below still surfaces as a panic.
		comp, ok := decodeEvent(data, s.client.IDSizes)
		if ok && wait(comp) {
			s.evMu.Lock()
			*next++
			s.evMu.Unlock()
			continue
		}
		s.evMu.Lock()
		s.evQueue = append(s.evQueue[:*next:*next], s.evQueue[*next+1:]...)
		s.evMu.Unlock()
		if ok {
			s.handleJdwpEvent(comp)
		}
	}
}

// decodeEvent decodes a composite, absorbing the codec's truncation panic.
func decodeEvent(data []byte, sizes jdwp.IDSizes) (comp jdwp.Composite, ok bool) {
	defer func() { ok = recover() == nil }()
	return jdwp.DecodeComposite(data, sizes), true
}

// handleJdwpEvent dispatches a decoded composite. Caller holds s.mu.
func (s *Session) handleJdwpEvent(comp jdwp.Composite) {
	// One class can match several ClassPrepare requests (a package pattern and
	// the main class); they arrive in one composite that suspended the VM once,
	// so it is resumed once.
	classPrepared := false
	// Two breakpoints of the client can sit on one location (a line and the
	// line above it that moved there), and a step can end on a breakpoint: one
	// composite, one stop.
	stopped := false
	var stopThread uint64
	// stepsOn: a step ended where there is no source to show and was asked for
	// again (continueStep). It goes on unless a breakpoint of the same
	// composite stops there.
	stepsOn := false
	// passed: an event that suspended the VM and stops nothing, like a
	// breakpoint in a method the debugger itself invoked. evaluated: one of
	// them was a breakpoint whose condition or log message was evaluated.
	// checked: the breakpoints whose hit was looked at.
	passed, evaluated := false, false
	checked := map[*requestedBp]bool{}
	defer func() {
		if stopped && stopThread == s.stepThread {
			// A stop of the stepping thread ends its step (a breakpoint in the
			// method it steps over, a step that went on): a continue runs freely.
			// Another thread's stop leaves it under way.
			s.clearStep()
		}
		if evaluated && !stopped && !s.anyInvocation() {
			// What the condition or the log message created. Not while a call
			// of an evaluation is waited for, which has objects of its own.
			s.releasePinned()
		}
		if classPrepared || ((stepsOn || passed) && !stopped) {
			_ = s.resumeVM()
		}
	}()
	if comp.SuspendPolicy == jdwp.SuspendAll {
		s.held++
	}
	for _, ev := range comp.Events {
		if (ev.Kind == jdwp.EKBreakpoint || ev.Kind == jdwp.EKSingleStep || ev.Kind == jdwp.EKException) && s.inInvocation(ev.Thread) {
			// The method runs for an evaluation: it returns to where the thread
			// was stopped, and there is nothing to show before that.
			passed = true
			continue
		}
		switch ev.Kind {
		case jdwp.EKBreakpoint:
			entry := s.hasEntry && ev.RequestID == s.entryRequestID
			if entry {
				s.hasEntry = false // the Count:1 request is spent
			}
			if stopped {
				continue
			}
			if !entry && !s.hitStops(ev, checked, &evaluated) {
				passed = true
				continue
			}
			stopped, stopThread = true, ev.Thread
			reason := "breakpoint"
			if entry {
				reason = "entry"
			}
			s.clearStopState()
			s.inStop = true
			s.eventThreads[ev.Thread] = true
			s.conn.SendEvent("stopped", dap.StoppedEventBody{Reason: reason, ThreadID: s.threadDapID(ev.Thread), AllThreadsStopped: true})
		case jdwp.EKSingleStep:
			if !s.hasStep || ev.RequestID != s.stepRequestID {
				// A step that the client replaced by another since the VM
				// reported it (the event waited for a stop to end).
				passed = true
				continue
			}
			s.clearStep()
			if stopped {
				continue
			}
			if s.continueStep(ev.Thread, ev.Location) {
				stepsOn = true
				continue
			}
			stopped, stopThread = true, ev.Thread
			s.clearStopState()
			s.inStop = true
			s.eventThreads[ev.Thread] = true
			s.conn.SendEvent("stopped", dap.StoppedEventBody{Reason: "step", ThreadID: s.threadDapID(ev.Thread), AllThreadsStopped: true})
		case jdwp.EKException:
			if stopped {
				continue
			}
			uncaught := ev.CatchLocation.ClassID == 0
			// Passed over too: an exception that the filters do not cover since
			// the client changed them after the VM reported it (the event
			// waited for a stop to end).
			covered := uncaught && s.breakOnUncaught || !uncaught && s.breakOnCaught
			if !covered || (!uncaught && s.inFilteredClass(ev.CatchLocation) && s.inFilteredClass(ev.Location)) {
				passed = true
				continue
			}
			stopped, stopThread = true, ev.Thread
			s.clearStopState()
			s.inStop = true
			s.eventThreads[ev.Thread] = true
			s.exceptions[ev.Thread] = exceptionStop{objectID: ev.Exception, uncaught: uncaught}
			typeName, message := s.throwableParts(ev.Exception)
			s.conn.SendEvent("stopped", dap.StoppedEventBody{
				Reason: "exception", ThreadID: s.threadDapID(ev.Thread), AllThreadsStopped: true,
				Description: "Paused on " + typeName, Text: message,
			})
		case jdwp.EKClassPrepare:
			s.onClassPrepare(ev)
			classPrepared = true
		case jdwp.EKThreadStart:
			s.conn.SendEvent("thread", dap.ThreadEventBody{Reason: "started", ThreadID: s.threadDapID(ev.Thread)})
		case jdwp.EKThreadDeath:
			s.conn.SendEvent("thread", dap.ThreadEventBody{Reason: "exited", ThreadID: s.threadDapID(ev.Thread)})
		case jdwp.EKVMStart:
			s.vmStarted = true
			if s.resumeAtStart {
				s.resumeAtStart = false
				_ = s.resumeVM()
			}
		case jdwp.EKVMDeath:
			// The launch's wait on the process sends `exited` and `terminated`
			// once the output is drained; a `terminated` from here would
			// overtake the program's last output.
		}
	}
}

// onClassPrepare binds deferred breakpoints in a freshly-loaded class. The
// ClassPrepare request suspended all threads; the caller resumes. Caller holds
// s.mu.
func (s *Session) onClassPrepare(ev jdwp.Event) {
	for _, entry := range s.breakpoints {
		if !s.compiledFrom(entry, ev.TypeID, ev.Signature) {
			continue
		}
		// A breakpoint changes when it binds, and when the class it was waiting
		// for turns out to have no code on its line.
		before := make([]dap.Breakpoint, len(entry.requested))
		for i, bp := range entry.requested {
			before[i] = s.dapBreakpoint(entry, bp)
		}
		s.bindClasses(entry, []classRef{{refTypeTag: ev.RefTypeTag, typeID: ev.TypeID}})
		for i, bp := range entry.requested {
			if after := s.dapBreakpoint(entry, bp); after != before[i] {
				s.conn.SendEvent("breakpoint", dap.BreakpointEventBody{Reason: "changed", Breakpoint: after})
			}
		}
	}
	if s.stopOnEntry && ev.Signature == s.mainSignature {
		s.setEntryBreakpoint(ev.Signature)
	}
}

// clearStopState forgets what belongs to the stop that ends (a resume) or that
// a new one replaces. Caller holds s.mu.
func (s *Session) clearStopState() {
	s.frames = map[int]frameHandle{}
	s.varNodes = map[int]varNode{}
	s.eventThreads = map[uint64]bool{}
	s.exceptions = map[uint64]exceptionStop{}
	s.releasePinned()
}

// releasePinned lets the VM collect the objects that evaluations kept alive.
func (s *Session) releasePinned() {
	for _, id := range s.pinned {
		_ = jdwp.SetCollection(s.client, id, false)
	}
	s.pinned = nil
}

func (s *Session) threadDapID(jdwpID uint64) int {
	if id, ok := s.threadDap[jdwpID]; ok {
		return id
	}
	id := s.nextThread
	s.nextThread++
	s.threadDap[jdwpID] = id
	s.threadJdwp[id] = jdwpID
	return id
}

func (s *Session) classSignature(classID uint64) string {
	if sig, ok := s.sigCache[classID]; ok {
		return sig
	}
	sig, _ := jdwp.ReferenceTypeSignature(s.client, classID)
	s.sigCache[classID] = sig
	return sig
}

func (s *Session) classMethods(classID uint64) []jdwp.MethodInfo {
	if m, ok := s.methodsCache[classID]; ok {
		return m
	}
	methods, _ := jdwp.ReferenceTypeMethods(s.client, classID)
	s.methodsCache[classID] = methods
	return methods
}

func (s *Session) methodName(classID, methodID uint64) string {
	for _, m := range s.classMethods(classID) {
		if m.MethodID == methodID {
			return m.Name
		}
	}
	return "<unknown>"
}

// lineTable is a method's line table, read once: every stack frame and every
// step asks for it. Empty for a method without line numbers.
func (s *Session) lineTable(classID, methodID uint64) []jdwp.LineTableEntry {
	key := [2]uint64{classID, methodID}
	lines, ok := s.lineTables[key]
	if !ok {
		if lt, err := jdwp.MethodLineTableCmd(s.client, classID, methodID); err == nil {
			lines = lt.Lines
		}
		s.lineTables[key] = lines
	}
	return lines
}

// clientLine is the JVM's line in the client's numbering; 0, a line not
// known, stays 0. Caller holds s.mu.
func (s *Session) clientLine(line int32) int {
	if line <= 0 {
		return 0
	}
	return int(line) - 1 + s.firstLine
}

func (s *Session) lineForLocation(loc jdwp.Location) int32 {
	var line int32
	var bestIndex uint64
	found := false
	for _, e := range s.lineTable(loc.ClassID, loc.MethodID) {
		if e.LineCodeIndex <= loc.Index && (!found || e.LineCodeIndex > bestIndex) {
			bestIndex = e.LineCodeIndex
			line = e.LineNumber
			found = true
		}
	}
	return line
}

func (s *Session) pumpOutput(r io.Reader, category string) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			s.conn.SendEvent("output", dap.OutputEventBody{Category: category, Output: string(buf[:n])})
		}
		if err != nil {
			return
		}
	}
}

var packageRe = regexp.MustCompile(`(?m)^\s*package\s+([\w.]+)\s*;`)

// packageOfSource reads the package a source file declares; "" for the default
// package or an unreadable file.
func packageOfSource(path string) string {
	if data, err := os.ReadFile(path); err == nil {
		if m := packageRe.FindSubmatch(data); m != nil {
			return string(m[1])
		}
	}
	return ""
}

// sourceFile is the class's SourceFile attribute, "" when it has none.
func (s *Session) sourceFile(classID uint64) string {
	if name, ok := s.sourceFiles[classID]; ok {
		return name
	}
	name, _ := jdwp.ReferenceTypeSourceFile(s.client, classID)
	s.sourceFiles[classID] = name
	return name
}

// sourcePathForClass finds the source file of a class under the source paths:
// the file its SourceFile attribute names, in its package's directory. That
// also holds for a secondary top-level class, whose name differs from the
// file's. Without the attribute the top-level type name stands in.
func (s *Session) sourcePathForClass(classID uint64, fqcn string) string {
	top := strings.SplitN(fqcn, "$", 2)[0]
	rel := strings.ReplaceAll(top, ".", "/") + ".java"
	if name := s.sourceFile(classID); name != "" {
		rel = filepath.Join(filepath.Dir(rel), name)
	}
	roots := s.sourceRoots()
	for _, root := range roots {
		p := filepath.Join(root, rel)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	// javac does not insist that a file sits in its package's directory: one
	// of that name that declares the package.
	pkg := ""
	if i := strings.LastIndex(top, "."); i >= 0 {
		pkg = top[:i]
	}
	if s.sourcesByName == nil {
		s.sourcesByName = map[string][]string{}
		for _, root := range roots {
			for _, file := range build.JavaFilesIn(root) {
				s.sourcesByName[filepath.Base(file)] = append(s.sourcesByName[filepath.Base(file)], file)
			}
		}
	}
	for _, file := range s.sourcesByName[filepath.Base(rel)] {
		if packageOfSource(file) == pkg {
			return file
		}
	}
	return ""
}

// sourceRoots are the directories the project's classes are compiled from:
// the sourcePaths, the test sources (a test launch runs them) and what the
// annotation processors generated for either: the main ones in the session's
// tree and in the project's builds' (an attached VM runs what those built),
// the test ones in the test launch's tree and in `cappu test`'s (whose class
// path an attach stands in).
func (s *Session) sourceRoots() []string {
	var roots []string
	for _, sp := range s.cfg.CompilerOptions.SourcePaths {
		roots = append(roots, s.cfg.ResolvePath(sp))
	}
	project := *s.cfg
	project.GeneratedDir = ""
	return append(roots,
		s.cfg.ResolvePath(config.DefaultTestSourcePath),
		processors.GeneratedSourcesDir(s.cfg),
		processors.GeneratedSourcesDir(&project),
		jtest.GeneratedTestSourcesDir(DebugTestConfig(s.cfg)),
		jtest.GeneratedTestSourcesDir(s.cfg))
}
