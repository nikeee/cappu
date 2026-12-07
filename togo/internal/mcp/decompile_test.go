package mcp

// The `decompile` tool beyond one whole class (#69): the classes of a jar, an
// outline, one member, and any jar path. The jars are built here from sources
// javac compiles.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
)

var accountSources = map[string]string{
	"p/Account.java": `package p;

public class Account {
  private long cents;

  public long deposit(long amount) {
    cents += amount;
    return cents;
  }

  public long deposit(String amount) {
    return deposit(Long.parseLong(amount));
  }

  public static class Rule {
    boolean allows(long amount) {
      return amount < 100;
    }
  }

  private enum Kind { SAVINGS }

  Object anonymous() {
    return new Object() {};
  }
}
`,
	"p/util/Text.java": "package p.util; public interface Text { String shout(String text); }",
	"Top.java":         "record Top(int x) {}",
}

// compileClasses runs javac over sources (path -> text) and returns the
// classes it wrote, by entry name (`p/Account.class`).
func compileClasses(t *testing.T, sources map[string]string) map[string][]byte {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("no javac")
	}
	src, out := t.TempDir(), t.TempDir()
	args := []string{"-d", out}
	for name, text := range sources {
		path := filepath.Join(src, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	if output, err := exec.Command("javac", args...).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, output)
	}
	classes := map[string][]byte{}
	err := filepath.WalkDir(out, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(out, path)
		classes[filepath.ToSlash(rel)] = mustRead(t, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return classes
}

// writeJarFile packs entries into a jar at a fresh path.
func writeJarFile(t *testing.T, entries map[string][]byte) string {
	t.Helper()
	var inputs []compiler.ZipEntryInput
	for name, b := range entries {
		inputs = append(inputs, compiler.ZipEntryInput{Name: name, Bytes: b})
	}
	path := filepath.Join(t.TempDir(), "account.jar")
	if err := os.WriteFile(path, compiler.WriteZip(inputs), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// decompileResult calls the tool and reads its result.
func decompileResult(t *testing.T, c *mcpTestClient, args map[string]any) DecompileResult {
	t.Helper()
	text, isError := callTool(t, c, "decompile", args)
	if isError {
		t.Fatalf("decompile(%v) = %s", args, text)
	}
	var result DecompileResult
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf("decompile(%v) is no result: %v\n%s", args, err, text)
	}
	return result
}

func TestMcpDecompileListsTheClassesOfAJar(t *testing.T) {
	classes := compileClasses(t, accountSources)
	classes["p/Garbage.class"] = []byte("not a class")
	classes["README.txt"] = []byte("hello")
	jar := writeJarFile(t, classes)
	// No project: the jar is any file, not one on a classPath.
	c := startMcpTestServer(t, nil)

	got := decompileResult(t, c, map[string]any{"jar": jar})
	want := []JarClassInfo{
		{"Top", "record", "package"},
		{"p.Account", "class", "public"},
		{"p.Account$Kind", "enum", "private"},
		{"p.Account$Rule", "class", "public"},
		{"p.util.Text", "interface", "public"},
	}
	if !reflect.DeepEqual(got.Classes, want) || got.Source != "" {
		t.Errorf("classes = %+v, source %q\nwant %+v", got.Classes, got.Source, want)
	}
	if len(got.Problems) != 1 || got.Problems[0] != "p/Garbage.class: not a class file" {
		t.Errorf("problems = %q", got.Problems)
	}
	for pattern, want := range map[string][]string{
		"p.*":      {"p.Account", "p.Account$Kind", "p.Account$Rule"},
		"p.**":     {"p.Account", "p.Account$Kind", "p.Account$Rule", "p.util.Text"},
		"*":        {"Top"},
		"p.util.*": {"p.util.Text"},
		"q.*":      {},
	} {
		got := decompileResult(t, c, map[string]any{"jar": jar, "className": pattern})
		names := []string{}
		for _, one := range got.Classes {
			names = append(names, one.Name)
		}
		if !reflect.DeepEqual(names, want) || got.Classes == nil {
			t.Errorf("%s: classes = %v, want %v", pattern, names, want)
		}
	}
	for _, args := range []map[string]any{
		{"jar": jar, "outline": true}, {"jar": jar, "disasm": true}, {"jar": jar, "member": "x"}, {"jar": jar, "className": "p.*", "outline": true},
	} {
		if text, isError := callTool(t, c, "decompile", args); !isError || !strings.Contains(text, "outline, disasm and member need the className of one class") {
			t.Errorf("decompile(%v) = %s, isError=%v", args, text, isError)
		}
	}
}

func TestMcpDecompileReadsAClassOfAnyJar(t *testing.T) {
	jar := writeJarFile(t, compileClasses(t, accountSources))
	c := startMcpTestServer(t, nil)
	got := decompileResult(t, c, map[string]any{"jar": jar, "className": "p.Account"})
	// The classes beside it come out of the same jar: Rule is written inside.
	for _, want := range []string{"package p;", "public class Account {", "public static class Rule {", "this.cents = this.cents + "} {
		if !strings.Contains(got.Source, want) {
			t.Errorf("source is missing %q:\n%s", want, got.Source)
		}
	}
	if got.Classes != nil {
		t.Errorf("a class came with a listing: %+v", got.Classes)
	}
	got = decompileResult(t, c, map[string]any{"jar": jar, "className": "p.Account$Rule", "disasm": true})
	if !strings.Contains(got.Source, "class p.Account$Rule {") || !strings.Contains(got.Source, "Code:") {
		t.Errorf("disasm:\n%s", got.Source)
	}
	// A path relative to the server's working directory is one too.
	t.Chdir(filepath.Dir(jar))
	got = decompileResult(t, c, map[string]any{"jar": "account.jar", "className": "Top"})
	if !strings.Contains(got.Source, "record Top(int x)") {
		t.Errorf("relative jar:\n%s", got.Source)
	}

	for want, args := range map[string]map[string]any{
		"class p.Missing not found in " + jar:    {"jar": jar, "className": "p.Missing"},
		"nope.jar: no such file or directory":    {"jar": filepath.Join(t.TempDir(), "nope.jar")},
		"give exactly one of file or className":  {"jar": jar, "file": jar},
		"Account.class: no such file or directo": {"file": "Account.class", "outline": true},
	} {
		if text, isError := callTool(t, c, "decompile", args); !isError || !strings.Contains(text, want) {
			t.Errorf("decompile(%v) = %s, isError=%v, want %q", args, text, isError, want)
		}
	}
	notAJar := filepath.Join(t.TempDir(), "broken.jar")
	if err := os.WriteFile(notAJar, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, isError := callTool(t, c, "decompile", map[string]any{"jar": notAJar}); !isError || !strings.Contains(text, "broken.jar: not a jar file") {
		t.Errorf("decompile(broken jar) = %s, isError=%v", text, isError)
	}
}

// An application jar keeps its classes under a prefix; they are still found
// by their names.
func TestMcpDecompileReadsAClassUnderAPrefix(t *testing.T) {
	prefixed := map[string][]byte{}
	for name, b := range compileClasses(t, accountSources) {
		prefixed["BOOT-INF/classes/"+name] = b
	}
	c := startMcpTestServer(t, nil)
	got := decompileResult(t, c, map[string]any{"jar": writeJarFile(t, prefixed), "className": "p.Account"})
	if !strings.Contains(got.Source, "public static class Rule {") {
		t.Errorf("source:\n%s", got.Source)
	}
}

func TestMcpDecompileOutline(t *testing.T) {
	classes := compileClasses(t, accountSources)
	jar := writeJarFile(t, classes)
	c := startMcpTestServer(t, nil)
	whole := decompileResult(t, c, map[string]any{"jar": jar, "className": "p.Account"}).Source
	got := decompileResult(t, c, map[string]any{"jar": jar, "className": "p.Account", "outline": true}).Source
	for _, want := range []string{
		"public class Account {", "private long cents;", "public long deposit(long arg0) {", "public long deposit(java.lang.String arg0) {",
		"public static class Rule {", "boolean allows(long arg0) {", "/* left out */",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the outline is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "return") || strings.Contains(got, "parseLong") || len(got) >= len(whole) {
		t.Errorf("the outline holds bodies:\n%s", got)
	}
	// Laid out by the formatter, like the whole source.
	if !strings.Contains(got, "\n  public long deposit(long arg0) {\n    /* left out */\n  }\n") {
		t.Errorf("the outline is not formatted:\n%s", got)
	}
	// From a class file as well.
	file := filepath.Join(t.TempDir(), "Account.class")
	if err := os.WriteFile(file, classes["p/Account.class"], 0o644); err != nil {
		t.Fatal(err)
	}
	if got := decompileResult(t, c, map[string]any{"file": file, "outline": true}).Source; !strings.Contains(got, "/* left out */") {
		t.Errorf("outline of a file:\n%s", got)
	}
	for _, args := range []map[string]any{
		{"file": file, "outline": true, "disasm": true}, {"file": file, "outline": true, "member": "deposit"},
	} {
		if text, isError := callTool(t, c, "decompile", args); !isError || !strings.Contains(text, "outline goes with neither disasm nor member") {
			t.Errorf("decompile(%v) = %s, isError=%v", args, text, isError)
		}
	}
}

func TestMcpDecompileOneMember(t *testing.T) {
	classes := compileClasses(t, accountSources)
	jar := writeJarFile(t, classes)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, jar, filepath.Join(dir, "lib", "account.jar"))
	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{"lib"}
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)
	file := filepath.Join(t.TempDir(), "Account.class")
	if err := os.WriteFile(file, classes["p/Account.class"], 0o644); err != nil {
		t.Fatal(err)
	}

	const long, text = "public long deposit(long arg0) {", "public long deposit(java.lang.String arg0) {"
	for _, one := range []struct {
		args       map[string]any
		with, none []string
	}{
		// Every overload of a name, on the classPath, as `Type#method`.
		{map[string]any{"className": "p.Account#deposit"}, []string{long, text}, []string{"Rule", "private long cents"}},
		{map[string]any{"className": "p.Account#deposit(String)"}, []string{text, "parseLong"}, []string{long}},
		{map[string]any{"className": "p.Account#deposit(J)J"}, []string{long}, []string{text}},
		{map[string]any{"className": "p.Account", "member": "deposit(long)"}, []string{long}, []string{text}},
		{map[string]any{"jar": jar, "className": "p.Account#deposit(java.lang.String)"}, []string{text}, []string{long}},
		{map[string]any{"jar": jar, "className": "p.Account$Rule", "member": "allows"}, []string{"boolean allows(long arg0) {"}, nil},
		{map[string]any{"file": file, "member": "deposit(long)"}, []string{"package p;", "public class Account {", "\n  " + long + "\n"}, []string{text}},
		// The listing of one method.
		{map[string]any{"file": file, "member": "deposit(String)", "disasm": true},
			[]string{"public class p.Account {", "public long deposit(java.lang.String);", "invokestatic"}, []string{"deposit(long);", "lreturn\n\n"}},
	} {
		got := decompileResult(t, c, one.args).Source
		for _, want := range one.with {
			if !strings.Contains(got, want) {
				t.Errorf("decompile(%v) is missing %q:\n%s", one.args, want, got)
			}
		}
		for _, not := range one.none {
			if strings.Contains(got, not) {
				t.Errorf("decompile(%v) holds %q:\n%s", one.args, not, got)
			}
		}
	}
	for want, args := range map[string]map[string]any{
		"p.Account: no method missing in p.Account":                         {"className": "p.Account#missing"},
		"no deposit(int) in p.Account; it has deposit(long), deposit(java.": {"className": "p.Account#deposit(int)"},
		"give the member once":                                              {"className": "p.Account#deposit", "member": "deposit"},
		"Type#method needs a class and a method name":                       {"className": "p.Account#"},
		`#deposit\": Type#method needs a class and a method name`:           {"file": file, "className": "#deposit"},
	} {
		if text, isError := callTool(t, c, "decompile", args); !isError || !strings.Contains(text, want) {
			t.Errorf("decompile(%v) = %s, isError=%v, want %q", args, text, isError, want)
		}
	}
}

// A module descriptor comes back as its declaration, whole or as an outline,
// and is in the listing as what it is.
func TestMcpDecompileModuleInfo(t *testing.T) {
	jar := writeJarFile(t, compileClasses(t, map[string]string{
		"module-info.java": "module cappu.test.mod { exports p; }",
		"p/A.java":         "package p; public class A {}",
	}))
	c := startMcpTestServer(t, nil)
	const want = "module cappu.test.mod {\n  exports p;\n}\n"
	for _, args := range []map[string]any{
		{"jar": jar, "className": "module-info"}, {"jar": jar, "className": "module-info", "outline": true},
	} {
		if got := decompileResult(t, c, args).Source; got != want {
			t.Errorf("decompile(%v) = %q, want %q", args, got, want)
		}
	}
	if got := decompileResult(t, c, map[string]any{"jar": jar}).Classes; !reflect.DeepEqual(got, []JarClassInfo{
		{"module-info", "module", "package"}, {"p.A", "class", "public"},
	}) {
		t.Errorf("classes = %+v", got)
	}
	if text, isError := callTool(t, c, "decompile", map[string]any{"jar": jar, "className": "module-info#x"}); !isError || !strings.Contains(text, "a module descriptor declares no methods") {
		t.Errorf("member of a module = %s, isError=%v", text, isError)
	}
}

// A multi-release jar on the classPath gives the classes of the project's
// release, as `cappu decompile` reads it.
func TestMcpDecompileReadsAMultiReleaseJarAsTheProjectsRelease(t *testing.T) {
	base := compileClasses(t, map[string]string{"p/V.java": "package p; class V { int base() { return 8; } }"})
	newer := compileClasses(t, map[string]string{"p/V.java": "package p; class V { int newer() { return 17; } }"})
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, writeJarFile(t, map[string][]byte{
		"META-INF/MANIFEST.MF":           []byte("Manifest-Version: 1.0\nMulti-Release: true\n\n"),
		"p/V.class":                      base["p/V.class"],
		"META-INF/versions/17/p/V.class": newer["p/V.class"],
	}), filepath.Join(dir, "lib", "v.jar"))
	for release, want := range map[int]string{0: "int newer()", 21: "int newer()", 11: "int base()"} {
		cfg := &config.Config{BaseDir: dir}
		cfg.CompilerOptions.ClassPath = []string{"lib"}
		cfg.CompilerOptions.SourcePaths = []string{}
		if release != 0 {
			cfg.CompilerOptions.Release = &release
		}
		c := startMcpTestServer(t, cfg)
		for _, args := range []map[string]any{{"className": "p.V"}, {"jar": filepath.Join(dir, "lib", "v.jar"), "className": "p.V"}} {
			if got := decompileResult(t, c, args).Source; !strings.Contains(got, want) {
				t.Errorf("release %d, %v: want %q in\n%s", release, args, want, got)
			}
		}
	}
}

