package dapserver

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dap"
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
// closest line above: a for loop's update is compiled after its body.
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

// runClass is a class file of lib/Flow whose one method, run(I)I, has code of
// length bytes and a LineNumberTable of rows of a start index and a line.
func runClass(length int, rows ...[2]int) []byte {
	u2 := func(b []byte, v int) []byte { return binary.BigEndian.AppendUint16(b, uint16(v)) }
	u4 := func(b []byte, v int) []byte { return binary.BigEndian.AppendUint32(b, uint32(v)) }
	b := u2([]byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 52}, 9)
	// 1 lib/Flow, 2 its class, 3 java/lang/Object, 4 its class, 5 to 8 the
	// method's name and descriptor and the attributes' names.
	for i, name := range []string{"lib/Flow", "", "java/lang/Object", "", "run", "(I)I", "Code", "LineNumberTable"} {
		if name == "" {
			b = u2(append(b, 7), i) // CONSTANT_Class of the one before
		} else {
			b = append(u2(append(b, 1), len(name)), name...)
		}
	}
	b = u2(u2(u2(u2(u2(b, 0x21), 2), 4), 0), 0) // flags, this, super, no interfaces or fields
	lines := u2(nil, len(rows))
	for _, r := range rows {
		lines = u2(u2(lines, r[0]), r[1])
	}
	b = u2(u2(u2(u2(u2(b, 1), 0x9), 5), 6), 1) // one public static method run(I)I, one attribute
	b = u4(u2(b, 7), 8+length+4+6+len(lines))
	b = append(u4(u2(u2(b, 2), 2), length), make([]byte, length)...)
	b = u2(u2(b, 0), 1) // no exception handlers, one attribute
	b = append(u4(u2(b, 8), len(lines)), lines...)
	return u2(b, 0)
}

// A java agent (JaCoCo, an inline mock maker, an APM agent) rewrites the code
// of the classes it instruments, not their lines: such a class is still the
// decompiled one. One whose lines differ is another class.
func TestTextClassUnderAnAgent(t *testing.T) {
	file := runClass(8, [2]int{0, 5}, [2]int{4, 6}, [2]int{6, 7})
	for _, c := range []struct {
		name  string
		lines []jdwp.LineTableEntry // as loaded; none for ABSENT_INFORMATION
		want  bool
	}{
		{"the file's", []jdwp.LineTableEntry{{LineCodeIndex: 0, LineNumber: 5}, {LineCodeIndex: 4, LineNumber: 6}, {LineCodeIndex: 6, LineNumber: 7}}, true},
		{"instrumented", []jdwp.LineTableEntry{{LineCodeIndex: 15, LineNumber: 7}, {LineCodeIndex: 3, LineNumber: 5}, {LineCodeIndex: 9, LineNumber: 6}}, true},
		{"another version", []jdwp.LineTableEntry{{LineCodeIndex: 0, LineNumber: 5}, {LineCodeIndex: 4, LineNumber: 6}, {LineCodeIndex: 6, LineNumber: 6}, {LineCodeIndex: 8, LineNumber: 7}}, false},
		{"lines in another order", []jdwp.LineTableEntry{{LineCodeIndex: 0, LineNumber: 5}, {LineCodeIndex: 4, LineNumber: 7}, {LineCodeIndex: 6, LineNumber: 6}}, false},
		{"no line table", nil, false},
	} {
		s, _ := attachedSession(t)
		s.methodsCache[1] = []jdwp.MethodInfo{{MethodID: 2, Name: "run", Signature: "(I)I"}}
		s.lineTables[[2]uint64{1, 2}] = c.lines
		if got := s.hasCodeOf(1, file); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	s, _ := attachedSession(t)
	s.methodsCache[1] = []jdwp.MethodInfo{{MethodID: 2, Name: "run", Signature: "(I)I"}}
	s.lineTables[[2]uint64{1, 2}] = nil
	if !s.hasCodeOf(1, runClass(8)) {
		t.Error("a method without lines, loaded without a line table: not the file's")
	}
	s.methodsCache[1] = []jdwp.MethodInfo{{MethodID: 2, Name: "run", Signature: "(J)I"}}
	if s.hasCodeOf(1, runClass(8)) {
		t.Error("a class without the file's run(I)I: the file's")
	}
}

// A bridge method's line is the class's, not a statement's: a breakpoint in a
// decompiled text does not bind in one, whatever line of the text the map
// puts it on.
func TestDecompiledBreakpointsSkipBridges(t *testing.T) {
	s, vm := attachedSession(t)
	s.sigCache[1], s.textClasses[1] = "Llib/C;", true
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

// framesReply is a fake VM's answer to ThreadReference.Frames: frame i+1 in
// each class given, at index 0 of its method 1.
func framesReply(classes ...uint64) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(classes)))
	for i, class := range classes {
		b = binary.BigEndian.AppendUint64(b, uint64(i+1))
		b = append(b, jdwp.TypeTagClass)
		b = binary.BigEndian.AppendUint64(b, class)
		b = binary.BigEndian.AppendUint64(b, 1)
		b = binary.BigEndian.AppendUint64(b, 0)
	}
	return b
}

