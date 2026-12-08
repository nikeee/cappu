// Package javacdiag turns javac stderr into located diagnostics. A leaf package
// (no compiler/compile imports) so both the compile driver and the
// annotation-processing runner can use it without an import cycle. Port of
// src/compiler/javacDiagnostics.ts.
package javacdiag

import (
	"regexp"
	"strconv"
	"strings"
)

// CompileDiagnostic is a source diagnostic located for display (1-based
// line/column). javac's column counts Java chars (UTF-16 code units), cappu's
// own compiler's code points; the two differ only past the Basic Multilingual
// Plane. 0 when unknown.
type CompileDiagnostic struct {
	Severity string // "error" | "warning"
	File     string
	Line     int
	Column   int
	Code     int
	Message  string
}

var (
	locatedRe    = regexp.MustCompile(`^(.+?):(\d+): (error|warning): (.*)$`)
	leadingSpace = regexp.MustCompile(`^\s`)
	summaryRe    = regexp.MustCompile(`^\d+ (error|warning)s?$`)
	caretRe      = regexp.MustCompile(`^[ \t]*\^\r?$`)
)

// ParseJavacDiagnostics parses javac's stderr: located `file:line: error|warning:
// msg` lines map 1:1; indented continuations and the `N errors` summary are
// dropped. If nothing located parses but something was printed, that collapses
// into one unlocated error. The column comes from the caret line javac prints
// under the source line, which follows the message's first line: javac writes a
// tab there for every tab before the caret in the source line and a space for
// every other char, so the caret's index is the column in Java chars, whatever
// the console did to the source line's own characters.
func ParseJavacDiagnostics(stderr string) []CompileDiagnostic {
	var diagnostics []CompileDiagnostic
	var leftovers []string
	lines := strings.Split(stderr, "\n")
	for i, line := range lines {
		if m := locatedRe.FindStringSubmatch(line); m != nil {
			sev := "error"
			if m[3] == "warning" {
				sev = "warning"
			}
			ln, _ := strconv.Atoi(m[2])
			column := 0
			if i+2 < len(lines) && caretRe.MatchString(lines[i+2]) {
				column = strings.IndexByte(lines[i+2], '^') + 1
			}
			diagnostics = append(diagnostics, CompileDiagnostic{Severity: sev, File: m[1], Line: ln, Column: column, Message: m[4]})
		} else if strings.TrimSpace(line) != "" && !leadingSpace.MatchString(line) && !summaryRe.MatchString(line) {
			leftovers = append(leftovers, line)
		}
	}
	if len(diagnostics) == 0 && len(leftovers) > 0 {
		diagnostics = append(diagnostics, CompileDiagnostic{Severity: "error", Message: strings.Join(leftovers, " ")})
	}
	return diagnostics
}

// ParseJavacWarnings parses the stderr of a javac run that succeeded: its
// located diagnostics, the warnings. The unlocated lines ParseJavacDiagnostics
// turns into an error for a failed run are notes here ("Note: Recompile with
// -Xlint:deprecation for details.").
func ParseJavacWarnings(stderr string) []CompileDiagnostic {
	var warnings []CompileDiagnostic
	for _, d := range ParseJavacDiagnostics(stderr) {
		if d.File != "" {
			warnings = append(warnings, d)
		}
	}
	return warnings
}
