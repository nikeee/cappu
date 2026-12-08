package dapserver

import (
	"encoding/binary"
	"encoding/json"
	"os"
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
	s.sourceRefs = []librarySource{{name: "Bad.java", class: func() ([]byte, compiler.Siblings) { panic("truncated") }}}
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
	if _, ok := s.findLibrarySource("lib/Lib", "lib/Lib.java"); ok {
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
		src, ok := s.findLibrarySource("lib/Lib", "lib/Lib.java")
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
