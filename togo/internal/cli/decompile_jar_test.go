package cli

// `cappu decompile <file>.jar` (#68): every top-level class with the classes
// it declares, to stdout or as a source tree under --out. The jars are built
// here from fixture sources javac compiles, with archive/zip.

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

var jarFixture = map[string]string{
	"lib/Shop.java": `package lib;

import java.util.ArrayList;
import java.util.List;

public class Shop {
  private final List<Item> items = new ArrayList<>();

  public enum Kind { FOOD, TOOL }

  public record Item(String name, Kind kind, int cents) {}

  public interface Pricing {
    int price(Item item);
  }

  public static class Flat implements Pricing {
    public int price(Item item) {
      return item.cents();
    }

    public class Inner {
      int twice(Item item) {
        return 2 * price(item);
      }
    }
  }

  public void add(Item item) {
    items.add(item);
  }

  public int total(Pricing pricing) {
    int sum = 0;
    for (Item item : items) {
      sum += pricing.price(item);
    }
    return sum;
  }
}
`,
	"lib/Helper.java": `package lib;

class Helper {
  static int twice(int value) {
    return value * 2;
  }

  // An enum of another file: javac keeps the map of this switch in Helper$1.
  static String label(Shop.Kind kind) {
    switch (kind) {
      case FOOD:
        return "food";
      default:
        return "tool";
    }
  }
}
`,
	"lib/util/Text.java": `package lib.util;

public final class Text {
  private Text() {}

  public static String shout(String text) {
    return text.toUpperCase() + "!";
  }
}
`,
	"Top.java": `public class Top {
  int answer() {
    return 42;
  }
}
`,
}

// compileFixture runs javac over sources (path -> text) and returns the
// directory holding the classes.
func compileFixture(t *testing.T, sources map[string]string) string {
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
	return out
}

