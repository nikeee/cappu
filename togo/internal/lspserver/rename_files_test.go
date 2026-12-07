package lspserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/lsp"
)

// Keeping a public top-level class and its file name in sync (nikeee/cappu#91):
// a rename of the class renames the file (RenameFile in documentChanges, when
// the client can apply it), and workspace/willRenameFiles renames the class
// when its file is renamed.

// renamingClient is the client capability that lets the server rename files.
var renamingClient = map[string]any{
	"capabilities": map[string]any{"workspace": map[string]any{"workspaceEdit": map[string]any{
		"documentChanges":    true,
		"resourceOperations": []string{"create", "rename", "delete"},
	}}},
}

// renameResult is a WorkspaceEdit with documentChanges kept raw (a mix of
// TextDocumentEdit and RenameFile).
type renameResult struct {
	Changes         map[string][]lsp.TextEdit `json:"changes"`
	DocumentChanges []json.RawMessage         `json:"documentChanges"`
}

type documentChange struct {
	Kind         string `json:"kind"`
	OldURI       string `json:"oldUri"`
	NewURI       string `json:"newUri"`
	Options      map[string]bool
	TextDocument *struct {
		URI     string `json:"uri"`
		Version *int   `json:"version"`
	} `json:"textDocument"`
	Edits []lsp.TextEdit `json:"edits"`
}

func rename(t *testing.T, c *testClient, uri, src, needle, newName string) renameResult {
	t.Helper()
	raw := c.request(t, "textDocument/rename", lsp.RenameParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
		Position:     posOf(src, needle),
		NewName:      newName,
	})
	var res renameResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return res
}

func documentChanges(t *testing.T, res renameResult) []documentChange {
	t.Helper()
	var out []documentChange
	for _, raw := range res.DocumentChanges {
		var dc documentChange
		if err := json.Unmarshal(raw, &dc); err != nil {
			t.Fatal(err)
		}
		out = append(out, dc)
	}
	return out
}

const fooSrc = "public class Foo {\n  static Foo make() { return new Foo(); }\n}\n"
const userSrc = "class User {\n  Foo f = Foo.make();\n}\n"

func TestServerRenamePublicClassRenamesFile(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Foo.java", fooSrc)
	openDoc(t, c, "file:///p/User.java", userSrc)

	res := rename(t, c, "file:///p/Foo.java", fooSrc, "Foo {", "Bar")
	if res.Changes != nil {
		t.Errorf("changes = %+v, want only documentChanges", res.Changes)
	}
	changes := documentChanges(t, res)
	if len(changes) != 3 {
		t.Fatalf("documentChanges = %+v, want two text edits and a rename", changes)
	}
	// Text edits first (they address the old URI), the file rename last.
	for i, want := range []string{"file:///p/Foo.java", "file:///p/User.java"} {
		dc := changes[i]
		if dc.Kind != "" || dc.TextDocument == nil || dc.TextDocument.URI != want {
			t.Fatalf("documentChanges[%d] = %+v, want the text edits of %s", i, dc, want)
		}
		if dc.TextDocument.Version == nil || *dc.TextDocument.Version != 1 {
			t.Errorf("%s: version = %v, want the open document's 1", want, dc.TextDocument.Version)
		}
		for _, e := range dc.Edits {
			if e.NewText != "Bar" {
				t.Errorf("%s: edit %+v, want Bar", want, e)
			}
		}
	}
	if n := len(changes[1].Edits); n != 2 {
		t.Errorf("User.java edits = %d, want 2 (the type and the qualifier)", n)
	}
	last := changes[2]
	if last.Kind != "rename" || last.OldURI != "file:///p/Foo.java" || last.NewURI != "file:///p/Bar.java" {
		t.Errorf("documentChanges[2] = %+v, want a rename of Foo.java to Bar.java", last)
	}
	// No overwrite, and no ignoreIfExists: should a file appear there before
	// the client applies the edit, the client reports the failure instead of
	// overwriting that file or silently skipping the rename.
	if len(last.Options) != 0 {
		t.Errorf("rename options = %v, want none", last.Options)
	}
}

