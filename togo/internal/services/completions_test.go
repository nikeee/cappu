package services

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
)

// Port of src/services/completions.test.ts.

func complete(text string) []CompletionItem {
	return completeWith(nil, text).Items
}

// completeWith completes at the /*|*/ marker of text, with files (name ->
// text) as further project files.
func completeWith(files map[string]string, text string) CompletionList {
	const marker = "/*|*/"
	offset := strings.Index(text, marker)
	clean := strings.Replace(text, marker, "", 1)
	program := compiler.NewProgram()
	compiler.LoadJdkStub(program)
	for name, content := range files {
		program.AddProjectFile(compiler.URI("file:///"+name), content)
	}
	program.SetOpenDocument("file:///T.java", clean, 1)
	checker := compiler.NewChecker(program)
	sf := program.GetSourceFile("file:///T.java")
	return GetCompletions(program, checker, sf, offset, nil)
}

// labeled returns the items with the label, in list order.
func labeled(items []CompletionItem, label string) []CompletionItem {
	var out []CompletionItem
	for _, it := range items {
		if it.Label == label {
			out = append(out, it)
		}
	}
	return out
}

// bySortText returns the labels in the order the client shows them.
func bySortText(items []CompletionItem) []string {
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b CompletionItem) int { return strings.Compare(a.SortText, b.SortText) })
	return labelsOf(sorted)
}

func labelsOf(items []CompletionItem) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.Label)
	}
	return out
}

func TestMemberCompletionListsMembers(t *testing.T) {
	items := complete("class P { int age; String name; } class U { void m(P p) { p./*|*/ } }")
	got := labelsOf(items)
	sort.Strings(got)
	want := []string{"age", "clone", "equals", "getClass", "hashCode", "name", "toString"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("members = %v, want %v", got, want)
	}
}

// Member completion must list a type's own members in source declaration order
// (matching the TS build's insertion-ordered SymbolTable), not the randomized
// order of a Go map and not alphabetical.
func TestMemberCompletionPreservesDeclarationOrder(t *testing.T) {
	labels := labelsOf(complete("class P { int zzz; int aaa; void mmm() {} } class U { void m(P p) { p./*|*/ } }"))
	indexOf := func(name string) int {
		for i, l := range labels {
			if l == name {
				return i
			}
		}
		return -1
	}
	z, a, m := indexOf("zzz"), indexOf("aaa"), indexOf("mmm")
	if z < 0 || a < 0 || m < 0 {
		t.Fatalf("missing own members in %v", labels)
	}
	if z >= a || a >= m {
		t.Errorf("own members should be in declaration order zzz,aaa,mmm; got %v", labels)
	}
}

func TestMemberCompletionIncompleteCode(t *testing.T) {
	labels := labelsOf(complete("class U { void m(String s) { s./*|*/ } }"))
	if !slices.Contains(labels, "length") || !slices.Contains(labels, "substring") {
		t.Errorf("expected length+substring, got %v", labels)
	}
}

func TestMemberCompletionUnknownReceiver(t *testing.T) {
	if items := complete("class U { void m() { mystery./*|*/ } }"); len(items) != 0 {
		t.Errorf("unknown receiver should yield no completions, got %v", labelsOf(items))
	}
}

func TestMemberCompletionPartialName(t *testing.T) {
	if !slices.Contains(labelsOf(complete("class U { void m(String s) { s.sub/*|*/ } }")), "substring") {
		t.Error("partial member name should still complete substring")
	}
	if !slices.Contains(labelsOf(complete("class C { String name; void m() { name.len/*|*/ } }")), "length") {
		t.Error("bare field receiver mid-token should complete length")
	}
}

func TestScopeCompletion(t *testing.T) {
	labels := labelsOf(complete("class Box { int field; void m(int param) { int local = 0; /*|*/ } }"))
	for _, want := range []string{"local", "param", "field", "Box", "String"} {
		if !slices.Contains(labels, want) {
			t.Errorf("scope completion missing %q (got %v)", want, labels)
		}
	}
}

func TestScopeCompletionBrokenCode(t *testing.T) {
	labels := labelsOf(complete("class C { void m(int p) { int x = ; /*|*/ } }"))
	if !slices.Contains(labels, "p") || !slices.Contains(labels, "x") {
		t.Errorf("broken-code scope completion missing p/x, got %v", labels)
	}
}

