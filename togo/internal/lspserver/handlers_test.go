package lspserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lsp"
)

// End-to-end transport coverage for the remaining LSP handlers (the TS build has
// no server test; the service logic is covered by the service-level tests, so
// these verify only that each request is wired and round-trips correctly).

const handlerSrc = "interface Shape { double area(); }\n" +
	"class Circle implements Shape {\n" +
	"  int radius;\n" +
	"  public double area() { return radius; }\n" +
	"  void m() { var c = new Circle(); area(); }\n" +
	"}\n"

func openedServer(t *testing.T) *testClient {
	t.Helper()
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	openDoc(t, c, "file:///S.java", handlerSrc)
	return c
}

func tdParams(needle string) lsp.TextDocumentPositionParams {
	return lsp.TextDocumentPositionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///S.java"},
		Position:     posOf(handlerSrc, needle),
	}
}

// posOfN returns the position of the nth (1-based) occurrence of needle.
func posOfN(src, needle string, n int) lsp.Position {
	idx := -1
	for i := 0; i < n; i++ {
		next := strings.Index(src[idx+1:], needle)
		idx = idx + 1 + next
	}
	line, char := 0, 0
	for i := 0; i < idx; i++ {
		if src[i] == '\n' {
			line, char = line+1, 0
		} else {
			char++
		}
	}
	return lsp.Position{Line: line, Character: char}
}

func TestServerDefinition(t *testing.T) {
	c := openedServer(t)
	// The 2nd `area(` is the bare call site inside Circle.m(); it resolves to
	// Circle's own override (line 3), not the interface declaration (line 0).
	result := c.request(t, "textDocument/definition", lsp.TextDocumentPositionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///S.java"},
		Position:     posOfN(handlerSrc, "area(", 3), // decl(0), override decl(1), call(2) -> 1-based 3
	})
	var loc lsp.Location
	if err := json.Unmarshal(result, &loc); err != nil {
		t.Fatal(err)
	}
	if loc.URI != "file:///S.java" || loc.Range.Start.Line != 3 {
		t.Errorf("definition = %+v, want the area() method on line 3", loc)
	}
}

func TestServerTypeDefinition(t *testing.T) {
	c := openedServer(t)
	// `c` is a Circle; go-to-type-definition lands on the Circle declaration.
	result := c.request(t, "textDocument/typeDefinition", tdParams("c = new"))
	var loc lsp.Location
	if err := json.Unmarshal(result, &loc); err != nil {
		t.Fatal(err)
	}
	if loc.Range.Start.Line != 1 {
		t.Errorf("typeDefinition line = %d, want 1 (class Circle)", loc.Range.Start.Line)
	}
}

func TestServerImplementation(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "textDocument/implementation", tdParams("Shape { double"))
	var locs []lsp.Location
	if err := json.Unmarshal(result, &locs); err != nil {
		t.Fatal(err)
	}
	if len(locs) != 1 {
		t.Errorf("implementations = %d, want 1 (Circle)", len(locs))
	}
}

func TestServerDocumentHighlight(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "textDocument/documentHighlight", tdParams("radius;"))
	var hs []lsp.DocumentHighlight
	if err := json.Unmarshal(result, &hs); err != nil {
		t.Fatal(err)
	}
	// declaration + the use in area()
	if len(hs) != 2 {
		t.Errorf("highlights = %d, want 2", len(hs))
	}
}

func TestServerFoldingRange(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "textDocument/foldingRange", lsp.DocumentSymbolParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///S.java"},
	})
	var ranges []lsp.FoldingRange
	if err := json.Unmarshal(result, &ranges); err != nil {
		t.Fatal(err)
	}
	if len(ranges) == 0 {
		t.Error("expected at least one folding range (the Circle body)")
	}
}

func TestServerSignatureHelp(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C { int add(int a, int b) { return 0; } void m() { add(1, ); } }"
	openDoc(t, c, "file:///C.java", src)
	result := c.request(t, "textDocument/signatureHelp", lsp.TextDocumentPositionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///C.java"},
		Position:     posOf(src, "1, )"), // inside the argument list
	})
	var help lsp.SignatureHelp
	if err := json.Unmarshal(result, &help); err != nil {
		t.Fatal(err)
	}
	if len(help.Signatures) != 1 || help.Signatures[0].Label != "int add(int a, int b)" {
		t.Errorf("signature help = %+v", help)
	}
}