// classesUnder lists the class files below dir by their slash path, sorted.
func classesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".class") {
			rel, _ := filepath.Rel(dir, path)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

type jarEntry struct {
	name  string
	bytes []byte
}

// writeJar packs entries with archive/zip, deflated as `jar` does.
func writeJar(t *testing.T, entries []jarEntry) string {
	t.Helper()
	var buffer bytes.Buffer
	w := zip.NewWriter(&buffer)
	for _, entry := range entries {
		f, err := w.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(entry.bytes); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lib.jar")
	if err := os.WriteFile(path, buffer.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// jarOf packs every class below dir.
func jarOf(t *testing.T, dir string) string {
	t.Helper()
	var entries []jarEntry
	for _, name := range classesUnder(t, dir) {
		entries = append(entries, jarEntry{name, mustReadFile(t, filepath.Join(dir, filepath.FromSlash(name)))})
	}
	return writeJar(t, entries)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// filesUnder reads every file below dir, by slash path.
func filesUnder(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		files[filepath.ToSlash(rel)] = string(mustReadFile(t, path))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// topLevelClasses are the fixture's classes that are not nested, in the
// order of their names - the order a jar is written in.
var topLevelClasses = []string{"Top", "lib/Helper", "lib/Shop", "lib/util/Text"}

// The issue's acceptance test: a jar decompiles to the same text as the loose
// class files it was built from.
func TestDecompileJarMatchesLooseClasses(t *testing.T) {
	dir := compileFixture(t, jarFixture)
	jar := jarOf(t, dir)
	var loose []string
	for _, name := range topLevelClasses {
		loose = append(loose, filepath.Join(dir, filepath.FromSlash(name)+".class"))
	}
	for _, disasm := range []bool{false, true} {
		files := loose
		if disasm {
			// A listing is of one class file: the jar lists every one it holds.
			files = nil
			var names []string
			for _, name := range classesUnder(t, dir) {
				names = append(names, strings.TrimSuffix(name, ".class"))
			}
			sort.Strings(names)
			for _, name := range names {
				files = append(files, filepath.Join(dir, filepath.FromSlash(name)+".class"))
			}
		}
		wantCode, want, wantErr := runDecompileMode(t, disasm, files...)
		code, got, stderr := runDecompileMode(t, disasm, jar)
		if wantCode != 0 || code != 0 || wantErr != "" || stderr != "" {
			t.Fatalf("disasm=%v: exit %d (loose %d), stderr %q (loose %q)", disasm, code, wantCode, stderr, wantErr)
		}
		if got != want {
			t.Errorf("disasm=%v: the jar reads differently from the loose classes:\n--- jar ---\n%s\n--- loose ---\n%s", disasm, got, want)
		}
		if !disasm {
			for _, text := range []string{"public class Shop {", "public record Item(", "public class Inner {", "case FOOD:", "class Helper {", "public class Top {"} {
				if !strings.Contains(got, text) {
					t.Errorf("stdout is missing %q", text)
				}
			}
			if strings.Count(got, "record Item(") != 1 {
				t.Errorf("a nested class is written more than once:\n%s", got)
			}
		}
	}
}

func TestDecompileJarWritesASourceTree(t *testing.T) {
	dir := compileFixture(t, jarFixture)
	jar := jarOf(t, dir)
	out := filepath.Join(t.TempDir(), "sources")
	code, stdout, stderr := runDecompileWith(t, DecompileOptions{Out: out}, jar)
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	got := filesUnder(t, out)
	want := map[string]string{}
	for _, name := range topLevelClasses {
		_, text, _ := runDecompile(t, filepath.Join(dir, filepath.FromSlash(name)+".class"))
		want[name+".java"] = text
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the tree under --out = %v\nwant %v", got, want)
	}

	// A listing is written per class file, and loose class files go into the
	// tree by the name they carry.
	listings := filepath.Join(t.TempDir(), "listings")
	code, _, stderr = runDecompileWith(t, DecompileOptions{Out: listings, Disasm: true}, jar, "lib.*")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	var names []string
	for name := range filesUnder(t, listings) {
		names = append(names, name)
	}
	sort.Strings(names)
	wantNames := []string{"lib/Helper$1.javap", "lib/Helper.javap", "lib/Shop$Flat$Inner.javap", "lib/Shop$Flat.javap", "lib/Shop$Item.javap", "lib/Shop$Kind.javap", "lib/Shop$Pricing.javap", "lib/Shop.javap"}
	if !reflect.DeepEqual(names, wantNames) {
		t.Errorf("listings = %v, want %v", names, wantNames)
	}
	loose := filepath.Join(t.TempDir(), "loose")
	code, _, stderr = runDecompileWith(t, DecompileOptions{Out: loose}, filepath.Join(dir, "lib", "util", "Text.class"))
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if got := filesUnder(t, loose); !reflect.DeepEqual(got, map[string]string{"lib/util/Text.java": want["lib/util/Text.java"]}) {
		t.Errorf("a loose class under --out = %v", got)
	}
}

func TestDecompileJarSelectsClasses(t *testing.T) {
	dir := compileFixture(t, jarFixture)
	jar := jarOf(t, dir)
	classOf := func(name string) string {
		_, text, _ := runDecompile(t, filepath.Join(dir, filepath.FromSlash(name)+".class"))
		return text
	}
	for _, one := range []struct {
		selectors []string
		want      []string
	}{
		{[]string{"lib.Helper"}, []string{"lib/Helper"}},
		{[]string{"lib/util/Text", "lib.Helper"}, []string{"lib/Helper", "lib/util/Text"}},
		{[]string{"lib.*"}, []string{"lib/Helper", "lib/Shop"}},
		{[]string{"lib.**"}, []string{"lib/Helper", "lib/Shop", "lib/util/Text"}},
		{[]string{"*"}, []string{"Top"}},
		{[]string{"lib.*", "lib.Helper"}, []string{"lib/Helper", "lib/Shop"}},
		// A nested class is written on its own only when it is named.
		{[]string{"lib.Shop$Flat"}, []string{"lib/Shop$Flat"}},
	} {
		code, got, stderr := runDecompile(t, append([]string{jar}, one.selectors...)...)
		want := ""
		for _, name := range one.want {
			want += classOf(name)
		}
		if code != 0 || stderr != "" || got != want {
			t.Errorf("%v: exit %d, stderr %q, stdout:\n%s\nwant:\n%s", one.selectors, code, stderr, got, want)
		}
	}
	// A name nothing answers to is an error, and the rest is still written.
	code, got, stderr := runDecompile(t, jar, "lib.Missing", "lib.Helper", "nope.*")
	if code != 1 || got != classOf("lib/Helper") ||
		!strings.Contains(stderr, "lib.jar: no class matches lib.Missing") || !strings.Contains(stderr, "lib.jar: no class matches nope.*") {
		t.Errorf("exit %d, stderr %q, stdout:\n%s", code, stderr, got)
	}
	// Names select from the jar before them; a class file after them is a file.
	code, got, stderr = runDecompile(t, jar, "lib.Helper", filepath.Join(dir, "Top.class"))
	if code != 0 || stderr != "" || got != classOf("lib/Helper")+classOf("Top") {
		t.Errorf("exit %d, stderr %q, stdout:\n%s", code, stderr, got)
	}
}

func TestDecompileMultiReleaseJar(t *testing.T) {
	base := compileFixture(t, map[string]string{"p/V.java": "package p; class V { int base() { return 8; } }"})
	newer := compileFixture(t, map[string]string{"p/V.java": "package p; class V { int newer() { return 17; } }"})
	jar := writeJar(t, []jarEntry{
		{"META-INF/MANIFEST.MF", []byte("Manifest-Version: 1.0\nMulti-Release: true\n\n")},
		{"p/V.class", mustReadFile(t, filepath.Join(base, "p", "V.class"))},
		{"META-INF/versions/17/p/V.class", mustReadFile(t, filepath.Join(newer, "p", "V.class"))},
	})
	for release, want := range map[int]string{0: "int newer()", 21: "int newer()", 17: "int newer()", 11: "int base()"} {
		code, stdout, stderr := runDecompileWith(t, DecompileOptions{Release: release}, jar)
		if code != 0 || stderr != "" || !strings.Contains(stdout, want) || strings.Count(stdout, "class V {") != 1 {
			t.Errorf("release %d: exit %d, stderr %q, stdout:\n%s", release, code, stderr, stdout)
		}
	}
}

func TestDecompileJarWritesTheModuleDeclaration(t *testing.T) {
	dir := compileFixture(t, map[string]string{
		"module-info.java": "module cappu.test.mod { exports p; }",
		"p/A.java":         "package p; public class A {}",
	})
	jar := jarOf(t, dir)
	out := t.TempDir()
	code, _, stderr := runDecompileWith(t, DecompileOptions{Out: out}, jar)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	got := filesUnder(t, out)
	if want := "module cappu.test.mod {\n  exports p;\n}\n"; got["module-info.java"] != want {
		t.Errorf("module-info.java = %q, want %q", got["module-info.java"], want)
	}
	if _, ok := got["p/A.java"]; !ok || len(got) != 2 {
		t.Errorf("the tree = %v", got)
	}
	code, stdout, stderr := runDecompileMode(t, true, jar, "module-info")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "module cappu.test.mod {\n  requires java.base;\n  exports p;\n}\n") {
		t.Errorf("exit %d, stderr %q, stdout:\n%s", code, stderr, stdout)
	}
}

// renamed is the class file of a class called placeholder, carrying name
// instead - which has to be of the same length, so that nothing else moves.
func renamed(t *testing.T, name string) []byte {
	t.Helper()
	placeholder := strings.Repeat("X", len(name))
	dir := compileFixture(t, map[string]string{placeholder + ".java": "public class " + placeholder + " {}"})
	b := mustReadFile(t, filepath.Join(dir, placeholder+".class"))
	if !bytes.Contains(b, []byte(placeholder)) {
		t.Fatal("the class file does not hold its name")
	}
	return bytes.ReplaceAll(b, []byte(placeholder), []byte(name))
}

// A jar is untrusted: neither the path of an entry nor the name a class
// carries may place a file outside --out.
func TestDecompileJarNeverWritesOutsideOut(t *testing.T) {
	dir := compileFixture(t, map[string]string{
		"Good.java":   "public class Good {}",
		"p/Deep.java": "package p; public class Deep {}",
	})
	good, deep := mustReadFile(t, filepath.Join(dir, "Good.class")), mustReadFile(t, filepath.Join(dir, "p", "Deep.class"))
	root := t.TempDir()
	out := filepath.Join(root, "a", "b", "out")
	absolute := filepath.Join(root, "abs")
	jar := writeJar(t, []jarEntry{
		// The path of an entry says nothing: the class goes where its name puts it.
		{"../../../escaped/Good.class", good},
		{filepath.ToSlash(absolute) + "/Deep.class", deep},
		// A name that walks up, an absolute one and ones no file can carry.
		{"up.class", renamed(t, "../../../Evil")},
		{"abs.class", renamed(t, "/"+strings.Repeat("e", 6))},
		{"dot.class", renamed(t, "a/./../../Evil")},
		{"backslash.class", renamed(t, `..\..\Evil`)},
		{"empty.class", renamed(t, "p//Evil")},
		{"drive.class", renamed(t, "C:Evil")},
	})
	code, _, stderr := runDecompileWith(t, DecompileOptions{Out: out}, jar)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	for _, entry := range []string{"up.class", "abs.class", "dot.class", "backslash.class", "empty.class", "drive.class"} {
		if !strings.Contains(stderr, "lib.jar!/"+entry+": ") {
			t.Errorf("stderr does not report %s:\n%s", entry, stderr)
		}
	}
	// Everything the run wrote is the two honest classes, under --out.
	if got := filesUnder(t, root); len(got) != 2 || got["a/b/out/Good.java"] == "" || got["a/b/out/p/Deep.java"] == "" {
		names := make([]string, 0, len(got))
		for name := range got {
			names = append(names, name)
		}
		t.Errorf("files written: %v\nstderr: %s", names, stderr)
	}
	if _, err := os.Stat("/" + strings.Repeat("e", 6) + ".java"); err == nil {
		t.Error("a file was written at the root of the file system")
	}
	// To stdout there is no path to protect, and every class is written.
	code, stdout, stderr := runDecompile(t, jar)
	if code != 0 || stderr != "" || strings.Count(stdout, "class ") != 8 {
		t.Errorf("stdout run: exit %d, stderr %q, stdout:\n%s", code, stderr, stdout)
	}
}

// A corrupt entry is reported and the rest is still written; the exit code
// says that something was left out.
func TestDecompileJarContinuesAfterACorruptEntry(t *testing.T) {
	dir := compileFixture(t, map[string]string{
		"p/Good.java":  "package p; public class Good { int one() { return 1; } }",
		"p/Other.java": "package p; public class Other { int two() { return 2; } }",
	})
	good, other := mustReadFile(t, filepath.Join(dir, "p", "Good.class")), mustReadFile(t, filepath.Join(dir, "p", "Other.class"))
	var buffer bytes.Buffer
	w := zip.NewWriter(&buffer)
	for _, entry := range []jarEntry{
		{"p/Broken.class", other}, // stored, and broken below
		{"p/Garbage.class", []byte("not a class")},
		{"p/Truncated.class", good[:len(good)/2]},
		{"p/Good.class", good},
		{"copy/Good.class", good},
	} {
		f, err := w.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(entry.bytes); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data := buffer.Bytes()
	at := bytes.Index(data, other)
	data[at+len(other)/2] ^= 0xff
	jar := filepath.Join(t.TempDir(), "lib.jar")
	if err := os.WriteFile(jar, data, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, options := range []DecompileOptions{{}, {Disasm: true}, {Out: t.TempDir()}} {
		code, stdout, stderr := runDecompileWith(t, options, jar)
		if code != 1 {
			t.Errorf("%+v: exit = %d, want 1", options, code)
		}
		for _, entry := range []string{"p/Broken.class", "p/Garbage.class", "p/Truncated.class", "copy/Good.class"} {
			if !strings.Contains(stderr, "lib.jar!/"+entry+": ") {
				t.Errorf("%+v: stderr does not report %s:\n%s", options, entry, stderr)
			}
		}
		if options.Out != "" {
			if got := filesUnder(t, options.Out); len(got) != 1 || !strings.Contains(got["p/Good.java"], "int one()") {
				t.Errorf("the tree = %v", got)
			}
		} else if !strings.Contains(stdout, "one()") || strings.Contains(stdout, "two()") {
			t.Errorf("%+v: stdout:\n%s", options, stdout)
		}
	}
}

func TestDecompileRejectsWhatIsNoJar(t *testing.T) {
	notAJar := filepath.Join(t.TempDir(), "broken.jar")
	if err := os.WriteFile(notAJar, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runDecompile(t, notAJar, filepath.Join(t.TempDir(), "missing.jar"))
	if code != 1 || !strings.Contains(stderr, "broken.jar: not a jar file") || !strings.Contains(stderr, "missing.jar: no such file or directory") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

// Two classes that would land in one file are not written over each other.
func TestDecompileOutDoesNotOverwriteWithinARun(t *testing.T) {
	first := compileFixture(t, map[string]string{"p/Same.java": "package p; class Same { int first() { return 1; } }"})
	second := compileFixture(t, map[string]string{"p/Same.java": "package p; class Same { int second() { return 2; } }"})
	out := t.TempDir()
	code, _, stderr := runDecompileWith(t, DecompileOptions{Out: out}, jarOf(t, first), jarOf(t, second))
	if code != 1 || !strings.Contains(stderr, "already written by this run") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
	if got := filesUnder(t, out); len(got) != 1 || !strings.Contains(got["p/Same.java"], "int first()") {
		t.Errorf("the tree = %v", got)
	}
}

func TestDecompileInputs(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("real.jar", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := decompileInputs([]string{
		"notes.txt", "a.class", "lib.jar", "com.acme.Foo", "com.acme.*", "com.acme.Jar", "missing.JAR",
		"real.jar", "sub/other.jar", "x.Y", "b.class", "z.Z",
	})
	want := []decompileInput{
		{path: "notes.txt"}, {path: "a.class"},
		{path: "lib.jar", jar: true, selectors: []string{"com.acme.Foo", "com.acme.*", "com.acme.Jar", "missing.JAR"}},
		{path: "real.jar", jar: true}, {path: "sub/other.jar", jar: true, selectors: []string{"x.Y"}},
		{path: "b.class"}, {path: "z.Z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inputs = %+v\nwant %+v", got, want)
	}
}

// A class called Jar is selected like any other.
func TestDecompileJarSelectsAClassCalledJar(t *testing.T) {
	dir := compileFixture(t, map[string]string{
		"p/Jar.java": "package p; public class Jar { int one() { return 1; } }",
		"p/Foo.java": "package p; public class Foo {}",
	})
	code, stdout, stderr := runDecompile(t, jarOf(t, dir), "p.Jar")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "class Jar {") || strings.Contains(stdout, "class Foo") {
		t.Errorf("exit %d, stderr %q, stdout:\n%s", code, stderr, stdout)
	}
}

// A local or anonymous class is read back inside the class around it; a jar
// that holds no such class still writes it, and says so.
func TestDecompileJarWritesALocalClassWithoutItsOuter(t *testing.T) {
	dir := compileFixture(t, map[string]string{
		"p/Host.java": "package p; class Host { Object make() { return new Object() { int inner() { return 7; } }; } }",
	})
	anonymous := mustReadFile(t, filepath.Join(dir, "p", "Host$1.class"))
	code, stdout, stderr := runDecompile(t, writeJar(t, []jarEntry{{"p/Host$1.class", anonymous}}))
	if code != 0 || !strings.Contains(stdout, "int inner()") ||
		!strings.Contains(stderr, "lib.jar!/p/Host$1.class: written on its own") {
		t.Errorf("exit %d, stderr %q, stdout:\n%s", code, stderr, stdout)
	}
	// With the class around it, it is written there and only there.
	code, stdout, stderr = runDecompile(t, jarOf(t, dir))
	if code != 0 || stderr != "" || strings.Count(stdout, "int inner()") != 1 {
		t.Errorf("whole jar: exit %d, stderr %q, stdout:\n%s", code, stderr, stdout)
	}
}

func TestDecompileJarWithoutClassesSaysSo(t *testing.T) {
	code, stdout, stderr := runDecompile(t, writeJar(t, []jarEntry{{"README.txt", []byte("hello")}}))
	if code != 0 || stdout != "" || !strings.Contains(stderr, "lib.jar: holds no classes") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// A nested class whose outer class the jar does not hold is still written,
// on its own, and the run says so.
func TestDecompileJarWritesANestedClassWithoutItsOuter(t *testing.T) {
	dir := compileFixture(t, jarFixture)
	jar := writeJar(t, []jarEntry{
		{"lib/Shop$Flat.class", mustReadFile(t, filepath.Join(dir, "lib", "Shop$Flat.class"))},
		{"lib/Shop$Flat$Inner.class", mustReadFile(t, filepath.Join(dir, "lib", "Shop$Flat$Inner.class"))},
	})
	code, stdout, stderr := runDecompile(t, jar)
	if code != 0 || strings.Count(stdout, "class Shop$Flat ") != 1 || strings.Count(stdout, "class Inner {") != 1 {
		t.Errorf("exit %d, stdout:\n%s", code, stdout)
	}
	if !strings.Contains(stderr, "lib.jar!/lib/Shop$Flat.class: written on its own, outside the class that declares it") ||
		strings.Contains(stderr, "Inner.class") {
		t.Errorf("stderr = %q", stderr)
	}
}
