package dap

// The subset of Debug Adapter Protocol request arguments, response bodies and
// event bodies cappu's adapter uses. JSON field names match the DAP spec (they
// go on the wire as-is). Port of src/services/dap/protocol.ts.

type Capabilities struct {
	SupportsConfigurationDoneRequest  bool `json:"supportsConfigurationDoneRequest,omitempty"`
	SupportsTerminateRequest          bool `json:"supportsTerminateRequest,omitempty"`
	SupportTerminateDebuggee          bool `json:"supportTerminateDebuggee,omitempty"`
	SupportsSetVariable               bool `json:"supportsSetVariable,omitempty"`
	SupportsEvaluateForHovers         bool `json:"supportsEvaluateForHovers,omitempty"`
	SupportsConditionalBreakpoints    bool `json:"supportsConditionalBreakpoints,omitempty"`
	SupportsHitConditionalBreakpoints bool `json:"supportsHitConditionalBreakpoints,omitempty"`
	SupportsLogPoints                 bool `json:"supportsLogPoints,omitempty"`
	SupportsExceptionInfoRequest      bool `json:"supportsExceptionInfoRequest,omitempty"`
	// ExceptionBreakpointFilters are the exception breakpoints the client
	// offers; it sends the chosen ones with setExceptionBreakpoints.
	ExceptionBreakpointFilters []ExceptionBreakpointsFilter `json:"exceptionBreakpointFilters,omitempty"`
}

type ExceptionBreakpointsFilter struct {
	Filter      string `json:"filter"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Default     bool   `json:"default,omitempty"`
}

type SetExceptionBreakpointsArguments struct {
	Filters []string `json:"filters"`
}

// ExceptionInfoResponseBody describes the exception a thread is stopped at.
// BreakMode is "always" for one the program catches, "unhandled" otherwise.
type ExceptionInfoResponseBody struct {
	ExceptionID string            `json:"exceptionId"`
	Description string            `json:"description,omitempty"`
	BreakMode   string            `json:"breakMode"`
	Details     *ExceptionDetails `json:"details,omitempty"`
}

type ExceptionDetails struct {
	Message      string `json:"message,omitempty"`
	TypeName     string `json:"typeName,omitempty"`
	FullTypeName string `json:"fullTypeName,omitempty"`
	StackTrace   string `json:"stackTrace,omitempty"`
}

// InitializeArguments is what the adapter reads of the client's capabilities.
type InitializeArguments struct {
	SupportsRunInTerminalRequest bool `json:"supportsRunInTerminalRequest,omitempty"`
	// LinesStartAt1 and ColumnsStartAt1 are true when absent.
	LinesStartAt1   *bool `json:"linesStartAt1,omitempty"`
	ColumnsStartAt1 *bool `json:"columnsStartAt1,omitempty"`
}

// LaunchArguments is the launch request. Console is where the program runs:
// "internalConsole" (the default: its output arrives as output events and it
// has no stdin), or "integratedTerminal" / "externalTerminal" (a terminal of
// the client, see RunInTerminalArguments).
type LaunchArguments struct {
	MainClass   string            `json:"mainClass,omitempty"`
	Args        []string          `json:"args,omitempty"`
	VMArgs      []string          `json:"vmArgs,omitempty"`
	ClassPath   []string          `json:"classPath,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	StopOnEntry bool              `json:"stopOnEntry,omitempty"`
	NoDebug     bool              `json:"noDebug,omitempty"`
	Console     string            `json:"console,omitempty"`
	// Test runs the JUnit tests instead of a main class, the tests of
	// TestClass (a name or * pattern, as `cappu test --class`) only when it is
	// set, and only its method TestMethod when that is set too.
	Test       bool   `json:"test,omitempty"`
	TestClass  string `json:"testClass,omitempty"`
	TestMethod string `json:"testMethod,omitempty"`
}

// AttachArguments is the attach request: the JDWP agent of a JVM started with
// -agentlib:jdwp=transport=dt_socket,server=y. HostName defaults to localhost.
type AttachArguments struct {
	HostName string `json:"hostName,omitempty"`
	Port     int    `json:"port,omitempty"`
}

type DisconnectArguments struct {
	TerminateDebuggee bool `json:"terminateDebuggee,omitempty"`
}

// RunInTerminalArguments is the reverse request that has the client start the
// program in one of its terminals. Kind is "integrated" or "external".
type RunInTerminalArguments struct {
	Kind  string            `json:"kind,omitempty"`
	Title string            `json:"title,omitempty"`
	Cwd   string            `json:"cwd"`
	Args  []string          `json:"args"`
	Env   map[string]string `json:"env,omitempty"`
}

// Source is a source file. One without a path but with a SourceReference has
// its text served by the source request. PresentationHint "deemphasize" greys
// out its frames (code that is not the project's); Origin says where a text
// comes from ("decompiled").
type Source struct {
	Name             string `json:"name,omitempty"`
	Path             string `json:"path,omitempty"`
	SourceReference  int    `json:"sourceReference,omitempty"`
	PresentationHint string `json:"presentationHint,omitempty"`
	Origin           string `json:"origin,omitempty"`
}