// A class's constructors carry its name: renaming the class, or renaming at one
// of its constructors, renames them all, so the renamed class compiles in its
// renamed file. A method that only shares the name keeps it.
func TestServerRenameClassRenamesConstructors(t *testing.T) {
	src := "public class Foo {\n  public Foo() {}\n  Foo(int x) { this(); }\n  void Foo() {}\n  void use() { Foo(); this.Foo(); Runnable r = this::Foo; }\n  static Foo make() { return new Foo(); }\n}\n"
	user := "class User {\n  Foo f = new Foo(1);\n}\n"
	want := map[string]string{
		"file:///p/Foo.java":  "public class Bar {\n  public Bar() {}\n  Bar(int x) { this(); }\n  void Foo() {}\n  void use() { Foo(); this.Foo(); Runnable r = this::Foo; }\n  static Bar make() { return new Bar(); }\n}\n",
		"file:///p/User.java": "class User {\n  Bar f = new Bar(1);\n}\n",
	}
	for _, needle := range []string{"Foo {", "Foo() {}", "Foo(int"} {
		c := startTestServer(t)
		c.request(t, "initialize", renamingClient)
		openDoc(t, c, "file:///p/Foo.java", src)
		openDoc(t, c, "file:///p/User.java", user)
		changes := documentChanges(t, rename(t, c, "file:///p/Foo.java", src, needle, "Bar"))
		if len(changes) != 3 || changes[2].Kind != "rename" || changes[2].NewURI != "file:///p/Bar.java" {
			t.Fatalf("rename at %q: documentChanges = %+v, want the edits of both files and the file rename", needle, changes)
		}
		for _, dc := range changes[:2] {
			old := map[string]string{"file:///p/Foo.java": src, "file:///p/User.java": user}[dc.TextDocument.URI]
			if got := applyEdits(t, old, dc.Edits, true); got != want[dc.TextDocument.URI] {
				t.Errorf("rename at %q: %s = %q, want %q", needle, dc.TextDocument.URI, got, want[dc.TextDocument.URI])
			}
		}
	}

	// The file rename direction, for a record and its compact constructor.
	record := "public record Foo(int x) {\n  public Foo {\n  }\n}\n"
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Foo.java", record)
	res := willRename(t, c, "file:///p/Foo.java", "file:///p/Bar.java")
	if got, want := applyEdits(t, record, res.Changes["file:///p/Foo.java"], true), strings.ReplaceAll(record, "Foo", "Bar"); got != want {
		t.Errorf("record after willRenameFiles = %q, want %q", got, want)
	}
}

// Inside a type with an explicit constructor, the type's own simple name in
// expression position (`Foo.N`, `Foo.this`, `Foo::new`, `Color.RED`) resolves
// to the constructor symbol. Those uses are renamed with the type, from
// wherever the rename starts, and by a file rename.
func TestServerRenameClassRenamesSelfReferences(t *testing.T) {
	src := "public class Foo {\n  static int N = 1;\n  int x;\n  public Foo() {}\n  static int g() { return Foo.N; }\n  class In { int y = Foo.this.x; }\n  static java.util.function.Supplier<Foo> s() { return Foo::new; }\n}\n"
	user := "class User {\n  int n = Foo.N;\n  Foo f;\n  Object o = new Foo() { int h() { return Foo.N; } };\n}\n"
	want := map[string]string{
		"file:///p/Foo.java":  strings.ReplaceAll(src, "Foo", "Bar"),
		"file:///p/User.java": strings.ReplaceAll(user, "Foo", "Bar"),
	}
	docs := map[string]string{"file:///p/Foo.java": src, "file:///p/User.java": user}
	for _, start := range []struct{ uri, needle string }{
		{"file:///p/Foo.java", "Foo {"},
		{"file:///p/Foo.java", "Foo() {}"},
		{"file:///p/Foo.java", "Foo.N"},
		{"file:///p/Foo.java", "Foo::new"},
		{"file:///p/User.java", "Foo f"},
	} {
		c := startTestServer(t)
		c.request(t, "initialize", renamingClient)
		openDoc(t, c, "file:///p/Foo.java", src)
		openDoc(t, c, "file:///p/User.java", user)
		changes := documentChanges(t, rename(t, c, start.uri, docs[start.uri], start.needle, "Bar"))
		if len(changes) != 3 || changes[2].Kind != "rename" || changes[2].NewURI != "file:///p/Bar.java" {
			t.Fatalf("rename at %q: documentChanges = %+v, want the edits of both files and the file rename", start.needle, changes)
		}
		for _, dc := range changes[:2] {
			if got := applyEdits(t, docs[dc.TextDocument.URI], dc.Edits, true); got != want[dc.TextDocument.URI] {
				t.Errorf("rename at %q: %s = %q, want %q", start.needle, dc.TextDocument.URI, got, want[dc.TextDocument.URI])
			}
		}
	}

	enum := "public enum Color {\n  RED(1);\n  Color(int x) {}\n  static Color pick() { return Color.RED; }\n}\n"
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Color.java", enum)
	res := willRename(t, c, "file:///p/Color.java", "file:///p/Hue.java")
	if got, want := applyEdits(t, enum, res.Changes["file:///p/Color.java"], true), strings.ReplaceAll(enum, "Color", "Hue"); got != want {
		t.Errorf("enum after willRenameFiles = %q, want %q", got, want)
	}
}

