package services

import (
	"sort"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/format"
)

// Port of src/services/codeActions.test.ts.

type actionCtx struct {
	program *compiler.Program
	checker *compiler.Checker
	text    string
}

func actionsSetup(text string, extra map[string]string) *actionCtx {
	program := compiler.NewProgram()
	compiler.LoadJdkStub(program)
	for uri, t := range extra {
		program.AddProjectFile(compiler.URI(uri), t)
	}
	program.SetOpenDocument("file:///T.java", text, 1)
	return &actionCtx{program: program, checker: compiler.NewChecker(program), text: text}
}

func apply(text string, action CodeActionResult) string {
	changes := append([]TextChange{}, action.Changes...)
	sort.SliceStable(changes, func(i, j int) bool { return changes[i].Start > changes[j].Start })
	out := text
	for _, c := range changes {
		out = out[:c.Start] + c.NewText + out[c.End:]
	}
	return out
}

// expectEdit applies the proposed edit and asserts it is correct: the result
// equals want AND re-parses as syntactically valid Java (no parse diagnostics),
// so a rewrite can never silently emit broken code.
func expectEdit(t *testing.T, text string, action CodeActionResult, want string) {
	t.Helper()
	out := apply(text, action)
	program := compiler.NewProgram()
	compiler.LoadJdkStub(program)
	program.SetOpenDocument("file:///T.java", out, 1)
	if diags := program.GetSourceFile("file:///T.java").AsSourceFile().ParseDiagnostics; len(diags) > 0 {
		t.Errorf("edit produced invalid Java (%d parse diagnostics):\n%s", len(diags), out)
	}
	if out != want {
		t.Errorf("apply =\n%s", out)
	}
}

func (ctx *actionCtx) actionsAt(needle string, occ int, release ...*int) []CodeActionResult {
	offset := -1
	for i := 0; i < occ; i++ {
		offset = strings.Index(ctx.text[offset+1:], needle) + offset + 1
	}
	sf := ctx.program.GetSourceFile("file:///T.java")
	var r *int
	if len(release) > 0 {
		r = release[0]
	}
	return GetCodeActions(ctx.program, ctx.checker, sf, offset, offset, NewLanguageFeatures(r))
}

func filterKind(actions []CodeActionResult, kind string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

func findKind(actions []CodeActionResult, kind string) *CodeActionResult {
	for i := range actions {
		if actions[i].Kind == kind {
			return &actions[i]
		}
	}
	return nil
}

func findTitle(actions []CodeActionResult, title string) *CodeActionResult {
	for i := range actions {
		if actions[i].Title == title {
			return &actions[i]
		}
	}
	return nil
}

func TestRemoveUnusedImportDeletesLine(t *testing.T) {
	text := "import java.util.List;\nimport java.util.Map;\n\nclass T { Map<String, String> m; }\n"
	ctx := actionsSetup(text, nil)
	actions := filterKind(ctx.actionsAt("java.util.List", 1), "quickfix")
	if len(actions) != 1 || actions[0].Title != "Remove unused import 'java.util.List'" {
		t.Fatalf("actions = %+v", actions)
	}
	if got := apply(text, actions[0]); got != "import java.util.Map;\n\nclass T { Map<String, String> m; }\n" {
		t.Errorf("apply = %q", got)
	}
}

func TestNoRemovalForUsedImport(t *testing.T) {
	ctx := actionsSetup("import java.util.Map;\n\nclass T { Map<String, String> m; }\n", nil)
	if got := filterKind(ctx.actionsAt("java.util.Map", 1), "quickfix"); len(got) != 0 {
		t.Errorf("used import should offer no removal, got %+v", got)
	}
	ctx2 := actionsSetup("import java.util.List;\n\nclass T { int x; }\n", nil)
	if got := filterKind(ctx2.actionsAt("int x", 1), "quickfix"); len(got) != 0 {
		t.Errorf("offset outside import should offer nothing, got %+v", got)
	}
}

func TestOffersImportForUnresolvedType(t *testing.T) {
	ctx := actionsSetup("package app;\nclass C { java_unused; List<String> xs; }", nil)
	actions := filterKind(ctx.actionsAt("List", 1), "quickfix")
	found := false
	for _, a := range actions {
		if a.Title == "Import 'java.util.List'" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected Import 'java.util.List', got %+v", actions)
	}
}

func TestInsertImportAfterExisting(t *testing.T) {
	ctx := actionsSetup("package app;\n\nimport java.util.Map;\n\nclass C { List<String> xs; }", nil)
	action := findTitle(ctx.actionsAt("List", 1), "Import 'java.util.List'")
	if action == nil {
		t.Fatal("no import action")
	}
	want := "package app;\n\nimport java.util.Map;\nimport java.util.List;\n\nclass C { List<String> xs; }"
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestInsertImportAfterPackage(t *testing.T) {
	ctx := actionsSetup("package app;\n\nclass C { List<String> xs; }", nil)
	action := findTitle(ctx.actionsAt("List", 1), "Import 'java.util.List'")
	if action == nil {
		t.Fatal("no import action")
	}
	want := "package app;\n\nimport java.util.List;\n\nclass C { List<String> xs; }"
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

// The import goes in the file's line separator; in a file without package
// and imports, after its leading comments (a license header), but not
// between the type and its Javadoc.
func TestInsertImportLineEndingAndHeader(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"package app;\r\n\r\nclass C { List<String> xs; }",
			"package app;\r\n\r\nimport java.util.List;\r\n\r\nclass C { List<String> xs; }"},
		{"package app;\r\nimport java.util.Map;\r\nclass C { List<String> xs; }",
			"package app;\r\nimport java.util.Map;\r\nimport java.util.List;\r\nclass C { List<String> xs; }"},
		{"// license\n// header\nclass C { List<String> xs; }",
			"// license\n// header\n\nimport java.util.List;\nclass C { List<String> xs; }"},
		{"/*\n * License.\n */\n\n/** The class. */\nclass C { List<String> xs; }",
			"/*\n * License.\n */\n\nimport java.util.List;\n\n/** The class. */\nclass C { List<String> xs; }"},
		{"/** The class. */\nclass C { List<String> xs; }",
			"import java.util.List;\n\n/** The class. */\nclass C { List<String> xs; }"},
		{"class C { List<String> xs; }", "import java.util.List;\n\nclass C { List<String> xs; }"},
	} {
		ctx := actionsSetup(tc.text, nil)
		action := findTitle(ctx.actionsAt("List", 1), "Import 'java.util.List'")
		if action == nil {
			t.Errorf("%q: no import action", tc.text)
			continue
		}
		expectEdit(t, tc.text, *action, tc.want)
	}
}

// A type of another package that is not public cannot be imported.
func TestNoImportForPackagePrivateType(t *testing.T) {
	ctx := actionsSetup("package app;\nclass C { Hidden h; Shown s; }", map[string]string{
		"file:///other/Hidden.java": "package other;\nclass Hidden {}",
		"file:///other/Shown.java":  "package other;\npublic class Shown {}",
	})
	if got := filterKind(ctx.actionsAt("Hidden", 1), "quickfix"); len(got) != 0 {
		t.Errorf("package-private type should offer no import, got %+v", got)
	}
	if findTitle(ctx.actionsAt("Shown", 1), "Import 'other.Shown'") == nil {
		t.Error("public type should offer its import")
	}
}

func TestNoImportForResolvedType(t *testing.T) {
	ctx := actionsSetup("package app;\nimport java.util.List;\nclass C { List<String> xs; }", nil)
	if got := filterKind(ctx.actionsAt("List", 2), "quickfix"); len(got) != 0 {
		t.Errorf("resolved type should offer no import, got %+v", got)
	}
}

func TestNoImportForSamePackage(t *testing.T) {
	ctx := actionsSetup("package app;\nclass C { Helper h; }", map[string]string{
		"file:///Helper.java": "package app;\npublic class Helper {}",
	})
	if got := filterKind(ctx.actionsAt("Helper", 1), "quickfix"); len(got) != 0 {
		t.Errorf("same-package type should offer no import, got %+v", got)
	}
}

func TestNoImportForJavaLang(t *testing.T) {
	ctx := actionsSetup("package app;\nclass C { String s; }", nil)
	if got := filterKind(ctx.actionsAt("String", 1), "quickfix"); len(got) != 0 {
		t.Errorf("java.lang type should offer no import, got %+v", got)
	}
}

func (ctx *actionCtx) organize() *CodeActionResult {
	return findKind(ctx.actionsAt("class", 1), "source.organizeImports")
}

// --- organize imports with a configured layout ---
//
// The action reuses the formatter's grouping (internal/format/importorder.go),
// so a configured ImportOrder has to reach it: organizing and then formatting
// must not fight over where the blank lines go.

func (ctx *actionCtx) organizeWith(layout format.ImportOrderOptions) *CodeActionResult {
	offset := strings.Index(ctx.text, "class")
	sf := ctx.program.GetSourceFile("file:///T.java")
	return findKind(
		GetCodeActionsLayout(ctx.program, ctx.checker, sf, offset, offset, NewLanguageFeatures(nil), layout),
		"source.organizeImports",
	)
}

var googleLayout = format.ImportOrderOptions{Style: "google", ImportOrder: []string{"java.*", "", "*"}}

func TestOrganizeWithLayout(t *testing.T) {
	tests := []struct {
		name   string
		text   string
		layout format.ImportOrderOptions
		want   string
	}{
		{
			name: "organize groups by the configured importOrder",
			text: "package app;\nimport org.junit.Test;\nimport java.util.List;\nimport java.util.Map;\n" +
				"class C { List<String> xs; Map<String,String> m; Test t; }",
			layout: googleLayout,
			want: "package app;\nimport java.util.List;\nimport java.util.Map;\n\nimport org.junit.Test;\n" +
				"class C { List<String> xs; Map<String,String> m; Test t; }",
		},
		{
			// The replaced range has to reach past the LAST import's comment, or
			// the action leaves a copy of it behind.
			name: "a comment on the last import moves with it into another group",
			text: "package app;\nimport java.util.List;\nimport org.junit.Test; // keep me\n" +
				"class C { List<String> xs; Test t; }",
			layout: googleLayout,
			want: "package app;\nimport java.util.List;\n\nimport org.junit.Test; // keep me\n" +
				"class C { List<String> xs; Test t; }",
		},
		{
			name:   "organize puts an on-demand import in its own package's group",
			text:   "package app;\nimport java.util.*;\nimport java.io.File;\nclass C { List<String> xs; File f; }",
			layout: format.ImportOrderOptions{Style: "google", ImportOrder: []string{"java.util.*", "", "java.*"}},
			want:   "package app;\nimport java.util.*;\n\nimport java.io.File;\nclass C { List<String> xs; File f; }",
		},
		{
			name: "organize leaves a file of only static imports in one group",
			text: "package app;\nimport static java.lang.Math.min;\nimport static java.lang.Math.max;\n" +
				"class C { int x = max(min(1,2),3); }",
			layout: googleLayout,
			want: "package app;\nimport static java.lang.Math.max;\nimport static java.lang.Math.min;\n" +
				"class C { int x = max(min(1,2),3); }",
		},
		{
			// The formatter drops a repeated import and keeps its comments on the
			// surviving line; the action renders the lines itself, so it has to do
			// the same or organizing then formatting rewrites the block twice.
			name: "organize collapses a duplicate import onto one line, keeping its comment",
			text: "package app;\nimport java.util.List;\nimport java.util.List; // and again\n" +
				"class C { List<String> xs; }",
			layout: googleLayout,
			want:   "package app;\nimport java.util.List; // and again\nclass C { List<String> xs; }",
		},
		{
			// The action rewrites whole lines, so it has to emit the separator the
			// file already uses - otherwise a CRLF file ends up with mixed endings.
			name: "organize keeps the file's CRLF line endings",
			text: "package app;\r\nimport org.junit.Test;\r\nimport java.util.List;\r\n" +
				"class C { List<String> xs; Test t; }\r\n",
			layout: googleLayout,
			want: "package app;\r\nimport java.util.List;\r\n\r\nimport org.junit.Test;\r\n" +
				"class C { List<String> xs; Test t; }\r\n",
		},
		{
			name: "organize follows the aosp built-in when no importOrder is configured",
			text: "package app;\nimport java.util.List;\nimport android.view.View;\nimport com.acme.Widget;\n" +
				"class C { List<String> xs; View v; Widget w; }",
			layout: format.ImportOrderOptions{Style: "aosp"},
			want: "package app;\nimport android.view.View;\n\nimport com.acme.Widget;\n\nimport java.util.List;\n" +
				"class C { List<String> xs; View v; Widget w; }",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := actionsSetup(tt.text, nil)
			action := ctx.organizeWith(tt.layout)
			if action == nil {
				t.Fatal("no organize action")
			}
			expectEdit(t, tt.text, *action, tt.want)
		})
	}
}