// The frames' texts are decompiled at once, and without the session's lock:
// one takes up to a second, and a stack shows many.
func TestStackTraceDecompilesOutsideTheLock(t *testing.T) {
	s, vm := attachedTo(t)
	vm.reply(jdwp.CSThreadReference, jdwp.TRFrameCount, []byte{0, 0, 0, 2})
	vm.reply(jdwp.CSThreadReference, jdwp.TRFrames, framesReply(1, 2))
	s.threadJdwp[1], s.threadDap[7] = 7, 1
	var held, oneByOne atomic.Bool
	var both sync.WaitGroup
	both.Add(2)
	decompile := func() ([]byte, compiler.Siblings) {
		if s.mu.TryLock() {
			s.mu.Unlock()
		} else {
			held.Store(true)
		}
		both.Done()
		done := make(chan struct{})
		go func() { both.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			oneByOne.Store(true)
		}
		return nil, nil
	}
	for id := uint64(1); id <= 2; id++ {
		s.sigCache[id] = fmt.Sprintf("Llib/C%d;", id)
		s.methodsCache[id] = []jdwp.MethodInfo{{MethodID: 1, Name: "m", Signature: "()V"}}
		s.sourceFiles[id] = fmt.Sprintf("C%d.java", id)
		s.lineTables[[2]uint64{id, 1}] = []jdwp.LineTableEntry{}
		s.sourceRefs = append(s.sourceRefs, &librarySource{name: s.sourceFiles[id], class: decompile})
		s.sourceRefByClass[id] = int(id)
	}
	if _, err := s.onStackTrace(json.RawMessage(`{"threadId": 1}`)); err != nil {
		t.Fatal(err)
	}
	if held.Load() || oneByOne.Load() {
		t.Errorf("decompiled under the lock %v, one after the other %v", held.Load(), oneByOne.Load())
	}
}