func TestCompletionKindsClassified(t *testing.T) {
	items := complete("class P { int age; String greet() { return null; } } class U { void m(P p) { p./*|*/ } }")
	byLabel := map[string]CompletionItemKind{}
	for _, it := range items {
		byLabel[it.Label] = it.Kind
	}
	if byLabel["age"] != CompletionItemKindField {
		t.Errorf("age kind = %d, want Field", byLabel["age"])
	}
	if byLabel["greet"] != CompletionItemKindMethod {
		t.Errorf("greet kind = %d, want Method", byLabel["greet"])
	}
}

func TestCompletionDeprecatedFlagged(t *testing.T) {
	items := complete("class P { @Deprecated int old; int cur; @Deprecated String gone() { return null; } String live() { return null; } }" +
		" class U { void m(P p) { p./*|*/ } }")
	byLabel := map[string]bool{}
	for _, it := range items {
		byLabel[it.Label] = it.Deprecated
	}
	for _, name := range []string{"old", "gone"} {
		if !byLabel[name] {
			t.Errorf("%s should be deprecated", name)
		}
	}
	for _, name := range []string{"cur", "live"} {
		if byLabel[name] {
			t.Errorf("%s should not be deprecated", name)
		}
	}
}

func TestClasspathResourceCompletion(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "cappu.json"), "{}\n")
	resDir := filepath.Join(dir, "src", "main", "resources")
	if err := os.MkdirAll(filepath.Join(resDir, "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(resDir, "messages.properties"), "x=1")
	mustWrite(t, filepath.Join(resDir, "db", "schema.sql"), "create")
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}

	src := "class C { void m() throws Exception { getClass().getResourceAsStream(\"/*|*/\"); } }"
	offset := strings.Index(src, "/*|*/")
	program := compiler.NewProgram()
	program.SetOpenDocument("file:///C.java", strings.Replace(src, "/*|*/", "", 1), 1)
	checker := compiler.NewChecker(program)
	sf := program.GetSourceFile("file:///C.java")

	items := GetCompletions(program, checker, sf, offset, cfg).Items
	got := labelsOf(items)
	sort.Strings(got)
	want := []string{"/db/schema.sql", "/messages.properties"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("resources = %v, want %v", got, want)
	}
	if len(items) > 0 && items[0].Kind != CompletionItemKindFile {
		t.Errorf("resource kind = %d, want File", items[0].Kind)
	}
}

// --- richer items (nikeee/cappu#90) -----------------------------------------

// Each overload is an item of its own: its signature is the detail, its call
// with a placeholder per parameter the snippet, and the overloads stay
// together in the order they are declared.
func TestCompletionOverloadsAreItemsOfTheirOwn(t *testing.T) {
	items := complete("class P { int add(int a, int b) { return a + b; } int add(int a) { return a; } int addend; }" +
		" class U { void m(P p) { p./*|*/ } }")
	adds := labeled(items, "add")
	if len(adds) != 2 {
		t.Fatalf("add items = %+v, want one per overload", adds)
	}
	want := [][2]string{{"int add(int a, int b)", "add(${1:a}, ${2:b})"}, {"int add(int a)", "add(${1:a})"}}
	for i, w := range want {
		if adds[i].Detail != w[0] || adds[i].Snippet != w[1] || adds[i].Kind != CompletionItemKindMethod {
			t.Errorf("overload %d = %+v, want detail %q snippet %q", i, adds[i], w[0], w[1])
		}
	}
	order := bySortText(items)
	at := slices.Index(order, "add")
	if at < 0 || order[at+1] != "add" || adds[0].SortText >= adds[1].SortText {
		t.Errorf("order %v: the add overloads should be adjacent, in declaration order", order)
	}
}

func TestCompletionDetailAndDocumentation(t *testing.T) {
	items := complete("package app;\n" +
		"class P {\n  /** The age in years. */\n  int age;\n  /** Says hello. */\n  String greet(String who) { return who; }\n" +
		"  /** First. */ int first, second;\n  void none() {}\n}\n" +
		"class U { void m(P p) { p./*|*/ } }")
	want := map[string][2]string{
		"age":    {"int", "The age in years."},
		"greet":  {"String greet(String who)", "Says hello."},
		"first":  {"int", "First."},
		"second": {"int", ""},
		"none":   {"void none()", ""},
	}
	for label, w := range want {
		got := labeled(items, label)
		if len(got) != 1 || got[0].Detail != w[0] || got[0].Documentation != w[1] {
			t.Errorf("%s = %+v, want detail %q documentation %q", label, got, w[0], w[1])
		}
	}
	scope := complete("package app;\nclass C { void m(int count) { /*|*/ } }")
	for label, detail := range map[string]string{"C": "app.C", "String": "java.lang.String", "count": "int"} {
		if got := labeled(scope, label); len(got) != 1 || got[0].Detail != detail {
			t.Errorf("%s = %+v, want detail %q", label, got, detail)
		}
	}
}

