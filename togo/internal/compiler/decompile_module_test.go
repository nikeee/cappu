package compiler

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var moduleFixture = map[string]string{
	"module-info.java": `open module cappu.test.mod {
  requires java.logging;
  requires transitive java.sql;
  requires static java.compiler;
  requires static transitive java.xml;
  exports p;
  exports p.q to java.logging, java.sql;
  uses p.Svc;
  provides p.Svc with p.Impl, p.Outer.Impl2;
}
`,
	"p/Svc.java":   "package p; public interface Svc {}",
	"p/Impl.java":  "package p; public class Impl implements Svc {}",
	"p/Outer.java": "package p; public class Outer { public static class Impl2 implements Svc {} }",
	"p/q/Q.java":   "package p.q; public class Q {}",
}

// What javac added (`requires java.base`) is not source; everything else comes
// back as it was written.
func TestDecompileModuleInfo(t *testing.T) {
	dir := compileJava(t, moduleFixture)
	got, err := Decompile(readClass(t, dir, "module-info"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(moduleFixture["module-info.java"], "requires static transitive", "requires transitive static", 1)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if diagnostics := ParseSourceFile("module-info.java", got).AsSourceFile().ParseDiagnostics; len(diagnostics) > 0 {
		t.Errorf("the declaration does not parse: %s", diagnostics[0].MessageText)
	}
}

func TestDecompileModuleInfoWithOpens(t *testing.T) {
	dir := compileJava(t, map[string]string{
		"module-info.java": "module m { requires java.base; opens p; opens p.q to java.sql; }",
		"p/A.java":         "package p; class A {}",
		"p/q/B.java":       "package p.q; class B {}",
	})
	got, err := Decompile(readClass(t, dir, "module-info"))
	if err != nil {
		t.Fatal(err)
	}
	// A `requires java.base` source wrote is not marked as javac's own.
	want := "module m {\n  requires java.base;\n  opens p;\n  opens p.q to java.sql;\n}\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestDisassembleModuleInfoLikeJavap(t *testing.T) {
	if !hasTool("javap") {
		t.Skip("no JDK (javap)")
	}
	dir := compileJava(t, moduleFixture)
	want, err := exec.Command("javap", "-c", "-p", filepath.Join(dir, "module-info.class")).Output()
	if err != nil {
		t.Fatalf("javap: %v", err)
	}
	got, err := Disassemble(readClass(t, dir, "module-info"))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("got:\n%s\njavap:\n%s", got, want)
	}
}

// A Module attribute that ends early is an error, not a crash and not half a
// declaration.
func TestDecompileTruncatedModuleAttribute(t *testing.T) {
	dir := compileJava(t, moduleFixture)
	classFile, err := ReadClassFile(readClass(t, dir, "module-info"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range classFile.Attributes {
		if classFile.Attributes[i].Name != "Module" {
			continue
		}
		whole := classFile.Attributes[i].Bytes
		for cut := 0; cut < len(whole); cut++ {
			classFile.Attributes[i].Bytes = whole[:cut]
			if _, err := decompileModule(classFile); err == nil {
				t.Fatalf("a Module attribute cut to %d of %d bytes was written", cut, len(whole))
			}
			if _, err := renderModule(classFile); err == nil {
				t.Fatalf("a Module attribute cut to %d of %d bytes was listed", cut, len(whole))
			}
		}
	}
}