// Organizing an organized file changes nothing, so no action is offered - the
// user cannot end up applying it forever.
func TestOrganizeIsAFixpoint(t *testing.T) {
	text := "package app;\nimport org.junit.Test;\nimport java.util.List;\n" +
		"class C { List<String> xs; Test t; }"
	action := actionsSetup(text, nil).organizeWith(googleLayout)
	if action == nil {
		t.Fatal("no organize action")
	}
	once := apply(text, *action)
	if again := actionsSetup(once, nil).organizeWith(googleLayout); again != nil {
		t.Errorf("organize offered again on:\n%s\ngiving:\n%s", once, apply(once, *again))
	}
}

// The promise of sharing internal/format/importorder.go is that organizing a
// file and formatting it cannot disagree, which is more than sharing the
// grouping: the action also has to render the block the way the printer does
// (duplicates, comment wrapping, line endings). Compare the two directly.
func TestOrganizedBlockMatchesTheFormatter(t *testing.T) {
	sources := []string{
		"package app;\nimport org.junit.Test;\nimport java.util.List;\nimport java.util.List;\n" +
			"class C { List<String> xs; Test t; }\n",
		"package app;\nimport java.util.List; // a comment long enough to run past the hundred column limit that gjf wraps at\n" +
			"class C { List<String> xs; }\n",
		"package app;\r\nimport org.junit.Test;\r\nimport java.util.List;\r\n" +
			"class C { List<String> xs; Test t; }\r\n",
	}
	for _, source := range sources {
		organized := source
		if action := actionsSetup(source, nil).organizeWith(googleLayout); action != nil {
			organized = apply(source, *action)
		}
		formatted, err := format.FormatSource(source, format.FormatOptions(googleLayout), "T.java")
		if err != nil {
			t.Fatalf("format: %v", err)
		}
		if got, want := importBlockOf(organized), importBlockOf(formatted); got != want {
			t.Errorf("organize gave:\n%q\nformat gave:\n%q", got, want)
		}
	}
}

// importBlockOf is the import block: the first `import ` line to the last.
func importBlockOf(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	first, last := -1, -1
	for i, l := range lines {
		if strings.HasPrefix(l, "import ") {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		return ""
	}
	return strings.Join(lines[first:last+1], "\n")
}

func TestOrganizeRemovesUnused(t *testing.T) {
	ctx := actionsSetup("package app;\nimport java.util.List;\nimport java.util.Map;\nclass C { List<String> xs; }", nil)
	action := ctx.organize()
	if action == nil {
		t.Fatal("no organize action")
	}
	if got := apply(ctx.text, *action); got != "package app;\nimport java.util.List;\nclass C { List<String> xs; }" {
		t.Errorf("apply = %q", got)
	}
}

// Static imports lead, in a block of their own - google-java-format's rule, and
// the same one `cappu format` applies, so organizing then formatting is stable.
func TestOrganizeSortsKeepsOnDemandStatic(t *testing.T) {
	ctx := actionsSetup("package app;\nimport java.util.Map;\nimport static java.lang.Math.max;\nimport java.util.*;\nimport java.util.List;\nclass C { List<String> xs; Map<String,String> m; }", nil)
	action := ctx.organize()
	if action == nil {
		t.Fatal("no organize action")
	}
	want := "package app;\nimport static java.lang.Math.max;\n\nimport java.util.*;\nimport java.util.List;\nimport java.util.Map;\nclass C { List<String> xs; Map<String,String> m; }"
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

// Organizing moves lines past each other, so the comments attached to an import
// must move with it: a same-line comment trails its import and own-line comments
// between two imports belong to the preceding one (google-java-format's rule).
// Before this, the action rebuilt the block from the parsed imports alone and
// deleted every comment in it.
func TestOrganizeMovesCommentsWithTheirImport(t *testing.T) {
	ctx := actionsSetup("package app;\nimport java.util.Map; // the map one\n// documents the list import\nimport java.util.List;\nclass C { List<String> xs; Map<String,String> m; }", nil)
	action := ctx.organize()
	if action == nil {
		t.Fatal("no organize action")
	}
	want := "package app;\nimport java.util.List;\nimport java.util.Map; // the map one\n// documents the list import\nclass C { List<String> xs; Map<String,String> m; }"
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

// An import with a comment on it is kept whatever the body looks like: the
// comment usually says why the import is there (`// NOPMD: Required by ECJ`),
// and removing the line would remove that explanation with it.
func TestOrganizeKeepsAnUnusedImportWithAComment(t *testing.T) {
	ctx := actionsSetup("package app;\nimport java.util.List;\nimport java.util.Map; // NOPMD: required by the annotation processor\nclass C { List<String> xs; }", nil)
	if ctx.organize() != nil {
		t.Error("an unused import carrying a comment should be kept")
	}
}

func TestNoOrganizeWhenSorted(t *testing.T) {
	ctx := actionsSetup("package app;\nimport java.util.List;\nclass C { List<String> xs; }", nil)
	if ctx.organize() != nil {
		t.Error("already-sorted imports should offer no organize action")
	}
}

func (ctx *actionCtx) extractAction(exprText string, occ int) *CodeActionResult {
	start := -1
	for i := 0; i < occ; i++ {
		start = strings.Index(ctx.text[start+1:], exprText) + start + 1
	}
	sf := ctx.program.GetSourceFile("file:///T.java")
	return findKind(GetCodeActions(ctx.program, ctx.checker, sf, start, start+len(exprText), NewLanguageFeatures(nil)), "refactor.extract")
}

func TestExtractBinaryExpression(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  int m() {", "    int b = compute() + 1;", "    return b;", "  }", "}"}, "\n"), nil)
	action := ctx.extractAction("compute() + 1", 1)
	if action == nil {
		t.Fatal("no extract action")
	}
	want := strings.Join([]string{"class C {", "  int m() {", "    var extracted = compute() + 1;", "    int b = extracted;", "    return b;", "  }", "}"}, "\n")
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestExtractCallArgument(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    use(a * b + c);", "  }", "}"}, "\n"), nil)
	action := ctx.extractAction("a * b + c", 1)
	if action == nil {
		t.Fatal("no extract action")
	}
	want := strings.Join([]string{"class C {", "  void m() {", "    var extracted = a * b + c;", "    use(extracted);", "  }", "}"}, "\n")
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestNoExtractForPartialExpression(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    use(a + b);", "  }", "}"}, "\n"), nil)
	if ctx.extractAction("a +", 1) != nil {
		t.Error("partial expression should offer no extract")
	}
}