// SourceArguments is the source request: Source's reference wins over
// SourceReference when both are set.
type SourceArguments struct {
	Source          *Source `json:"source,omitempty"`
	SourceReference int     `json:"sourceReference"`
}

type SourceResponseBody struct {
	Content  string `json:"content"`
	MimeType string `json:"mimeType,omitempty"`
}

// SourceBreakpoint is a line breakpoint. Condition is a boolean Java
// expression, HitCondition a count ("5", "> 5", "% 5", see
// dapserver.parseHitCondition); LogMessage makes it a logpoint that prints
// the message, with its {expressions} evaluated, instead of stopping.
type SourceBreakpoint struct {
	Line         int    `json:"line"`
	Condition    string `json:"condition,omitempty"`
	HitCondition string `json:"hitCondition,omitempty"`
	LogMessage   string `json:"logMessage,omitempty"`
}

type SetBreakpointsArguments struct {
	Source      Source             `json:"source"`
	Breakpoints []SourceBreakpoint `json:"breakpoints,omitempty"`
	Lines       []int              `json:"lines,omitempty"`
}

type Breakpoint struct {
	ID       int    `json:"id,omitempty"`
	Verified bool   `json:"verified"`
	Line     int    `json:"line"` // 0 is a line for a client whose lines start at 0
	Message  string `json:"message,omitempty"`
}

type Thread struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type StackFrame struct {
	ID     int     `json:"id"`
	Name   string  `json:"name"`
	Source *Source `json:"source,omitempty"`
	Line   int     `json:"line"`
	Column int     `json:"column"`
}

type StackTraceArguments struct {
	ThreadID   int `json:"threadId"`
	StartFrame int `json:"startFrame,omitempty"`
	Levels     int `json:"levels,omitempty"`
}

type Scope struct {
	Name               string `json:"name"`
	VariablesReference int    `json:"variablesReference"`
	Expensive          bool   `json:"expensive"`
}

type ScopesArguments struct {
	FrameID int `json:"frameId"`
}

type Variable struct {
	Name               string `json:"name"`
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
	IndexedVariables   int    `json:"indexedVariables,omitempty"`
}

// VariablesArguments names the variables to read. Start and Count page the
// indexed children (array elements); a Count of 0 asks for all of them.
type VariablesArguments struct {
	VariablesReference int `json:"variablesReference"`
	Start              int `json:"start,omitempty"`
	Count              int `json:"count,omitempty"`
}

type SetVariableArguments struct {
	VariablesReference int    `json:"variablesReference"`
	Name               string `json:"name"`
	Value              string `json:"value"`
}

// EvaluateArguments is an expression to evaluate in a frame. Context says what
// for: "watch", "repl", "hover" (which must have no side effects), ...
type EvaluateArguments struct {
	Expression string `json:"expression"`
	FrameID    int    `json:"frameId,omitempty"`
	Context    string `json:"context,omitempty"`
}

type EvaluateResponseBody struct {
	Result             string `json:"result"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
	IndexedVariables   int    `json:"indexedVariables,omitempty"`
}

type ThreadArgument struct {
	ThreadID int `json:"threadId"`
}

// --- Event bodies -----------------------------------------------------------

type StoppedEventBody struct {
	Reason            string `json:"reason"`
	ThreadID          int    `json:"threadId,omitempty"`
	AllThreadsStopped bool   `json:"allThreadsStopped,omitempty"`
	Description       string `json:"description,omitempty"`
	Text              string `json:"text,omitempty"`
}

type OutputEventBody struct {
	Category string `json:"category"`
	Output   string `json:"output"`
}

type ExitedEventBody struct {
	ExitCode int `json:"exitCode"`
}

type ThreadEventBody struct {
	Reason   string `json:"reason"`
	ThreadID int    `json:"threadId"`
}

type ContinueResponseBody struct {
	AllThreadsContinued bool `json:"allThreadsContinued"`
}

type StackTraceResponseBody struct {
	StackFrames []StackFrame `json:"stackFrames"`
	TotalFrames int          `json:"totalFrames"`
}

type ThreadsResponseBody struct {
	Threads []Thread `json:"threads"`
}

type ScopesResponseBody struct {
	Scopes []Scope `json:"scopes"`
}

type VariablesResponseBody struct {
	Variables []Variable `json:"variables"`
}

type SetVariableResponseBody struct {
	Value              string `json:"value"`
	Type               string `json:"type,omitempty"`
	VariablesReference int    `json:"variablesReference"`
	IndexedVariables   int    `json:"indexedVariables,omitempty"`
}

type SetBreakpointsResponseBody struct {
	Breakpoints []Breakpoint `json:"breakpoints"`
}

type BreakpointEventBody struct {
	Reason     string     `json:"reason"`
	Breakpoint Breakpoint `json:"breakpoint"`
}