// No call snippet where the parentheses are there already, or for a method
// reference.
func TestCompletionNoCallSnippetBeforeParenOrAfterColons(t *testing.T) {
	for _, src := range []string{
		"class P { int add(int a) { return a; } } class U { void m(P p) { p.ad/*|*/(1); } }",
		"class P { int add(int a) { return a; } } class U { void m(P p) { p.ad/*|*/ (1); } }",
		"class U { int add(int a) { return a; } void m() { java.util.function.IntUnaryOperator f = this::ad/*|*/; } }",
	} {
		adds := labeled(complete(src), "add")
		if len(adds) != 1 || adds[0].Snippet != "" {
			t.Errorf("%s: add = %+v, want no snippet", src, adds)
		}
	}
}

func TestCompletionCallSnippetEscapesDollar(t *testing.T) {
	adds := labeled(complete("class P { void a$b(int x$y) {} } class U { void m(P p) { p./*|*/ } }"), "a$b")
	if len(adds) != 1 || adds[0].Snippet != `a\$b(${1:x\$y})` {
		t.Errorf("a$b = %+v, want the $ escaped", adds)
	}
}

// A type from a package the file does not import is offered once a prefix
// is typed, and selecting it adds the import.
func TestCompletionImportsTypeFromAnotherPackage(t *testing.T) {
	files := map[string]string{"util/Helper.java": "package util;\n/** Helps. */\npublic class Helper {}\n"}
	src := "package app;\n\nclass C { void m() { hel/*|*/ } }"
	list := completeWith(files, src)
	helpers := labeled(list.Items, "Helper")
	if len(helpers) != 1 {
		t.Fatalf("Helper items = %+v, want one", helpers)
	}
	h := helpers[0]
	if h.Detail != "util.Helper" || h.Documentation != "Helps." || h.Kind != CompletionItemKindClass {
		t.Errorf("Helper = %+v", h)
	}
	end := len("package app;")
	if want := []TextChange{{Start: end, End: end, NewText: "\n\nimport util.Helper;"}}; !slices.Equal(h.AdditionalChanges, want) {
		t.Errorf("Helper changes = %+v, want %+v", h.AdditionalChanges, want)
	}
	if list.Incomplete {
		t.Error("a list for a typed prefix is complete")
	}
	// The types that need an import come after the names in scope.
	order := bySortText(list.Items)
	if slices.Index(order, "Helper") < slices.Index(order, "String") {
		t.Errorf("order %v: Helper should follow the visible names", order)
	}

	// Not without a prefix: the list then says it is incomplete.
	blank := completeWith(files, "package app;\n\nclass C { void m() { /*|*/ } }")
	if len(labeled(blank.Items, "Helper")) != 0 || !blank.Incomplete {
		t.Errorf("blank: Helper offered or list complete (incomplete=%v)", blank.Incomplete)
	}
	// From the JDK too, after the last import.
	jdk := complete("import java.util.List;\nclass C { void m() { ArrayL/*|*/ } }")
	if got := labeled(jdk, "ArrayList"); len(got) != 1 || len(got[0].AdditionalChanges) != 1 ||
		got[0].AdditionalChanges[0] != (TextChange{Start: 22, End: 22, NewText: "\nimport java.util.ArrayList;"}) {
		t.Errorf("ArrayList = %+v", got)
	}
}

func TestCompletionNoImportForVisibleTypes(t *testing.T) {
	files := map[string]string{
		"util/Helper.java":   "package util;\npublic class Helper {}\n",
		"app/Handler.java":   "package app;\nclass Handler {}\n",
		"other/Handler.java": "package other;\npublic class Handler {}\n",
	}
	items := completeWith(files, "package app;\nimport util.Helper;\nclass C { void m() { H/*|*/ } }").Items
	for _, label := range []string{"Helper", "Handler"} {
		got := labeled(items, label)
		if len(got) != 1 || len(got[0].AdditionalChanges) != 0 {
			t.Errorf("%s = %+v, want the visible type alone, without an import", label, got)
		}
	}
	// A type parameter or local class of the name hides the other type.
	shadowed := completeWith(files, "package app;\nclass C<Helper> { void m() { Hel/*|*/ } }").Items
	if got := labeled(shadowed, "Helper"); len(got) != 1 || got[0].Kind != CompletionItemKindTypeParameter {
		t.Errorf("Helper = %+v, want only the type parameter", got)
	}
	// Nothing to import inside an import or package declaration.
	for _, src := range []string{"package app;\nimport Hel/*|*/;\nclass C {}", "package Hel/*|*/;\nclass C {}"} {
		if got := labeled(completeWith(files, src).Items, "Helper"); len(got) != 0 {
			t.Errorf("%q: Helper = %+v, want none", src, got)
		}
	}
}

