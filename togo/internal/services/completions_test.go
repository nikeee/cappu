package services

import (
	"fmt"
	"maps"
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
	return completeWithConfig(files, text, nil)
}

func completeWithConfig(files map[string]string, text string, cfg *config.Config) CompletionList {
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
	return GetCompletions(program, checker, sf, offset, cfg)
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

// A type that is not public cannot be imported from another package.
func TestCompletionImportsOnlyPublicTypes(t *testing.T) {
	files := map[string]string{
		"other/Hidden.java": "package other;\nclass Hidden {}\n",
		"other/Hint.java":   "package other;\npublic class Hint {}\n",
	}
	items := completeWith(files, "package app;\n\nclass C { void m() { Hi/*|*/ } }").Items
	if got := labeled(items, "Hidden"); len(got) != 0 {
		t.Errorf("Hidden = %+v, want none", got)
	}
	if got := labeled(items, "Hint"); len(got) != 1 || len(got[0].AdditionalChanges) != 1 {
		t.Errorf("Hint = %+v, want it with its import", got)
	}
	// The import keeps the file's line separator.
	crlf := completeWith(files, "package app;\r\n\r\nclass C { void m() { Hi/*|*/ } }").Items
	end := len("package app;")
	if got := labeled(crlf, "Hint"); len(got) != 1 ||
		!slices.Equal(got[0].AdditionalChanges, []TextChange{{Start: end, End: end, NewText: "\r\n\r\nimport other.Hint;"}}) {
		t.Errorf("Hint = %+v, want the import in CRLF", got)
	}
}

// More than 100 matching types to import: the first 100 by name, and the
// list says it is incomplete, so the client asks again as the prefix grows.
func TestCompletionCapsTypesToImport(t *testing.T) {
	files := map[string]string{"q/C.java": "package q;\npublic class C {}\n"}
	for i := range 150 {
		files[fmt.Sprintf("p/C%d.java", i)] = fmt.Sprintf("package p;\npublic class C%d {}\n", i)
	}
	imports := func(items []CompletionItem) []string {
		var out []string
		for _, it := range items {
			if len(it.AdditionalChanges) > 0 {
				out = append(out, it.Detail)
			}
		}
		return out
	}
	capped := completeWith(files, "package app;\n\nclass X { void m() { C/*|*/ } }")
	got := imports(capped.Items)
	if len(got) != 100 || !capped.Incomplete {
		t.Fatalf("%d types to import (incomplete=%v), want 100 and incomplete", len(got), capped.Incomplete)
	}
	if !slices.Contains(got, "q.C") {
		t.Errorf("the exact match q.C should be among the first 100: %v", got)
	}
	// the exact matches (java.util.List, q.List) come first whatever the case
	// of the others
	upper := map[string]string{"q/List.java": "package q;\npublic class List {}\n"}
	for i := range 120 {
		upper[fmt.Sprintf("p/LIST%d.java", i)] = fmt.Sprintf("package p;\npublic class LIST%d {}\n", i)
	}
	if got := imports(completeWith(upper, "package app;\n\nclass X { void m() { List/*|*/ } }").Items); len(got) != 100 ||
		!slices.Contains(got, "q.List") || slices.Index(got, "q.List") > slices.Index(got, "p.LIST0") {
		t.Errorf("%d types to import starting %v, want 100 with q.List before p.LIST0", len(got), got[:min(3, len(got))])
	}
	narrow := completeWith(files, "package app;\n\nclass X { void m() { C14/*|*/ } }")
	if got := imports(narrow.Items); len(got) != 11 || narrow.Incomplete {
		t.Errorf("C14: %v (incomplete=%v), want C14 and C140..C149, complete", got, narrow.Incomplete)
	}
}

// A subtype's method hides the method it overrides, not its supertypes'
// overloads; a method of an enclosing class is hidden by an inner class's
// method of the name (JLS 15.12.1).
func TestCompletionInheritedOverloads(t *testing.T) {
	const types = "class A { void f(String s) {} void g(int a) {} void h(int... a) {} } " +
		"class B extends A { void f(int x) {} @Override void g(int b) {} void h(int[] b) {} } "
	details := func(items []CompletionItem, label string) []string {
		var out []string
		for _, it := range labeled(items, label) {
			out = append(out, it.Detail)
		}
		return out
	}
	for _, src := range []string{
		types + "class U { void m(B b) { b./*|*/ } }",
		types + "class C extends B { void m() { /*|*/ } }",
	} {
		items := complete(src)
		for label, want := range map[string][]string{
			"f": {"void f(int x)", "void f(String s)"},
			"g": {"void g(int b)"},
			"h": {"void h(int[] b)"},
		} {
			if got := details(items, label); !slices.Equal(got, want) {
				t.Errorf("%s: %s = %v, want %v", src, label, got, want)
			}
		}
	}
	inner := complete("class Outer { void f(String s) {} class Inner { void f(int x) {} void m() { /*|*/ } } }")
	if got := details(inner, "f"); !slices.Equal(got, []string{"void f(int x)"}) {
		t.Errorf("f = %v, want the inner class's alone", got)
	}
	// A supertype's type variable stands for the subtype's type argument;
	// overloads of one class all stay.
	generic := complete("class Box<T> { void put(T t) {} <U extends Number> void f(U u) {} void f(Object o) {} } " +
		"class S extends Box<String> { void put(String s) {} } class U { void m(S s, String t) { s./*|*/ } }")
	if got := details(generic, "put"); !slices.Equal(got, []string{"void put(String s)"}) {
		t.Errorf("put = %v, want S's alone", got)
	}
	if got := details(generic, "f"); len(got) != 2 {
		t.Errorf("f = %v, want both overloads of Box", got)
	}
	if got := details(complete("class U { void m(String s) { s./*|*/ } }"), "compareTo"); !slices.Equal(got, []string{"int compareTo(String o)"}) {
		t.Errorf("String.compareTo = %v, want one", got)
	}
}

// What a method of a subtype does not override stays: a primitive is no
// type argument, a non-generic method overrides a generic one only with its
// erasure, a sibling supertype's type variable is not substituted by the
// other's method, and unresolved types are no match. A class's method does
// override an interface's of the same signature (JLS 8.4.8).
func TestCompletionOverloadsThatStay(t *testing.T) {
	for _, tc := range []struct {
		src, label string
		want       []string
	}{
		{"class Box<T> { void put(T t) {} } class B extends Box<Integer> { void put(int i) {} }",
			"put", []string{"void put(int i)", "void put(T t)"}},
		{"class A { <T> void f(T[] a) {} } class B extends A { void f(int[] a) {} }",
			"f", []string{"void f(int[] a)", "<T> void f(T[] a)"}},
		{"class Box<T> { void arr(T[] a) {} } class B extends Box<int[]> { void arr(int[][] a) {} }",
			"arr", []string{"void arr(int[][] a)"}},
		{"class A { <T> void f(T t) {} } class B extends A { void f(String s) {} }",
			"f", []string{"void f(String s)", "<T> void f(T t)"}},
		{"class A { <T> void f(T t) {} } class B extends A { void f(Object o) {} }",
			"f", []string{"void f(Object o)"}},
		{"class A { <T extends Number> void f(T t) {} } class B extends A { void f(Number n) {} }",
			"f", []string{"void f(Number n)"}},
		{"class A { void f(String s) {} } interface I<T> { void f(T t); } abstract class B extends A implements I<Integer> {}",
			"f", []string{"void f(String s)", "void f(T t)"}},
		{"class A { public void f() {} } interface I { default void f() {} } class B extends A implements I {}",
			"f", []string{"void f()"}},
		{"class A { void f(Foo x) {} } class B extends A { void f(Bar x) {} }",
			"f", []string{"void f(Bar x)", "void f(Foo x)"}},
		// a supertype's private method is not inherited
		{"class A { private void f(String s) {} } class B extends A { void f(int x) {} }",
			"f", []string{"void f(int x)"}},
	} {
		items := complete(tc.src + " class U { void m(B b) { b./*|*/ } }")
		var got []string
		for _, it := range labeled(items, tc.label) {
			got = append(got, it.Detail)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %s = %v, want %v", tc.src, tc.label, got, tc.want)
		}
	}
}

// Each overload says whether it is deprecated itself.
func TestCompletionOverloadDeprecation(t *testing.T) {
	for _, src := range []string{
		"class A { @Deprecated void f(String s) {} } class B extends A { void f(int x) {} }",
		"class B { void f(int x) {} @Deprecated void f(String s) {} }",
	} {
		items := complete(src + " class U { void m(B b) { b./*|*/ } }")
		got := map[string]bool{}
		for _, it := range labeled(items, "f") {
			got[it.Detail] = it.Deprecated
		}
		if want := map[string]bool{"void f(int x)": false, "void f(String s)": true}; !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", src, got, want)
		}
	}
}