// Constructors are not inherited (JLS 8.8): in a subclass the qualifier `Foo`
// names whichever Foo is in scope there, which need not be the superclass.
func TestServerRenameClassLeavesOtherTypeOfItsName(t *testing.T) {
	docs := map[string]string{
		"file:///p/a/Foo.java":  "package a;\npublic class Foo {\n  public static int N;\n  public Foo() {}\n}\n",
		"file:///p/b/Foo.java":  "package b;\npublic class Foo {\n  public static int N;\n}\n",
		"file:///p/c/Sub.java":  "package c;\nimport b.Foo;\nclass Sub extends a.Foo {\n  int g() { return Foo.N; }\n}\n",
		"file:///p/a/Sub2.java": "package a;\nclass Sub2 extends Foo {\n  int g() { return Foo.N; }\n}\n",
	}
	for _, tc := range []struct {
		name, uri, needle string
		want              map[string]string // per file; a file not listed stays
		renamed           string            // the file renamed to Bar.java
	}{
		{
			name: "the superclass", uri: "file:///p/a/Foo.java", needle: "Foo {",
			want: map[string]string{
				"file:///p/a/Foo.java":  "package a;\npublic class Bar {\n  public static int N;\n  public Bar() {}\n}\n",
				"file:///p/c/Sub.java":  "package c;\nimport b.Foo;\nclass Sub extends a.Bar {\n  int g() { return Foo.N; }\n}\n",
				"file:///p/a/Sub2.java": "package a;\nclass Sub2 extends Bar {\n  int g() { return Bar.N; }\n}\n",
			},
			renamed: "file:///p/a/Foo.java",
		},
		{
			name: "the imported class, at the qualifier", uri: "file:///p/c/Sub.java", needle: "Foo.N",
			want: map[string]string{
				"file:///p/b/Foo.java": "package b;\npublic class Bar {\n  public static int N;\n}\n",
				"file:///p/c/Sub.java": "package c;\nimport b.Bar;\nclass Sub extends a.Foo {\n  int g() { return Bar.N; }\n}\n",
			},
			renamed: "file:///p/b/Foo.java",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startTestServer(t)
			c.request(t, "initialize", renamingClient)
			// Declarations first: the resolver remembers a name it could not
			// resolve before the file declaring it was opened.
			for _, uri := range []string{"file:///p/a/Foo.java", "file:///p/b/Foo.java", "file:///p/c/Sub.java", "file:///p/a/Sub2.java"} {
				openDoc(t, c, uri, docs[uri])
			}
			changes := documentChanges(t, rename(t, c, tc.uri, docs[tc.uri], tc.needle, "Bar"))
			if len(changes) == 0 || changes[len(changes)-1].Kind != "rename" || changes[len(changes)-1].OldURI != tc.renamed {
				t.Fatalf("documentChanges = %+v, want %s renamed last", changes, tc.renamed)
			}
			edits := map[string][]lsp.TextEdit{}
			for _, dc := range changes[:len(changes)-1] {
				edits[dc.TextDocument.URI] = dc.Edits
			}
			for uri, src := range docs {
				want, ok := tc.want[uri]
				if !ok {
					want = src
				}
				if got := applyEdits(t, src, edits[uri], true); got != want {
					t.Errorf("%s = %q, want %q", uri, got, want)
				}
			}
		})
	}
}

const thisSrc = "public class Foo {\n  int Foo;\n  int x;\n  class In { int y = Foo.this.x; int h() { return Foo.super.hashCode(); } }\n  static java.util.function.Supplier<Foo> s() { return Foo::new; }\n}\n"

