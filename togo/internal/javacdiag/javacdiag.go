// Package javacdiag turns javac stderr into located diagnostics. A leaf package
// (no compiler/compile imports) so both the compile driver and the
// annotation-processing runner can use it without an import cycle. Port of
// src/compiler/javacDiagnostics.ts.
package javacdiag

import (
	"regexp"
	"slices"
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
	// cappedRe matches the line under a list javac capped (-Xmaxerrs,
	// -Xmaxwarns; 100 each by default).
	cappedRe = regexp.MustCompile(`^only showing the first \d+ (error|warning)s, of (\d+) total`)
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
	diagnostics, leftovers := parse(stderr, nil)
	if len(diagnostics) == 0 && len(leftovers) > 0 {
		diagnostics = append(diagnostics, CompileDiagnostic{Severity: "error", Message: strings.Join(leftovers, " ")})
	}
	return diagnostics
}

// parse splits javac's stderr (CRLF or LF) into the located diagnostics and
// the leftover lines: neither located, nor the source line echoed above a
// caret, nor the caret (also one at column 0), nor indented continuations,
// nor the summary. unlocated, if not nil, may turn a leftover line into a
// diagnostic, which joins the others where javac printed it.
func parse(stderr string, unlocated func(line string) (CompileDiagnostic, bool)) (diagnostics []CompileDiagnostic, leftovers []string) {
	lines := strings.Split(strings.ReplaceAll(stderr, "\r\n", "\n"), "\n")
	echo, caret := -1, -1 // the source and caret lines of the last located diagnostic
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
				echo, caret = i+1, i+2
			}
			diagnostics = append(diagnostics, CompileDiagnostic{Severity: sev, File: m[1], Line: ln, Column: column, Message: m[4]})
		} else if i != echo && i != caret && strings.TrimSpace(line) != "" && !leadingSpace.MatchString(line) && !summaryRe.MatchString(line) {
			if unlocated != nil {
				if d, ok := unlocated(line); ok {
					diagnostics = append(diagnostics, d)
					continue
				}
			}
			leftovers = append(leftovers, line)
		}
	}
	return diagnostics, leftovers
}

// unlocatedLine makes a diagnostic without a file of javac's unlocated
// warnings ("warning: [options] source value 8 is obsolete ...") and of the
// line under a list of errors or warnings it capped ("only showing the first
// 100 warnings, of 153 total; ...", see Counts).
func unlocatedLine(line string) (CompileDiagnostic, bool) {
	if warning, ok := strings.CutPrefix(line, "warning: "); ok {
		return CompileDiagnostic{Severity: "warning", Message: warning}, true
	}
	if m := cappedRe.FindStringSubmatch(line); m != nil {
		return CompileDiagnostic{Severity: m[1], Message: line}, true
	}
	return CompileDiagnostic{}, false
}

// Counts counts the errors and warnings among diagnostics; for a kind whose
// list javac capped, it is the total javac names.
func Counts(diagnostics []CompileDiagnostic) (errors, warnings int) {
	shown := map[string]int{}
	total := map[string]int{}
	for _, d := range diagnostics {
		if m := cappedRe.FindStringSubmatch(d.Message); m != nil && d.File == "" {
			total[m[1]], _ = strconv.Atoi(m[2])
			continue
		}
		shown[d.Severity]++
	}
	count := func(kind string) int {
		if n, ok := total[kind]; ok {
			return n
		}
		return shown[kind]
	}
	return count("error"), count("warning")
}

// ParseJavacFailure parses the stderr of a javac run that failed, which
// always holds an error: javac also fails over warnings alone (-Werror
// prints "error: warnings found and -Werror specified" unlocated). Its
// warnings are those of ParseJavacWarnings. Without a located error the
// leftover lines become one unlocated error, else fallback does; notes and
// the JVM's own lines ("Picked up JAVA_TOOL_OPTIONS: ...", "WARNING: A
// terminally deprecated method ...") are left out.
func ParseJavacFailure(stderr, fallback string) []CompileDiagnostic {
	diagnostics, leftovers := parse(stderr, unlocatedLine)
	if slices.ContainsFunc(diagnostics, func(d CompileDiagnostic) bool { return d.Severity == "error" }) {
		return diagnostics
	}
	var reason []string
	for _, line := range leftovers {
		if !strings.HasPrefix(line, "Note: ") && !strings.HasPrefix(line, "Picked up ") && !strings.HasPrefix(line, "WARNING: ") {
			reason = append(reason, strings.TrimPrefix(line, "error: "))
		}
	}
	message := strings.Join(reason, " ")
	if message == "" {
		message = fallback
	}
	return append(diagnostics, CompileDiagnostic{Severity: "error", Message: message})
}

// ParseJavacWarnings parses the stderr of a javac run that succeeded: its
// warnings, located or not (see unlocatedLine). The other unlocated lines
// are notes then ("Note: Recompile with -Xlint:deprecation for details."),
// and a run javac passed has no errors: a line that only looks like one (a
// processor may write to stderr itself) is dropped too.
func ParseJavacWarnings(stderr string) []CompileDiagnostic {
	diagnostics, _ := parse(stderr, unlocatedLine)
	return slices.DeleteFunc(diagnostics, func(d CompileDiagnostic) bool { return d.Severity != "warning" })
}
