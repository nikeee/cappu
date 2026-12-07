package compiler

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// compileJava runs javac over the given sources (path under the source root
// -> text) and returns the directory the classes were written to.
func compileJava(t *testing.T, sources map[string]string) string {
	t.Helper()
	if !hasTool("javac") {
		t.Skip("no JDK (javac)")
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

func readClass(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)+".class"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const multiReleaseManifest = "Manifest-Version: 1.0\r\nMulti-Release: true\r\n\r\n"

func TestJarTakesTheVersionOfTheRelease(t *testing.T) {
	base := readClass(t, compileJava(t, map[string]string{"p/V.java": "package p; class V { void base() {} }"}), "p/V")
	v17 := readClass(t, compileJava(t, map[string]string{"p/V.java": "package p; class V { void v17() {} }"}), "p/V")
	v21 := readClass(t, compileJava(t, map[string]string{"p/V.java": "package p; class V { void v21() {} }"}), "p/V")
	only21 := readClass(t, compileJava(t, map[string]string{"p/New.java": "package p; class New {}"}), "p/New")
	entries := []ZipEntryInput{
		{Name: "META-INF/versions/21/p/V.class", Bytes: v21},
		{Name: "META-INF/versions/21/p/New.class", Bytes: only21},
		{Name: "p/V.class", Bytes: base},
		{Name: "META-INF/versions/17/p/V.class", Bytes: v17},
	}
	versioned := WriteZip(append([]ZipEntryInput{{Name: "META-INF/MANIFEST.MF", Bytes: []byte(multiReleaseManifest)}}, entries...))
	for release, want := range map[int][]byte{8: base, 11: base, 17: v17, 20: v17, 21: v21, 25: v21, 0: v21} {
		jar, err := OpenJar(versioned, release)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := jar.Read("p/V"); !ok || !bytes.Equal(got, want) {
			t.Errorf("release %d reads another p/V than its version", release)
		}
		classes, problems := jar.Classes()
		var names []string
		for _, one := range classes {
			names = append(names, one.Name)
		}
		wantNames := []string{"p/V"}
		if release == 0 || release >= 21 {
			wantNames = []string{"p/New", "p/V"}
		}
		if !reflect.DeepEqual(names, wantNames) || len(problems) != 0 {
			t.Errorf("release %d: classes = %v, problems = %v, want %v", release, names, problems, wantNames)
		}
	}
	// Without the manifest attribute the versions are resources, as for the JVM.
	plain := WriteZip(append([]ZipEntryInput{{Name: "META-INF/MANIFEST.MF", Bytes: []byte("Manifest-Version: 1.0\r\n\r\nMulti-Release: true\r\n")}}, entries...))
	jar, err := OpenJar(plain, 21)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := jar.Read("p/V"); !ok || !bytes.Equal(got, base) {
		t.Error("a jar that is not multi-release reads a versioned p/V")
	}
	if classes, problems := jar.Classes(); len(classes) != 1 || len(problems) != 0 {
		t.Errorf("classes = %v, problems = %v, want only p/V", classes, problems)
	}
}

func TestJarReportsWhatItCannotRead(t *testing.T) {
	dir := compileJava(t, map[string]string{
		"p/Good.java":  "package p; public class Good {}",
		"p/Other.java": "package p; class Other { int field = 12345678; }",
	})
	good, other := readClass(t, dir, "p/Good"), readClass(t, dir, "p/Other")
	data := WriteZip([]ZipEntryInput{
		{Name: "p/Good.class", Bytes: good},
		{Name: "p/Garbage.class", Bytes: []byte("not a class")},
		{Name: "p/Other.class", Bytes: other},
		{Name: "elsewhere/Good.class", Bytes: good}, // p.Good a second time
		{Name: "BOOT-INF/classes/q/../../Odd.class", Bytes: good},
		{Name: "README.txt", Bytes: []byte("hello")},
	})
	// Break the stored bytes of p/Other: its checksum no longer holds.
	at := bytes.Index(data, other)
	if at < 0 {
		t.Fatal("the stored class is not in the archive")
	}
	data[at+len(other)/2] ^= 0xff

	jar, err := OpenJar(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	classes, problems := jar.Classes()
	if len(classes) != 1 || classes[0].Name != "p/Good" || classes[0].Entry != "p/Good.class" {
		t.Errorf("classes = %+v, want only p/Good from its own path", classes)
	}
	var entries []string
	for _, one := range problems {
		entries = append(entries, one.Entry)
	}
	want := []string{"BOOT-INF/classes/q/../../Odd.class", "elsewhere/Good.class", "p/Garbage.class", "p/Other.class"}
	if !reflect.DeepEqual(entries, want) {
		t.Errorf("problems = %v, want %v", problems, want)
	}
	if _, ok := jar.Read("p/Other"); ok {
		t.Error("a broken entry was read")
	}
	if _, err := OpenJar([]byte("no zip at all"), 0); err == nil || err.Error() != "not a jar file" {
		t.Errorf("err = %v, want not a jar file", err)
	}
}

// An application jar keeps its classes under a prefix: they are found by the
// name they carry.
func TestJarFindsAClassByTheNameItCarries(t *testing.T) {
	dir := compileJava(t, map[string]string{"p/App.java": "package p; public class App { static class Inner {} }"})
	jar, err := OpenJar(WriteZip([]ZipEntryInput{
		{Name: "BOOT-INF/classes/p/App.class", Bytes: readClass(t, dir, "p/App")},
		{Name: "BOOT-INF/classes/p/App$Inner.class", Bytes: readClass(t, dir, "p/App$Inner")},
	}), 0)
	if err != nil {
		t.Fatal(err)
	}
	classes, problems := jar.Classes()
	if len(classes) != 2 || classes[0].Name != "p/App" || classes[1].Name != "p/App$Inner" || len(problems) != 0 {
		t.Fatalf("classes = %+v, problems = %v", classes, problems)
	}
	if _, ok := SiblingClass(jar.Read, "p/App$Inner"); !ok {
		t.Error("p.App$Inner is not read by its name")
	}
}

func TestJarDescribesItsClasses(t *testing.T) {
	dir := compileJava(t, map[string]string{
		"p/Shapes.java": `package p;
public class Shapes {
  public interface Shape {}
  protected static class Square implements Shape {}
  private enum Color { RED }
  record Point(int x, int y) {}
  @interface Marker {}
  Object anonymous() { return new Object() {}; }
  void local() { class Local {} }
}`,
		"p/package-info.java": "/** doc */ @Deprecated package p;",
	})
	var entries []ZipEntryInput
	files, err := os.ReadDir(filepath.Join(dir, "p"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		entries = append(entries, ZipEntryInput{Name: "p/" + file.Name(), Bytes: readClass(t, dir, "p/"+strings.TrimSuffix(file.Name(), ".class"))})
	}
	jar, err := OpenJar(WriteZip(entries), 0)
	if err != nil {
		t.Fatal(err)
	}
	classes, _ := jar.Classes()
	got := map[string]string{}
	for _, one := range classes {
		text := one.Access + " " + one.Kind
		if one.Enclosed {
			text += " enclosed"
		}
		if one.Local {
			text += " local"
		}
		got[one.Name] = text
	}
	want := map[string]string{
		"p/Shapes":        "public class",
		"p/Shapes$Shape":  "public interface enclosed",
		"p/Shapes$Square": "protected class enclosed",
		"p/Shapes$Color":  "private enum enclosed",
		"p/Shapes$Point":  "package record enclosed",
		"p/Shapes$Marker": "package annotation enclosed",
		"p/Shapes$1":      "package class enclosed local",
		"p/Shapes$1Local": "package class enclosed local",
		"p/package-info":  "package package",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("classes = %v\nwant %v", got, want)
	}
}

// An entry that inflates beyond any class file is refused by name, whatever
// size the directory claims for it, and the rest of the jar is read.
func TestJarRefusesAnEntryBuiltToExhaustMemory(t *testing.T) {
	good := readClass(t, compileJava(t, map[string]string{"p/Good.java": "package p; class Good {}"}), "p/Good")
	var buffer bytes.Buffer
	w := zip.NewWriter(&buffer)
	for name, content := range map[string][]byte{"p/Good.class": good, "p/Bomb.class": make([]byte, maxJarEntry+1)} {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if buffer.Len() > 1<<20 {
		t.Fatalf("the jar itself is %d bytes", buffer.Len())
	}
	jar, err := OpenJar(buffer.Bytes(), 0)
	if err != nil {
		t.Fatal(err)
	}
	classes, problems := jar.Classes()
	if len(classes) != 1 || classes[0].Name != "p/Good" {
		t.Errorf("classes = %+v", classes)
	}
	if len(problems) != 1 || problems[0].Entry != "p/Bomb.class" || !strings.Contains(problems[0].Err.Error(), "larger than 64 MiB, not read") {
		t.Errorf("problems = %v", problems)
	}
	if _, ok := jar.Read("p/Bomb"); ok {
		t.Error("the entry was read")
	}
}

func TestClassNamePattern(t *testing.T) {
	for _, one := range []struct {
		pattern, name string
		want          bool
	}{
		{"com.acme.Foo", "com/acme/Foo", true},
		{"com/acme/Foo", "com.acme.Foo", true},
		{"com.acme.Foo", "com/acme/Foo$Bar", false},
		{"com.acme.Foo", "com/acmeXFoo", false},
		{"com.acme.*", "com/acme/Foo", true},
		{"com.acme.*", "com/acme/Foo$Bar", true},
		{"com.acme.*", "com/acme/sub/Foo", false},
		{"com.acme.*", "com/acme", false},
		{"com.acme.**", "com/acme/sub/Foo", true},
		{"com.acme.F*", "com/acme/Foo", true},
		{"com.acme.F*", "com/acme/Goo", false},
		{"*", "Top", true},
		{"*", "p/Top", false},
		{"**", "p/Top", true},
		{"p.Foo$Bar", "p/Foo$Bar", true},
		{"p.(Foo|Bar)", "p/Foo", false},
	} {
		if got := ClassNamePattern(one.pattern)(one.name); got != one.want {
			t.Errorf("ClassNamePattern(%q)(%q) = %v, want %v", one.pattern, one.name, got, one.want)
		}
	}
}
