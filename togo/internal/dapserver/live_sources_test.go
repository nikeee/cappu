package dapserver

// Live test of issue #63: frames in a dependency and in the JDK get their
// source through a sourceReference.

import (
	"archive/zip"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/packages"
)

const libSource = `package lib;

public class Lib {
  public static int twice(int n) {
    int doubled = n * 2;
    return doubled;
  }
}
`

const otherSource = `package other;

public class Other {
  public static int thrice(int n) {
    return n * 3;
  }
}
`

const librariesMain = `package app;

public class M {
  public static void main(String[] a) {
    int r = lib.Lib.twice(21); // LIB
    r += other.Other.thrice(1); // OTHER
    java.util.List<Integer> list = new java.util.ArrayList<>(java.util.List.of(3, 1, 2));
    list.sort((x, y) -> {
      return Integer.compare(x, y); // CMP
    });
    System.out.println("done " + r);
  }
}
`

// libraryJar compiles a class with javac -g and packs it, with the classes
// javac wrote beside it (nested, anonymous), into a jar.
func libraryJar(t *testing.T, binary, source string) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, filepath.Base(binary)+".java")
	if err := os.WriteFile(src, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	classes := filepath.Join(dir, "classes")
	if out, err := exec.Command("javac", "-g", "-d", classes, src).CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	var entries []compiler.ZipEntryInput
	err := filepath.WalkDir(classes, func(file string, _ fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(file, ".class") {
			return err
		}
		b, err := os.ReadFile(file)
		rel, _ := filepath.Rel(classes, file)
		entries = append(entries, compiler.ZipEntryInput{Name: filepath.ToSlash(rel), Bytes: b})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return compiler.WriteZip(entries)
}

// stepIntoSource steps into the call on the line a breakpoint stopped at and
// returns the source of the frame it lands in, and that source's text.
func (d *driver) stepIntoSource(t *testing.T, threadID int, wantFrame string) (map[string]any, string) {
	t.Helper()
	d.request(t, "stepIn", map[string]any{"threadId": threadID})
	_, top := d.stoppedTop(t)
	if top["name"] != wantFrame {
		t.Fatalf("stepped into %v, want %s", top["name"], wantFrame)
	}
	source, _ := top["source"].(map[string]any)
	return source, d.sourceText(t, source)
}

// sourceText is the text the source request gives for a frame's source.
func (d *driver) sourceText(t *testing.T, source map[string]any) string {
	t.Helper()
	ref, _ := source["sourceReference"].(float64)
	if ref <= 0 || source["path"] != nil {
		t.Fatalf("source %v, want a sourceReference and no path", source)
	}
	resp := d.request(t, "source", map[string]any{"source": source, "sourceReference": int(ref)})
	if resp["success"] != true {
		t.Fatalf("source request failed: %v", resp["message"])
	}
	return resp["body"].(map[string]any)["content"].(string)
}

// A frame in a dependency shows the dependency's -sources.jar from the
// package store, or the decompiled class when the store has none; a frame in
// the JDK shows the JDK's src.zip, or the decompiled class from its jmods.
func TestDebugLibrarySourcesLive(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CAPPU_PACKAGE_STORE", store)
	d, dir := startFiles(t, map[string]string{
		"cappu.json":               `{}`,
		"src/main/java/app/M.java": librariesMain,
		"cappu-lock.json": `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "lib", "version": "1.0" }, "source": "maven-central", "sha256": "" },
  { "coordinates": { "groupId": "com.example", "artifactId": "other", "version": "1.0" }, "source": "maven-central", "sha256": "" }
] }`,
	}, nil)
	writeFiles(t, dir, map[string]string{
		".cappu/lib/classes/lib-1.0.jar":   string(libraryJar(t, "lib/Lib", libSource)),
		".cappu/lib/classes/other-1.0.jar": string(libraryJar(t, "other/Other", otherSource)),
	})
	sources, ok := install.StorePathFor(packages.NewCoordinates("com.example", "lib", "1.0").WithClassifier("sources"))
	if !ok {
		t.Fatal("no store path for the sources jar")
	}
	if err := os.MkdirAll(filepath.Dir(sources), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sources, compiler.WriteZip([]compiler.ZipEntryInput{{Name: "lib/Lib.java", Bytes: []byte(libSource)}}), 0o644); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	d.setBreakpoints(t, path, markerLine(t, librariesMain, "LIB"), markerLine(t, librariesMain, "OTHER"), markerLine(t, librariesMain, "CMP"))
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	d.request(t, "configurationDone", nil)

	threadID, _ := d.stoppedTop(t)
	source, text := d.stepIntoSource(t, threadID, "lib.Lib.twice")
	if source["name"] != "Lib.java" || text != libSource {
		t.Errorf("Lib source %v with text %q, want the sources jar's", source, text)
	}
	// Not the project's code: VS Code greys such frames out. Only a decompiled
	// text says where it comes from.
	if source["presentationHint"] != "deemphasize" || source["origin"] != nil {
		t.Errorf("Lib source %v, want it deemphasized without an origin", source)
	}

	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.stoppedTop(t)
	source, text = d.stepIntoSource(t, threadID, "other.Other.thrice")
	if source["name"] != "Other.java" || !strings.Contains(text, "class Other") || !strings.Contains(text, "thrice(") {
		t.Errorf("Other source %v with text %q, want the decompiled class", source, text)
	}
	if source["presentationHint"] != "deemphasize" || source["origin"] != "decompiled" {
		t.Errorf("Other source %v, want it deemphasized and decompiled", source)
	}

	d.request(t, "continue", map[string]any{"threadId": threadID})
	d.stoppedTop(t)
	stack := d.request(t, "stackTrace", map[string]any{"threadId": threadID})
	var jdkFrame map[string]any
	for _, f := range stack["body"].(map[string]any)["stackFrames"].([]any) {
		if frame := f.(map[string]any); strings.HasPrefix(frame["name"].(string), "java.util.") {
			jdkFrame = frame
			break
		}
	}
	if jdkFrame == nil {
		t.Fatal("no java.util frame below the comparator")
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	home := (&Session{cfg: cfg}).jdkHome()
	srcZip := filepath.Join(home, "lib", "src.zip")
	if fileExists(srcZip) || compiler.NewJdkImage(home) != nil {
		source, _ := jdkFrame["source"].(map[string]any)
		text := d.sourceText(t, source)
		if !strings.Contains(text, "package java.util;") {
			t.Errorf("JDK frame %v: source text %q", jdkFrame["name"], text)
		}
		if source["presentationHint"] != "deemphasize" {
			t.Errorf("JDK frame %v: source %v, want it deemphasized", jdkFrame["name"], source)
		}
		if name, _ := source["name"].(string); fileExists(srcZip) && text != srcZipEntry(t, srcZip, name) {
			t.Errorf("JDK frame %v: source text is not src.zip's", jdkFrame["name"])
		}
	} else if jdkFrame["source"] != nil {
		t.Errorf("JDK frame %v has a source %v without src.zip and jmods", jdkFrame["name"], jdkFrame["source"])
	}
	d.setBreakpoints(t, path) // the comparator runs more than once
	d.runToEnd(t, threadID)
	if !strings.Contains(d.output(), "done 45") {
		t.Errorf("output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// srcZipEntry is the text of java/util/name in the JDK's src.zip, below the
// java.base module directory since JDK 9.
func srcZipEntry(t *testing.T, srcZip, name string) string {
	r, err := zip.OpenReader(srcZip)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	for _, entry := range []string{"java.base/java/util/" + name, "java/util/" + name} {
		if b, err := fs.ReadFile(r, entry); err == nil {
			return string(b)
		}
	}
	t.Fatalf("src.zip has no java/util/%s", name)
	return ""
}

const projectMain = `package app;

public class M {
  public static void main(String[] a) {
    String g = gen.Greeting.text(); // GEN
    other.Weird.w(); // WEIRD
    Gone.g(); // GONE
    System.out.println("done " + g);
  }
}
`

// The project's own classes are not library code: a class an annotation
// processor generated shows its generated file, one whose file is not in its
// package's directory that file, and one whose file is gone no source rather
// than a decompiled stand-in.
func TestDebugProjectSourcesLive(t *testing.T) {
	d, dir := startFiles(t, map[string]string{
		"cappu.json":                   `{}`,
		"src/main/java/app/M.java":     projectMain,
		"src/main/java/app/Weird.java": "package other;\n\npublic class Weird {\n  public static void w() {\n    System.out.println(\"weird\");\n  }\n}\n",
		"src/main/java/app/Gone.java":  "package app;\n\npublic class Gone {\n  public static void g() {\n    System.out.println(\"gone\");\n  }\n}\n",
	}, nil)
	writeFiles(t, dir, map[string]string{".cappu/lib/processors/gen.jar": string(genProcessorJar(t))})
	path := filepath.Join(dir, "src", "main", "java", "app", "M.java")
	d.setBreakpoints(t, path, markerLine(t, projectMain, "GEN"), markerLine(t, projectMain, "WEIRD"), markerLine(t, projectMain, "GONE"))
	if launch := d.request(t, "launch", map[string]any{}); launch["success"] != true {
		t.Fatalf("launch failed: %v", launch["message"])
	}
	if err := os.Remove(filepath.Join(dir, "src", "main", "java", "app", "Gone.java")); err != nil {
		t.Fatal(err)
	}
	d.request(t, "configurationDone", nil)

	for _, c := range []struct{ frame, path string }{
		{"gen.Greeting.text", sessionTree(t, dir, "generated-sources", "sources", "gen", "Greeting.java")},
		{"other.Weird.w", filepath.Join(dir, "src", "main", "java", "app", "Weird.java")},
		{"app.Gone.g", ""},
	} {
		threadID, _ := d.stoppedTop(t)
		d.request(t, "stepIn", map[string]any{"threadId": threadID})
		_, top := d.stoppedTop(t)
		source, _ := top["source"].(map[string]any)
		switch {
		case top["name"] != c.frame:
			t.Errorf("stepped into %v, want %s", top["name"], c.frame)
		case c.path == "" && source != nil:
			t.Errorf("%s: source %v, want none: its file is gone", c.frame, source)
		case c.path != "" && (source["path"] != c.path || source["sourceReference"] != nil):
			t.Errorf("%s: source %v, want the file %s", c.frame, source, c.path)
		}
		d.request(t, "continue", map[string]any{"threadId": threadID})
	}
	d.event(t, "terminated")
	if !strings.Contains(d.output(), "done generated!") {
		t.Errorf("output = %q", d.output())
	}
	d.request(t, "disconnect", nil)
}