// The binder merges every member named like its type into one symbol: the
// constructors, and a field, enum constant, record component or method of that
// name. A rename changes only the member (or the type) it starts at; a record
// component and its accessor are one member.
func TestServerRenameMembersNamedLikeTheirType(t *testing.T) {
	fieldUser := "class User {\n  int g(Foo f) { return f.Foo; }\n}\n"
	for _, tc := range []struct {
		name, src, needle, newName string
		want                       map[string]string // per file; a file not listed stays
		renamesFile                bool
	}{
		{
			name: "field, renamed", src: "public class Foo {\n  int Foo;\n  Foo() { this.Foo = 1; }\n}\n", needle: "Foo;", newName: "count",
			want: map[string]string{
				"file:///p/Foo.java":  "public class Foo {\n  int count;\n  Foo() { this.count = 1; }\n}\n",
				"file:///p/User.java": "class User {\n  int g(Foo f) { return f.count; }\n}\n",
			},
		},
		{
			name: "class with a field, renamed", src: "public class Foo {\n  int Foo;\n  Foo() { this.Foo = 1; }\n}\n", needle: "Foo {", newName: "Bar",
			want: map[string]string{
				"file:///p/Foo.java":  "public class Bar {\n  int Foo;\n  Bar() { this.Foo = 1; }\n}\n",
				"file:///p/User.java": "class User {\n  int g(Bar f) { return f.Foo; }\n}\n",
			},
			renamesFile: true,
		},
		{
			name: "enum constant, renamed", src: "public enum Foo {\n  Foo;\n  Foo() {}\n}\n", needle: "Foo;", newName: "ONLY",
			want: map[string]string{"file:///p/Foo.java": "public enum Foo {\n  ONLY;\n  Foo() {}\n}\n"},
		},
		{
			name: "class with a method and no constructor, renamed", src: "public class Foo {\n  static int N;\n  void Foo() {}\n  int g() { Foo(); return Foo.N; }\n}\n", needle: "Foo {", newName: "Bar",
			want: map[string]string{
				"file:///p/Foo.java":  "public class Bar {\n  static int N;\n  void Foo() {}\n  int g() { Foo(); return Bar.N; }\n}\n",
				"file:///p/User.java": "class User {\n  void g(Bar f) { f.Foo(); }\n}\n",
			},
			renamesFile: true,
		},
		{
			name: "method, renamed", src: "public class Foo {\n  static int N;\n  Foo() {}\n  void Foo() {}\n  int g() { Foo(); return Foo.N; }\n}\n", needle: "Foo();", newName: "run",
			want: map[string]string{
				"file:///p/Foo.java":  "public class Foo {\n  static int N;\n  Foo() {}\n  void run() {}\n  int g() { run(); return Foo.N; }\n}\n",
				"file:///p/User.java": "class User {\n  void g(Foo f) { f.run(); }\n}\n",
			},
		},
		{
			name: "record component, renamed", src: "public record Foo(int Foo) {\n  int twice() { return Foo * 2 + Foo(); }\n}\n", needle: "Foo)", newName: "count",
			want: map[string]string{
				"file:///p/Foo.java":  "public record Foo(int count) {\n  int twice() { return count * 2 + count(); }\n}\n",
				"file:///p/User.java": "class User {\n  void g(Foo f) { f.count(); }\n}\n",
			},
		},
		{
			name: "record accessor, renamed", src: "public record Foo(int Foo) {\n  int twice() { return Foo * 2 + Foo(); }\n}\n", needle: "Foo(); }", newName: "count",
			want: map[string]string{
				"file:///p/Foo.java":  "public record Foo(int count) {\n  int twice() { return count * 2 + count(); }\n}\n",
				"file:///p/User.java": "class User {\n  void g(Foo f) { f.count(); }\n}\n",
			},
		},
		{
			name: "record with a component, renamed", src: "public record Foo(int Foo) {\n  int twice() { return Foo * 2 + Foo(); }\n}\n", needle: "Foo(int", newName: "Bar",
			want: map[string]string{
				"file:///p/Foo.java":  "public record Bar(int Foo) {\n  int twice() { return Foo * 2 + Foo(); }\n}\n",
				"file:///p/User.java": "class User {\n  void g(Bar f) { f.Foo(); }\n}\n",
			},
			renamesFile: true,
		},
		{
			name: "static field of a record, renamed", src: "public record Foo(int x) {\n  static int Foo = 1;\n  static void Foo() {}\n  static int g() { Foo(); return Foo; }\n}\n", needle: "Foo = 1", newName: "count",
			want: map[string]string{"file:///p/Foo.java": "public record Foo(int x) {\n  static int count = 1;\n  static void Foo() {}\n  static int g() { Foo(); return count; }\n}\n"},
		},
		{
			// Only a type name may stand before .this, .super and ::new, also
			// when a field has the type's name.
			name: "class with a field and qualified this, renamed", src: thisSrc, needle: "Foo {", newName: "Bar",
			want: map[string]string{
				"file:///p/Foo.java":  "public class Bar {\n  int Foo;\n  int x;\n  class In { int y = Bar.this.x; int h() { return Bar.super.hashCode(); } }\n  static java.util.function.Supplier<Bar> s() { return Bar::new; }\n}\n",
				"file:///p/User.java": "class User {\n  int g(Bar f) { return f.Foo; }\n}\n",
			},
			renamesFile: true,
		},
		{
			name: "field next to qualified this, renamed", src: thisSrc, needle: "Foo;", newName: "count",
			want: map[string]string{
				"file:///p/Foo.java":  strings.Replace(thisSrc, "int Foo;", "int count;", 1),
				"file:///p/User.java": "class User {\n  int g(Foo f) { return f.count; }\n}\n",
			},
		},
		{
			name: "nested class constructor, renamed", src: "public class Foo {\n  static class In {\n    In() {}\n    In make() { return new In(); }\n  }\n}\n", needle: "In() {}", newName: "Out",
			want: map[string]string{"file:///p/Foo.java": "public class Foo {\n  static class Out {\n    Out() {}\n    Out make() { return new Out(); }\n  }\n}\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := "class User {\n  void g(Foo f) { f.Foo(); }\n}\n"
			if strings.Contains(tc.src, "int Foo;") {
				user = fieldUser
			}
			c := startTestServer(t)
			c.request(t, "initialize", renamingClient)
			openDoc(t, c, "file:///p/Foo.java", tc.src)
			openDoc(t, c, "file:///p/User.java", user)
			docs := map[string]string{"file:///p/Foo.java": tc.src, "file:///p/User.java": user}
			res := rename(t, c, "file:///p/Foo.java", tc.src, tc.needle, tc.newName)
			edits := res.Changes
			if tc.renamesFile {
				changes := documentChanges(t, res)
				if len(changes) == 0 || changes[len(changes)-1].Kind != "rename" {
					t.Fatalf("documentChanges = %+v, want a file rename last", changes)
				}
				edits = map[string][]lsp.TextEdit{}
				for _, dc := range changes[:len(changes)-1] {
					edits[dc.TextDocument.URI] = dc.Edits
				}
			} else if res.DocumentChanges != nil {
				t.Fatalf("documentChanges = %s, want plain changes and no file rename", res.DocumentChanges)
			}
			for uri, src := range docs {
				want, ok := tc.want[uri]
				if !ok {
					want = src
				}
				if got := applyEdits(t, src, edits[uri], true); got != want {
					t.Errorf("%s = %q, want %q", uri, got, want)
				}
			}
		})
	}
}

