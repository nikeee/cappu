package dapserver

// What a breakpoint does when it is hit, beyond stopping: a condition and a
// hit count decide whether it stops at all, a logpoint prints instead of
// stopping. And the breakpoints that are not lines: exceptions. Conditions and
// logpoints use the expression evaluator (evaluate.go). All callers hold s.mu.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nikeee/cappu/internal/dap"
	"github.com/nikeee/cappu/internal/jdwp"
)

// hitTest is a parsed hit condition: the breakpoint stops when the number of
// its hits passes it. The zero value passes every hit.
type hitTest struct {
	op string // "==", ">", ">=", "<", "<=", "%", or "" for none
	n  int
}

var hitConditionRe = regexp.MustCompile(`^(==|=|>=|<=|>|<|%)?\s*(\d+)$`)

// parseHitCondition reads a hit condition: a count ("5", "== 5": the fifth
// hit), a comparison ("> 5", ">= 5", "< 5", "<= 5") or a divisor ("% 5":
// every fifth hit). Empty means none.
func parseHitCondition(text string) (hitTest, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return hitTest{}, nil
	}
	m := hitConditionRe.FindStringSubmatch(text)
	invalid := fmt.Errorf("hit condition %q is not a count like 5, > 5, >= 5, < 5, <= 5 or %% 5", text)
	if m == nil {
		return hitTest{}, invalid
	}
	n, err := strconv.Atoi(m[2])
	if (err == nil && n > math.MaxInt32) || errors.Is(err, strconv.ErrRange) {
		// The VM counts in a JDWP int.
		return hitTest{}, fmt.Errorf("hit condition %q: a count is at most %d", text, math.MaxInt32)
	}
	if err != nil || n == 0 {
		return hitTest{}, invalid
	}
	op := m[1]
	if op == "" || op == "=" {
		op = "=="
	}
	return hitTest{op: op, n: n}, nil
}

func (h hitTest) passes(hits int) bool {
	switch h.op {
	case "==":
		return hits == h.n
	case ">":
		return hits > h.n
	case ">=":
		return hits >= h.n
	case "<":
		return hits < h.n
	case "<=":
		return hits <= h.n
	case "%":
		return hits%h.n == 0
	}
	return true
}

// countedByVM reports whether the VM counts the breakpoint's hits itself, with
// a Count modifier: it then reports the n-th hit only, and nothing has to be
// evaluated for the ones before. That is "== n" without a condition (the hits
// that count are then the ones where the condition holds, which only the
// adapter knows). The VM counts per location: a breakpoint with code in
// several methods of its line (a lambda and the method around it) counts in
// each.
func (bp *requestedBp) countedByVM() bool {
	return bp.hit.op == "==" && bp.condition == ""
}

// configure takes the condition, hit condition and log message of a
// breakpoint from the client's request. A breakpoint with one that cannot be
// read is not set: invalid says why.
func (bp *requestedBp) configure(b dap.SourceBreakpoint) {
	bp.condition = strings.TrimSpace(b.Condition)
	bp.logMessage = b.LogMessage
	if bp.condition != "" {
		if _, _, err := parseExpression(bp.condition); err != nil {
			bp.invalid = "condition: " + err.Error()
			return
		}
	}
	hit, err := parseHitCondition(b.HitCondition)
	if err != nil {
		bp.invalid = err.Error()
		return
	}
	bp.hit = hit
}

// unverifiedMessage says why a breakpoint is not bound.
func (s *Session) unverifiedMessage(entry *sourceBreakpoints, bp *requestedBp) string {
	switch {
	case bp.bound:
		return ""
	case bp.invalid != "":
		return bp.invalid
	case s.client == nil:
		return "the program is not running under the debugger"
	case entry.library != nil && entry.library.err != nil:
		return entry.library.err.Error()
	case entry.library != nil && len(entry.library.lines) == 0:
		return "which code the lines of this decompiled text show is not known"
	case len(entry.boundTo) == 0:
		return "the class of this line is not loaded yet"
	}
	return "no executable code on this line in the classes loaded so far"
}