// Names whose type fits where the completion goes rank first: a variable's
// initializer, an assignment's right side, a return value.
func TestCompletionExpectedTypeRanksFirst(t *testing.T) {
	const p = "class P { int age; String name; int size() { return 0; } String title() { return null; } void run() {} } "
	for _, tc := range []struct {
		src          string
		first, after []string
	}{
		{p + "class U { void m(P p) { String s = p./*|*/ } }", []string{"name", "title", "toString"}, []string{"age", "size", "run", "hashCode"}},
		{p + "class U { void m(P p) { String s = p.ti/*|*/ } }", []string{"name", "title"}, []string{"age", "size"}},
		{p + "class U { void m(P p) { int n; n = p./*|*/ } }", []string{"age", "size", "hashCode"}, []string{"name", "title", "run"}},
		{p + "class U { int m(P p) { return p./*|*/ } }", []string{"age", "size"}, []string{"name", "title"}},
		{"class U { String label; int count; void m() { String s = /*|*/ } }", []string{"label"}, []string{"count", "m"}},
		{"class U { String label; int count; void m() { String s = c/*|*/ } }", []string{"label"}, []string{"count"}},
		{"class U { String label; int count; int m() { return /*|*/ } }", []string{"count"}, []string{"label"}},
	} {
		order := bySortText(complete(tc.src))
		for _, a := range tc.first {
			for _, b := range tc.after {
				if i, j := slices.Index(order, a), slices.Index(order, b); i < 0 || j < 0 || i > j {
					t.Errorf("%s: %s should rank before %s in %v", tc.src, a, b, order)
				}
			}
		}
	}
}

// Without an expected type the list is alphabetical (ignoring case).
func TestCompletionSortsByName(t *testing.T) {
	order := bySortText(complete("class P { int zeta; int Alpha; int beta; } class U { void m(P p) { p./*|*/ } }"))
	if i, j, k := slices.Index(order, "Alpha"), slices.Index(order, "beta"), slices.Index(order, "zeta"); i > j || j > k {
		t.Errorf("order %v, want Alpha, beta, zeta", order)
	}
}

// Statement templates where a statement can start; `main` where a member
// can.
func TestCompletionTemplates(t *testing.T) {
	statements := []string{"sout", "fori", "foreach", "try"}
	for _, tc := range []struct {
		src  string
		want []string
		not  []string
	}{
		{"class C { void m() { /*|*/ } }", statements, []string{"main"}},
		{"class C { void m() { int x = 1; so/*|*/ } }", statements, []string{"main"}},
		{"class C { void m() { if (true) so/*|*/ } }", statements, nil},
		{"class C { /*|*/ }", []string{"main"}, statements},
		{"class C { int f; ma/*|*/ }", []string{"main"}, statements},
		{"class C { void m() { int x = /*|*/ } }", nil, append([]string{"main"}, statements...)},
		{"class C { void m() { int x = so/*|*/ } }", nil, append([]string{"main"}, statements...)},
		{"class C { public ma/*|*/ }", nil, []string{"main"}},
		{"class C { String ma/*|*/ }", nil, []string{"main"}},
		{"class C { void m(String s) { s./*|*/ } }", nil, append([]string{"main"}, statements...)},
	} {
		items := complete(tc.src)
		for _, label := range tc.want {
			got := labeled(items, label)
			if len(got) != 1 || got[0].Kind != CompletionItemKindSnippet || got[0].Snippet == "" {
				t.Errorf("%s: %s = %+v, want a template", tc.src, label, got)
			}
		}
		for _, label := range tc.not {
			for _, it := range labeled(items, label) {
				if it.Kind == CompletionItemKindSnippet {
					t.Errorf("%s: unexpected template %s", tc.src, label)
				}
			}
		}
	}
	if got := labeled(complete("class C { void m() { /*|*/ } }"), "sout"); len(got) == 1 && got[0].Snippet != "System.out.println($0);" {
		t.Errorf("sout snippet = %q", got[0].Snippet)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