// Nothing inside a comment or a literal, not after a dot either; next to
// one it is code again.
func TestCompletionNothingInCommentsAndLiterals(t *testing.T) {
	files := map[string]string{"util/Helper.java": "package util;\npublic class Helper {}\n"}
	for _, src := range []string{
		"package app;\nclass C { void m() { String s = \"Hel/*|*/\"; } }",
		"package app;\nclass C { void m() { String s = \"Hel/*|*/\n } }",
		"package app;\nclass C { void m() { char c = 's/*|*/'; } }",
		"package app;\nclass C { void m() { String s = \"\"\"\n so/*|*/\n\"\"\"; } }",
		"package app;\nclass C { void m() { String s = \"\"\"\n so/*|*/",
		"package app;\nclass C { void m() { String s = \"\"\"\n a \"\" so/*|*/\n\"\"\"; } }",
		"package app;\nclass C { void m() { String s = \"\\\"so/*|*/\"; } }",
		"package app;\nclass C { void m() { String s = \"abc so/*|*/",
		"package app;\nclass C { void m() { char c = 'so/*|*/",
		"package app;\nclass C { void m() { int x; // Hel/*|*/\n } }",
		"package app;\nclass C { void m() { int x; // a; so/*|*/\n } }",
		"package app;\nclass C { void m() { int x; /* a; so/*|*/ */ } }",
		"package app;\nclass C { void m() { /* a\n * b\n so/*|*/\n */ } }",
		"package app;\nclass C { void m() { /* never closed so/*|*/",
		"package app;\n/** see Hel/*|*/ */\nclass C { }",
		"package app;\nclass C { void m() { int x; // a; so/*|*/",
		"package app;\nclass C { void m() { foo(/* c/*|*/ */ 1); } }",
		// after a dot in text
		"package app;\nclass C { void m() { String s = \"see www./*|*/\"; } }",
		"package app;\nclass C { String name; void m() { // name./*|*/\n } }",
		"package app;\nclass C { String name; /** see name./*|*/ */ void m() {} }",
	} {
		if items := completeWith(files, src).Items; len(items) != 0 {
			t.Errorf("%q: %d items (%s, ...), want none", src, len(items), items[0].Label)
		}
	}
	for _, src := range []string{
		"package app;\nclass C { void m() { /* c */ so/*|*/ } }",
		"package app;\nclass C { void m() { /* a */ /* b */ so/*|*/ } }",
		"package app;\nclass C { void m() { /**/ so/*|*/ } }",
		"package app;\nclass C { void m() { String s = \"a\"; so/*|*/ } }",
		"package app;\nclass C { void m() { String s = \"a//b\"; so/*|*/ } }",
		"package app;\nclass C { void m() { String s = \"a/*b\"; so/*|*/ } }",
		"package app;\nclass C { void m() { char c = '\\''; so/*|*/ } }",
		"package app;\nclass C { void m() { char c = '\"'; so/*|*/ } }",
		"package app;\nclass C { void m() { String s = \"\"\"\n a \"\" b\n\"\"\"; so/*|*/ } }",
		"package app;\nclass C { void m() { int x = 1 / 2; so/*|*/ } }",
		"package app;\nclass C { void m() { // c\n so/*|*/ } }",
		"package app;\nclass C { void m() { so/*|*/ } } // tail",
	} {
		if got := labeled(completeWith(files, src).Items, "sout"); len(got) != 1 {
			t.Errorf("%q: sout = %+v, want the template", src, got)
		}
	}
	if got := labeled(completeWith(files, "package app;\nclass C { void m() { /* c */ Hel/*|*/ } }").Items, "Helper"); len(got) != 1 {
		t.Errorf("Helper = %+v, want it after the comment", got)
	}
	if got := labeled(complete("class C { void m() { String s = \"x\"./*|*/ } }"), "length"); len(got) != 1 {
		t.Errorf("length = %+v, want String's members after a closed literal", got)
	}
}