func TestNoExtractOutsideBlock(t *testing.T) {
	ctx := actionsSetup("class C { int f = 1 + 2; }", nil)
	if ctx.extractAction("1 + 2", 1) != nil {
		t.Error("field initializer should offer no extract")
	}
}

func (ctx *actionCtx) inlineAt(needle string, occ int) *CodeActionResult {
	offset := -1
	for i := 0; i < occ; i++ {
		offset = strings.Index(ctx.text[offset+1:], needle) + offset + 1
	}
	sf := ctx.program.GetSourceFile("file:///T.java")
	return findKind(GetCodeActions(ctx.program, ctx.checker, sf, offset, offset, NewLanguageFeatures(nil)), "refactor.inline")
}

func TestInlineSingleUse(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  int m() {", "    int total = 1;", "    return total + 2;", "  }", "}"}, "\n"), nil)
	action := ctx.inlineAt("total", 1)
	if action == nil {
		t.Fatal("no inline action")
	}
	want := strings.Join([]string{"class C {", "  int m() {", "    return 1 + 2;", "  }", "}"}, "\n")
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestInlineMultipleUses(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    String msg = name();", "    use(msg, msg);", "  }", "}"}, "\n"), nil)
	action := ctx.inlineAt("msg", 1)
	if action == nil {
		t.Fatal("no inline action")
	}
	want := strings.Join([]string{"class C {", "  void m() {", "    use(name(), name());", "  }", "}"}, "\n")
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestInlineWrapsCompound(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  int m() {", "    int sum = a + b;", "    return sum * 2;", "  }", "}"}, "\n"), nil)
	action := ctx.inlineAt("sum", 1)
	if action == nil {
		t.Fatal("no inline action")
	}
	want := strings.Join([]string{"class C {", "  int m() {", "    return (a + b) * 2;", "  }", "}"}, "\n")
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestNoInlineWhenReassigned(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    int n = 1;", "    n = 2;", "    use(n);", "  }", "}"}, "\n"), nil)
	if ctx.inlineAt("n ", 1) != nil {
		t.Error("reassigned local should offer no inline")
	}
}

func TestNoInlineWithoutInitializer(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    int x;", "    use(x);", "  }", "}"}, "\n"), nil)
	if ctx.inlineAt("x", 1) != nil {
		t.Error("local without initializer should offer no inline")
	}
}

func TestNoInlineForLoopVariable(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m(int n) {", "    for (int i = 1; i <= n; i++) {", "      use(i);", "    }", "  }", "}"}, "\n"), nil)
	if ctx.inlineAt("i =", 1) != nil {
		t.Error("for-loop variable should offer no inline")
	}
}

func TestNoInlineWhenIncremented(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    int n = 0;", "    n++;", "    use(n);", "  }", "}"}, "\n"), nil)
	if ctx.inlineAt("n =", 1) != nil {
		t.Error("incremented local should offer no inline")
	}
}