func TestServerCodeAction(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "import java.util.List;\nclass C { int x; }\n"
	openDoc(t, c, "file:///C.java", src)
	result := c.request(t, "textDocument/codeAction", lsp.CodeActionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///C.java"},
		Range:        lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 0, Character: 20}},
	})
	var actions []lsp.CodeAction
	if err := json.Unmarshal(result, &actions); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range actions {
		if strings.Contains(a.Title, "Remove unused import") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a 'Remove unused import' action, got %+v", actions)
	}
}

func TestServerConvertClassToRecordMultiFile(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	point := "class Point {\n  private final int x;\n  Point(int x) { this.x = x; }\n  public int getX() { return x; }\n}\n"
	other := "class U { int m(Point p) { return p.getX(); } }\n"
	openDoc(t, c, "file:///Point.java", point)
	openDoc(t, c, "file:///U.java", other)
	result := c.request(t, "textDocument/codeAction", lsp.CodeActionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///Point.java"},
		Range:        lsp.Range{Start: posOf(point, "class Point"), End: posOf(point, "class Point")},
	})
	var actions []lsp.CodeAction
	if err := json.Unmarshal(result, &actions); err != nil {
		t.Fatal(err)
	}
	var action *lsp.CodeAction
	for i := range actions {
		if actions[i].Title == "Convert class to record" {
			action = &actions[i]
		}
	}
	if action == nil {
		t.Fatalf("expected a convert-to-record action, got %+v", actions)
	}
	if _, ok := action.Edit.Changes["file:///Point.java"]; !ok {
		t.Error("expected an edit for Point.java")
	}
	if _, ok := action.Edit.Changes["file:///U.java"]; !ok {
		t.Errorf("expected a cross-file edit for U.java, got %+v", action.Edit.Changes)
	}
}

func TestServerSemanticTokens(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "textDocument/semanticTokens/full", lsp.DocumentSymbolParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///S.java"},
	})
	var tokens lsp.SemanticTokens
	if err := json.Unmarshal(result, &tokens); err != nil {
		t.Fatal(err)
	}
	// every entry is 5 uints; a non-empty, multiple-of-5 data array
	if len(tokens.Data) == 0 || len(tokens.Data)%5 != 0 {
		t.Errorf("semantic tokens data length = %d, want a non-zero multiple of 5", len(tokens.Data))
	}
}

func TestServerInlayHint(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C { static int twice(int value) { return value; } void m() { var n = twice(21); } }"
	openDoc(t, c, "file:///C.java", src)
	result := c.request(t, "textDocument/inlayHint", lsp.InlayHintParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///C.java"},
		Range:        lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 0, Character: 200}},
	})
	var hints []lsp.InlayHint
	if err := json.Unmarshal(result, &hints); err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, h := range hints {
		labels = append(labels, h.Label)
	}
	if len(labels) < 2 { // ": int" var-type and "value:" parameter
		t.Errorf("inlay hints = %v, want a var-type and a parameter hint", labels)
	}
}

func TestServerCodeLens(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "textDocument/codeLens", lsp.DocumentSymbolParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///S.java"},
	})
	var lenses []lsp.CodeLens
	if err := json.Unmarshal(result, &lenses); err != nil {
		t.Fatal(err)
	}
	if len(lenses) == 0 {
		t.Error("expected reference/implementation code lenses")
	}
}

// Run and Debug above a main method, Run test and Debug test above a test
// class and a test method, each with a command the client executes
// (nikeee/cappu#92); they
// come before the reference counts.
// runCodeLenses opens src at uri and renders its run lenses as "<line>
// <title>: <command> <arguments>"; references reports whether the reference
// counts follow them (and only them).
func runCodeLenses(t *testing.T, c *testClient, uri, src string) (got []string, references bool) {
	t.Helper()
	openDoc(t, c, uri, src)
	var lenses []lsp.CodeLens
	if err := json.Unmarshal(c.request(t, "textDocument/codeLens", lsp.DocumentSymbolParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
	}), &lenses); err != nil {
		t.Fatal(err)
	}
	for _, l := range lenses {
		if l.Command.Command == "cappu.showReferences" {
			references = true
			continue
		}
		args, err := json.Marshal(l.Command.Arguments)
		if err != nil {
			t.Fatal(err)
		}
		if references {
			t.Errorf("lens %q after the reference counts", l.Command.Title)
		}
		got = append(got, fmt.Sprintf("%d %s: %s %s", l.Range.Start.Line, l.Command.Title, l.Command.Command, args))
	}
	return got, references
}

