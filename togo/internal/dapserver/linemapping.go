package dapserver

// Map a source line to JDWP code locations across the methods of the classes
// compiled from a file. A line can hold code of several methods (a lambda
// body, a one-line class), so a breakpoint binds once per method, at the lowest
// code index reporting the line. If the exact line has no entry anywhere, the
// breakpoint moves to the next executable line of the method the line is
// written in (Session.movedTarget picks that method). Began as a port of
// src/services/dap/lineMapping.ts, which resolved against one class only.

import "github.com/nikeee/cappu/internal/jdwp"

type MethodLines struct {
	MethodID uint64
	Name     string // the JVM method name: "main", "<init>", "lambda$main$0"
	Lines    []jdwp.LineTableEntry
}

type ResolvedLocation struct {
	MethodID uint64
	Index    uint64
	Line     int32
}

// LocationsOnLine is one location per method that has code on line: its lowest
// code index reporting the line.
func LocationsOnLine(methods []MethodLines, line int32) []ResolvedLocation {
	var out []ResolvedLocation
	for _, m := range methods {
		has := false
		var index uint64
		for _, e := range m.Lines {
			if e.LineNumber == line && (!has || e.LineCodeIndex < index) {
				index, has = e.LineCodeIndex, true
			}
		}
		if has {
			out = append(out, ResolvedLocation{MethodID: m.MethodID, Index: index, Line: line})
		}
	}
	return out
}

// lineSpan is the number of lines between a method's first and last line with
// code; -1 for a method without a line table.
func lineSpan(m MethodLines) int32 {
	if len(m.Lines) == 0 {
		return -1
	}
	low, high := m.Lines[0].LineNumber, m.Lines[0].LineNumber
	for _, e := range m.Lines {
		low, high = min(low, e.LineNumber), max(high, e.LineNumber)
	}
	return high - low
}

// NextLine is the lowest line after requestedLine that has code and for which
// sameMethod reports that it is written in the method requestedLine is in. ok
// is false when there is none.
func NextLine(methods []MethodLines, requestedLine int32, sameMethod func(line int32) bool) (next int32, ok bool) {
	for _, m := range methods {
		for _, e := range m.Lines {
			if e.LineNumber > requestedLine && (!ok || e.LineNumber < next) && sameMethod(e.LineNumber) {
				next, ok = e.LineNumber, true
			}
		}
	}
	return next, ok
}