func TestInlineKeepsSameLineNeighbour(t *testing.T) {
	ctx := actionsSetup(strings.Join([]string{"class C {", "  void m() {", "    int a = 1; use(a);", "  }", "}"}, "\n"), nil)
	action := ctx.inlineAt("a =", 1)
	if action == nil {
		t.Fatal("no inline action")
	}
	want := strings.Join([]string{"class C {", "  void m() {", "    use(1);", "  }", "}"}, "\n")
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func (ctx *actionCtx) rewriteAt(needle string, occ int) *CodeActionResult {
	offset := -1
	for i := 0; i < occ; i++ {
		offset = strings.Index(ctx.text[offset+1:], needle) + offset + 1
	}
	sf := ctx.program.GetSourceFile("file:///T.java")
	return findKind(GetCodeActions(ctx.program, ctx.checker, sf, offset, offset, NewLanguageFeatures(nil)), "refactor.rewrite")
}

func TestRemoveUnusedMiddleParameter(t *testing.T) {
	ctx := actionsSetup("class C { void m(int aa, int bb, int cc) { use(aa, cc); } void caller() { m(1, 2, 3); } }", nil)
	action := ctx.rewriteAt("bb", 1)
	if action == nil || action.Title != "Remove unused parameter 'bb'" {
		t.Fatalf("action = %+v", action)
	}
	want := "class C { void m(int aa, int cc) { use(aa, cc); } void caller() { m(1, 3); } }"
	if got := apply(ctx.text, *action); got != want {
		t.Errorf("apply = %q", got)
	}
}

func TestRemoveUnusedLastParameter(t *testing.T) {
	ctx := actionsSetup("class C { void m(int aa, int bb) { use(aa); } void caller() { m(1, 2); } }", nil)
	action := ctx.rewriteAt("bb", 1)
	if action == nil {
		t.Fatal("no rewrite action")
	}
	if got := apply(ctx.text, *action); got != "class C { void m(int aa) { use(aa); } void caller() { m(1); } }" {
		t.Errorf("apply = %q", got)
	}
}

func TestRemoveOnlyParameter(t *testing.T) {
	ctx := actionsSetup("class C { void m(int aa) {} void caller() { m(1); } }", nil)
	action := ctx.rewriteAt("aa", 1)
	if action == nil {
		t.Fatal("no rewrite action")
	}
	if got := apply(ctx.text, *action); got != "class C { void m() {} void caller() { m(); } }" {
		t.Errorf("apply = %q", got)
	}
}

func TestNoRemoveWhenParameterUsed(t *testing.T) {
	ctx := actionsSetup("class C { void m(int aa) { use(aa); } }", nil)
	if ctx.rewriteAt("aa", 1) != nil {
		t.Error("used parameter should offer no remove")
	}
}

func TestNoRemoveForOverloadedMethod(t *testing.T) {
	ctx := actionsSetup("class C { void m(int aa) {} void m(int aa, int bb) {} }", nil)
	if ctx.rewriteAt("aa", 1) != nil {
		t.Error("overloaded method should offer no remove-parameter")
	}
}

func TestRemoveRedundantOverride(t *testing.T) {
	text := "class Base { void real() {} }\n" +
		"class T extends Base {\n" +
		"  @Override void notThere() {}\n" +
		"  @Override void real() {}\n" +
		"}"
	ctx := actionsSetup(text, nil)
	actions := filterKind(ctx.actionsAt("notThere", 1), "quickfix")
	if len(actions) != 1 || actions[0].Title != "Remove redundant '@Override'" {
		t.Fatalf("actions = %+v", actions)
	}
	want := "class Base { void real() {} }\n" +
		"class T extends Base {\n" +
		"  void notThere() {}\n" +
		"  @Override void real() {}\n" +
		"}"
	if got := apply(text, actions[0]); got != want {
		t.Errorf("apply =\n%s", got)
	}
}

func TestNoRemoveOverrideOnRealOverride(t *testing.T) {
	text := "class Base { void real() {} }\nclass T extends Base { @Override void real() {} }"
	ctx := actionsSetup(text, nil)
	if a := filterKind(ctx.actionsAt("real", 2), "quickfix"); len(a) != 0 {
		t.Errorf("expected no quickfix on a real override, got %+v", a)
	}
}

// Port of the make-field-final tests in src/services/codeActions.test.ts
// (nikeee/cappu#38).

func TestMakeFieldFinalWithInitializer(t *testing.T) {
	text := "class T {\n  private int x = 1;\n  int use() { return x; }\n}"
	ctx := actionsSetup(text, nil)
	actions := filterKind(ctx.actionsAt("x = 1", 1), "quickfix")
	if len(actions) != 1 || actions[0].Title != "Add 'final' modifier" {
		t.Fatalf("actions = %+v", actions)
	}
	want := "class T {\n  private final int x = 1;\n  int use() { return x; }\n}"
	if got := apply(text, actions[0]); got != want {
		t.Errorf("apply =\n%s", got)
	}
}

func TestMakeFieldFinalAfterAllModifiers(t *testing.T) {
	text := "class T {\n  @Deprecated private static int N = 1;\n}"
	ctx := actionsSetup(text, nil)
	actions := filterKind(ctx.actionsAt("N = 1", 1), "quickfix")
	if len(actions) != 1 || actions[0].Title != "Add 'final' modifier" {
		t.Fatalf("actions = %+v", actions)
	}
	want := "class T {\n  @Deprecated private static final int N = 1;\n}"
	if got := apply(text, actions[0]); got != want {
		t.Errorf("apply =\n%s", got)
	}
}

func TestMakeFieldFinalCtorAssigned(t *testing.T) {
	text := "class T {\n  private int y;\n  T(int v) { this.y = v; }\n}"
	ctx := actionsSetup(text, nil)
	actions := filterKind(ctx.actionsAt("int y", 1), "quickfix")
	if len(actions) != 1 || actions[0].Title != "Add 'final' modifier" {
		t.Fatalf("actions = %+v", actions)
	}
	want := "class T {\n  private final int y;\n  T(int v) { this.y = v; }\n}"
	if got := apply(text, actions[0]); got != want {
		t.Errorf("apply =\n%s", got)
	}
}

func TestMakeFieldFinalMultiDeclarator(t *testing.T) {
	text := "class T {\n  private int a = 1, b = 2;\n}"
	ctx := actionsSetup(text, nil)
	actions := filterKind(ctx.actionsAt("a = 1", 1), "quickfix")
	if len(actions) != 1 || actions[0].Title != "Add 'final' modifier" {
		t.Fatalf("actions = %+v", actions)
	}
	want := "class T {\n  private final int a = 1, b = 2;\n}"
	if got := apply(text, actions[0]); got != want {
		t.Errorf("apply =\n%s", got)
	}
}

func TestNoMakeFieldFinalWhenNotApplicable(t *testing.T) {
	reassigned := actionsSetup("class T {\n  private int x = 1;\n  void m() { x = 2; }\n}", nil)
	if a := filterKind(reassigned.actionsAt("x = 1", 1), "quickfix"); len(a) != 0 {
		t.Errorf("expected no quickfix on a reassigned field, got %+v", a)
	}
	alreadyFinal := actionsSetup("class T {\n  private final int x = 1;\n}", nil)
	if a := filterKind(alreadyFinal.actionsAt("x = 1", 1), "quickfix"); len(a) != 0 {
		t.Errorf("expected no quickfix on a final field, got %+v", a)
	}
	elsewhere := actionsSetup("class T {\n  private int x = 1;\n  void m() { int local = 2; }\n}", nil)
	if a := filterKind(elsewhere.actionsAt("local", 1), "quickfix"); len(a) != 0 {
		t.Errorf("expected no quickfix outside the field, got %+v", a)
	}
}

// --- convert class to record -------------------------------------------------------

const pointSrc = "class Point {\n" +
	"  private final int x;\n" +
	"  private final int y;\n" +
	"  Point(int x, int y) { this.x = x; this.y = y; }\n" +
	"  public int getX() { return x; }\n" +
	"  public int getY() { return this.y; }\n" +
	"}\n"

func recordAction(actions []CodeActionResult) *CodeActionResult {
	for i := range actions {
		if actions[i].Title == "Convert class to record" {
			return &actions[i]
		}
	}
	return nil
}

func TestConvertClassToRecordGatedOnRelease(t *testing.T) {
	ctx := actionsSetup(pointSrc, nil)
	fifteen, sixteen := 15, 16
	if got := recordAction(ctx.actionsAt("class Point", 1, &fifteen)); got != nil {
		t.Errorf("release 15: expected no action, got %+v", got)
	}
	if got := recordAction(ctx.actionsAt("class Point", 1, &sixteen)); got == nil {
		t.Error("release 16: expected a convert-to-record action")
	}
}

func TestConvertClassToRecord(t *testing.T) {
	ctx := actionsSetup(pointSrc, nil)
	action := recordAction(ctx.actionsAt("class Point", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	if action.Kind != "refactor.rewrite" {
		t.Errorf("kind = %q, want refactor.rewrite", action.Kind)
	}
	if got := apply(pointSrc, *action); got != "record Point(int x, int y) {\n}\n" {
		t.Errorf("apply = %q", got)
	}
}

func TestConvertClassToRecordPreservesHeader(t *testing.T) {
	text := "public class Box<T> implements java.io.Serializable {\n" +
		"  private final T v;\n" +
		"  public Box(T v) { this.v = v; }\n" +
		"  public T getV() { return v; }\n" +
		"}\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class Box", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	want := "public record Box<T>(T v) implements java.io.Serializable {\n}\n"
	if got := apply(text, *action); got != want {
		t.Errorf("apply = %q, want %q", got, want)
	}
}

func TestConvertClassToRecordBooleanIsAccessor(t *testing.T) {
	text := "class Flag {\n" +
		"  private final boolean on;\n" +
		"  Flag(boolean on) { this.on = on; }\n" +
		"  public boolean isOn() { return on; }\n" +
		"}\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class Flag", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	if got := apply(text, *action); got != "record Flag(boolean on) {\n}\n" {
		t.Errorf("apply = %q", got)
	}
}

func TestConvertClassToRecordRenamesCrossFile(t *testing.T) {
	other := "class U { int m(Point p) { return p.getX() + p.getY(); } }\n"
	ctx := actionsSetup(pointSrc, map[string]string{"file:///U.java": other})
	action := recordAction(ctx.actionsAt("class Point", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	edits := action.AdditionalEdits["file:///U.java"]
	if len(edits) == 0 {
		t.Fatal("expected cross-file edits for U.java")
	}
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].Start > edits[j].Start })
	out := other
	for _, c := range edits {
		out = out[:c.Start] + c.NewText + out[c.End:]
	}
	if want := "class U { int m(Point p) { return p.x() + p.y(); } }\n"; out != want {
		t.Errorf("renamed = %q, want %q", out, want)
	}
}

func TestConvertClassToRecordNotOffered(t *testing.T) {
	cases := []string{
		"class C { private final int x = 5; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		"class C { private int x; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		"class C { final int x; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		"class C { static int Z; private final int x; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		"class C { private final int x; C(int x) { this.x = x; } public int getX() { return x; } public void run() {} }\n",
		"class C extends B { private final int x; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		"abstract class C { private final int x; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		"class C { private final int x; private final int y; C(int y, int x) { this.x = x; this.y = y; } }\n",
		"class C { private final int x; C(int x) throws Exception { this.x = x; } public int getX() { return x; } }\n",
		"class C { private final int x; C(int x) { this.x = x; run(); } public int getX() { return x; } }\n",
		"class C { private final int x; C(int x) { this.x = x; } public int getX() { return x + 1; } }\n",
		"class C { private final int x; public int getX() { return x; } }\n",
		// getter body returns a literal, not the field
		"class C { private final int x; C(int x) { this.x = x; } public int getX() { return 0; } }\n",
		// getter body has more than one statement
		"class C { private final int x; C(int x) { this.x = x; } public int getX() { log(); return x; } }\n",
		// isX accessor on a non-boolean field
		"class C { private final int x; C(int x) { this.x = x; } public int isX() { return x; } }\n",
		// getter maps to no declared field
		"class C { private final int x; C(int x) { this.x = x; } public int getZ() { return x; } }\n",
		// getter takes a parameter
		"class C { private final int x; C(int x) { this.x = x; } public int getX(int i) { return x; } }\n",
		// generic getter
		"class C { private final int x; C(int x) { this.x = x; } public <T> int getX() { return x; } }\n",
		// getter declares throws
		"class C { private final int x; C(int x) { this.x = x; } public int getX() throws Exception { return x; } }\n",
		// static getter
		"class C { private final int x; C(int x) { this.x = x; } public static int getX() { return x; } }\n",
		// field carrying an annotation
		"class C { @Deprecated private final int x; C(int x) { this.x = x; } public int getX() { return x; } }\n",
		// constructor parameter type differs from the field type
		"class C { private final int x; C(long x) { this.x = x; } public int getX() { return x; } }\n",
		// varargs constructor parameter
		"class C { private final int[] x; C(int... x) { this.x = x; } public int[] getX() { return x; } }\n",
		// more than one constructor
		"class C { private final int x; C(int x) { this.x = x; } C() { this.x = 0; } public int getX() { return x; } }\n",
		// a field assigned twice while another is never assigned
		"class C { private final int x; private final int y; C(int x, int y) { this.x = x; this.x = y; } }\n",
		// non-static inner class cannot be a record
		"class O { class C { private final int x; C(int x) { this.x = x; } public int getX() { return x; } } }\n",
	}
	for _, text := range cases {
		ctx := actionsSetup(text, nil)
		if a := recordAction(ctx.actionsAt("class C", 1)); a != nil {
			t.Errorf("unexpected action for %q", text)
		}
	}
}

func TestConvertClassToRecordFieldWithoutGetter(t *testing.T) {
	text := "class P {\n  private final int x;\n  private final int y;\n  P(int x, int y) { this.x = x; this.y = y; }\n  public int getX() { return x; }\n}\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class P", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	if got := apply(text, *action); got != "record P(int x, int y) {\n}\n" {
		t.Errorf("apply = %q", got)
	}
}

func TestConvertClassToRecordBareNameAssignment(t *testing.T) {
	text := "class P { private final int v; P(int v) { v = v; } public int getV() { return v; } }\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class P", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	if got := apply(text, *action); got != "record P(int v) {\n}\n" {
		t.Errorf("apply = %q", got)
	}
}

func TestConvertClassToRecordMultipleInterfaces(t *testing.T) {
	text := "class M implements A, B { private final int x; M(int x) { this.x = x; } public int getX() { return x; } }\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class M", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	if got := apply(text, *action); got != "record M(int x) implements A, B {\n}\n" {
		t.Errorf("apply = %q", got)
	}
}

func TestConvertClassToRecordStaticNested(t *testing.T) {
	text := "class Outer {\n  static class Inner { private final int x; Inner(int x) { this.x = x; } public int getX() { return x; } }\n}\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class Inner", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	want := "class Outer {\n  static record Inner(int x) {\n}\n}\n"
	if got := apply(text, *action); got != want {
		t.Errorf("apply = %q, want %q", got, want)
	}
}

func TestConvertClassToRecordRenamesSameFile(t *testing.T) {
	text := "class P { private final int x; P(int x) { this.x = x; } public int getX() { return x; } }\n" +
		"class Q { int m(P p) { return p.getX(); } }\n"
	ctx := actionsSetup(text, nil)
	action := recordAction(ctx.actionsAt("class P", 1))
	if action == nil {
		t.Fatal("expected a convert-to-record action")
	}
	want := "record P(int x) {\n}\nclass Q { int m(P p) { return p.x(); } }\n"
	if got := apply(text, *action); got != want {
		t.Errorf("apply = %q, want %q", got, want)
	}
}

func TestConvertClassToRecordNotOnRecordOrAway(t *testing.T) {
	rec := actionsSetup("record R(int x) {}\n", nil)
	if a := recordAction(rec.actionsAt("record R", 1)); a != nil {
		t.Error("unexpected action on a record")
	}
	imp := actionsSetup("import java.util.List;\nclass C { private final int x; C(int x){this.x=x;} }\n", nil)
	if a := recordAction(imp.actionsAt("import", 1)); a != nil {
		t.Error("unexpected action away from a class")
	}
}

func TestConvertClassToRecordNotWhenExtended(t *testing.T) {
	base := "class Base {\n  private final int x;\n  Base(int x) { this.x = x; }\n  public int getX() { return x; }\n}\n"
	ctx := actionsSetup(base, map[string]string{"file:///Sub.java": "class Sub extends Base {}\n"})
	if a := recordAction(ctx.actionsAt("class Base", 1)); a != nil {
		t.Error("unexpected action for an extended class")
	}
}

// --- use 'var' for a local variable ------------------------------------------

func varActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Use 'var' for local variable" {
			out = append(out, a)
		}
	}
	return out
}

func TestVarOfferedForConstructorCall(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.ArrayList<String> xs = new java.util.ArrayList<String>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := varActions(ctx.actionsAt("xs =", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m() {\n    var xs = new java.util.ArrayList<String>();\n  }\n}")
}

func TestVarOfferedForCast(t *testing.T) {
	text := "class T {\n  void m(Object o) {\n    String s = (String) o;\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := varActions(ctx.actionsAt("s =", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(Object o) {\n    var s = (String) o;\n  }\n}")
}

func TestVarOfferedForLiteralKeepsFinal(t *testing.T) {
	text := "class T {\n  void m() {\n    final int n = 42;\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := varActions(ctx.actionsAt("n =", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m() {\n    final var n = 42;\n  }\n}")
}

func TestVarNotOfferedForDiamond(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList<>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := varActions(ctx.actionsAt("xs =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestVarNotOfferedWhenAlreadyVar(t *testing.T) {
	text := "class T {\n  void m() {\n    var s = (String) null;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := varActions(ctx.actionsAt("s =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestVarNotOfferedForMethodCall(t *testing.T) {
	text := "class T {\n  int f() { return 1; }\n  void m() {\n    int n = f();\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := varActions(ctx.actionsAt("n =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestVarGatedOnRelease(t *testing.T) {
	text := "class T {\n  void m() {\n    String s = (String) null;\n  }\n}"
	ctx := actionsSetup(text, nil)
	nine, ten := 9, 10
	if got := varActions(ctx.actionsAt("s =", 1, &nine)); len(got) != 0 {
		t.Errorf("release 9: expected no action, got %+v", got)
	}
	if got := varActions(ctx.actionsAt("s =", 1, &ten)); len(got) != 1 {
		t.Errorf("release 10: expected 1 action, got %+v", got)
	}
}

// --- convert anonymous class to lambda ---------------------------------------

func lambdaActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Convert anonymous class to lambda" {
			out = append(out, a)
		}
	}
	return out
}

func TestLambdaConvertsRunnable(t *testing.T) {
	text := "class T {\n  Runnable r = new Runnable() {\n    public void run() { System.out.println(\"hi\"); }\n  };\n}"
	ctx := actionsSetup(text, nil)
	actions := lambdaActions(ctx.actionsAt("new Runnable", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  Runnable r = () -> { System.out.println(\"hi\"); };\n}")
}

func TestLambdaConvertsComparatorIgnoringDefaultAndStatic(t *testing.T) {
	text := "class T {\n  java.util.Comparator<String> c = new java.util.Comparator<String>() {\n    public int compare(String a, String b) { return 0; }\n  };\n}"
	ctx := actionsSetup(text, nil)
	actions := lambdaActions(ctx.actionsAt("new java.util.Comparator", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  java.util.Comparator<String> c = (a, b) -> { return 0; };\n}")
}

func TestLambdaNotOfferedForNonFunctionalInterface(t *testing.T) {
	text := "class T {\n  interface Two { void a(); void b(); }\n  Two t = new Two() { public void a() {} };\n}"
	ctx := actionsSetup(text, nil)
	if got := lambdaActions(ctx.actionsAt("new Two", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestLambdaNotOfferedWithExtraMember(t *testing.T) {
	text := "class T {\n  Runnable r = new Runnable() {\n    int x = 1;\n    public void run() {}\n  };\n}"
	ctx := actionsSetup(text, nil)
	if got := lambdaActions(ctx.actionsAt("new Runnable", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestLambdaNotOfferedWhenBodyUsesThis(t *testing.T) {
	text := "class T {\n  Runnable r = new Runnable() {\n    public void run() { this.hashCode(); }\n  };\n}"
	ctx := actionsSetup(text, nil)
	if got := lambdaActions(ctx.actionsAt("new Runnable", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestLambdaNotOfferedForNonInterface(t *testing.T) {
	text := "class T {\n  abstract static class A { abstract void go(); }\n  A a = new A() { void go() {} };\n}"
	ctx := actionsSetup(text, nil)
	if got := lambdaActions(ctx.actionsAt("new A", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestLambdaGatedOnRelease(t *testing.T) {
	text := "class T {\n  Runnable r = new Runnable() {\n    public void run() {}\n  };\n}"
	ctx := actionsSetup(text, nil)
	seven, eight := 7, 8
	if got := lambdaActions(ctx.actionsAt("new Runnable", 1, &seven)); len(got) != 0 {
		t.Errorf("release 7: expected no action, got %+v", got)
	}
	if got := lambdaActions(ctx.actionsAt("new Runnable", 1, &eight)); len(got) != 1 {
		t.Errorf("release 8: expected 1 action, got %+v", got)
	}
}

// --- convert instanceof + cast to a pattern binding --------------------------

func patternActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Replace cast with pattern binding" {
			out = append(out, a)
		}
	}
	return out
}

func TestPatternFoldsInstanceofAndCast(t *testing.T) {
	text := "class T {\n  void m(Object o) {\n    if (o instanceof String) {\n      String s = (String) o;\n      System.out.println(s);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := patternActions(ctx.actionsAt("instanceof", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(Object o) {\n    if (o instanceof String s) {\n      System.out.println(s);\n    }\n  }\n}")
}

func TestPatternNotOfferedWhenTypeDiffers(t *testing.T) {
	text := "class T {\n  void m(Object o) {\n    if (o instanceof CharSequence) {\n      String s = (String) o;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := patternActions(ctx.actionsAt("instanceof", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestPatternNotOfferedWhenOperandDiffers(t *testing.T) {
	text := "class T {\n  void m(Object o, Object p) {\n    if (o instanceof String) {\n      String s = (String) p;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := patternActions(ctx.actionsAt("instanceof", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestPatternNotOfferedWhenThenNotBlock(t *testing.T) {
	text := "class T {\n  void m(Object o) {\n    if (o instanceof String) return;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := patternActions(ctx.actionsAt("instanceof", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestPatternNotOfferedWhenPartialCondition(t *testing.T) {
	text := "class T {\n  void m(Object o, boolean b) {\n    if (o instanceof String && b) {\n      String s = (String) o;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := patternActions(ctx.actionsAt("instanceof", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestPatternNotOfferedWhenAlreadyPattern(t *testing.T) {
	text := "class T {\n  void m(Object o) {\n    if (o instanceof String s) {\n      System.out.println(s);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := patternActions(ctx.actionsAt("instanceof", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestPatternGatedOnRelease(t *testing.T) {
	text := "class T {\n  void m(Object o) {\n    if (o instanceof String) {\n      String s = (String) o;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	fifteen, sixteen := 15, 16
	if got := patternActions(ctx.actionsAt("instanceof", 1, &fifteen)); len(got) != 0 {
		t.Errorf("release 15: expected no action, got %+v", got)
	}
	if got := patternActions(ctx.actionsAt("instanceof", 1, &sixteen)); len(got) != 1 {
		t.Errorf("release 16: expected 1 action, got %+v", got)
	}
}

// --- use the diamond operator ------------------------------------------------

func diamondActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Use diamond operator" {
			out = append(out, a)
		}
	}
	return out
}

func TestDiamondOfferedOnTypedLocal(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList<String>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := diamondActions(ctx.actionsAt("xs =", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList<>();\n  }\n}")
}

func TestDiamondOfferedOnField(t *testing.T) {
	text := "class T {\n  java.util.Map<String, Integer> m = new java.util.HashMap<String, Integer>();\n}"
	ctx := actionsSetup(text, nil)
	actions := diamondActions(ctx.actionsAt("m =", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  java.util.Map<String, Integer> m = new java.util.HashMap<>();\n}")
}

func TestDiamondNotOfferedWhenRhsHasNoArgs(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList();\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := diamondActions(ctx.actionsAt("xs =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestDiamondNotOfferedWhenAlreadyDiamond(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList<>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := diamondActions(ctx.actionsAt("xs =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestDiamondNotOfferedForVar(t *testing.T) {
	text := "class T {\n  void m() {\n    var xs = new java.util.ArrayList<String>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := diamondActions(ctx.actionsAt("xs =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestDiamondNotOfferedWhenArgsDiffer(t *testing.T) {
	text := "class T {\n  void m() {\n    Object o = new java.util.ArrayList<String>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := diamondActions(ctx.actionsAt("o =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestDiamondNotOfferedForAnonymousBody(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList<String>() {};\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := diamondActions(ctx.actionsAt("xs =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestDiamondGatedOnRelease(t *testing.T) {
	text := "class T {\n  void m() {\n    java.util.List<String> xs = new java.util.ArrayList<String>();\n  }\n}"
	ctx := actionsSetup(text, nil)
	six, seven := 6, 7
	if got := diamondActions(ctx.actionsAt("xs =", 1, &six)); len(got) != 0 {
		t.Errorf("release 6: expected no action, got %+v", got)
	}
	if got := diamondActions(ctx.actionsAt("xs =", 1, &seven)); len(got) != 1 {
		t.Errorf("release 7: expected 1 action, got %+v", got)
	}
}

// --- convert a string accumulation to StringBuilder --------------------------

func sbActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Convert to StringBuilder" {
			out = append(out, a)
		}
	}
	return out
}

func TestStringBuilderConvertsLoopAccumulation(t *testing.T) {
	text := "class T {\n  String m(java.util.List<String> xs) {\n    String s = \"\";\n    for (String x : xs) {\n      s += x;\n    }\n    return s;\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := sbActions(ctx.actionsAt("s =", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  String m(java.util.List<String> xs) {\n    StringBuilder s = new StringBuilder();\n    for (String x : xs) {\n      s.append(x);\n    }\n    return s.toString();\n  }\n}")
}

func TestStringBuilderNotOfferedWithoutLoop(t *testing.T) {
	text := "class T {\n  String m() {\n    String s = \"\";\n    s += \"a\";\n    return s;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := sbActions(ctx.actionsAt("s =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestStringBuilderNotOfferedWhenReset(t *testing.T) {
	text := "class T {\n  String m(java.util.List<String> xs) {\n    String s = \"\";\n    for (String x : xs) s += x;\n    s = \"reset\";\n    return s;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := sbActions(ctx.actionsAt("s =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestStringBuilderNotOfferedWhenIdentityCompared(t *testing.T) {
	text := "class T {\n  String m(java.util.List<String> xs) {\n    String s = \"\";\n    for (String x : xs) s += x;\n    if (s == null) return \"\";\n    return s;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := sbActions(ctx.actionsAt("s =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestStringBuilderNotOfferedForNonEmptyInit(t *testing.T) {
	text := "class T {\n  String m(java.util.List<String> xs) {\n    String s = \"x\";\n    for (String x : xs) s += x;\n    return s;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := sbActions(ctx.actionsAt("s =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestStringBuilderNotOfferedWhenAppendReadsVariable(t *testing.T) {
	text := "class T {\n  String m(java.util.List<String> xs) {\n    String s = \"\";\n    for (String x : xs) s += s;\n    return s;\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := sbActions(ctx.actionsAt("s =", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

// --- convert a colon switch to an arrow switch -------------------------------

func arrowActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Convert to arrow switch" {
			out = append(out, a)
		}
	}
	return out
}

func TestArrowSwitchMergesLabelsAndBlocksReturns(t *testing.T) {
	text := "class T {\n  int m(int x) {\n    switch (x) {\n      case 1:\n        return 10;\n      case 2:\n      case 3:\n        return 20;\n      default:\n        return 0;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := arrowActions(ctx.actionsAt("switch", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  int m(int x) {\n    switch (x) {\n        case 1 -> {\n            return 10;\n        }\n        case 2, 3 -> {\n            return 20;\n        }\n        default -> {\n            return 0;\n        }\n    }\n  }\n}")
}

func TestArrowSwitchInlinesAndDropsBreak(t *testing.T) {
	text := "class T {\n  void m(int x) {\n    switch (x) {\n      case 1:\n        System.out.println(\"one\");\n        break;\n      default:\n        System.out.println(\"other\");\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := arrowActions(ctx.actionsAt("switch", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(int x) {\n    switch (x) {\n        case 1 -> System.out.println(\"one\");\n        default -> System.out.println(\"other\");\n    }\n  }\n}")
}

func TestArrowSwitchNotOfferedOnFallThrough(t *testing.T) {
	text := "class T {\n  void m(int x) {\n    switch (x) {\n      case 1:\n        foo();\n      case 2:\n        bar();\n        break;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := arrowActions(ctx.actionsAt("switch", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestArrowSwitchNotOfferedWhenBodyBreaksConditionally(t *testing.T) {
	text := "class T {\n  void m(int x, boolean y) {\n    switch (x) {\n      case 1:\n        if (y) break;\n        foo();\n        break;\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := arrowActions(ctx.actionsAt("switch", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestArrowSwitchNotOfferedWhenAlreadyArrow(t *testing.T) {
	text := "class T {\n  void m(int x) {\n    switch (x) {\n      case 1 -> foo();\n      default -> bar();\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := arrowActions(ctx.actionsAt("switch", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestArrowSwitchGatedOnRelease(t *testing.T) {
	text := "class T {\n  void m(int x) {\n    switch (x) {\n      case 1:\n        foo();\n        break;\n      default:\n        bar();\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	thirteen, fourteen := 13, 14
	if got := arrowActions(ctx.actionsAt("switch", 1, &thirteen)); len(got) != 0 {
		t.Errorf("release 13: expected no action, got %+v", got)
	}
	if got := arrowActions(ctx.actionsAt("switch", 1, &fourteen)); len(got) != 1 {
		t.Errorf("release 14: expected 1 action, got %+v", got)
	}
}

// --- merge catch clauses into a multi-catch ----------------------------------

func catchActions(actions []CodeActionResult) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range actions {
		if a.Title == "Merge catch clauses" {
			out = append(out, a)
		}
	}
	return out
}

func TestMultiCatchMergesIdenticalBodies(t *testing.T) {
	text := "class A extends Exception {}\nclass B extends Exception {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (A e) {\n      handle(e);\n    } catch (B e) {\n      handle(e);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := catchActions(ctx.actionsAt("catch", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class A extends Exception {}\nclass B extends Exception {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (A | B e) {\n      handle(e);\n    }\n  }\n}")
}

func TestMultiCatchMergesThreeClauses(t *testing.T) {
	text := "class A extends Exception {}\nclass B extends Exception {}\nclass C extends Exception {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (A e) {\n      log(e);\n    } catch (B e) {\n      log(e);\n    } catch (C e) {\n      log(e);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	actions := catchActions(ctx.actionsAt("catch", 1))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class A extends Exception {}\nclass B extends Exception {}\nclass C extends Exception {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (A | B | C e) {\n      log(e);\n    }\n  }\n}")
}

func TestMultiCatchNotOfferedWhenBodiesDiffer(t *testing.T) {
	text := "class A extends Exception {}\nclass B extends Exception {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (A e) {\n      handleA(e);\n    } catch (B e) {\n      handleB(e);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := catchActions(ctx.actionsAt("catch", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestMultiCatchNotOfferedWhenSubtype(t *testing.T) {
	text := "class Base extends Exception {}\nclass Sub extends Base {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (Sub e) {\n      handle(e);\n    } catch (Base e) {\n      handle(e);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	if got := catchActions(ctx.actionsAt("catch", 1)); len(got) != 0 {
		t.Errorf("expected no action, got %+v", got)
	}
}

func TestMultiCatchGatedOnRelease(t *testing.T) {
	text := "class A extends Exception {}\nclass B extends Exception {}\nclass T {\n  void m() {\n    try {\n      work();\n    } catch (A e) {\n      handle(e);\n    } catch (B e) {\n      handle(e);\n    }\n  }\n}"
	ctx := actionsSetup(text, nil)
	six, seven := 6, 7
	if got := catchActions(ctx.actionsAt("catch", 1, &six)); len(got) != 0 {
		t.Errorf("release 6: expected no action, got %+v", got)
	}
	if got := catchActions(ctx.actionsAt("catch", 1, &seven)); len(got) != 1 {
		t.Errorf("release 7: expected 1 action, got %+v", got)
	}
}

// Port of the Optional.ofNullable(x).ifPresent null-check tests in
// src/services/codeActions.test.ts (nikeee/cappu#42).

func nullCheckActions(ctx *actionCtx) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt("ifPresent", 1) {
		if a.Title == "Replace with null check" {
			out = append(out, a)
		}
	}
	return out
}

func TestNullCheckExpressionBodyLambda(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m(String s) {\n    Optional.ofNullable(s).ifPresent(v -> System.out.println(v));\n  }\n}"
	actions := nullCheckActions(actionsSetup(text, nil))
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.Optional;\nclass T {\n  void m(String s) {\n    if (s != null) { System.out.println(s); }\n  }\n}")
}

func TestNullCheckBlockBodyLambda(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m(String s) {\n    Optional.ofNullable(s).ifPresent(v -> { System.out.println(v); v.length(); });\n  }\n}"
	actions := nullCheckActions(actionsSetup(text, nil))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.Optional;\nclass T {\n  void m(String s) {\n    if (s != null) { System.out.println(s); s.length(); }\n  }\n}")
}

func TestNullCheckRenamesParam(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m(String s) {\n    Optional.ofNullable(s).ifPresent(s2 -> use(s2, s2.length()));\n  }\n}"
	actions := nullCheckActions(actionsSetup(text, nil))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.Optional;\nclass T {\n  void m(String s) {\n    if (s != null) { use(s, s.length()); }\n  }\n}")
}

func TestNullCheckDoesNotRenameFieldAccess(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  int v;\n  void m(String s, T o) {\n    Optional.ofNullable(s).ifPresent(v -> use(v, o.v));\n  }\n}"
	actions := nullCheckActions(actionsSetup(text, nil))
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.Optional;\nclass T {\n  int v;\n  void m(String s, T o) {\n    if (s != null) { use(s, o.v); }\n  }\n}")
}

func TestNullCheckNotOfferedForNonVariable(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m(String s) {\n    Optional.ofNullable(s.trim()).ifPresent(v -> System.out.println(v));\n  }\n}"
	if actions := nullCheckActions(actionsSetup(text, nil)); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

func TestNullCheckNotOfferedForMethodRef(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m(String s) {\n    Optional.ofNullable(s).ifPresent(System.out::println);\n  }\n}"
	if actions := nullCheckActions(actionsSetup(text, nil)); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

func TestNullCheckNotOfferedOutsideStatement(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  Runnable r(String s) {\n    return () -> Optional.ofNullable(s).ifPresent(v -> System.out.println(v));\n  }\n}"
	if actions := nullCheckActions(actionsSetup(text, nil)); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- size()/length() compared to 0/1 -> isEmpty()/!isEmpty() (nikeee/cappu#42) ---

func countCheckActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Replace with isEmpty() check" {
			out = append(out, a)
		}
	}
	return out
}

func TestCountCheckSizeEqualsZeroRewrites(t *testing.T) {
	text := "import java.util.List;\nimport java.util.ArrayList;\nclass T {\n  void m(List<String> xs) {\n    if (xs.size() == 0) {}\n  }\n}"
	actions := countCheckActions(actionsSetup(text, nil), "size()")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.List;\nimport java.util.ArrayList;\nclass T {\n  void m(List<String> xs) {\n    if (xs.isEmpty()) {}\n  }\n}")
}

func TestCountCheckSizeGreaterThanZeroRewrites(t *testing.T) {
	text := "import java.util.List;\nclass T {\n  void m(List<String> xs) {\n    if (xs.size() > 0) {}\n  }\n}"
	actions := countCheckActions(actionsSetup(text, nil), "size()")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.List;\nclass T {\n  void m(List<String> xs) {\n    if (!xs.isEmpty()) {}\n  }\n}")
}

func TestCountCheckLiteralOnLeftRewrites(t *testing.T) {
	text := "import java.util.List;\nclass T {\n  void m(List<String> xs) {\n    if (0 == xs.size()) {}\n  }\n}"
	actions := countCheckActions(actionsSetup(text, nil), "size()")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0],
		"import java.util.List;\nclass T {\n  void m(List<String> xs) {\n    if (xs.isEmpty()) {}\n  }\n}")
}

func TestCountCheckStringLengthRewrites(t *testing.T) {
	text := "class T {\n  void m(String s) {\n    if (s.length() == 0) {}\n  }\n}"
	actions := countCheckActions(actionsSetup(text, nil), "length()")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(String s) {\n    if (s.isEmpty()) {}\n  }\n}")
}

func TestCountCheckUnrecognizedComboNotOffered(t *testing.T) {
	text := "import java.util.List;\nclass T {\n  void m(List<String> xs) {\n    if (xs.size() == 2) {}\n  }\n}"
	if actions := countCheckActions(actionsSetup(text, nil), "size()"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- == / != on Strings -> equals() (nikeee/cappu#42) ---------------------------

func stringEqActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if strings.HasPrefix(a.Title, "Replace with") {
			out = append(out, a)
		}
	}
	return out
}

func TestStringEqSimpleIdentifiersRewrite(t *testing.T) {
	text := "class T {\n  void m(String a, String b) {\n    if (a == b) {}\n  }\n}"
	actions := stringEqActions(actionsSetup(text, nil), "a == b")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(String a, String b) {\n    if (a.equals(b)) {}\n  }\n}")
}

func TestStringNotEqRewritesNegated(t *testing.T) {
	text := "class T {\n  void m(String a, String b) {\n    if (a != b) {}\n  }\n}"
	actions := stringEqActions(actionsSetup(text, nil), "a != b")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(String a, String b) {\n    if (!a.equals(b)) {}\n  }\n}")
}