// The class of `import static p.Consts.*` is renamed with the class, from
// either end.
func TestServerRenameClassInStaticImport(t *testing.T) {
	consts := "package p;\npublic final class Consts {\n  private Consts() {}\n  public static final int N = 1;\n}\n"
	user := "package q;\nimport static p.Consts.*;\nclass U {\n  int g() { return N; }\n}\n"
	docs := map[string]string{"file:///p/p/Consts.java": consts, "file:///p/q/U.java": user}
	want := map[string]string{
		"file:///p/p/Consts.java": strings.ReplaceAll(consts, "Consts", "Limits"),
		"file:///p/q/U.java":      strings.ReplaceAll(user, "Consts", "Limits"),
	}
	for _, start := range []struct{ uri, needle string }{
		{"file:///p/p/Consts.java", "Consts {"},
		{"file:///p/q/U.java", "Consts.*"},
	} {
		c := startTestServer(t)
		c.request(t, "initialize", renamingClient)
		openDoc(t, c, "file:///p/p/Consts.java", consts)
		openDoc(t, c, "file:///p/q/U.java", user)
		changes := documentChanges(t, rename(t, c, start.uri, docs[start.uri], start.needle, "Limits"))
		if len(changes) != 3 || changes[2].NewURI != "file:///p/p/Limits.java" {
			t.Fatalf("rename at %q: documentChanges = %+v, want the edits of both files and the file rename", start.needle, changes)
		}
		for _, dc := range changes[:2] {
			if got := applyEdits(t, docs[dc.TextDocument.URI], dc.Edits, true); got != want[dc.TextDocument.URI] {
				t.Errorf("rename at %q: %s = %q, want %q", start.needle, dc.TextDocument.URI, got, want[dc.TextDocument.URI])
			}
		}
	}
}

// Labels, case labels and annotation elements named like the enclosing class
// do not name it (the resolver meets the class's constructor there): renaming
// the class leaves them, and there is nothing to rename at them.
func TestServerRenameClassLeavesNamesThatAreNoType(t *testing.T) {
	src := "public class Foo {\n  Foo() {}\n  @Ann(Foo = 1)\n  int g(E e) {\n    Foo: for (;;) { break Foo; }\n    switch (e) { case Foo: return 1; default: return 0; }\n  }\n}\n"
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/E.java", "enum E { Foo, B }\n")
	openDoc(t, c, "file:///p/Ann.java", "@interface Ann { int Foo(); }\n")
	openDoc(t, c, "file:///p/Foo.java", src)
	changes := documentChanges(t, rename(t, c, "file:///p/Foo.java", src, "Foo {", "Bar"))
	if len(changes) != 2 || changes[1].Kind != "rename" {
		t.Fatalf("documentChanges = %+v, want the edits of Foo.java and the file rename", changes)
	}
	want := strings.Replace(strings.Replace(src, "class Foo", "class Bar", 1), "Foo() {}", "Bar() {}", 1)
	if got := applyEdits(t, src, changes[0].Edits, true); got != want {
		t.Errorf("Foo.java = %q, want %q", got, want)
	}
	for _, needle := range []string{"Foo:", "Foo; }", "Foo: return", "Foo = 1"} {
		pos := posOf(src, needle)
		if raw := c.request(t, "textDocument/prepareRename", lsp.TextDocumentPositionParams{TextDocument: lsp.TextDocumentIdentifier{URI: "file:///p/Foo.java"}, Position: pos}); string(raw) != "null" {
			t.Errorf("prepareRename at %q = %s, want null", needle, raw)
		}
		if res := rename(t, c, "file:///p/Foo.java", src, needle, "Bar"); res.Changes != nil || res.DocumentChanges != nil {
			t.Errorf("rename at %q = %+v, want null", needle, res)
		}
	}
}

