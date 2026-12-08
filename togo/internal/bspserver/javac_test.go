package bspserver

import (
	"archive/zip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/lsp"
)

// blockingProcessor puts an annotation processor into dir's
// .cappu/lib/processors that keeps javac busy: in its first round it creates
// the marker file, then waits until the release file exists. Both paths reach
// it through the environment javac inherits. Gated on javac.
func blockingProcessor(t *testing.T, dir string) (marker, release string) {
	t.Helper()
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	work := t.TempDir()
	marker, release = filepath.Join(work, "running"), filepath.Join(work, "release")
	t.Setenv("CAPPU_BLOCKER_MARKER", marker)
	t.Setenv("CAPPU_BLOCKER_RELEASE", release)
	src := filepath.Join(work, "Blocker.java")
	write(t, src, `import java.nio.file.*;
import java.util.Set;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.TypeElement;

@SupportedAnnotationTypes("*")
public class Blocker extends AbstractProcessor {
  @Override public SourceVersion getSupportedSourceVersion() { return SourceVersion.latestSupported(); }
  @Override public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment round) {
    if (round.processingOver()) return false;
    try {
      Files.writeString(Path.of(System.getenv("CAPPU_BLOCKER_MARKER")), "running");
      Path release = Path.of(System.getenv("CAPPU_BLOCKER_RELEASE"));
      while (!Files.exists(release)) Thread.sleep(10);
    } catch (Exception e) {
      throw new RuntimeException(e);
    }
    return false;
  }
}
`)
	classes := filepath.Join(work, "classes")
	if out, err := exec.Command("javac", "-d", classes, src).CombinedOutput(); err != nil {
		t.Fatalf("javac Blocker.java: %v: %s", err, out)
	}
	class, err := os.ReadFile(filepath.Join(classes, "Blocker.class"))
	if err != nil {
		t.Fatal(err)
	}
	jar := filepath.Join(dir, ".cappu/lib/processors/blocker.jar")
	if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(jar)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, content := range map[string][]byte{
		"Blocker.class": class,
		"META-INF/services/javax.annotation.processing.Processor": []byte("Blocker\n"),
	} {
		w, err := zw.Create(name)
		if err == nil {
			_, err = w.Write(content)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return marker, release
}

// awaitFile waits until path exists, failing when the server answers a
// request first (the processor never ran). It returns the notifications that
// arrived meanwhile.
func (c *client) awaitFile(path string) []msg {
	c.t.Helper()
	deadline := time.After(2 * time.Minute)
	var notes []msg
	for {
		if _, err := os.Stat(path); err == nil {
			return notes
		}
		select {
		case m, ok := <-c.msgs:
			if !ok {
				c.t.Fatal("the server closed the connection")
			}
			if m.Method == "" {
				c.t.Fatalf("request %s answered before javac reached the processor: %s", m.ID, m.Result)
			}
			notes = append(notes, m)
		case <-deadline:
			c.t.Fatalf("%s did not appear within two minutes", path)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// response reads up to the response to the request with the given id and
// returns it with the notifications before it.
func (c *client) response(id string) (msg, []msg) {
	c.t.Helper()
	var notes []msg
	for {
		m := c.read()
		if m.Method != "" {
			notes = append(notes, m)
			continue
		}
		if string(m.ID) != id {
			c.t.Fatalf("response to %s while waiting for %s: %s", m.ID, id, m.Result)
		}
		return m, notes
	}
}

// A $/cancelRequest during a compile stops javac and answers StatusCode 3
// (#56): the processor keeps javac running until the release file appears,
// which it never does, so only killing javac ends the request. Nothing of the
// cancelled compile reaches the class directory or the diagnostics, and the
// next compile builds normally.
func TestCompileCancelStopsJavac(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M { int x = \"s\"; }")
	marker, _ := blockingProcessor(t, dir)
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	main := map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}, "originId": "o"}

	c.send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "buildTarget/compile", "params": main})
	before := c.awaitFile(marker)
	c.send(map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": 7}})
	res, notes := c.response("7")
	notes = append(before, notes...)
	var r struct {
		StatusCode int `json:"statusCode"`
	}
	_ = json.Unmarshal(res.Result, &r)
	if r.StatusCode != statusCancelled {
		t.Fatalf("cancelled compile: %s", res.Result)
	}
	for _, n := range notes {
		if n.Method == "build/publishDiagnostics" {
			t.Errorf("the cancelled compile published diagnostics: %s", n.Params)
		}
	}
	// Its compile-task finishes cancelled, without a compile-report (#52).
	if tasks := taskNotes(t, notes); len(tasks) != 2 || tasks[0].DataKind != "compile-task" ||
		tasks[1].Method != "build/taskFinish" || tasks[1].Status != statusCancelled || tasks[1].DataKind != "" {
		t.Errorf("task notifications of the cancelled compile: %+v", tasks)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, ".cappu/test-build/classes")); err == nil && len(entries) > 0 {
		t.Errorf("the cancelled compile wrote %d entries into the class directory", len(entries))
	}

	if err := os.Remove(filepath.Join(dir, ".cappu/lib/processors/blocker.jar")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M {}")
	result, _ := c.call("buildTarget/compile", main)
	_ = json.Unmarshal(result, &r)
	if _, err := os.Stat(filepath.Join(dir, ".cappu/test-build/classes/app/M.class")); r.StatusCode != statusOK || err != nil {
		t.Fatalf("compile after the cancel: %s, %v", result, err)
	}
}

// Diagnostics underline the token javac points at (#56), with columns in
// UTF-16 code units: a tab is one, the emoji two.
func TestCompileDiagnosticRanges(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src/main/java/app/M.java")
	write(t, src, "package app;\nclass M {\n\tString s = \"\U0001F600\"; int y = zz;\n\tint x = \"s\";\n}\n")
	c := start(t, dir)
	c.call("build/initialize", map[string]any{})
	_, notes := c.call("buildTarget/compile", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}})
	var got []lsp.Range
	for _, n := range notes {
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Diagnostics []lsp.Diagnostic `json:"diagnostics"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if n.Method == "build/publishDiagnostics" && p.TextDocument.URI == pathToURI(src) {
			for _, d := range p.Diagnostics {
				got = append(got, d.Range)
			}
		}
	}
	want := []lsp.Range{
		{Start: lsp.Position{Line: 2, Character: 26}, End: lsp.Position{Line: 2, Character: 28}}, // zz
		{Start: lsp.Position{Line: 3, Character: 9}, End: lsp.Position{Line: 3, Character: 12}},  // "s"
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ranges %+v, want %+v", got, want)
	}
}

func TestDiagnosticRange(t *testing.T) {
	text := "class M {\r\n  int y = a.missing();\r\n  int z = 1\r\n\tchar c = 'x\\'' ;\r\n  int w = 12 + q; \r\n}"
	cases := []struct {
		name         string
		line, column int
		want         [2]int // start and end character on line-1
	}{
		{"an identifier", 2, 11, [2]int{10, 11}},
		{"a dot with the name after it", 2, 12, [2]int{11, 19}},
		{"another character", 2, 21, [2]int{20, 21}},
		{"the end of the line: the line without its indentation", 3, 12, [2]int{2, 11}},
		{"no column: the line", 2, 0, [2]int{2, 22}},
		{"a char literal with an escaped quote", 4, 11, [2]int{10, 15}},
		{"a number", 5, 11, [2]int{10, 12}},
		{"a space: the line without trailing blanks", 5, 13, [2]int{2, 17}},
		{"a column past the line", 6, 9, [2]int{0, 1}},
	}
	for _, tc := range cases {
		got := diagnosticRange(text, tc.line, tc.column)
		want := lsp.Range{Start: lsp.Position{Line: tc.line - 1, Character: tc.want[0]}, End: lsp.Position{Line: tc.line - 1, Character: tc.want[1]}}
		if got != want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, want)
		}
	}
	// a line the text does not have keeps javac's position
	if got, want := diagnosticRange(text, 9, 3), (lsp.Range{Start: lsp.Position{Line: 8, Character: 2}, End: lsp.Position{Line: 8, Character: 2}}); got != want {
		t.Errorf("missing line: got %+v, want %+v", got, want)
	}
}