const runLensSource = "package app;\nclass AppTest {\n  public static void main(String[] args) {}\n  @Test void adds() {}\n}\n"

func TestServerRunCodeLenses(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{InitializationOptions: json.RawMessage(`{"runLenses": true}`)})
	got, references := runCodeLenses(t, c, "file:///AppTest.java", runLensSource)
	want := []string{
		`1 Run test: cappu.runTest ["file:///AppTest.java","app.AppTest"]`,
		`1 Debug test: cappu.debugTest ["file:///AppTest.java","app.AppTest"]`,
		`2 Run: cappu.run ["file:///AppTest.java","app.AppTest"]`,
		`2 Debug: cappu.debug ["file:///AppTest.java","app.AppTest"]`,
		`3 Run test: cappu.runTest ["file:///AppTest.java","app.AppTest","adds"]`,
		`3 Debug test: cappu.debugTest ["file:///AppTest.java","app.AppTest","adds"]`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("run lenses:\n got %q\nwant %q", got, want)
	}
	if !references {
		t.Error("the reference counts are gone")
	}
}

// The run lenses' commands are the client's to run: a client that does not
// ask for them gets none.
func TestServerRunCodeLensesOnlyOnRequest(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	got, references := runCodeLenses(t, c, "file:///AppTest.java", runLensSource)
	if len(got) != 0 || !references {
		t.Errorf("run lenses %q (references %v), want none but the reference counts", got, references)
	}
}

// runLensServer starts a server the way `cappu lsp` does, its config loaded
// from serverCwd (cmd/cappu/main.go: config.Load("", cwd)), for a client
// that asks for the run lenses. titles renders a file's run lenses as
// "<line> <title>".
func runLensServer(t *testing.T, serverCwd string) (titles func(path string) []string) {
	t.Helper()
	cfg, err := config.Load("", serverCwd)
	if err != nil {
		t.Fatal(err)
	}
	c := startTestServerWith(t, cfg)
	c.request(t, "initialize", lsp.InitializeParams{InitializationOptions: json.RawMessage(`{"runLenses": true}`)})
	return func(path string) []string {
		got, _ := runCodeLenses(t, c, string(pathToURI(FsPath(path))), runLensSource)
		var out []string
		for _, l := range got {
			out = append(out, strings.SplitN(l, ":", 2)[0])
		}
		return out
	}
}

func writeConfig(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

var (
	mainLenses = []string{"2 Run", "2 Debug"}
	testLenses = []string{"1 Run test", "1 Debug test", "3 Run test", "3 Debug test"}
)

// Run and Debug where cappu dap compiles the class (its project's source
// paths), Run test where cappu test does (src/test/java), whatever directory
// the server runs in: each file goes by the nearest cappu.json above it.
func TestServerRunCodeLensesByProject(t *testing.T) {
	project := t.TempDir()
	writeConfig(t, project, `{"compilerOptions": {"sourcePaths": ["src/main/java", "gen"]}}`)
	titles := runLensServer(t, t.TempDir())
	for rel, want := range map[string][]string{
		"src/main/java/app/AppTest.java": mainLenses,
		"gen/app/AppTest.java":           mainLenses,
		"src/test/java/app/AppTest.java": testLenses,
		"other/app/AppTest.java":         nil,
		"src/main/javax/AppTest.java":    nil,
	} {
		if got := titles(filepath.Join(project, rel)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", rel, got, want)
		}
	}
}

// A project inside another one has its own source paths.
func TestServerRunCodeLensesNestedProject(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, `{}`)
	writeConfig(t, filepath.Join(root, "sub"), `{"compilerOptions": {"sourcePaths": ["lib"]}}`)
	titles := runLensServer(t, root)
	for rel, want := range map[string][]string{
		"src/main/java/app/AppTest.java":     mainLenses,
		"sub/lib/app/AppTest.java":           mainLenses,
		"sub/src/test/java/app/AppTest.java": testLenses,
		"sub/src/main/java/app/AppTest.java": nil,
	} {
		if got := titles(filepath.Join(root, rel)); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", rel, got, want)
		}
	}
}