func (s *Session) dapBreakpoint(entry *sourceBreakpoints, bp *requestedBp) dap.Breakpoint {
	return dap.Breakpoint{ID: bp.id, Verified: bp.bound, Line: s.clientLine(bp.actual), Message: s.unverifiedMessage(entry, bp)}
}

// console prints a line of the debugger's own into the client's debug console.
func (s *Session) console(text string) {
	s.conn.SendEvent("output", dap.OutputEventBody{Category: "console", Output: text + "\n"})
}

// topFrame is the frame an event's thread is stopped in.
func (s *Session) topFrame(thread uint64) (frameHandle, error) {
	frames, err := jdwp.ThreadFrames(s.client, thread, 0, 1)
	if err != nil {
		return frameHandle{}, err
	}
	if len(frames) != 1 {
		return frameHandle{}, errors.New("the thread has no frame")
	}
	return frameHandle{threadID: thread, frameID: frames[0].FrameID, location: frames[0].Location, gen: s.frameGen[thread]}, nil
}

// hitStops reports whether a breakpoint event stops: whether a breakpoint of
// the client that it is a hit of does (breakpointStops). That is the one of
// its request, or when the client set the file's breakpoints again since the
// VM reported the hit (the event waited for a stop to end), the ones at its
// location now; none when the client removed them. One whose hit count the VM
// counts is not of them, as its new request counts from zero. A breakpoint is
// looked at once in a composite (checked); evaluated is set when the
// condition, hit count or log message of one lets the hit go on.
func (s *Session) hitStops(ev jdwp.Event, checked map[*requestedBp]bool, evaluated *bool) bool {
	var bps []*requestedBp
	if bp := s.bpByRequest[ev.RequestID]; bp != nil {
		bps = []*requestedBp{bp}
	} else {
		for id, loc := range s.bpLocations {
			bp := s.bpByRequest[id]
			at := loc.ClassID == ev.Location.ClassID && loc.MethodID == ev.Location.MethodID && loc.Index == ev.Location.Index
			if at && !bp.countedByVM() && !slices.Contains(bps, bp) {
				bps = append(bps, bp)
			}
		}
		slices.SortFunc(bps, func(a, b *requestedBp) int { return cmp.Compare(a.id, b.id) })
	}
	for _, bp := range bps {
		if checked[bp] {
			continue
		}
		checked[bp] = true
		// The condition may call methods, which only a thread that an event
		// suspended can.
		s.eventThreads[ev.Thread] = true
		if s.breakpointStops(bp, ev.Thread) {
			return true
		}
		delete(s.eventThreads, ev.Thread)
		*evaluated = true
	}
	return false
}

// breakpointStops decides what a hit of the breakpoint on the thread does. It
// stops when the condition holds and the hit count is reached, unless it is a
// logpoint, which prints its message then and goes on. A condition that
// cannot be evaluated stops, and says why in the console: a breakpoint that
// silently never stops would be worse.
func (s *Session) breakpointStops(bp *requestedBp, thread uint64) bool {
	counts := bp.hit.op != "" && !bp.countedByVM()
	if bp.condition == "" && bp.logMessage == "" && !counts {
		return true
	}
	frame, err := s.topFrame(thread)
	if err != nil {
		return true
	}
	if bp.condition != "" {
		holds, err := s.evaluateCondition(frame, bp.condition)
		if err != nil {
			s.console(fmt.Sprintf("breakpoint condition %q at line %d: %v", bp.condition, bp.actual, err))
			return true
		}
		if !holds {
			return false
		}
	}
	if counts {
		if bp.hits++; !bp.hit.passes(bp.hits) {
			return false
		}
	}
	if bp.logMessage != "" {
		s.console(s.interpolate(frame, bp.logMessage))
		return false
	}
	return true
}