func TestStringEqParenthesizesNonPrimaryLeft(t *testing.T) {
	text := "class T {\n  void m(String a, String b, String c) {\n    if (a + b == c) {}\n  }\n}"
	actions := stringEqActions(actionsSetup(text, nil), "==")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(String a, String b, String c) {\n    if ((a + b).equals(c)) {}\n  }\n}")
}

func TestStringEqNotOfferedAgainstNull(t *testing.T) {
	text := "class T {\n  void m(String a) {\n    if (a == null) {}\n  }\n}"
	if actions := stringEqActions(actionsSetup(text, nil), "a == null"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

func TestStringEqNotOfferedForNonString(t *testing.T) {
	text := "class T {\n  void m(int a, int b) {\n    if (a == b) {}\n  }\n}"
	if actions := stringEqActions(actionsSetup(text, nil), "a == b"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- boxing constructors -> valueOf() (nikeee/cappu#42) --------------------------

func boxingActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Replace with valueOf()" {
			out = append(out, a)
		}
	}
	return out
}

func TestBoxingCtorIntegerRewrites(t *testing.T) {
	text := "class T {\n  void m() {\n    Integer i = new Integer(5);\n  }\n}"
	actions := boxingActions(actionsSetup(text, nil), "new Integer")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m() {\n    Integer i = Integer.valueOf(5);\n  }\n}")
}

func TestBoxingCtorBooleanRewrites(t *testing.T) {
	text := "class T {\n  void m() {\n    Boolean b = new Boolean(true);\n  }\n}"
	actions := boxingActions(actionsSetup(text, nil), "new Boolean")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m() {\n    Boolean b = Boolean.valueOf(true);\n  }\n}")
}

