package dapserver

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/jdwp"
	"github.com/nikeee/cappu/internal/packages"
	"github.com/nikeee/cappu/internal/processors"
	jtest "github.com/nikeee/cappu/internal/testing"
)

// A JDK's src.zip keeps each source below its module's directory (JDK 9 and
// later) or at its package path (JDK 8); either is found by the package path.
func TestJdkSourceEntries(t *testing.T) {
	srcZip := filepath.Join(t.TempDir(), "src.zip")
	if err := os.WriteFile(srcZip, compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "java.base/java/util/ArrayList.java", Bytes: []byte("class ArrayList {}")},
		{Name: "java.base/module-info.java", Bytes: []byte("module java.base {}")},
		{Name: "javax/swing/JFrame.java", Bytes: []byte("class JFrame {}")},
		{Name: "java.base/java/util/doc-files/a.html", Bytes: []byte("<p>")},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	got := jdkSourceEntries(srcZip)
	want := map[string]string{
		"java/util/ArrayList.java": "java.base/java/util/ArrayList.java",
		"module-info.java":         "java.base/module-info.java",
		"javax/swing/JFrame.java":  "javax/swing/JFrame.java",
	}
	if len(got) != len(want) {
		t.Errorf("entries %v, want %v", got, want)
	}
	for rel, entry := range want {
		if got[rel] != entry {
			t.Errorf("%s: %q, want %q", rel, got[rel], entry)
		}
	}
	if missing := jdkSourceEntries(filepath.Join(t.TempDir(), "none.zip")); missing == nil || len(missing) != 0 {
		t.Errorf("without a src.zip: %v, want an empty map", missing)
	}
}

// A source request for a reference no frame handed out fails.
func TestSourceUnknownReference(t *testing.T) {
	s, _ := attachedSession(t)
	for _, args := range []string{`{"sourceReference": 0}`, `{"sourceReference": 3}`, `{"source": {"sourceReference": 2}, "sourceReference": 0}`} {
		if _, err := s.onSource(json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "no source has the reference") {
			t.Errorf("%s: %v", args, err)
		}
	}
}

// Reading a class to decompile reads whatever a jar holds: a panic there is
// the source request's error, not the end of the adapter.
func TestSourceReadPanicIsAnError(t *testing.T) {
	s, _ := attachedSession(t)
	s.sourceRefs = []*librarySource{{name: "Bad.java", class: func() ([]byte, compiler.Siblings) { panic("truncated") }}}
	if _, err := s.onSource(json.RawMessage(`{"sourceReference": 1}`)); err == nil || !strings.Contains(err.Error(), "Bad.java") {
		t.Errorf("error %v, want one naming Bad.java", err)
	}
}

// jdwpStrings encodes JDWP strings.
func jdwpStrings(strs ...string) []byte {
	var b []byte
	for _, s := range strs {
		b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
		b = append(b, s...)
	}
	return b
}

