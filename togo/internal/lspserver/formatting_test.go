package lspserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/format"
	"github.com/nikeee/cappu/internal/lsp"
)

// textDocument/formatting and textDocument/rangeFormatting (nikeee/cappu#89).

func formattingParams(uri string) map[string]any {
	return map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"options":      map[string]any{"tabSize": 8, "insertSpaces": false},
	}
}

func rangeFormattingParams(uri string, r lsp.Range) map[string]any {
	p := formattingParams(uri)
	p["range"] = r
	return p
}

func decodeEdits(t *testing.T, raw json.RawMessage) []lsp.TextEdit {
	t.Helper()
	var edits []lsp.TextEdit
	if err := json.Unmarshal(raw, &edits); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return edits
}

// applyEdits applies edits the way a client does: all positions refer to the
// original text, edits must not overlap, and inserts at one position come
// before a replacement starting there, in array order (LSP TextEdit). With
// utf16Columns (the protocol's default encoding) a character must land exactly
// on a character boundary of its line; otherwise it counts code points, and a
// character past the line end is clamped to the line end (LSP Position: "it
// defaults back to the line length").
func applyEdits(t *testing.T, text string, edits []lsp.TextEdit, utf16Columns bool) string {
	t.Helper()
	lineStarts := compiler.ComputeLineStarts(text)
	offset := func(p lsp.Position) int {
		if p.Line >= len(lineStarts) {
			return len(text)
		}
		b, units := lineStarts[p.Line], 0
		for units < p.Character && b < len(text) && text[b] != '\r' && text[b] != '\n' {
			r, size := utf8.DecodeRuneInString(text[b:])
			if utf16Columns {
				units += utf16.RuneLen(r)
			} else {
				units++
			}
			b += size
		}
		if utf16Columns && units != p.Character {
			t.Fatalf("position %+v is past its line end or inside a surrogate pair of %q", p, text)
		}
		return b
	}
	type span struct {
		start, end int
		edit       lsp.TextEdit
	}
	spans := make([]span, len(edits))
	for i, e := range edits {
		spans[i] = span{offset(e.Range.Start), offset(e.Range.End), e}
		if spans[i].start > spans[i].end {
			t.Fatalf("edit %+v: start after end", e)
		}
	}
	slices.SortStableFunc(spans, func(a, b span) int { return a.start - b.start })
	var out strings.Builder
	prev := 0
	for i, s := range spans {
		if s.start < prev {
			t.Fatalf("edits overlap: %+v and %+v", spans[i-1].edit, s.edit)
		}
		out.WriteString(text[prev:s.start])
		out.WriteString(s.edit.NewText)
		prev = s.end
	}
	out.WriteString(text[prev:])
	return out.String()
}

func formatted(t *testing.T, src string, options format.FormatOptions) string {
	t.Helper()
	out, err := format.FormatSource(src, options, "")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestServerAdvertisesFormatting(t *testing.T) {
	c := startTestServer(t)
	var res struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := json.Unmarshal(c.request(t, "initialize", lsp.InitializeParams{}), &res); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"documentFormattingProvider", "documentRangeFormattingProvider"} {
		if res.Capabilities[key] != true {
			t.Errorf("capability %s = %v, want true", key, res.Capabilities[key])
		}
	}
}

func TestServerDocumentFormattingMatchesCappuFormat(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\nint x;\n  void m() {}\n}\n"
	openDoc(t, c, "file:///C.java", src)
	edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///C.java")))
	if got, want := applyEdits(t, src, edits, true), formatted(t, src, format.FormatOptions{}); got != want {
		t.Errorf("formatted document = %q, want %q", got, want)
	}
	// Only the changed line is replaced (its indent), and the blank line gjf
	// puts between members is inserted; the untouched lines get no edit.
	want := []lsp.TextEdit{
		{Range: lsp.Range{Start: lsp.Position{Line: 1}, End: lsp.Position{Line: 2}}, NewText: "  int x;\n"},
		{Range: lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2}}, NewText: "\n"},
	}
	if !slices.Equal(edits, want) {
		t.Errorf("edits = %+v, want %+v", edits, want)
	}
}

func TestServerDocumentFormattingAlreadyFormatted(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\n  int x;\n}\n"
	openDoc(t, c, "file:///C.java", src)
	raw := c.request(t, "textDocument/formatting", formattingParams("file:///C.java"))
	if edits := decodeEdits(t, raw); len(edits) != 0 {
		t.Errorf("edits on a formatted file = %+v, want none", edits)
	}
}

