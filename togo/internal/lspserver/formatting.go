package lspserver

// textDocument/formatting and textDocument/rangeFormatting (nikeee/cappu#89):
// the formatter behind `cappu format`, configured by the same formatterOptions.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/nikeee/cappu/internal/build"
	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/format"
	"github.com/nikeee/cappu/internal/lsp"
)

func (s *Server) onFormatting(params json.RawMessage) (any, *lsp.ResponseError) {
	p := decode[lsp.DocumentFormattingParams](params)
	return s.formatEdits(compiler.URI(p.TextDocument.URI), nil), nil
}

func (s *Server) onRangeFormatting(params json.RawMessage) (any, *lsp.ResponseError) {
	p := decode[lsp.DocumentRangeFormattingParams](params)
	return s.formatEdits(compiler.URI(p.TextDocument.URI), &p.Range), nil
}

// formattingRegistrations limit formatting to Java documents when the client
// registers it dynamically: a static capability applies to every document the
// client syncs, cappu.json included, where cappu would compete with the
// client's own JSON formatter.
func formattingRegistrations() []map[string]any {
	javaFiles := map[string]any{"documentSelector": []map[string]any{{"scheme": "file", "language": "java"}}}
	return []map[string]any{
		{"id": "format-java", "method": "textDocument/formatting", "registerOptions": javaFiles},
		{"id": "range-format-java", "method": "textDocument/rangeFormatting", "registerOptions": javaFiles},
	}
}

var (
	errFormatIgnored  = errors.New("formatterOptions.ignore")
	errRangeEntangled = errors.New("the range cannot be formatted apart from the rest of the file")
)

// formatEdits formats an open Java document as `cappu format --write` would and
// returns the changed lines as edits; with within set, only those for its
// lines. A file the formatter refuses (a syntax error, a comment it cannot
// place) gets no edits and a log line, as the CLI skips it with a warning. So
// does a file formatterOptions.ignore excludes: format on save covers every
// file the editor saves, like the project-wide `cappu format` run, which
// leaves it out (silently; `cappu format <file>` would format it), and the log
// line tells why nothing changed. The client's FormattingOptions (tabSize,
// insertSpaces) are not read: the style is the project's.
func (s *Server) formatEdits(uri compiler.URI, within *lsp.Range) any {
	text, ok := s.docs[uri]
	if !ok || !isJavaURI(string(uri)) {
		return nil
	}
	path := string(uriToPath(uri))
	options := format.FormatOptions{Style: "google"}
	if s.config != nil {
		options = format.FormatOptions{Style: s.config.FormatterOptions.Style, ImportOrder: s.config.FormatterOptions.ImportOrder}
	}
	edits, err := []lsp.TextEdit{}, errFormatIgnored
	if s.config == nil || !build.FormatIgnoreMatcher(s.config)(path) {
		edits, err = documentEdits(text, options, path, within)
	}
	if err != nil {
		_ = s.conn.Notify("window/logMessage", map[string]any{
			"type":    3, // Info
			"message": fmt.Sprintf("format: skipped %s (%s)", path, err),
		})
	}
	return edits
}

// documentEdits formats text and returns the edits turning it into the
// formatter's output, one per changed line or run of lines. Every edit starts
// at a line start and ends at one or at the end of text, so none splits a CRLF.
//
// With within set, the whole file is formatted and the edits on its lines are
// kept, grown over neighbouring edits until they stand apart from the rest: a
// formatter move (an import sorted up, an annotation joined onto its
// declaration) is a deletion and an insertion that must travel together, and
// re-indenting part of a text block changes the string. The formatter is the
// judge: the text with only the chosen edits applied, and the text with only
// all the others applied, must both format to the same output as the text
// itself. A move split between the two loses code on one side and repeats it
// on the other (which the formatter accepts for an import, as it drops the
// duplicate). The formatter is not idempotent everywhere (a long trailing
// comment is wrapped, then joined again), so either text may also format to
// the output formatted once more: where it holds that spot already formatted,
// the formatter takes it one step further. No such edits: errRangeEntangled.
func documentEdits(text string, options format.FormatOptions, path string, within *lsp.Range) ([]lsp.TextEdit, error) {
	formatted, err := format.FormatSource(text, options, path)
	if err != nil { // format.ErrUnsupportedSyntax, the only error it returns
		return []lsp.TextEdit{}, err
	}
	lineStarts := compiler.ComputeLineStarts(text)
	old := splitLines(text, lineStarts)
	lines := splitLines(formatted, compiler.ComputeLineStarts(formatted))
	hunks, exact := diffLines(old, lines)
	if within != nil {
		twice, haveTwice := "", false // formatted formatted again, on demand
		keepsCode := func(group []lineHunk) bool {
			got, err := format.FormatSource(applyHunks(old, lines, group), options, path)
			if err != nil {
				return false
			}
			if got != formatted && !haveTwice {
				twice, _ = format.FormatSource(formatted, options, path)
				haveTwice = true
			}
			return got == formatted || got == twice
		}
		standsApart := func(i, j int) bool {
			return keepsCode(hunks[i:j]) && keepsCode(slices.Concat(hunks[:i], hunks[j:]))
		}
		i, j, ok := rangeHunks(hunks, exact, *within, standsApart)
		if !ok {
			return []lsp.TextEdit{}, errRangeEntangled
		}
		hunks = hunks[i:j]
	}
	edits := make([]lsp.TextEdit, len(hunks))
	for i, h := range hunks {
		edits[i] = lsp.TextEdit{
			Range:   lsp.Range{Start: linePos(text, lineStarts, h.a0), End: linePos(text, lineStarts, h.a1)},
			NewText: strings.Join(lines[h.b0:h.b1], ""),
		}
	}
	return edits, nil
}