func TestBoxingCtorNotOfferedForNonBoxing(t *testing.T) {
	text := "import java.util.List;\nimport java.util.ArrayList;\nclass T {\n  void m() {\n    List<String> xs = new ArrayList<>();\n  }\n}"
	if actions := boxingActions(actionsSetup(text, nil), "new ArrayList"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- indexOf(...) != -1 -> contains(...) (nikeee/cappu#42) -----------------------

func indexOfActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Replace with contains()" {
			out = append(out, a)
		}
	}
	return out
}

func TestIndexOfNotEqualsRewrites(t *testing.T) {
	text := `class T {
  void m(String s) {
    if (s.indexOf("a") != -1) {}
  }
}`
	actions := indexOfActions(actionsSetup(text, nil), "indexOf")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], `class T {
  void m(String s) {
    if (s.contains("a")) {}
  }
}`)
}

func TestIndexOfEqualsRewritesNegated(t *testing.T) {
	text := `class T {
  void m(String s) {
    if (s.indexOf("a") == -1) {}
  }
}`
	actions := indexOfActions(actionsSetup(text, nil), "indexOf")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], `class T {
  void m(String s) {
    if (!s.contains("a")) {}
  }
}`)
}

func TestIndexOfLiteralOnLeftRewrites(t *testing.T) {
	text := `class T {
  void m(String s) {
    if (-1 != s.indexOf("a")) {}
  }
}`
	actions := indexOfActions(actionsSetup(text, nil), "indexOf")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], `class T {
  void m(String s) {
    if (s.contains("a")) {}
  }
}`)
}

