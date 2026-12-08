package dapserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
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