// `cappu format` skips a file it cannot format without losing information
// (a syntax error) and leaves it untouched; the server returns no edits.
func TestServerDocumentFormattingSyntaxErrorLeavesFileAlone(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\nint x;\n  void m( {}\n}\n"
	openDoc(t, c, "file:///C.java", src)
	raw := c.request(t, "textDocument/formatting", formattingParams("file:///C.java"))
	if edits := decodeEdits(t, raw); len(edits) != 0 {
		t.Errorf("edits on a file with a syntax error = %+v, want none", edits)
	}
	raw = c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", lsp.Range{End: lsp.Position{Line: 4}}))
	if edits := decodeEdits(t, raw); len(edits) != 0 {
		t.Errorf("range edits on a file with a syntax error = %+v, want none", edits)
	}
}

// A CRLF (or CR) file keeps its line separator (gjf's guessLineSeparator), and
// every edit boundary sits at a line start, never between the \r and the \n.
func TestServerDocumentFormattingCRLF(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	for _, sep := range []string{"\r\n", "\r"} {
		src := strings.ReplaceAll("class C {\nint x;\n  void m() {}\n}\n", "\n", sep)
		openDoc(t, c, "file:///C.java", src)
		edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///C.java")))
		want := formatted(t, src, format.FormatOptions{})
		if !strings.Contains(want, sep+"  int x;"+sep) {
			t.Fatalf("formatter output %q lost the %q separator", want, sep)
		}
		if got := applyEdits(t, src, edits, true); got != want {
			t.Errorf("formatted document = %q, want %q", got, want)
		}
		for _, e := range edits {
			if e.Range.Start.Character != 0 || e.Range.End.Character != 0 {
				t.Errorf("edit %+v does not start and end at a line start", e)
			}
		}
		// Range formatting: the edit of line 1 alone (the blank line inserted
		// before line 2 belongs to line 2).
		r := lsp.Range{Start: lsp.Position{Line: 1}, End: lsp.Position{Line: 1, Character: 3}}
		edits = decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", r)))
		if got, want := applyEdits(t, src, edits, true), strings.ReplaceAll("class C {\n  int x;\n  void m() {}\n}\n", "\n", sep); got != want {
			t.Errorf("range-formatted document = %q, want %q", got, want)
		}
	}
}

// The last line of a file without a final line break is formatted (it gains
// the break) by a range on it too.
func TestServerRangeFormattingUnterminatedLastLine(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\n  int x;\n}"
	openDoc(t, c, "file:///C.java", src)
	r := lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2, Character: 1}}
	edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", r)))
	if got, want := applyEdits(t, src, edits, true), formatted(t, src, format.FormatOptions{}); got != want {
		t.Errorf("range-formatted document = %q, want %q", got, want)
	}
}

// An empty document formats like `cappu format` formats an empty file.
func TestServerDocumentFormattingEmptyDocument(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	openDoc(t, c, "file:///C.java", "")
	edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///C.java")))
	if got, want := applyEdits(t, "", edits, true), formatted(t, "", format.FormatOptions{}); got != want {
		t.Errorf("formatted empty document = %q, want %q", got, want)
	}
}