// Renaming a class to its own name changes nothing on disk.
func TestServerRenamePublicClassToItsName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Foo.java")
	if err := os.WriteFile(path, []byte(fooSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	for _, uri := range []string{string(pathToURI(FsPath(path))), "file:///unsaved/Foo.java"} {
		openDoc(t, c, uri, fooSrc)
		if res := rename(t, c, uri, fooSrc, "Foo {", "Foo"); res.DocumentChanges != nil {
			t.Errorf("%s: documentChanges = %s, want plain changes and no file rename", uri, res.DocumentChanges)
		}
	}
}

// A type cannot be renamed to a name that is no TypeIdentifier.
func TestServerRenameTypeToRestrictedName(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Foo.java", fooSrc)
	for _, name := range []string{"var", "record", "yield", "sealed", "permits", "_"} {
		if got := renameError(t, c, "file:///p/Foo.java", fooSrc, "Foo {", name).Message; !strings.Contains(got, "'"+name+"'") {
			t.Errorf("rename to %s: error %q, want it to name %q", name, got, name)
		}
	}
}

// The parser reads a method without a return type as a constructor: renaming
// it renames that method, not the class it does not name.
func TestServerRenameMisnamedConstructor(t *testing.T) {
	src := "public class Foo {\n  foo() {}\n}\n"
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Foo.java", src)
	res := rename(t, c, "file:///p/Foo.java", src, "foo()", "bar")
	if res.DocumentChanges != nil {
		t.Fatalf("documentChanges = %s, want plain changes without a file rename", res.DocumentChanges)
	}
	if got, want := applyEdits(t, src, res.Changes["file:///p/Foo.java"], true), "public class Foo {\n  bar() {}\n}\n"; got != want {
		t.Errorf("Foo.java = %q, want %q", got, want)
	}
}

// Without documentChanges and the rename resource operation the client cannot
// rename the file: the class rename (constructors included) stays plain text
// edits.
func TestServerRenamePublicClassWithoutResourceOperations(t *testing.T) {
	src := "public class Foo {\n  Foo() {}\n  static Foo make() { return new Foo(); }\n}\n"
	for name, init := range map[string]any{
		"no capabilities":    lsp.InitializeParams{},
		"no documentChanges": map[string]any{"capabilities": map[string]any{"workspace": map[string]any{"workspaceEdit": map[string]any{"resourceOperations": []string{"rename"}}}}},
		"no rename":          map[string]any{"capabilities": map[string]any{"workspace": map[string]any{"workspaceEdit": map[string]any{"documentChanges": true, "resourceOperations": []string{"create", "delete"}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			c := startTestServer(t)
			c.request(t, "initialize", init)
			openDoc(t, c, "file:///p/Foo.java", src)
			res := rename(t, c, "file:///p/Foo.java", src, "Foo {", "Bar")
			if res.DocumentChanges != nil {
				t.Errorf("documentChanges = %s, want plain changes", res.DocumentChanges)
			}
			if got, want := applyEdits(t, src, res.Changes["file:///p/Foo.java"], true), strings.ReplaceAll(src, "Foo", "Bar"); got != want {
				t.Errorf("Foo.java = %q, want %q", got, want)
			}
		})
	}
}

// Every kind of public top-level type moves its file, also when the rename
// starts at a use in another file.
func TestServerRenamePublicTypeKindsRenameFile(t *testing.T) {
	for _, src := range []string{
		"public interface Foo {}\n",
		"public enum Foo { A }\n",
		"public record Foo(int x) {}\n",
		"public @interface Foo {}\n",
		"public abstract class Foo<T extends Comparable<T>> {}\n",
		"import java.util.List;\n\n@Deprecated\npublic final class Foo {}\n",
	} {
		c := startTestServer(t)
		c.request(t, "initialize", renamingClient)
		openDoc(t, c, "file:///p/Foo.java", src)
		use := "class User { Foo f; }\n"
		openDoc(t, c, "file:///p/User.java", use)
		changes := documentChanges(t, rename(t, c, "file:///p/User.java", use, "Foo", "Bar"))
		if len(changes) == 0 || changes[len(changes)-1].NewURI != "file:///p/Bar.java" {
			t.Errorf("%q: documentChanges = %+v, want the file renamed to Bar.java", src, changes)
		}
	}
}

// Only the public top-level class whose file is named after it moves its file.
func TestServerRenameWithoutFileRename(t *testing.T) {
	for _, tc := range []struct{ name, src, needle, newName string }{
		{"non-public class", "class Foo {}\n", "Foo", "Bar"},
		{"secondary top-level class", "public class Foo {}\nclass Helper {}\n", "Helper", "Aid"},
		{"file named differently", "public class Baz {}\n", "Baz", "Qux"},
		{"nested class", "public class Foo {\n  public static class Inner {}\n}\n", "Inner", "Outer"},
		{"member", "public class Foo {\n  int Foo2;\n}\n", "Foo2", "Bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startTestServer(t)
			c.request(t, "initialize", renamingClient)
			openDoc(t, c, "file:///p/Foo.java", tc.src)
			res := rename(t, c, "file:///p/Foo.java", tc.src, tc.needle, tc.newName)
			if res.DocumentChanges != nil || len(res.Changes["file:///p/Foo.java"]) == 0 {
				t.Errorf("rename = %+v, want plain changes and no file rename", res)
			}
		})
	}
}

// renameError sends a rename expected to fail and returns its error.
func renameError(t *testing.T, c *testClient, uri, src, needle, newName string) *lsp.ResponseError {
	t.Helper()
	c.send(t, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "textDocument/rename", "params": lsp.RenameParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri},
		Position:     posOf(src, needle),
		NewName:      newName,
	}})
	for msg := range c.incoming {
		if msg.idEquals(99) {
			if msg.Error == nil {
				t.Fatalf("rename result %s, want an error", msg.Result)
			}
			return msg.Error
		}
	}
	t.Fatal("connection closed before the rename response")
	return nil
}