// Paths compare with their symlinks resolved: the document's, the project's
// and an absolute source path's.
func TestServerRunCodeLensesThroughSymlinks(t *testing.T) {
	real := t.TempDir()
	gen := filepath.Join(real, "generated")
	link, genLink := filepath.Join(t.TempDir(), "link"), filepath.Join(t.TempDir(), "gen")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	for target, name := range map[string]string{real: link, gen: genLink} {
		if err := os.Symlink(target, name); err != nil {
			t.Skip("no symlinks:", err)
		}
	}
	writeConfig(t, real, `{"compilerOptions": {"sourcePaths": ["src/main/java", "`+filepath.ToSlash(genLink)+`"]}}`)
	titles := runLensServer(t, link)
	for _, path := range []string{
		filepath.Join(real, "src/main/java/app/AppTest.java"),
		filepath.Join(link, "src/main/java/app/AppTest.java"),
		filepath.Join(gen, "app/AppTest.java"),
	} {
		if got := titles(path); !slices.Equal(got, mainLenses) {
			t.Errorf("%s: %q, want %q", path, got, mainLenses)
		}
	}
	if got := titles(filepath.Join(link, "src/test/java/app/AppTest.java")); !slices.Equal(got, testLenses) {
		t.Errorf("test source through the link: %q, want %q", got, testLenses)
	}
}

// Without a cappu.json above the file there is nothing to tell where cappu
// compiles it: both lenses.
func TestServerRunCodeLensesOutsideProjects(t *testing.T) {
	dir := t.TempDir()
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "cappu.json")); err == nil {
			t.Skip("cappu.json above the temp dir:", d)
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	titles := runLensServer(t, t.TempDir())
	if got, want := titles(filepath.Join(dir, "AppTest.java")), []string{"1 Run test", "1 Debug test", "2 Run", "2 Debug", "3 Run test", "3 Debug test"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestServerWorkspaceSymbol(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "workspace/symbol", lsp.WorkspaceSymbolParams{Query: "circle"})
	var syms []lsp.SymbolInformation
	if err := json.Unmarshal(result, &syms); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range syms {
		if s.Name == "Circle" {
			found = true
		}
	}
	if !found {
		t.Errorf("workspace/symbol 'circle' should find Circle, got %+v", syms)
	}
}

func TestServerPrepareRename(t *testing.T) {
	c := openedServer(t)
	result := c.request(t, "textDocument/prepareRename", tdParams("radius;"))
	var rng lsp.Range
	if err := json.Unmarshal(result, &rng); err != nil {
		t.Fatal(err)
	}
	if rng.Start.Line != 2 {
		t.Errorf("prepareRename range line = %d, want 2 (the radius field)", rng.Start.Line)
	}
}

func TestServerIncrementalDidChange(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	openDoc(t, c, "file:///C.java", "class C { int foo; }\n")
	// Replace "foo" (chars 14..17 on line 0) with "renamed".
	c.notify(t, "textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{URI: "file:///C.java", Version: 2},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{
			Range: &lsp.Range{Start: lsp.Position{Line: 0, Character: 14}, End: lsp.Position{Line: 0, Character: 17}},
			Text:  "renamed",
		}},
	})
	// The field is now "renamed": a documentSymbol confirms the incremental edit applied.
	result := c.request(t, "textDocument/documentSymbol", lsp.DocumentSymbolParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///C.java"},
	})
	var syms []lsp.DocumentSymbol
	if err := json.Unmarshal(result, &syms); err != nil {
		t.Fatal(err)
	}
	if len(syms) != 1 || len(syms[0].Children) != 1 || syms[0].Children[0].Name != "renamed" {
		t.Errorf("after incremental change, field = %+v, want 'renamed'", syms)
	}
}

func TestServerMakeFieldFinalCodeAction(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", lsp.InitializeParams{})
	src := "class C {\n  private int x = 1;\n}\n"
	openDoc(t, c, "file:///C.java", src)
	result := c.request(t, "textDocument/codeAction", lsp.CodeActionParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: "file:///C.java"},
		Range:        lsp.Range{Start: lsp.Position{Line: 1, Character: 14}, End: lsp.Position{Line: 1, Character: 14}},
	})
	var actions []lsp.CodeAction
	if err := json.Unmarshal(result, &actions); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range actions {
		if a.Title == "Add 'final' modifier" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an \"Add 'final' modifier\" action, got %+v", actions)
	}
}

func TestToSeveritySuggestionIsHint(t *testing.T) {
	if got := toSeverity(compiler.CategorySuggestion); got != lsp.SeverityHint {
		t.Errorf("toSeverity(CategorySuggestion) = %d, want %d", got, lsp.SeverityHint)
	}
}