func TestIndexOfNotOfferedForNonNegativeOne(t *testing.T) {
	text := `class T {
  void m(String s) {
    if (s.indexOf("a") != 0) {}
  }
}`
	if actions := indexOfActions(actionsSetup(text, nil), "indexOf"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- redundant new String(...) (nikeee/cappu#42) ---------------------------------

func newStringActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Remove redundant String wrapper" {
			out = append(out, a)
		}
	}
	return out
}

func TestNewStringEmptyRewrites(t *testing.T) {
	text := "class T {\n  void m() {\n    String s = new String();\n  }\n}"
	actions := newStringActions(actionsSetup(text, nil), "new String")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m() {\n    String s = \"\";\n  }\n}")
}

func TestNewStringArgUnwraps(t *testing.T) {
	text := "class T {\n  void m(String a) {\n    String b = new String(a);\n  }\n}"
	actions := newStringActions(actionsSetup(text, nil), "new String")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(String a) {\n    String b = a;\n  }\n}")
}

func TestNewStringFromBytesNotOffered(t *testing.T) {
	text := "class T {\n  void m(byte[] bs) {\n    String s = new String(bs);\n  }\n}"
	if actions := newStringActions(actionsSetup(text, nil), "new String"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- equals("") -> isEmpty() (nikeee/cappu#42) ------------------------------------

func equalsEmptyActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Replace with isEmpty()" {
			out = append(out, a)
		}
	}
	return out
}