// A file already at the new name is never overwritten, and the class is not
// renamed without its file either (javac would reject it): the rename fails
// with a message saying why.
func TestServerRenamePublicClassTargetExists(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Bar.java"), []byte("class Other {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	foo := string(pathToURI(FsPath(filepath.Join(dir, "Foo.java"))))
	openDoc(t, c, foo, fooSrc)
	err := renameError(t, c, foo, fooSrc, "Foo {", "Bar")
	if want := (lsp.ResponseError{Code: lsp.ErrRequestFailed, Message: "Cannot rename Foo to Bar: Bar.java already exists."}); *err != want {
		t.Errorf("error = %+v, want %+v", *err, want)
	}

	// Also when the target is only known to the server (an open, unsaved buffer).
	openDoc(t, c, "file:///q/Bar.java", "class Other {}\n")
	openDoc(t, c, "file:///q/Foo.java", fooSrc)
	if got := renameError(t, c, "file:///q/Foo.java", fooSrc, "Foo {", "Bar").Message; !strings.Contains(got, "already exists") {
		t.Errorf("error = %q, want the target to exist", got)
	}
}

// On a case-insensitive disk (macOS, Windows) the new name of a case-only
// rename is the old file itself: that is not a file in the way. A hard link
// stands in for such a disk here: both names are one file.
func TestServerRenamePublicClassCaseOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Foo.java")
	if err := os.WriteFile(path, []byte(fooSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "FOO.java")); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	foo := string(pathToURI(FsPath(path)))
	openDoc(t, c, foo, fooSrc)
	changes := documentChanges(t, rename(t, c, foo, fooSrc, "Foo {", "FOO"))
	if len(changes) == 0 {
		t.Fatal("no documentChanges")
	}
	last := changes[len(changes)-1]
	if last.Kind != "rename" || !strings.HasSuffix(last.NewURI, "/FOO.java") {
		t.Errorf("last document change = %+v, want a rename to FOO.java", last)
	}
}

// A file the client has not opened is addressed with version null: its
// content on disk is the one the edits apply to.
func TestServerRenamePublicClassUnopenedFileVersionNull(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{"Foo.java": fooSrc, "User.java": userSrc} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := startTestServer(t)
	init := map[string]any{"rootUri": string(pathToURI(FsPath(dir)))}
	init["capabilities"] = renamingClient["capabilities"]
	c.request(t, "initialize", init)
	foo := string(pathToURI(FsPath(filepath.Join(dir, "Foo.java"))))
	user := string(pathToURI(FsPath(filepath.Join(dir, "User.java"))))
	openDoc(t, c, foo, fooSrc)
	changes := documentChanges(t, rename(t, c, foo, fooSrc, "Foo {", "Bar"))
	versions := map[string]string{}
	for _, dc := range changes {
		if dc.TextDocument == nil {
			continue
		}
		v := "null"
		if dc.TextDocument.Version != nil {
			v = "open"
		}
		versions[dc.TextDocument.URI] = v
	}
	if versions[foo] != "open" || versions[user] != "null" {
		t.Errorf("versions = %v, want Foo.java open and User.java null", versions)
	}
	if len(changes) == 0 {
		t.Fatal("no documentChanges")
	}
	if last := changes[len(changes)-1]; last.Kind != "rename" || !strings.HasSuffix(last.NewURI, "/Bar.java") {
		t.Errorf("last document change = %+v, want the file rename", last)
	}
}