func (s *Session) evaluateCondition(frame frameHandle, condition string) (bool, error) {
	node, source, err := parseExpression(condition)
	if err != nil {
		return false, err
	}
	e := &evaluator{s: s, frame: frame, source: source}
	return e.truth(node)
}

// logSegment is a piece of a log message: text, or an expression to evaluate.
type logSegment struct {
	text       string
	expression bool
}

// logSegments splits a log message at its {expressions}. Braces nest, so an
// expression can hold an array initializer or a lambda's block, and a brace
// in one of its string or char literals does not count. A brace that is never
// closed, and empty braces, are text; so is a brace after a backslash, and two
// backslashes are one.
func logSegments(message string) []logSegment {
	var out []logSegment
	var text strings.Builder
	for i := 0; i < len(message); i++ {
		switch c := message[i]; {
		case c == '\\' && i+1 < len(message) && strings.IndexByte(`{}\`, message[i+1]) >= 0:
			i++
			text.WriteByte(message[i])
			continue
		case c != '{':
			text.WriteByte(c)
			continue
		}
		switch end := closingBrace(message, i); {
		case end < 0:
			text.WriteString(message[i:])
			i = len(message)
		case strings.TrimSpace(message[i+1:end]) == "":
			text.WriteString(message[i : end+1])
			i = end
		default:
			if text.Len() > 0 {
				out = append(out, logSegment{text: text.String()})
				text.Reset()
			}
			out = append(out, logSegment{text: message[i+1 : end], expression: true})
			i = end
		}
	}
	if text.Len() > 0 {
		out = append(out, logSegment{text: text.String()})
	}
	return out
}

// closingBrace is the index of the brace that closes the one at open, -1 when
// none does. Braces in string and char literals do not count.
func closingBrace(message string, open int) int {
	depth := 0
	for i := open; i < len(message); i++ {
		switch message[i] {
		case '"', '\'':
			quote := message[i]
			for i++; i < len(message) && message[i] != quote; i++ {
				if message[i] == '\\' {
					i++
				}
			}
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

// interpolate is a logpoint's message with each {expression} replaced by its
// value in the frame, as string concatenation would show it. One that cannot
// be evaluated stays, with the reason.
func (s *Session) interpolate(frame frameHandle, message string) string {
	var out strings.Builder
	for _, segment := range logSegments(message) {
		if !segment.expression {
			out.WriteString(segment.text)
			continue
		}
		value, err := s.evaluateText(frame, segment.text)
		if err != nil {
			value = fmt.Sprintf("{%s: %v}", segment.text, err)
		}
		out.WriteString(value)
	}
	return out.String()
}

// evaluateText evaluates an expression to the text a log message shows: a
// string without quotes, an array by its summary, any other object by its
// toString().
func (s *Session) evaluateText(frame frameHandle, expression string) (string, error) {
	node, source, err := parseExpression(expression)
	if err != nil {
		return "", err
	}
	e := &evaluator{s: s, frame: frame, source: source}
	o, err := e.value(node)
	if err != nil {
		return "", err
	}
	if o.v.Tag == jdwp.TagArray || o.v.Tag == jdwp.TagVoid {
		return s.renderValue(o.v), nil
	}
	return e.text(o)
}

// --- Exception breakpoints ----------------------------------------------------

// exceptionFilters are the exception breakpoints a client can switch on.
var exceptionFilters = []dap.ExceptionBreakpointsFilter{
	{Filter: "caught", Label: "Caught Exceptions", Description: "Stop when an exception is thrown that the program catches. Exceptions the JDK throws and catches itself are passed over."},
	{Filter: "uncaught", Label: "Uncaught Exceptions", Description: "Stop when an exception is thrown that nothing catches.", Default: true},
}

// exceptionStop is the exception a thread is stopped at.
type exceptionStop struct {
	objectID uint64
	uncaught bool
}

func (s *Session) onSetExceptionBreakpoints(raw json.RawMessage) (any, error) {
	var args dap.SetExceptionBreakpointsArguments
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.breakOnCaught, s.breakOnUncaught = false, false
	for _, f := range args.Filters {
		switch f {
		case "caught":
			s.breakOnCaught = true
		case "uncaught":
			s.breakOnUncaught = true
		}
	}
	if s.client != nil {
		s.armExceptions()
	}
	return struct{}{}, nil
}

// armExceptions replaces the VM's exception request by one for the filters
// the client chose. Caller holds s.mu.
func (s *Session) armExceptions() {
	if s.hasExceptionRequest {
		_ = jdwp.EventRequestClear(s.client, jdwp.EKException, s.exceptionRequestID)
		s.hasExceptionRequest = false
	}
	if !s.breakOnCaught && !s.breakOnUncaught {
		return
	}
	id, err := jdwp.EventRequestSet(s.client, jdwp.EKException, jdwp.SuspendAll,
		[]jdwp.Modifier{{Kind: jdwp.ModExceptionOnly, Caught: s.breakOnCaught, Uncaught: s.breakOnUncaught}})
	if err == nil {
		s.exceptionRequestID, s.hasExceptionRequest = id, true
	}
}

// matchesClassPattern matches a class name against a JDWP class pattern: a
// name, or one with a leading or trailing "*".
func matchesClassPattern(pattern, name string) bool {
	switch {
	case strings.HasPrefix(pattern, "*"):
		return strings.HasSuffix(name, pattern[1:])
	case strings.HasSuffix(pattern, "*"):
		return strings.HasPrefix(name, pattern[:len(pattern)-1])
	}
	return pattern == name
}

// inFilteredClass reports whether a location is in a class of
// dapOptions.stepFilters (the JDK's by default). An exception that such a
// class throws and one catches is passed over: the JDK throws and catches
// exceptions among its own classes all the time (class loading, parsing), and
// a stop at each would bury the ones of the program, which is also one that
// the program throws and the JDK catches (a task's, kept by an executor).
func (s *Session) inFilteredClass(loc jdwp.Location) bool {
	name := SignatureToType(s.classSignature(loc.ClassID))
	for _, pattern := range s.cfg.DapOptions.StepFilters {
		if matchesClassPattern(pattern, name) {
			return true
		}
	}
	return false
}

func (s *Session) onExceptionInfo(raw json.RawMessage) (any, error) {
	var args dap.ThreadArgument
	_ = json.Unmarshal(raw, &args)
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threadJdwp[args.ThreadID]
	stop, ok := s.exceptions[thread]
	if !ok || s.client == nil {
		return nil, fmt.Errorf("thread %d is not stopped at an exception", args.ThreadID)
	}
	typeName, message := s.throwableParts(stop.objectID)
	breakMode := "always"
	if stop.uncaught {
		breakMode = "unhandled"
	}
	return dap.ExceptionInfoResponseBody{
		ExceptionID: typeName,
		Description: message,
		BreakMode:   breakMode,
		Details: &dap.ExceptionDetails{
			Message:      message,
			TypeName:     typeName[strings.LastIndexAny(typeName, ".$")+1:],
			FullTypeName: typeName,
			StackTrace:   s.throwableText(stop.objectID) + "\n" + s.stackText(thread),
		},
	}, nil
}

// stackText is the stack of a thread in the form of a Java stack trace. For a
// thread stopped at an exception event it is the trace of that exception: the
// event comes where the exception is thrown.
func (s *Session) stackText(thread uint64) string {
	frames, err := jdwp.ThreadFrames(s.client, thread, 0, -1)
	if err != nil {
		return ""
	}
	var out strings.Builder
	for _, f := range frames {
		loc := f.Location
		source := s.sourceFile(loc.ClassID)
		switch line := s.lineForLocation(loc); {
		case source == "":
			source = "Unknown Source"
		case line > 0:
			source = fmt.Sprintf("%s:%d", source, line)
		}
		fmt.Fprintf(&out, "\tat %s.%s(%s)\n", SignatureToType(s.classSignature(loc.ClassID)), s.methodName(loc.ClassID, loc.MethodID), source)
	}
	return out.String()
}