// The texts of a stack trace are decompiled at once, and the JDK's read the
// one image of the session, which takes one class at a time.
func TestJdkTextsReadAtOnce(t *testing.T) {
	cfg, err := config.Load("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{cfg: cfg, jdkSources: map[string]string{}} // decompiled, not src.zip's
	if compiler.NewJdkImage(s.jdkHome()) == nil {
		t.Skip("no JDK with jmods on this machine")
	}
	var texts []*librarySource
	for _, name := range []string{"java/util/ArrayList", "java/util/HashMap"} {
		src, ok := s.findLibrarySource(name, "")
		if !ok || src.files == nil {
			t.Fatalf("%s has no decompiled text", name)
		}
		texts = append(texts, src)
	}
	// Classes of modules not read yet, as a decompiler reads a supertype.
	var wg sync.WaitGroup
	for i, name := range []string{"java/sql/Date", "java/net/http/HttpClient", "java/util/logging/Logger", "javax/xml/parsers/DocumentBuilder"} {
		wg.Go(func() {
			if _, ok := texts[i%2].files(name); !ok {
				t.Errorf("%s was not read", name)
			}
		})
	}
	wg.Wait()
}

// A decompiled text is decompiled once in the process, whichever session
// shows it first: by what it is decompiled from.
func TestDecompiledTextsAreSharedInTheProcess(t *testing.T) {
	calls := 0
	text := func(key string) *librarySource {
		return &librarySource{name: "C.java", cacheKey: key, class: func() ([]byte, compiler.Siblings) { calls++; return nil, nil }}
	}
	key := fmt.Sprintf("%s %d", t.Name(), time.Now().UnixNano())
	first, second, other := text(key), text(key), text(key+" other")
	for _, src := range []*librarySource{first, second, other} {
		_ = src.load()
	}
	if calls != 2 || first.err == nil || !errors.Is(second.err, first.err) {
		t.Errorf("%d decompilations, errors %v and %v, want 2 and one error shared", calls, first.err, second.err)
	}
}

// Only a decompiled text takes breakpoints: any other source answers one
// unverified breakpoint for each requested one, saying why. So does a
// reference the client names another source with.
func TestSetBreakpointsWithoutADecompiledText(t *testing.T) {
	s, _ := attachedTo(t)
	s.sourceRefs = []*librarySource{
		{name: "Lib.java", archive: "lib-sources.jar", entry: "lib/Lib.java"},
		{name: "Other.java", class: func() ([]byte, compiler.Siblings) { return nil, nil }, loaded: true},
	}
	for _, c := range []struct {
		source  string
		message string
	}{
		{`{"name": "Lib.java", "sourceReference": 1}`, "only in a class it decompiled"},
		{`{"name": "Lib.java", "sourceReference": 3}`, "no source has the reference 3"},
		{`{"name": "Lib.java", "sourceReference": 2}`, "the reference 2 is Other.java, not Lib.java"},
		{`{"name": "Lib.java"}`, "neither a path nor a reference"},
	} {
		resp, err := s.onSetBreakpoints(json.RawMessage(`{"source": ` + c.source + `, "breakpoints": [{"line": 3}, {"line": 5}]}`))
		if err != nil {
			t.Fatal(err)
		}
		bps := resp.(dap.SetBreakpointsResponseBody).Breakpoints
		if len(bps) != 2 || bps[0].Line != 3 || bps[1].Line != 5 {
			t.Errorf("%s: %+v, want lines 3 and 5", c.source, bps)
			continue
		}
		for _, b := range bps {
			if b.Verified || !strings.Contains(b.Message, c.message) {
				t.Errorf("%s: %+v, want it unverified: %s", c.source, b, c.message)
			}
		}
	}
}

// A step in a frame of the project's asks the VM nothing more for the
// decompiled texts (textStep).
func TestTextStepInTheProjectAsksNoFrameCount(t *testing.T) {
	s, vm := attachedTo(t)
	writeFiles(t, s.cfg.BaseDir, map[string]string{"src/main/java/app/M.java": "package app;\nclass M {}\n"})
	vm.reply(jdwp.CSThreadReference, jdwp.TRFrames, framesReply(1))
	vm.reply(jdwp.CSThreadReference, jdwp.TRFrameCount, []byte{0, 0, 0, 1})
	s.sigCache[1], s.sourceFiles[1] = "Lapp/M;", "M.java"
	if from := s.textStepAt(7, jdwp.StepDepthOver); from != (textStep{}) {
		t.Errorf("textStep %+v in the project", from)
	}
	if n := vm.count(jdwp.CSThreadReference, jdwp.TRFrameCount); n != 0 {
		t.Errorf("%d frame counts asked for", n)
	}
}