func TestServerAdvertisesWillRenameFiles(t *testing.T) {
	c := startTestServer(t)
	var res struct {
		Capabilities struct {
			Workspace struct {
				FileOperations struct {
					WillRename struct {
						Filters []struct {
							Scheme  string `json:"scheme"`
							Pattern struct {
								Glob    string `json:"glob"`
								Matches string `json:"matches"`
							} `json:"pattern"`
						} `json:"filters"`
					} `json:"willRename"`
				} `json:"fileOperations"`
			} `json:"workspace"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(c.request(t, "initialize", lsp.InitializeParams{}), &res); err != nil {
		t.Fatal(err)
	}
	filters := res.Capabilities.Workspace.FileOperations.WillRename.Filters
	if len(filters) != 1 || filters[0].Scheme != "file" || filters[0].Pattern.Glob != "**/*.java" || filters[0].Pattern.Matches != "file" {
		t.Errorf("willRename filters = %+v, want file:// **/*.java files", filters)
	}
}

func willRename(t *testing.T, c *testClient, oldURI, newURI string) renameResult {
	t.Helper()
	raw := c.request(t, "workspace/willRenameFiles", map[string]any{
		"files": []map[string]string{{"oldUri": oldURI, "newUri": newURI}},
	})
	var res renameResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return res
}

func TestServerWillRenameFilesRenamesClass(t *testing.T) {
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Foo.java", fooSrc)
	openDoc(t, c, "file:///p/User.java", userSrc)
	res := willRename(t, c, "file:///p/Foo.java", "file:///p/Bar.java")
	if res.DocumentChanges != nil {
		t.Errorf("documentChanges = %s, want plain changes (the client renames the file itself)", res.DocumentChanges)
	}
	// The edit is applied before the rename, so it addresses the old URI.
	if got, want := applyEdits(t, fooSrc, res.Changes["file:///p/Foo.java"], true), strings.ReplaceAll(fooSrc, "Foo", "Bar"); got != want {
		t.Errorf("Foo.java after the edit = %q, want %q", got, want)
	}
	if got, want := applyEdits(t, userSrc, res.Changes["file:///p/User.java"], true), strings.ReplaceAll(userSrc, "Foo", "Bar"); got != want {
		t.Errorf("User.java after the edit = %q, want %q", got, want)
	}
}

func TestServerWillRenameFilesLeavesClassAlone(t *testing.T) {
	for _, tc := range []struct{ name, src, newURI string }{
		{"not a Java identifier", fooSrc, "file:///p/Foo-copy.java"},
		{"starts with a digit", fooSrc, "file:///p/1Foo.java"},
		{"a keyword", fooSrc, "file:///p/class.java"},
		{"the underscore keyword", fooSrc, "file:///p/_.java"},
		{"var, not a type name", fooSrc, "file:///p/var.java"},
		{"record, not a type name", fooSrc, "file:///p/record.java"},
		{"yield, not a type name", fooSrc, "file:///p/yield.java"},
		{"sealed, not a type name", fooSrc, "file:///p/sealed.java"},
		{"permits, not a type name", fooSrc, "file:///p/permits.java"},
		{"no longer a .java file", fooSrc, "file:///p/Foo.txt"},
		{"moved, same name", fooSrc, "file:///q/Foo.java"},
		{"non-public class", "class Foo {}\n", "file:///p/Bar.java"},
		{"class named differently", "public class Baz {}\n", "file:///p/Bar.java"},
		// After a class rename the class is already Bar when the client renames the file.
		{"already in sync", strings.ReplaceAll(fooSrc, "Foo", "Bar"), "file:///p/Bar.java"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startTestServer(t)
			c.request(t, "initialize", renamingClient)
			openDoc(t, c, "file:///p/Foo.java", tc.src)
			if res := willRename(t, c, "file:///p/Foo.java", tc.newURI); res.Changes != nil || res.DocumentChanges != nil {
				t.Errorf("willRenameFiles = %+v, want null", res)
			}
		})
	}
	// A folder rename lists only the folder, never its files, also for a
	// folder whose name ends in .java.
	c := startTestServer(t)
	c.request(t, "initialize", renamingClient)
	openDoc(t, c, "file:///p/Foo.java", fooSrc)
	openDoc(t, c, "file:///p/lib.java/Foo.java", fooSrc)
	for _, oldURI := range []string{"file:///p", "file:///p/lib.java"} {
		if res := willRename(t, c, oldURI, "file:///p/Bar.java"); res.Changes != nil {
			t.Errorf("folder rename of %s = %+v, want null", oldURI, res)
		}
	}
}

// Files the editor has not opened (known from disk) are renamed too, and one
// request may rename several files. The client may spell a URI with more
// percent-escapes than the server does (VS Code escapes `+` and `@`).
func TestServerWillRenameFilesUnopenedAndSeveral(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a+b@c")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"Foo.java": fooSrc, "Baz.java": "public class Baz {}\n", "User.java": userSrc} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := startTestServer(t)
	c.request(t, "initialize", map[string]any{"rootUri": string(pathToURI(FsPath(dir)))})
	uri := func(name string) string { return string(pathToURI(FsPath(filepath.Join(dir, name)))) }
	clientURI := func(name string) string {
		return strings.NewReplacer("+", "%2B", "@", "%40").Replace(uri(name))
	}
	raw := c.request(t, "workspace/willRenameFiles", map[string]any{"files": []map[string]string{
		{"oldUri": clientURI("Foo.java"), "newUri": clientURI("Bar.java")},
		{"oldUri": uri("Baz.java"), "newUri": uri("Qux.java")},
	}})
	var res renameResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"Foo.java":  strings.ReplaceAll(fooSrc, "Foo", "Bar"),
		"Baz.java":  "public class Qux {}\n",
		"User.java": strings.ReplaceAll(userSrc, "Foo", "Bar"),
	} {
		src, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := applyEdits(t, string(src), res.Changes[uri(name)], true); got != want {
			t.Errorf("%s after willRenameFiles = %q, want %q", name, got, want)
		}
	}
}