// main only where the type has no main(String[]) yet, never in an
// annotation type.
func TestCompletionMainTemplateWhereMissing(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want bool
	}{
		{"class C { public static void main(String[] args) {} ma/*|*/ }", false},
		{"class C { static void main(String... a) {} ma/*|*/ }", false},
		{"class C { void main(int x) {} ma/*|*/ }", true},
		{"class C { public static void main(String[] a) {} static class N { ma/*|*/ } }", true},
		{"@interface A { ma/*|*/ }", false},
		{"@interface A { /*|*/ }", false},
		{"interface I { ma/*|*/ }", true},
		{"enum E { A; ma/*|*/ }", true},
	} {
		got := false
		for _, it := range labeled(complete(tc.src), "main") {
			got = got || it.Kind == CompletionItemKindSnippet
		}
		if got != tc.want {
			t.Errorf("%s: main template offered = %v, want %v", tc.src, got, tc.want)
		}
	}
}

// foreach declares its variable with var, which needs Java 10: below that
// release it is left out.
func TestCompletionForeachNeedsVar(t *testing.T) {
	const src = "class C { void m() { /*|*/ } }"
	for _, tc := range []struct {
		json string
		want bool
	}{
		{`{"compilerOptions": {"release": 8}}`, false},
		{`{"compilerOptions": {"release": 10}}`, true},
		{`{}`, true},
	} {
		cfg, err := config.Parse([]byte(tc.json), filepath.Join(t.TempDir(), "cappu.json"))
		if err != nil {
			t.Fatal(err)
		}
		items := completeWithConfig(nil, src, cfg).Items
		if got := len(labeled(items, "foreach")) == 1; got != tc.want || len(labeled(items, "fori")) != 1 {
			t.Errorf("%s: foreach offered = %v, want %v (fori always)", tc.json, got, tc.want)
		}
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