func TestEqualsEmptyReceiverRewrites(t *testing.T) {
	text := "class T {\n  void m(String s) {\n    if (s.equals(\"\")) {}\n  }\n}"
	actions := equalsEmptyActions(actionsSetup(text, nil), "equals")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(String s) {\n    if (s.isEmpty()) {}\n  }\n}")
}

func TestEqualsEmptyArgNotOffered(t *testing.T) {
	text := "class T {\n  void m(String s) {\n    if (\"\".equals(s)) {}\n  }\n}"
	if actions := equalsEmptyActions(actionsSetup(text, nil), "equals"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- boxed reference == comparison -> equals() (nikeee/cappu#42 follow-up) -------

func boxedEqActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Replace with equals()" {
			out = append(out, a)
		}
	}
	return out
}

func TestBoxedEqSimpleIdentifiersRewrite(t *testing.T) {
	text := "class T {\n  void m(Integer a, Integer b) {\n    if (a == b) {}\n  }\n}"
	actions := boxedEqActions(actionsSetup(text, nil), "a == b")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(Integer a, Integer b) {\n    if (a.equals(b)) {}\n  }\n}")
}

func TestBoxedNotEqRewritesNegated(t *testing.T) {
	text := "class T {\n  void m(Integer a, Integer b) {\n    if (a != b) {}\n  }\n}"
	actions := boxedEqActions(actionsSetup(text, nil), "a != b")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(Integer a, Integer b) {\n    if (!a.equals(b)) {}\n  }\n}")
}

func TestBoxedEqNotOfferedAgainstNull(t *testing.T) {
	text := "class T {\n  void m(Integer a) {\n    if (a == null) {}\n  }\n}"
	if actions := boxedEqActions(actionsSetup(text, nil), "a == null"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

func TestBoxedEqNotOfferedWithPrimitive(t *testing.T) {
	text := "class T {\n  void m(Integer a, int b) {\n    if (a == b) {}\n  }\n}"
	if actions := boxedEqActions(actionsSetup(text, nil), "a == b"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- Optional.of(null) -> ofNullable (nikeee/cappu#42 follow-up) -----------------

func optionalOfNullActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Replace with Optional.ofNullable(null)" {
			out = append(out, a)
		}
	}
	return out
}

func TestOptionalOfNullRewrites(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m() {\n    Optional<String> o = Optional.of(null);\n  }\n}"
	actions := optionalOfNullActions(actionsSetup(text, nil), "Optional.of")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "import java.util.Optional;\nclass T {\n  void m() {\n    Optional<String> o = Optional.ofNullable(null);\n  }\n}")
}

func TestOptionalOfNonNullNotOffered(t *testing.T) {
	text := "import java.util.Optional;\nclass T {\n  void m() {\n    Optional<String> o = Optional.of(\"x\");\n  }\n}"
	if actions := optionalOfNullActions(actionsSetup(text, nil), "Optional.of"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- boolean literal comparison simplification (nikeee/cappu#42 follow-up) -------

func boolComparisonActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Simplify boolean comparison" {
			out = append(out, a)
		}
	}
	return out
}

func TestBoolComparisonEqualsTrueRewrites(t *testing.T) {
	text := "class T {\n  void m(boolean b) {\n    if (b == true) {}\n  }\n}"
	actions := boolComparisonActions(actionsSetup(text, nil), "b == true")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(boolean b) {\n    if (b) {}\n  }\n}")
}

func TestBoolComparisonEqualsFalseRewrites(t *testing.T) {
	text := "class T {\n  void m(boolean b) {\n    if (b == false) {}\n  }\n}"
	actions := boolComparisonActions(actionsSetup(text, nil), "b == false")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(boolean b) {\n    if (!b) {}\n  }\n}")
}

func TestBoolComparisonNegatedNonPrimaryParenthesized(t *testing.T) {
	text := "class T {\n  void m(boolean a, boolean b) {\n    if ((a || b) == false) {}\n  }\n}"
	actions := boolComparisonActions(actionsSetup(text, nil), "== false")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(boolean a, boolean b) {\n    if (!(a || b)) {}\n  }\n}")
}

func TestBoolComparisonNotOfferedForNonLiteral(t *testing.T) {
	text := "class T {\n  void m(int a, int b) {\n    if (a == b) {}\n  }\n}"
	if actions := boolComparisonActions(actionsSetup(text, nil), "a == b"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- if/else returning booleans -> return cond (nikeee/cappu#42 follow-up) -------

func ifElseBoolActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Simplify to return statement" {
			out = append(out, a)
		}
	}
	return out
}

func TestIfElseBoolTrueFalseRewrites(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    if (a) { return true; } else { return false; }\n  }\n}"
	actions := ifElseBoolActions(actionsSetup(text, nil), "if (a)")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  boolean m(boolean a) {\n    return a;\n  }\n}")
}

func TestIfElseBoolFalseTrueRewrites(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    if (a) { return false; } else { return true; }\n  }\n}"
	actions := ifElseBoolActions(actionsSetup(text, nil), "if (a)")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  boolean m(boolean a) {\n    return !a;\n  }\n}")
}

func TestIfElseBoolBracelessRewrites(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    if (a) return true; else return false;\n  }\n}"
	actions := ifElseBoolActions(actionsSetup(text, nil), "if (a)")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  boolean m(boolean a) {\n    return a;\n  }\n}")
}

func TestIfElseBoolSameValueNotOffered(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    if (a) { return true; } else { return true; }\n  }\n}"
	if actions := ifElseBoolActions(actionsSetup(text, nil), "if (a)"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- ternary with boolean literals (nikeee/cappu#42 follow-up) -------------------

func ternaryBoolActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Simplify boolean ternary" {
			out = append(out, a)
		}
	}
	return out
}

func TestTernaryBoolTrueFalseRewrites(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    return a ? true : false;\n  }\n}"
	actions := ternaryBoolActions(actionsSetup(text, nil), "a ? true")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  boolean m(boolean a) {\n    return a;\n  }\n}")
}

func TestTernaryBoolFalseTrueRewrites(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    return a ? false : true;\n  }\n}"
	actions := ternaryBoolActions(actionsSetup(text, nil), "a ? false")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  boolean m(boolean a) {\n    return !a;\n  }\n}")
}

func TestTernaryBoolSameValueNotOffered(t *testing.T) {
	text := "class T {\n  boolean m(boolean a) {\n    return a ? true : true;\n  }\n}"
	if actions := ternaryBoolActions(actionsSetup(text, nil), "a ? true"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

// --- collapsible nested if -> merge with && (nikeee/cappu#42 follow-up) ----------

func collapsibleIfActions(ctx *actionCtx, needle string) []CodeActionResult {
	var out []CodeActionResult
	for _, a := range ctx.actionsAt(needle, 1) {
		if a.Title == "Collapse nested if" {
			out = append(out, a)
		}
	}
	return out
}

func TestCollapsibleIfBracedRewrites(t *testing.T) {
	text := "class T {\n  void m(boolean a, boolean b) {\n    if (a) {\n      if (b) {\n        foo();\n      }\n    }\n  }\n}"
	actions := collapsibleIfActions(actionsSetup(text, nil), "if (a)")
	if len(actions) != 1 || actions[0].Kind != "quickfix" {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(boolean a, boolean b) {\n    if ((a) && (b)) {\n        foo();\n      }\n  }\n}")
}

func TestCollapsibleIfBracelessRewrites(t *testing.T) {
	text := "class T {\n  void m(boolean a, boolean b) {\n    if (a) if (b) foo();\n  }\n}"
	actions := collapsibleIfActions(actionsSetup(text, nil), "if (a)")
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	expectEdit(t, text, actions[0], "class T {\n  void m(boolean a, boolean b) {\n    if ((a) && (b)) foo();\n  }\n}")
}

func TestCollapsibleIfInnerElseNotOffered(t *testing.T) {
	text := "class T {\n  void m(boolean a, boolean b) {\n    if (a) { if (b) { foo(); } else { bar(); } }\n  }\n}"
	if actions := collapsibleIfActions(actionsSetup(text, nil), "if (a)"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

func TestCollapsibleIfOuterElseNotOffered(t *testing.T) {
	text := "class T {\n  void m(boolean a, boolean b) {\n    if (a) { if (b) { foo(); } } else { bar(); }\n  }\n}"
	if actions := collapsibleIfActions(actionsSetup(text, nil), "if (a)"); len(actions) != 0 {
		t.Errorf("actions = %+v", actions)
	}
}

func TestCollapsibleIfCommentNotOffered(t *testing.T) {
	before := "class T {\n  void m(boolean a, boolean b) {\n    if (a) {\n      // note\n      if (b) { foo(); }\n    }\n  }\n}"
	if actions := collapsibleIfActions(actionsSetup(before, nil), "if (a)"); len(actions) != 0 {
		t.Errorf("leading comment: actions = %+v", actions)
	}
	after := "class T {\n  void m(boolean a, boolean b) {\n    if (a) {\n      if (b) { foo(); }\n      // note\n    }\n  }\n}"
	if actions := collapsibleIfActions(actionsSetup(after, nil), "if (a)"); len(actions) != 0 {
		t.Errorf("trailing comment: actions = %+v", actions)
	}
}