// attachedTo is an attached session on a project with defaults, to a fake VM.
func attachedTo(t *testing.T) (*Session, *fakeVM) {
	t.Helper()
	s, vm := attachedSession(t)
	cfg, err := config.Load("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.cfg, s.attached = cfg, true
	return s, vm
}

// After an attach the JDK the adapter starts java from has the JDK's sources
// only when it is the version the VM runs: another one's have other lines.
func TestAttachedJdkSourcesNeedTheVMsVersion(t *testing.T) {
	s, _ := attachedTo(t)
	s.attached = false
	home := s.jdkHome()
	release, _ := os.ReadFile(filepath.Join(home, "release"))
	m := regexp.MustCompile(`(?m)^JAVA_VERSION="([^"]+)"`).FindSubmatch(release)
	if home == "" || m == nil {
		t.Skip("no JDK with a release file")
	}
	for _, c := range []struct{ vm, want string }{
		{string(m[1]), home},
		{"1.2.3+4", ""},
	} {
		s, vm := attachedTo(t)
		vm.reply(jdwp.CSVirtualMachine, jdwp.VMVersion, slices.Concat(jdwpStrings("Java Debug Wire Protocol"), []byte{0, 0, 0, 21, 0, 0, 0, 0}, jdwpStrings(c.vm, "OpenJDK 64-Bit Server VM")))
		if got := s.jdkHome(); got != c.want {
			t.Errorf("VM %s: JDK %q, want %q", c.vm, got, c.want)
		}
	}
}

// An attached VM through a loopback port has the entries of its own class path
// looked in that are on this machine, relative ones below its working
// directory, then the project's test run's, which stands in for the rest; a
// remote one only the latter.
func TestAttachedClassPath(t *testing.T) {
	s, vm := attachedTo(t)
	work := t.TempDir()
	writeFiles(t, work, map[string]string{"app.jar": ""})
	vm.reply(jdwp.CSVirtualMachine, jdwp.VMClassPaths, slices.Concat(jdwpStrings(work), []byte{0, 0, 0, 2}, jdwpStrings("app.jar", "/in/a/container/classes"), []byte{0, 0, 0, 0}))
	s.attachLocal = true
	if got, want := s.attachedClassPath(), append([]string{filepath.Join(work, "app.jar")}, jtest.TestRuntimeClassPath(s.cfg)...); !slices.Equal(got, want) {
		t.Errorf("local: %v, want %v", got, want)
	}
	s.attachLocal = false
	if got, want := s.attachedClassPath(), jtest.TestRuntimeClassPath(s.cfg); !slices.Equal(got, want) {
		t.Errorf("remote: %v, want %v", got, want)
	}
	// A VM's answer the codec cannot read means no source, not a dead adapter.
	s, _ = attachedTo(t)
	s.attachLocal = true
	if _, ok := s.findLibrarySource("lib/Lib", "Lib.java"); ok {
		t.Error("a source without a class path")
	}
}

// The project's class directories are known also as `cappu run` builds them
// and by another path to the same directory (a symlink).
func TestIsProjectOutput(t *testing.T) {
	s, _ := attachedTo(t)
	dir := s.cfg.BaseDir
	writeFiles(t, dir, map[string]string{
		".cappu/run-build/classes/app/M.class":   "",
		".cappu/debug-build/classes/app/M.class": "",
		"other/classes/app/M.class":              "",
	})
	link := filepath.Join(t.TempDir(), "classes")
	if err := os.Symlink(filepath.Join(dir, ".cappu", "debug-build", "classes"), link); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{
		filepath.Join(dir, ".cappu", "run-build", "classes"):   true,
		filepath.Join(dir, ".cappu", "debug-build", "classes"): true,
		link:                                   true,
		filepath.Join(dir, "other", "classes"): false,
	} {
		if got := s.isProjectOutput(dir); got != want {
			t.Errorf("%s: %v, want %v", dir, got, want)
		}
	}
}

// A class a test annotation processor generated shows its file, from the test
// launch's tree and from `cappu test`'s, whose class path an attach stands in.
func TestGeneratedTestSourcesAreSourceRoots(t *testing.T) {
	s, vm := attachedTo(t)
	vm.reply(jdwp.CSReferenceType, jdwp.RTSourceFile, jdwpStrings("G.java"))
	for _, cfg := range []*config.Config{DebugTestConfig(s.cfg), s.cfg} {
		file := filepath.Join(jtest.GeneratedTestSourcesDir(cfg), "gen", "G.java")
		writeFiles(t, filepath.Dir(file), map[string]string{"G.java": "package gen;\nclass G {}\n"})
		if got := s.sourcePathForClass(1, "gen.G"); got != file {
			t.Errorf("%s, want %s", got, file)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		s.sourcesByName = nil
	}
}

// A later jar's sources jar is the class's only when that jar holds the same
// class (a fat jar copies it unchanged): the project's lib 1.0 has nothing to
// say about the lib 2.0 a VM runs, whose class is decompiled instead.
func TestLaterJarsSourcesNeedTheSameClass(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	s, _ := attachedTo(t)
	dir := s.cfg.BaseDir
	writeFiles(t, dir, map[string]string{
		"cappu-lock.json": `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "lib", "version": "1.0" }, "source": "maven-central", "sha256": "" }
] }`,
		".cappu/lib/classes/lib-1.0.jar": string(compiler.WriteZip([]compiler.ZipEntryInput{{Name: "lib/Lib.class", Bytes: []byte("1.0")}})),
	})
	sources, _ := install.StorePathFor(packages.NewCoordinates("com.example", "lib", "1.0").WithClassifier("sources"))
	writeFiles(t, filepath.Dir(sources), map[string]string{filepath.Base(sources): string(compiler.WriteZip([]compiler.ZipEntryInput{{Name: "lib/Lib.java", Bytes: []byte("class Lib {}")}}))})
	for _, c := range []struct {
		vmClass, archive string
	}{{"2.0", ""}, {"1.0", sources}} {
		vmJar := filepath.Join(t.TempDir(), "app-all.jar")
		writeFiles(t, filepath.Dir(vmJar), map[string]string{filepath.Base(vmJar): string(compiler.WriteZip([]compiler.ZipEntryInput{{Name: "lib/Lib.class", Bytes: []byte(c.vmClass)}}))})
		s.classPath, s.classJars = []string{vmJar, filepath.Join(dir, ".cappu", "lib", "classes", "lib-1.0.jar")}, nil
		src, ok := s.findLibrarySource("lib/Lib", "Lib.java")
		if !ok || src.archive != c.archive || (c.archive == "") != (src.class != nil) {
			t.Errorf("VM's class %s: source %+v (%v), want archive %q", c.vmClass, src, ok, c.archive)
		}
	}
}

// A session's own build generates into its own tree, which is looked in
// first; an attached VM runs what the project's builds generated, in
// .cappu/generated-sources, which is looked in too.
func TestGeneratedSourcesOfTheSessionAndTheProject(t *testing.T) {
	s, vm := attachedTo(t)
	project := s.cfg
	s.cfg = sessionConfig(project)
	if rel, err := filepath.Rel(s.cfg.DebugBuildDir, processors.GeneratedSourcesDir(s.cfg)); err != nil || rel != filepath.Join("generated-sources", "sources") {
		t.Fatalf("the session generates into %s, not into its tree %s", processors.GeneratedSourcesDir(s.cfg), s.cfg.DebugBuildDir)
	}
	vm.reply(jdwp.CSReferenceType, jdwp.RTSourceFile, jdwpStrings("G.java"))
	for _, cfg := range []*config.Config{project, s.cfg} {
		file := filepath.Join(processors.GeneratedSourcesDir(cfg), "gen", "G.java")
		writeFiles(t, filepath.Dir(file), map[string]string{"G.java": "package gen;\nclass G {}\n"})
		if got := s.sourcePathForClass(1, "gen.G"); got != file {
			t.Errorf("%s, want %s", got, file)
		}
		s.sourcesByName = nil
	}
}

// The class a text is decompiled from is the top-level one that a frame's
// class is written in, as the classes' attributes say: a member class names
// the class it is a member of, a local or anonymous class the class of its
// method. A $ says nothing: a top-level class's name can have one too.
func TestOutermostClass(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not on PATH")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"Out.java": `package p;

public class Out {
  class In {
    Runnable r = new Runnable() {
      public void run() {}
    };
  }

  void m() {
    class Local {}
    new Local();
  }
}

class Out$Top {
  class In {}
}
`})
	if out, err := exec.Command("javac", "-d", dir, filepath.Join(dir, "Out.java")).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	read := compiler.SiblingsBeside(filepath.Join(dir, "p", "Out.class"), "p/Out")
	for name, want := range map[string]string{
		"p/Out":        "p/Out",
		"p/Out$In":     "p/Out",
		"p/Out$In$1":   "p/Out",
		"p/Out$1Local": "p/Out",
		"p/Out$Top":    "p/Out$Top",
		"p/Out$Top$In": "p/Out$Top",
		"p/Gone$In":    "p/Gone$In", // not to be read
	} {
		if got := outermostClass(name, read); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

// A frame's line in a decompiled text is the one the line of its instruction
// is on. An instruction whose line the text does not show has the one of the
// closest instruction before it in the code that has one, not the one of the
// closest line above: a loop's condition is compiled below its body.
func TestTextLine(t *testing.T) {
	s, _ := attachedSession(t)
	s.sigCache[1] = "Llib/Lib;"
	s.methodsCache[1] = []jdwp.MethodInfo{{MethodID: 2, Name: "m", Signature: "()V"}, {MethodID: 3, Name: "n", Signature: "()V"}}
	table := []jdwp.LineTableEntry{{LineCodeIndex: 0, LineNumber: 9}, {LineCodeIndex: 2, LineNumber: 10}, {LineCodeIndex: 4, LineNumber: 12}, {LineCodeIndex: 8, LineNumber: 11}, {LineCodeIndex: 12, LineNumber: 13}}
	s.lineTables[[2]uint64{1, 2}], s.lineTables[[2]uint64{1, 3}] = table, table
	lib := &librarySource{lines: compiler.LineMap{{Class: "lib/Lib", Name: "m", Descriptor: "()V"}: {10: 3, 12: 5, 13: 6}}}
	for _, c := range []struct {
		method, index uint64
		want          int32
	}{
		{2, 0, 0}, // line 9 is not shown, and no code before it
		{2, 3, 3},
		{2, 4, 5},
		{2, 9, 5}, // line 11 is not shown: line 12 runs into it
		{2, 12, 6},
		{3, 4, 0}, // the text shows nothing of n
	} {
		if got := s.textLine(lib, jdwp.Location{ClassID: 1, MethodID: c.method, Index: c.index}); got != c.want {
			t.Errorf("method %d at %d: line %d, want %d", c.method, c.index, got, c.want)
		}
	}
}

// A bridge method's line is the class's, not a statement's: a breakpoint in a
// decompiled text does not bind in one, whatever line of the text the map
// puts it on.
func TestDecompiledBreakpointsSkipBridges(t *testing.T) {
	s, vm := attachedSession(t)
	s.sigCache[1] = "Llib/C;"
	s.methodsCache[1] = []jdwp.MethodInfo{
		{MethodID: 2, Name: "compareTo", Signature: "(Ljava/lang/Object;)I", ModBits: jdwp.ModBitBridge | jdwp.ModBitSynthetic},
		{MethodID: 3, Name: "compareTo", Signature: "(Llib/C;)I"},
	}
	// Both methods get this table: line 3 at 0, line 7 at 4.
	vm.reply(jdwp.CSMethod, jdwp.MLineTable, slices.Concat(make([]byte, 16), []byte{0, 0, 0, 2}, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3}, []byte{0, 0, 0, 0, 0, 0, 0, 4, 0, 0, 0, 7}))
	vm.reply(jdwp.CSEventRequest, jdwp.ERSet, []byte{0, 0, 0, 1})
	entry := &sourceBreakpoints{boundTo: map[uint64]bool{}, library: &librarySource{loaded: true, lines: compiler.LineMap{
		{Class: "lib/C", Name: "compareTo", Descriptor: "(Ljava/lang/Object;)I"}: {3: 5},
		{Class: "lib/C", Name: "compareTo", Descriptor: "(Llib/C;)I"}:            {7: 9},
	}}}
	entry.requested = []*requestedBp{{line: 5, actual: 5, id: 1}, {line: 9, actual: 9, id: 2}}
	s.bindClasses(entry, []classRef{{refTypeTag: jdwp.TypeTagClass, typeID: 1}})
	if entry.requested[0].bound || !entry.requested[1].bound || len(s.bpLocations) != 1 {
		t.Errorf("bound %v and %v at %v, want only the second, in compareTo(C)", entry.requested[0].bound, entry.requested[1].bound, s.bpLocations)
	}
	for _, loc := range s.bpLocations {
		if loc.MethodID != 3 || loc.Index != 4 {
			t.Errorf("bound at %+v, want method 3 at 4", loc)
		}
	}
}