// rangeHunks picks the hunks range formatting applies, hunks[i:j]: those
// touching r, grown over their neighbours until standsApart accepts them, by
// one hunk on each side in turn, then two, four, ... to bound the formatter
// runs, then shrunk back as far as standsApart still accepts. false: not even
// all hunks together are accepted, or the diff degraded (exact false) to one
// coarse hunk reaching outside the range.
func rangeHunks(hunks []lineHunk, exact bool, r lsp.Range, standsApart func(i, j int) bool) (i, j int, ok bool) {
	i = slices.IndexFunc(hunks, func(h lineHunk) bool { return hunkTouches(h, r) })
	if i < 0 {
		return 0, 0, true
	}
	if first, last := rangeLines(r); !exact && (hunks[i].a0 < first || hunks[i].a1 > last+1) {
		return 0, 0, false
	}
	j = i + 1
	for j < len(hunks) && hunkTouches(hunks[j], r) {
		j++
	}
	touchedI, touchedJ := i, j
	for n := 0; !standsApart(i, j); n++ {
		if i == 0 && j == len(hunks) {
			return 0, 0, false
		}
		step := 1 << (n / 2) // left 1, right 1, left 2, right 2, left 4, ...
		if n%2 == 0 && i > 0 || j == len(hunks) {
			i = max(i-step, 0)
		} else {
			j = min(j+step, len(hunks))
		}
	}
	// The growth overshoots: by up to its last step, and a partner on one side
	// grew the other side too. Binary search each side back, moving only to
	// accepted groups.
	for hi := touchedI; i < hi; {
		if mid := (i + hi + 1) / 2; standsApart(mid, j) {
			i = mid
		} else {
			hi = mid - 1
		}
	}
	for lo := touchedJ; lo < j; {
		if mid := (lo + j) / 2; standsApart(i, mid) {
			j = mid
		} else {
			lo = mid + 1
		}
	}
	return i, j, true
}

// applyHunks is old with only the group's hunks applied.
func applyHunks(old, lines []string, group []lineHunk) string {
	var b strings.Builder
	prev := 0
	for _, h := range group {
		b.WriteString(strings.Join(old[prev:h.a0], ""))
		b.WriteString(strings.Join(lines[h.b0:h.b1], ""))
		prev = h.a1
	}
	b.WriteString(strings.Join(old[prev:], ""))
	return b.String()
}

// splitLines cuts text at lineStarts, each line keeping its terminator.
func splitLines(text string, lineStarts []int) []string {
	lines := make([]string, 0, len(lineStarts))
	for i, start := range lineStarts {
		end := len(text)
		if i+1 < len(lineStarts) {
			end = lineStarts[i+1]
		}
		if start < end { // only the empty tail after a final line break is skipped
			lines = append(lines, text[start:end])
		}
	}
	return lines
}

// linePos is the position of the start of line (one past the last line: the
// end of text). Only the end of an unterminated last line has a non-zero
// column, counted in UTF-16 code units, the protocol's default encoding; a
// client counting code points gets a value at least as large and clamps it
// back to the line end (LSP Position), so the edit fits either way.
func linePos(text string, lineStarts []int, line int) lsp.Position {
	if line < len(lineStarts) {
		return lsp.Position{Line: line}
	}
	last := len(lineStarts) - 1
	return lsp.Position{Line: last, Character: len(utf16.Encode([]rune(text[lineStarts[last]:])))}
}

// hunkTouches reports whether a hunk changes one of the lines r covers. A pure
// insertion belongs to the line it is inserted before.
func hunkTouches(h lineHunk, r lsp.Range) bool {
	first, last := rangeLines(r)
	return h.a0 <= last && max(h.a1, h.a0+1) > first
}