// The end of an unterminated last line is the one edit position with a
// non-zero column. It counts UTF-16 code units, so a client using the protocol's
// default encoding lands exactly on the end, and one counting code points clamps
// the larger value back to the line end: both get the formatted text.
func TestServerDocumentFormattingSupplementaryCharacterAtEOF(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C { String s = \"é😀\"; }" // 28 code points, 29 UTF-16 code units
	openDoc(t, c, "file:///C.java", src)
	edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///C.java")))
	if len(edits) != 1 || edits[0].Range != (lsp.Range{End: lsp.Position{Character: 29}}) {
		t.Fatalf("edits = %+v, want one edit from 0:0 to 0:29", edits)
	}
	want := formatted(t, src, format.FormatOptions{})
	if got := applyEdits(t, src, edits, true); got != want {
		t.Errorf("UTF-16 client: formatted document = %q, want %q", got, want)
	}
	if got := applyEdits(t, src, edits, false); got != want {
		t.Errorf("code-point client: formatted document = %q, want %q", got, want)
	}
}

func TestServerFormattingUnknownOrNonJavaDocument(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	openDoc(t, c, "file:///cappu.json", "{\n\"version\":\"1.0.0\"}\n")
	for _, uri := range []string{"file:///cappu.json", "file:///NotOpen.java"} {
		raw := c.request(t, "textDocument/formatting", formattingParams(uri))
		if edits := decodeEdits(t, raw); len(edits) != 0 {
			t.Errorf("%s: edits = %+v, want none", uri, edits)
		}
	}
}

// formatterOptions from cappu.json: the style (aosp is 4-space), the import
// order and the ignore globs `cappu format` honours.
func TestServerDocumentFormattingHonoursFormatterOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cappu.json")
	body := `{"formatterOptions":{"style":"aosp","importOrder":["org.*","","*"],"ignore":["src/gen/**"]}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	c := startTestServerWith(t, cfg)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\nint x;\n}\n"

	main := string(pathToURI(FsPath(filepath.Join(dir, "src", "main", "java", "C.java"))))
	openDoc(t, c, main, src)
	edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams(main)))
	if got, want := applyEdits(t, src, edits, true), "class C {\n    int x;\n}\n"; got != want {
		t.Errorf("aosp formatting = %q, want %q", got, want)
	}

	imports := "import java.util.List;\nimport org.x.A;\n\nclass D {\n    List<A> a;\n}\n"
	other := string(pathToURI(FsPath(filepath.Join(dir, "src", "main", "java", "D.java"))))
	openDoc(t, c, other, imports)
	edits = decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams(other)))
	want := "import org.x.A;\n\nimport java.util.List;\n\nclass D {\n    List<A> a;\n}\n"
	if got := applyEdits(t, imports, edits, true); got != want {
		t.Errorf("importOrder formatting = %q, want %q", got, want)
	}

	genPath := filepath.Join(dir, "src", "gen", "C.java")
	generated := string(pathToURI(FsPath(genPath)))
	openDoc(t, c, generated, src)
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "textDocument/formatting", "params": formattingParams(generated)})
	var msg struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(c.awaitNotification(t, "window/logMessage"), &msg); err != nil {
		t.Fatal(err)
	}
	if want := "format: skipped " + genPath + " (formatterOptions.ignore)"; msg.Message != want {
		t.Errorf("log message = %q, want %q", msg.Message, want)
	}
	for res := range c.incoming {
		if res.idEquals(99) {
			if edits := decodeEdits(t, res.Result); len(edits) != 0 {
				t.Errorf("edits for a file formatterOptions.ignore excludes = %+v, want none", edits)
			}
			break
		}
	}
	r := lsp.Range{End: lsp.Position{Line: 3}}
	if edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams(generated, r))); len(edits) != 0 {
		t.Errorf("range edits for a file formatterOptions.ignore excludes = %+v, want none", edits)
	}
}

// Range formatting formats the whole file and keeps only the edits on the
// selected lines.
func TestServerRangeFormattingKeepsOnlyEditsInRange(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class A {\n  void a() {\n  int x = 1;\n  }\n\n  void b() {\n    int y = 2;\n  }\n\n  void c() {\n  int z = 3;\n  }\n}\n"
	openDoc(t, c, "file:///A.java", src)
	lineOf := func(needle string) int { return posOf(src, needle).Line }

	// The selection covers c() only.
	r := lsp.Range{Start: lsp.Position{Line: lineOf("void c()")}, End: lsp.Position{Line: lineOf("int z"), Character: 5}}
	edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r)))
	want := strings.Replace(src, "  int z = 3;", "    int z = 3;", 1)
	if got := applyEdits(t, src, edits, true); got != want {
		t.Errorf("range-formatted document = %q, want %q", got, want)
	}

	// A selection ending at column 0 of a line does not include that line: the
	// lines of a() up to (not including) `int x` change nothing.
	r = lsp.Range{Start: lsp.Position{Line: 0}, End: lsp.Position{Line: lineOf("int x")}}
	raw := c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r))
	if edits := decodeEdits(t, raw); len(edits) != 0 {
		t.Errorf("edits for a range without unformatted lines = %+v, want none", edits)
	}

	// The whole document as the range is the same as document formatting.
	r = lsp.Range{End: lsp.Position{Line: len(strings.Split(src, "\n"))}}
	edits = decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r)))
	if got, want := applyEdits(t, src, edits, true), formatted(t, src, format.FormatOptions{}); got != want {
		t.Errorf("whole-range formatting = %q, want %q", got, want)
	}
}

// A re-indented line is an edit of its own, so formatting one line of a block
// that is all mis-indented changes that line only.
func TestServerRangeFormattingReindentsOnlyTheRange(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class A {\nvoid a() {\nint x = 1;\nint y = 2;\nint z = 3;\n}\n}\n"
	openDoc(t, c, "file:///A.java", src)
	r := lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2, Character: 3}}
	edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r)))
	want := []lsp.TextEdit{{Range: lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 3}}, NewText: "    int x = 1;\n"}}
	if !slices.Equal(edits, want) {
		t.Errorf("edits = %+v, want %+v", edits, want)
	}
}

// The formatter moves code: it sorts an import up, it joins an annotation onto
// the declaration below a blank line. The diff sees a deletion here and an
// insertion there; range formatting either line applies both, never the
// deletion alone.
func TestServerRangeFormattingKeepsMovedCode(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	for _, tc := range []struct {
		src   string
		lines []int
		want  string
	}{
		{
			src:   "import java.util.List;\nimport java.util.ArrayList;\n\nclass C {\n  List<String> a = new ArrayList<>();\n}\n",
			lines: []int{0, 2},
			want:  "import java.util.ArrayList;\nimport java.util.List;\n\nclass C {\n  List<String> a = new ArrayList<>();\n}\n",
		},
		{
			src:   "class T {\n  /** A. */\n\n  @Deprecated\n  int d;\n\n  /** B. */\n\n  void m() {}\n}\n",
			lines: []int{2, 3, 4, 5},
			want:  "class T {\n  /** A. */\n  @Deprecated int d;\n\n  /** B. */\n\n  void m() {}\n}\n",
		},
	} {
		openDoc(t, c, "file:///C.java", tc.src)
		for _, line := range tc.lines {
			r := lsp.Range{Start: lsp.Position{Line: line}, End: lsp.Position{Line: line, Character: 3}}
			edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", r)))
			if got := applyEdits(t, tc.src, edits, true); got != tc.want {
				t.Errorf("range formatting line %d of %q = %q, want %q", line, tc.src, got, tc.want)
			}
		}
	}
}

// The formatter is not idempotent everywhere: a field with a long trailing
// comment is wrapped the first time and joined again the second. That spot
// does not keep range formatting off the rest of the file, and the edits of a
// range stay on it when the hunk the formatter moves is elsewhere.
func TestServerRangeFormattingNextToUnstableSpot(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\n  int x; // trailing comment that is very long very long very long very long very long very long very long\n\n  void m() {\n  int y = 1;\n  }\n}\n"
	once := formatted(t, src, format.FormatOptions{})
	if formatted(t, once, format.FormatOptions{}) == once {
		t.Fatal("the formatter became idempotent on this input: pick another unstable spot")
	}
	openDoc(t, c, "file:///C.java", src)
	r := lsp.Range{Start: lsp.Position{Line: 4}, End: lsp.Position{Line: 4, Character: 3}}
	edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", r)))
	want := []lsp.TextEdit{{Range: lsp.Range{Start: lsp.Position{Line: 4}, End: lsp.Position{Line: 5}}, NewText: "    int y = 1;\n"}}
	if !slices.Equal(edits, want) {
		t.Errorf("edits = %+v, want %+v", edits, want)
	}
	// The unstable line itself, and the whole document as the range, get what
	// document formatting gives there.
	for _, r := range []lsp.Range{
		{Start: lsp.Position{Line: 1}, End: lsp.Position{Line: 1, Character: 3}},
		{End: lsp.Position{Line: 7}},
	} {
		edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", r)))
		got := applyEdits(t, src, edits, true)
		if r.End.Line == 7 && got != once {
			t.Errorf("whole-document range formatting = %q, want %q", got, once)
		}
		if !strings.Contains(got, strings.SplitAfter(once, "\n")[1]) {
			t.Errorf("range %+v: %q lacks the formatted line 1 of %q", r, got, once)
		}
	}
}

// Growing over neighbours does not keep what it did not need: a mis-indented
// line before the moved import stays out of the import's edits.
func TestServerRangeFormattingShrinksBack(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := " package p;\n\nimport java.util.List;\nimport java.util.ArrayList;\n\nclass C {\n  List<String> a = new ArrayList<>();\n}\n"
	openDoc(t, c, "file:///C.java", src)
	r := lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2, Character: 3}}
	edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///C.java", r)))
	want := " package p;\n\nimport java.util.ArrayList;\nimport java.util.List;\n\nclass C {\n  List<String> a = new ArrayList<>();\n}\n"
	if got := applyEdits(t, src, edits, true); got != want {
		t.Errorf("range-formatted document = %q, want %q", got, want)
	}
}

// rangeHunks grows the touched hunks over their neighbours, alternating sides
// with doubling steps, until standsApart accepts the group, then shrinks each
// side back as far as standsApart still accepts.
func TestRangeHunks(t *testing.T) {
	hunks := make([]lineHunk, 20)
	for i := range hunks {
		hunks[i] = lineHunk{2 * i, 2*i + 1, 2 * i, 2*i + 1} // line 2i changes
	}
	line := func(l int) lsp.Range {
		return lsp.Range{Start: lsp.Position{Line: l}, End: lsp.Position{Line: l, Character: 1}}
	}
	for _, tc := range []struct {
		name       string
		r          lsp.Range
		accept     func(i, j int) bool
		i, j       int
		ok         bool
		maxChecked int
	}{
		{"untouched", line(1), nil, 0, 0, true, 0},
		{"alone", line(10), func(int, int) bool { return true }, 5, 6, true, 1},
		{"two lines", lsp.Range{Start: lsp.Position{Line: 10}, End: lsp.Position{Line: 12, Character: 1}}, func(int, int) bool { return true }, 5, 7, true, 1},
		{"partner before", line(10), func(i, j int) bool { return i <= 4 }, 4, 6, true, 3},
		{"partner after", line(10), func(i, j int) bool { return j >= 7 }, 5, 7, true, 5},
		{"partner at the start", line(2), func(i, j int) bool { return i == 0 }, 0, 2, true, 3},
		{"partner at the end", line(38), func(i, j int) bool { return j == 20 && i <= 15 }, 15, 20, true, 6},
		{"far partner", line(20), func(i, j int) bool { return j == 20 }, 10, 20, true, 16},
		{"never", line(10), func(int, int) bool { return false }, 0, 0, false, 9},
	} {
		checked := 0
		i, j, ok := rangeHunks(hunks, true, tc.r, func(i, j int) bool {
			checked++
			return tc.accept(i, j)
		})
		if i != tc.i || j != tc.j || ok != tc.ok || checked > tc.maxChecked {
			t.Errorf("%s: rangeHunks = %d, %d, %v after %d checks, want %d, %d, %v after at most %d", tc.name, i, j, ok, checked, tc.i, tc.j, tc.ok, tc.maxChecked)
		}
	}
	if _, _, ok := rangeHunks([]lineHunk{{0, 40, 0, 50}}, false, line(10), nil); ok {
		t.Error("degraded diff: rangeHunks found hunks, want none")
	}
}

// Range formatting one line, at every line of every formatter fixture (as
// written, with CRLF, and with all indentation stripped), never changes what
// the file formats to: no edit set loses, duplicates or garbles code. And a
// range on a changed line always gets edits.
func TestRangeFormattingFixtureSweep(t *testing.T) {
	inputs, err := filepath.Glob(filepath.Join("..", "..", "..", "test-fixtures", "format", "cases", "*.input"))
	if err != nil || len(inputs) == 0 {
		t.Fatalf("no formatter fixtures (%v)", err)
	}
	unindent := func(src string) string {
		lines := strings.SplitAfter(src, "\n")
		for i, l := range lines {
			lines[i] = strings.TrimLeft(l, " \t")
		}
		return strings.Join(lines, "")
	}
	for _, input := range inputs {
		raw, err := os.ReadFile(input)
		if err != nil {
			t.Fatal(err)
		}
		src := strings.ReplaceAll(string(raw), "\r\n", "\n")
		for _, text := range []string{src, strings.ReplaceAll(src, "\n", "\r\n"), unindent(src)} {
			want, err := format.FormatSource(text, format.FormatOptions{}, "")
			if err != nil {
				continue
			}
			before, after := codeLines(text), codeLines(want)
			hunks, _ := diffLines(splitLines(text, compiler.ComputeLineStarts(text)), splitLines(want, compiler.ComputeLineStarts(want)))
			for line := range strings.Count(text, "\n") + 1 {
				r := lsp.Range{Start: lsp.Position{Line: line}, End: lsp.Position{Line: line, Character: 1}}
				edits, err := documentEdits(text, format.FormatOptions{}, "", &r)
				if err != nil && !errors.Is(err, errRangeEntangled) {
					t.Fatalf("%s line %d: %v", input, line, err)
				}
				if len(edits) == 0 && slices.ContainsFunc(hunks, func(h lineHunk) bool { return hunkTouches(h, r) }) {
					t.Fatalf("%s line %d: no edits for a changed line (%v)", input, line, err)
				}
				result := applyEdits(t, text, edits, true)
				if got, err := format.FormatSource(result, format.FormatOptions{}, ""); err != nil || got != want {
					t.Fatalf("%s line %d: edits %+v give %q, which formats to %q (%v), want %q", input, line, edits, result, got, err, want)
				}
				// Nothing is repeated either (the formatter drops a repeated
				// import): no line of code shows up more often than in the text
				// or in the formatter's output.
				for code, n := range codeLines(result) {
					if n > max(before[code], after[code]) {
						t.Fatalf("%s line %d: edits %+v give %q, with %q more often than before or after formatting", input, line, edits, result, code)
					}
				}
			}
		}
	}
}

// codeLines counts the trimmed lines of text, leaving out blank lines and
// those of comments (whose `*` lines a javadoc rewrite adds and drops).
func codeLines(text string) map[string]int {
	counts := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "*") && !strings.HasPrefix(line, "/") {
			counts[line]++
		}
	}
	return counts
}

// Re-indenting many lines is cheap for the diff (it aligns trimmed lines), so
// the edit of a range stays inside the range in a long file too.
func TestServerRangeFormattingLongReindentedFile(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	var b strings.Builder
	b.WriteString("class A {\n  void a() {\n")
	for i := range 1500 {
		fmt.Fprintf(&b, "      int x%d = %d;\n", i, i)
	}
	b.WriteString("  }\n\n  void c() {\n  int z = 3;\n  }\n}\n")
	src := b.String()
	openDoc(t, c, "file:///A.java", src)
	line := posOf(src, "int z").Line
	r := lsp.Range{Start: lsp.Position{Line: line}, End: lsp.Position{Line: line, Character: 5}}
	edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r)))
	want := []lsp.TextEdit{{Range: lsp.Range{Start: lsp.Position{Line: line}, End: lsp.Position{Line: line + 1}}, NewText: "    int z = 3;\n"}}
	if !slices.Equal(edits, want) {
		t.Errorf("edits = %+v, want only the int z line", edits)
	}
	edits = decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///A.java")))
	if got, want := applyEdits(t, src, edits, true), formatted(t, src, format.FormatOptions{}); got != want {
		t.Error("document formatting of the long file does not match cappu format")
	}
}

// When the formatter restructures more lines than the diff budget allows, the
// diff degrades to one hunk over the differing middle: document formatting
// still applies it, range formatting returns nothing rather than rewriting
// lines far outside the range.
func TestServerRangeFormattingAfterDiffBudget(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	var b strings.Builder
	b.WriteString("class A {\n")
	for i := range maxDiffEdits / 2 {
		fmt.Fprintf(&b, "  int a%d; int b%d;\n", i, i) // one line becomes two
	}
	b.WriteString("}\n")
	src := b.String()
	openDoc(t, c, "file:///A.java", src)
	r := lsp.Range{Start: lsp.Position{Line: 3}, End: lsp.Position{Line: 3, Character: 5}}
	if edits := decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r))); len(edits) != 0 {
		t.Errorf("range edits past the diff budget = %d edits, want none", len(edits))
	}
	edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///A.java")))
	if got, want := applyEdits(t, src, edits, true), formatted(t, src, format.FormatOptions{}); got != want {
		t.Error("document formatting past the diff budget does not match cappu format")
	}
	// A range covering the coarse hunk gets it.
	r = lsp.Range{End: lsp.Position{Line: maxDiffEdits/2 + 2}}
	edits = decodeEdits(t, c.request(t, "textDocument/rangeFormatting", rangeFormattingParams("file:///A.java", r)))
	if got, want := applyEdits(t, src, edits, true), formatted(t, src, format.FormatOptions{}); got != want {
		t.Error("whole-document range formatting past the diff budget does not match cappu format")
	}
}

func TestHunkTouches(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    lineHunk
		r    lsp.Range
		want bool
	}{
		{"inside", lineHunk{2, 3, 2, 3}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2, Character: 4}}, true},
		{"before", lineHunk{1, 2, 1, 2}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 3}}, false},
		{"after", lineHunk{3, 4, 3, 4}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 3}}, false},
		{"overlapping the start", lineHunk{1, 3, 1, 2}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 5}}, true},
		{"cursor at column 0", lineHunk{2, 3, 2, 3}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2}}, true},
		{"insertion before a range line", lineHunk{2, 2, 2, 3}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2, Character: 1}}, true},
		{"insertion after the range", lineHunk{3, 3, 3, 4}, lsp.Range{Start: lsp.Position{Line: 2}, End: lsp.Position{Line: 2, Character: 1}}, false},
	} {
		if got := hunkTouches(tc.h, tc.r); got != tc.want {
			t.Errorf("%s: hunkTouches(%+v, %+v) = %v, want %v", tc.name, tc.h, tc.r, got, tc.want)
		}
	}
}

// A client registering formatting dynamically gets it for Java documents only
// (not for cappu.json, which it also syncs); the static capability is off.
func TestServerRegistersFormattingForJavaDocuments(t *testing.T) {
	c := startTestServer(t)
	var res struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	init := map[string]any{"capabilities": map[string]any{"textDocument": map[string]any{
		"formatting":      map[string]any{"dynamicRegistration": true},
		"rangeFormatting": map[string]any{"dynamicRegistration": true},
	}}}
	if err := json.Unmarshal(c.request(t, "initialize", init), &res); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"documentFormattingProvider", "documentRangeFormattingProvider"} {
		if res.Capabilities[key] != false {
			t.Errorf("capability %s = %v, want false (registered dynamically)", key, res.Capabilities[key])
		}
	}
	c.notify(t, "initialized", map[string]any{})
	var reg struct {
		Registrations []struct {
			Method          string `json:"method"`
			RegisterOptions struct {
				DocumentSelector []map[string]string `json:"documentSelector"`
			} `json:"registerOptions"`
		} `json:"registrations"`
	}
	if err := json.Unmarshal(c.awaitNotification(t, "client/registerCapability"), &reg); err != nil {
		t.Fatal(err)
	}
	methods := map[string]bool{}
	for _, r := range reg.Registrations {
		methods[r.Method] = true
		if strings.HasSuffix(r.Method, "ormatting") {
			if want := []map[string]string{{"scheme": "file", "language": "java"}}; !reflect.DeepEqual(r.RegisterOptions.DocumentSelector, want) {
				t.Errorf("%s selector = %v, want %v", r.Method, r.RegisterOptions.DocumentSelector, want)
			}
		}
	}
	// The file watchers registered before formatting existed are still there.
	if !methods["textDocument/formatting"] || !methods["textDocument/rangeFormatting"] || !methods["workspace/didChangeWatchedFiles"] {
		t.Errorf("registered %v, want both formatting methods and the file watchers", methods)
	}

	// A client registering only one of the two dynamically gets both statically.
	c = startTestServer(t)
	init = map[string]any{"capabilities": map[string]any{"textDocument": map[string]any{
		"formatting": map[string]any{"dynamicRegistration": true},
	}}}
	if err := json.Unmarshal(c.request(t, "initialize", init), &res); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"documentFormattingProvider", "documentRangeFormattingProvider"} {
		if res.Capabilities[key] != true {
			t.Errorf("capability %s = %v, want true (formatting alone is dynamic)", key, res.Capabilities[key])
		}
	}
}

// A skipped file is logged, as `cappu format` warns about it.
func TestServerFormattingLogsSkippedFile(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	openDoc(t, c, "file:///C.java", "class C { void m( {} }\n")
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "textDocument/formatting", "params": formattingParams("file:///C.java")})
	var msg struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(c.awaitNotification(t, "window/logMessage"), &msg); err != nil {
		t.Fatal(err)
	}
	if want := "format: skipped /C.java (unsupported syntax)"; msg.Message != want {
		t.Errorf("log message = %q, want %q", msg.Message, want)
	}
}

// Incremental changes count the character in UTF-16 code units, as clients
// send them: an edit right of an emoji changes the character the client
// changed, so formatting (which writes whole lines of the server's copy back)
// does not revert the user's edit.
func TestServerIncrementalChangeCountsUTF16(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\nint x; // 😀abc\n}\n"
	openDoc(t, c, "file:///C.java", src)
	// UTF-16 columns 13-14 of line 1 are the "b" (the emoji takes 10-11).
	c.notify(t, "textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument:   lsp.VersionedTextDocumentIdentifier{URI: "file:///C.java", Version: 2},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{Range: &lsp.Range{Start: lsp.Position{Line: 1, Character: 13}, End: lsp.Position{Line: 1, Character: 14}}}},
	})
	client := "class C {\nint x; // 😀ac\n}\n"
	edits := decodeEdits(t, c.request(t, "textDocument/formatting", formattingParams("file:///C.java")))
	if got, want := applyEdits(t, client, edits, true), formatted(t, client, format.FormatOptions{}); got != want {
		t.Errorf("formatted client buffer = %q, want %q", got, want)
	}
}

// diffLines is checked against random line lists: the hunks are ordered,
// separated by at least one unchanged line unless one of two neighbours is a
// re-indented line, and turn a into b, also when the edit budget runs out and
// the diff degrades to one hunk. For lines that differ in more than
// indentation, the hunks change as few lines as possible (the edit cost is
// n+m-2*LCS).
func TestDiffLinesRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	randomLines := func(indent bool) []string {
		lines := make([]string, rng.IntN(14))
		for i := range lines {
			lines[i] = string(rune('a'+rng.IntN(3))) + "\n"
			if indent && rng.IntN(2) == 0 {
				lines[i] = "  " + lines[i]
			}
		}
		return lines
	}
	lcs := func(a, b []string) int {
		table := make([][]int, len(a)+1)
		for i := range table {
			table[i] = make([]int, len(b)+1)
		}
		for i := len(a) - 1; i >= 0; i-- {
			for j := len(b) - 1; j >= 0; j-- {
				if a[i] == b[j] {
					table[i][j] = table[i+1][j+1] + 1
				} else {
					table[i][j] = max(table[i+1][j], table[i][j+1])
				}
			}
		}
		return table[0][0]
	}
	for i := range 10000 {
		indent := i%2 == 0
		a, b := randomLines(indent), randomLines(indent)
		reindent := func(h lineHunk) bool {
			return h.a1 == h.a0+1 && h.b1 == h.b0+1 && strings.TrimSpace(a[h.a0]) == strings.TrimSpace(b[h.b0])
		}
		for _, budget := range []int{maxDiffEdits, 2} {
			hunks, exact := diffLinesWithin(a, b, budget)
			var out []string
			prev := 0
			for i, h := range hunks {
				touching := i > 0 && h.a0 == prev && !reindent(h) && !reindent(hunks[i-1])
				if h.a0 < prev || touching || h.a1 < h.a0 || h.b1 < h.b0 || (h.a0 == h.a1 && h.b0 == h.b1) {
					t.Fatalf("diffLines(%q, %q) budget %d: bad hunk %+v in %+v", a, b, budget, h, hunks)
				}
				out = append(out, a[prev:h.a0]...)
				out = append(out, b[h.b0:h.b1]...)
				prev = h.a1
			}
			out = append(out, a[prev:]...)
			if !slices.Equal(out, b) {
				t.Fatalf("diffLines(%q, %q) budget %d = %+v, applies to %q", a, b, budget, hunks, out)
			}
			if !indent && exact {
				cost := 0
				for _, h := range hunks {
					cost += h.a1 - h.a0 + h.b1 - h.b0
				}
				if want := len(a) + len(b) - 2*lcs(a, b); cost != want {
					t.Fatalf("diffLines(%q, %q) = %+v changes %d lines, want %d", a, b, hunks, cost, want)
				}
			}
		}
	}
	// One changed line in the middle is one one-line hunk; so is a re-indented one.
	a := []string{"a\n", "b\n", "c\n", "d\n", "e\n"}
	for _, changed := range []string{"X\n", "  c\n"} {
		b := []string{"a\n", "b\n", changed, "d\n", "e\n"}
		if got, _ := diffLines(a, b); !slices.Equal(got, []lineHunk{{a0: 2, a1: 3, b0: 2, b1: 3}}) {
			t.Errorf("diffLines(.., %q) = %+v, want the single line 2", changed, got)
		}
	}
	// Re-indented lines stay apart from each other and from an insertion next
	// to them; changed lines in a row merge.
	b := []string{"a\n", "  b\n", "  c\n", "X\n", "d\n", "e\n"}
	want := []lineHunk{{1, 2, 1, 2}, {2, 3, 2, 3}, {3, 3, 3, 4}}
	if got, _ := diffLines(a, b); !slices.Equal(got, want) {
		t.Errorf("diffLines(.., %q) = %+v, want %+v", b, got, want)
	}
	b = []string{"a\n", "X\n", "Y\n", "d\n", "e\n"}
	if got, _ := diffLines(a, b); !slices.Equal(got, []lineHunk{{1, 3, 1, 3}}) {
		t.Errorf("diffLines(.., %q) = %+v, want lines 1-2 as one hunk", b, got)
	}
}