// With test sources the other tools see the test classpath (issue #65), so
// `decompile` reads a class by name from there too.
func TestMcpDecompileReadsAClassOfTheTestClassPath(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/Foo.java":     fooSource,
		"src/test/java/app/FooTest.java": "package app;\nclass FooTest {}\n",
	})
	testLib := filepath.Join(dir, ".cappu", "lib", "test-classes")
	if err := os.MkdirAll(testLib, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), filepath.Join(testLib, "util.jar"))
	c := startMcpTestServer(t, cfg)
	if got := decompileResult(t, c, map[string]any{"className": "lib.Util"}).Source; !strings.Contains(got, "class Util") {
		t.Errorf("decompile(lib.Util) = %q", got)
	}
}

// An annotation on a module declaration is written back like any other.
func TestMcpDecompileModuleInfoKeepsItsAnnotations(t *testing.T) {
	jar := writeJarFile(t, compileClasses(t, map[string]string{
		"module-info.java": "@Deprecated module cappu.test.mod { exports p; }",
		"p/A.java":         "package p; public class A {}",
	}))
	c := startMcpTestServer(t, nil)
	const want = "@java.lang.Deprecated\nmodule cappu.test.mod {\n  exports p;\n}\n"
	if got := decompileResult(t, c, map[string]any{"jar": jar, "className": "module-info"}).Source; got != want {
		t.Errorf("decompile(module-info) = %q, want %q", got, want)
	}
}