// rangeLines is the first and last line r covers: a range ending at column 0
// does not include that line.
func rangeLines(r lsp.Range) (first, last int) {
	first, last = r.Start.Line, r.End.Line
	if r.End.Character == 0 && last > first {
		last--
	}
	return first, last
}

// lineHunk replaces lines [a0, a1) of the old text with lines [b0, b1) of the new.
type lineHunk struct{ a0, a1, b0, b1 int }

// maxDiffEdits bounds the Myers search (its trace grows with the square of
// the edits): past it, the differing middle becomes one coarse hunk.
const maxDiffEdits = 1000

func diffLines(a, b []string) ([]lineHunk, bool) { return diffLinesWithin(a, b, maxDiffEdits) }

// diffLinesWithin is a line diff after trimming the common head and tail. It
// aligns lines on their trimmed text, so a line the formatter only re-indents
// is a cheap match (then a one-line hunk of its own) instead of a deletion plus
// an insertion: re-indenting a long file stays far below the budget, and a
// range edit in a re-indented block reaches no further than its lines. When
// the alignment needs more than budget inserted or deleted lines it returns
// the whole differing middle as one hunk and false.
func diffLinesWithin(a, b []string, budget int) ([]lineHunk, bool) {
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	endA, endB := len(a), len(b)
	for endA > head && endB > head && a[endA-1] == b[endB-1] {
		endA--
		endB--
	}
	midA, midB := a[head:endA], b[head:endB]
	if len(midA) == 0 && len(midB) == 0 {
		return nil, true
	}
	hunks, ok := myers(midA, midB, budget)
	if !ok {
		return []lineHunk{{head, endA, head, endB}}, false
	}
	for i := range hunks {
		hunks[i].a0 += head
		hunks[i].a1 += head
		hunks[i].b0 += head
		hunks[i].b1 += head
	}
	return hunks, true
}

// myers aligns a and b on their trimmed lines with Myers' O(ND) greedy
// algorithm and returns the hunks, or false when the alignment needs more than
// maxD inserted or deleted lines.
func myers(a, b []string, maxD int) ([]lineHunk, bool) {
	keyA, keyB := make([]string, len(a)), make([]string, len(b))
	for i, line := range a {
		keyA[i] = strings.TrimSpace(line)
	}
	for i, line := range b {
		keyB[i] = strings.TrimSpace(line)
	}
	n, m := len(a), len(b)
	maxD = min(maxD, n+m)
	off := maxD + 1
	v := make([]int, 2*maxD+3) // v[off+k]: furthest x on diagonal k = x-y
	var trace [][]int          // trace[d][d+k]: v[off+k] after round d
	for d := 0; d <= maxD; d++ {
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = v[off+k+1] // down: insert b[y]
			} else {
				x = v[off+k-1] + 1 // right: delete a[x]
			}
			y := x - k
			for x < n && y < m && keyA[x] == keyB[y] {
				x++
				y++
			}
			v[off+k] = x
			if x >= n && y >= m {
				return backtrack(a, b, trace, d), true
			}
		}
		trace = append(trace, slices.Clone(v[off-d:off+d+1]))
	}
	return nil, false
}

// backtrack walks the trace of a d-edit alignment back from the end. Each
// inserted or deleted line, and each aligned pair whose lines still differ
// (in indentation), is a change. Insertions and deletions with no unchanged
// line between them merge into one hunk; a re-indented line stays a hunk of
// its own, next to its neighbours (LSP allows edits that touch: an insertion
// before a replacement at the same position, or one ending where the next
// starts).
func backtrack(a, b []string, trace [][]int, d int) []lineHunk {
	var hunks []lineHunk // built back to front
	alone := false       // the last hunk is a re-indented line
	change := func(x0, x1, y0, y1 int, reindent bool) {
		if last := len(hunks) - 1; last >= 0 && !reindent && !alone && hunks[last].a0 == x1 && hunks[last].b0 == y1 {
			hunks[last].a0, hunks[last].b0 = x0, y0
		} else {
			hunks = append(hunks, lineHunk{x0, x1, y0, y1})
		}
		alone = reindent
	}
	x, y := len(a), len(b)
	for ; d >= 0; d-- {
		prevX, prevY := 0, 0 // round 0 starts at the origin
		if d > 0 {
			prev := func(k int) int { return trace[d-1][d-1+k] }
			k := x - y
			prevK := k - 1
			if k == -d || (k != d && prev(k-1) < prev(k+1)) {
				prevK = k + 1
			}
			prevX = prev(prevK)
			prevY = prevX - prevK
		}
		for x > prevX && y > prevY { // the aligned run after the edit
			x--
			y--
			if a[x] != b[y] {
				change(x, x+1, y, y+1, true)
			}
		}
		if d > 0 {
			change(prevX, x, prevY, y, false)
			x, y = prevX, prevY
		}
	}
	slices.Reverse(hunks)
	return hunks
}
