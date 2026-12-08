package compile

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
)

func hasJDK() bool {
	return exec.Command("javac", "-version").Run() == nil && exec.Command("javap", "-version").Run() == nil
}

// End-to-end orchestrator test: RunCompile under the experimental compiler emits
// the same class bytes the emitter baseline records, written to the output tree.
func TestRunCompileExperimentalClasses(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "Hello.java")
	if err := os.WriteFile(src, []byte(`public class Hello { public static void main(String[] args) { System.out.println("Hello, world"); } }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"),
		[]byte(`{"compilerOptions":{"output":"classes","experimentalCompiler":{"enabled":true}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(dir, "dist")
	result := RunCompile(context.Background(), []string{src}, Options{OutDir: outDir, Config: cfg})
	if !result.Success {
		t.Fatalf("compile failed: %+v", result.Diagnostics)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "Hello.class"))
	if err != nil {
		t.Fatalf("Hello.class not written: %v", err)
	}
	want, err := os.ReadFile(filepath.Join("..", "..", "..", "test-fixtures", "emitter", "emit-baselines", "Hello.class"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("written Hello.class (%d bytes) differs from the emitter baseline (%d bytes)", len(got), len(want))
	}
}

// The experimental compiler reports semantic errors and writes nothing.
func TestRunCompileReportsErrors(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "Bad.java")
	if err := os.WriteFile(src, []byte("class Bad { void f(String s) {} void m() { f(1); } }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"),
		[]byte(`{"compilerOptions":{"output":"classes","experimentalCompiler":{"enabled":true}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load("", dir)
	result := RunCompile(context.Background(), []string{src}, Options{OutDir: filepath.Join(dir, "dist"), Config: cfg})
	if result.Success {
		t.Error("expected a failing compile for an undefined symbol")
	}
	if len(result.Written) != 0 {
		t.Errorf("a failing compile must write nothing, wrote %v", result.Written)
	}
	if !hasError(result.Diagnostics) {
		t.Errorf("expected an error diagnostic, got %+v", result.Diagnostics)
	}
}

// RunCheck reports a type error without writing class files (#30).
func TestRunCheckReportsErrors(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "Bad.java")
	if err := os.WriteFile(src, []byte(`class Bad { int x = "no"; }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load("", dir)
	diagnostics := RunCheck([]string{src}, cfg)
	if !hasError(diagnostics) {
		t.Errorf("expected an error diagnostic, got %+v", diagnostics)
	}
}

// RunCheck returns no errors for clean code.
func TestRunCheckClean(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "A.java")
	if err := os.WriteFile(src, []byte("class A { int x = 1; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load("", dir)
	if hasError(RunCheck([]string{src}, cfg)) {
		t.Error("expected no errors for clean code")
	}
}

// experimentalCompiler.debugInfo threads through to the emitter: with it on, a
// method's locals produce a LocalVariableTable (like javac -g); off (the
// default) matches default javac and emits none.
func TestRunCompileDebugInfoEmitsLocalVariableTable(t *testing.T) {
	compileWith := func(debugInfo bool) []byte {
		dir := t.TempDir()
		src := writeFile(t, dir, "L.java", "class L { int f() { int x = 1; return x; } }")
		writeFile(t, dir, "cappu.json",
			`{"compilerOptions":{"experimentalCompiler":{"enabled":true,"debugInfo":`+strconv.FormatBool(debugInfo)+`}}}`)
		r := RunCompile(context.Background(), []string{src}, Options{OutDir: dir, Config: loadCfg(t, dir)})
		if !r.Success {
			t.Fatalf("compile failed: %+v", r)
		}
		b, err := os.ReadFile(filepath.Join(dir, "L.class"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if on := compileWith(true); !bytes.Contains(on, []byte("LocalVariableTable")) {
		t.Error("debugInfo:true should emit a LocalVariableTable")
	}
	if off := compileWith(false); bytes.Contains(off, []byte("LocalVariableTable")) {
		t.Error("debugInfo:false (default) should not emit a LocalVariableTable")
	}
}

// A fully-qualified static call (gen.Greeting.text(), no import) must resolve and
// emit, not degrade to a placeholder. Regression for the qualified-type-name
// receiver case (nikeee/cappu CI processor e2e).
func TestRunCompileFullyQualifiedStaticCall(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "src/main/java/gen/Greeting.java",
		`package gen; public class Greeting { public static String text() { return "hi"; } }`)
	main := writeFile(t, dir, "src/main/java/Main.java",
		"public class Main { public static void main(String[] a) { System.out.println(gen.Greeting.text()); } }")
	greeting := filepath.Join(dir, "src/main/java/gen/Greeting.java")
	writeFile(t, dir, "cappu.json", "{}")
	r := RunCompile(context.Background(), []string{main, greeting}, Options{Experimental: boolp(true), OutDir: filepath.Join(dir, "dist"), Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("fully-qualified static call should compile, got %+v", r)
	}
	if len(r.Degraded) != 0 {
		t.Errorf("Main.main should not degrade, degraded = %v", r.Degraded)
	}
}

// TestValidateAgainstJavac ports validateJavac.test.ts (JDK-gated): our emitted
// bytecode's normalized disassembly must match javac's.
func TestValidateAgainstJavac(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac/javap not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "V.java")
	if err := os.WriteFile(src, []byte("class V { int add(int a, int b) { return a + b; } }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"),
		[]byte(`{"compilerOptions":{"output":"classes","experimentalCompiler":{"enabled":true}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load("", dir)
	result := RunCompile(context.Background(), []string{src}, Options{OutDir: dir, Config: cfg})
	if !result.Success {
		t.Fatalf("compile failed: %+v", result.Diagnostics)
	}
	v := compiler.ValidateAgainstJavac([]string{src}, result.Written, "javac")
	if !v.OK || v.Compared != 1 {
		t.Errorf("validation = %+v, want OK with 1 class compared", v)
	}
}

func TestValidateUnavailableJavac(t *testing.T) {
	v := compiler.ValidateAgainstJavac([]string{"X.java"}, nil, "cappu-no-such-javac")
	if v.OK || v.Error == "" {
		t.Errorf("an unavailable javac should yield an error result, got %+v", v)
	}
}

// --- runCompile suite (port of src/compiler/compiler.test.ts) ---------------

func boolp(b bool) *bool { return &b }

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func loadCfg(t *testing.T, dir string) *config.Config {
	t.Helper()
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func zipNames(t *testing.T, jar string) []string {
	t.Helper()
	b, err := os.ReadFile(jar)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range compiler.ReadZipEntries(b) {
		names = append(names, e.Name)
	}
	return names
}

func TestRunCompileCleanReturnsWritten(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "A.java", "class A { int x = 1; }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Config: loadCfg(t, dir)})
	if !r.Success || len(r.Written) != 1 || r.Written[0] != filepath.Join(dir, "A.class") {
		t.Errorf("result = %+v", r)
	}
	if len(r.Degraded) != 0 {
		t.Errorf("degraded = %v", r.Degraded)
	}
}

func TestRunCompileParseErrorLocated(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "Broken.java", "class Broken {")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Config: loadCfg(t, dir)})
	if r.Success || len(r.Written) != 0 || len(r.Diagnostics) == 0 {
		t.Fatalf("expected a failing located diagnostic, got %+v", r)
	}
	d := r.Diagnostics[0]
	if d.Severity != "error" || d.File != src || d.Line <= 0 || d.Column <= 0 {
		t.Errorf("diagnostic = %+v", d)
	}
}

func TestRunCompileCheckerDiagAndTypeCheckOff(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "C.java", `class C { int x = "s"; }`)
	checked := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Config: loadCfg(t, dir)})
	if checked.Success || !hasError(checked.Diagnostics) {
		t.Errorf("checked compile should fail, got %+v", checked)
	}
	unchecked := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, TypeCheck: boolp(false), Config: loadCfg(t, dir)})
	if !unchecked.Success {
		t.Errorf("typeCheck:false should succeed, got %+v", unchecked)
	}
}

func TestRunCompileFailOnDegrade(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "D.java", "class D { D() { this(1); } D(int x) { } }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, FailOnDegrade: boolp(true), Config: loadCfg(t, dir)})
	if len(r.Degraded) == 0 {
		return // construct became supported; nothing to assert
	}
	if r.Success {
		t.Error("failOnDegrade should fail when a body degraded")
	}
}

// Port of compiler.test.ts "the experimental compiler surfaces nullness warnings".
func TestRunCompileNullnessWarning(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "A.java", "@NullMarked class A { void f(String s) {} void g() { f(null); } }")
	writeFile(t, dir, "cappu.json", `{"compilerOptions":{"nullness":{"enabled":true}}}`)
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Config: loadCfg(t, dir)})
	if !r.Success { // warnings do not fail the build
		t.Fatalf("expected success, got %+v", r)
	}
	if !slices.ContainsFunc(r.Diagnostics, func(d CompileDiagnostic) bool {
		return d.Code == 1307 && d.Severity == "warning"
	}) {
		t.Errorf("expected a 1307 nullness warning, got %+v", r.Diagnostics)
	}
}

// Port of compiler.test.ts "the experimental compiler stays silent ... when off".
func TestRunCompileNullnessOffByDefault(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "A.java", "@NullMarked class A { void f(String s) {} void g() { f(null); } }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("expected success, got %+v", r)
	}
	if slices.ContainsFunc(r.Diagnostics, func(d CompileDiagnostic) bool { return d.Code == 1307 }) {
		t.Errorf("nullness off by default should emit no 1307, got %+v", r.Diagnostics)
	}
}

func TestMissingConfiguredPathsWarnsOnlyWithConfig(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "cappu.json", `{ "compilerOptions": { "classPath": ["./no-such-dir"] } }`)
	missing := MissingConfiguredPaths(loadCfg(t, dir))
	if !contains(missing, filepath.Join(dir, "no-such-dir")) || !contains(missing, filepath.Join(dir, "src/main/java")) {
		t.Errorf("missing = %v", missing)
	}
	bare := t.TempDir()
	if m := MissingConfiguredPaths(loadCfg(t, bare)); len(m) != 0 {
		t.Errorf("no cappu.json should warn nothing, got %v", m)
	}
}

func TestMissingConfiguredPathsSkipsExternalDefaults(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "cappu.json", "{}")
	missing := MissingConfiguredPaths(loadCfg(t, dir))
	for _, ext := range []string{"target/dependency", "build/libs", "lib", "libs"} {
		if contains(missing, filepath.Join(dir, ext)) {
			t.Errorf("external default %s should not warn", ext)
		}
	}
}

func TestRunCompileAbsentDirsNoThrow(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "cappu.json", `{ "compilerOptions": { "classPath": ["./nope"], "sourcePaths": ["./nada"] } }`)
	src := writeFile(t, dir, "A.java", "class A { }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Config: loadCfg(t, dir)})
	if !r.Success {
		t.Errorf("compile with absent dirs should succeed, got %+v", r)
	}
}

func TestRunCompileJarPacksClasses(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "A.java", "package app; class A { }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: filepath.Join(dir, "dist"), Output: "jar", Config: loadCfg(t, dir)})
	if !r.Success || len(r.Written) == 0 || !strings.HasSuffix(r.Written[0], ".jar") {
		t.Fatalf("result = %+v", r)
	}
	got := zipNames(t, r.Written[0])
	want := []string{"META-INF/MANIFEST.MF", "app/A.class"}
	if !equalStrings(got, want) {
		t.Errorf("jar entries = %v, want %v", got, want)
	}
}

func TestRunCompileReportsMainClass(t *testing.T) {
	// an application: a single main(String[]) entry point is detected
	app := t.TempDir()
	src := writeFile(t, app, "App.java", "package app; public class App { public static void main(String[] a) {} }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: filepath.Join(app, "dist"), Output: "jar", Config: loadCfg(t, app)})
	if !r.Success || r.MainClass != "app.App" {
		t.Fatalf("app: MainClass = %q (success=%v)", r.MainClass, r.Success)
	}
	// a library: no main, so no Main-Class and no run hint
	lib := t.TempDir()
	libSrc := writeFile(t, lib, "Lib.java", "package app; public class Lib { }")
	r = RunCompile(context.Background(), []string{libSrc}, Options{Experimental: boolp(true), OutDir: filepath.Join(lib, "dist"), Output: "jar", Config: loadCfg(t, lib)})
	if !r.Success || r.MainClass != "" {
		t.Fatalf("library: MainClass = %q (success=%v)", r.MainClass, r.Success)
	}
}

func TestRunCompileResourcesCopied(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "A.java", "package app; class A { }")
	writeFile(t, dir, "src/main/resources/conf/app.properties", "k=v\n")
	writeFile(t, dir, "src/main/resources/top.txt", "hi")
	out := filepath.Join(dir, "dist")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: out, Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("compile failed: %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "conf", "app.properties")); string(b) != "k=v\n" {
		t.Errorf("app.properties = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "top.txt")); string(b) != "hi" {
		t.Errorf("top.txt = %q", b)
	}
	jarred := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: out, Output: "jar", Config: loadCfg(t, dir)})
	got := append([]string{}, zipNames(t, jarred.Written[0])...)
	sortStrings(got)
	want := []string{"META-INF/MANIFEST.MF", "app/A.class", "conf/app.properties", "top.txt"}
	if !equalStrings(got, want) {
		t.Errorf("jar entries = %v, want %v", got, want)
	}
}

func TestRunCompileMainClass(t *testing.T) {
	decodeManifest := func(t *testing.T, jar string) string {
		b, _ := os.ReadFile(jar)
		return string(compiler.ReadZipEntries(b)[0].Read())
	}
	// unique main -> detected
	dir := t.TempDir()
	src := writeFile(t, dir, "M.java", "package app; public class M { public static void main(String[] a) {} }")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: dir, Output: "jar", Config: loadCfg(t, dir)})
	if !r.Success || decodeManifest(t, r.Written[0]) != "Manifest-Version: 1.0\r\nMain-Class: app.M\r\n\r\n" {
		t.Errorf("unique main manifest = %q", decodeManifest(t, r.Written[0]))
	}
	// two mains, nothing configured -> no Main-Class
	dir2 := t.TempDir()
	a := writeFile(t, dir2, "A.java", "public class A { public static void main(String[] a) {} }")
	b := writeFile(t, dir2, "B.java", "public class B { public static void main(String... a) {} }")
	r2 := RunCompile(context.Background(), []string{a, b}, Options{Experimental: boolp(true), OutDir: dir2, Output: "jar", Config: loadCfg(t, dir2)})
	if !r2.Success || decodeManifest(t, r2.Written[0]) != "Manifest-Version: 1.0\r\n\r\n" {
		t.Errorf("two-mains manifest = %q", decodeManifest(t, r2.Written[0]))
	}
	// configured mainClass wins
	dir3 := t.TempDir()
	writeFile(t, dir3, "cappu.json", `{ "compilerOptions": { "mainClass": "B" } }`)
	a3 := writeFile(t, dir3, "A.java", "public class A { public static void main(String[] a) {} }")
	b3 := writeFile(t, dir3, "B.java", "public class B { public static void main(String[] a) {} }")
	r3 := RunCompile(context.Background(), []string{a3, b3}, Options{Experimental: boolp(true), OutDir: dir3, Output: "jar", Config: loadCfg(t, dir3)})
	if !r3.Success || decodeManifest(t, r3.Written[0]) != "Manifest-Version: 1.0\r\nMain-Class: B\r\n\r\n" {
		t.Errorf("configured-main manifest = %q", decodeManifest(t, r3.Written[0]))
	}
}

func TestRunCompileMultipleMainsWarn(t *testing.T) {
	dir := t.TempDir()
	a := writeFile(t, dir, "A.java", "public class A { public static void main(String[] a) {} }")
	b := writeFile(t, dir, "B.java", "public class B { public static void main(String[] a) {} }")
	r := RunCompile(context.Background(), []string{a, b}, Options{Experimental: boolp(true), OutDir: filepath.Join(dir, "dist"), Output: "jar", Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("compile failed: %+v", r)
	}
	warned := false
	for _, w := range r.Warnings {
		if strings.Contains(w, "several classes declare main") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("expected a multiple-mains warning, got %v", r.Warnings)
	}
}

func TestRunCompileFatJarMergesDeps(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "B.java", "package app; class B { }")
	depDir := filepath.Join(dir, ".cappu", "lib", "classes")
	_ = os.MkdirAll(depDir, 0o755)
	depJar := compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "META-INF/MANIFEST.MF", Bytes: []byte{1}}, // must not leak
		{Name: "org/dep/D.class", Bytes: []byte{7}},
		{Name: "app/B.class", Bytes: []byte{9}}, // loses to ours
	})
	if err := os.WriteFile(filepath.Join(depDir, "dep.jar"), depJar, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "cappu.json", "{}")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: filepath.Join(dir, "dist"), Output: "fat-jar", Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("compile failed: %+v", r)
	}
	jb, _ := os.ReadFile(r.Written[0])
	entries := compiler.ReadZipEntries(jb)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	if !equalStrings(names, []string{"META-INF/MANIFEST.MF", "app/B.class", "org/dep/D.class"}) {
		t.Errorf("fat-jar entries = %v", names)
	}
	if len(entries[1].Read()) <= 9 {
		t.Errorf("our app/B.class should win over the 1-byte dependency fake")
	}
}

func TestRunCompileFatJarMergesDescriptors(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "B.java", "package app; class B { }")
	depDir := filepath.Join(dir, ".cappu", "lib", "classes")
	_ = os.MkdirAll(depDir, 0o755)
	// two dependency jars that register at the SAME META-INF paths
	depA := compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "META-INF/MANIFEST.MF", Bytes: []byte{1}}, // must not leak
		{Name: "META-INF/services/com.example.Svc", Bytes: []byte("com.a.Provider\n")},
		{Name: "META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports", Bytes: []byte("com.a.AutoConfig\n")},
		{Name: "META-INF/spring.factories", Bytes: []byte("com.example.Listener=com.a.L1,com.a.L2\n")},
	})
	depB := compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "META-INF/services/com.example.Svc", Bytes: []byte("com.b.Provider\n")},
		{Name: "META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports", Bytes: []byte("com.b.AutoConfig\n")},
		// same key as dep-a: a naive concat would let java.util.Properties drop one
		{Name: "META-INF/spring.factories", Bytes: []byte("com.example.Listener=com.b.L3\n")},
	})
	if err := os.WriteFile(filepath.Join(depDir, "dep-a.jar"), depA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "dep-b.jar"), depB, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "cappu.json", "{}")
	r := RunCompile(context.Background(), []string{src}, Options{Experimental: boolp(true), OutDir: filepath.Join(dir, "dist"), Output: "fat-jar", Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("compile failed: %+v", r)
	}
	jb, _ := os.ReadFile(r.Written[0])
	entries := compiler.ReadZipEntries(jb)
	find := func(name string) string {
		for _, e := range entries {
			if e.Name == name {
				return string(e.Read())
			}
		}
		t.Fatalf("missing entry %s", name)
		return ""
	}
	sortedLines := func(s string) []string {
		var out []string
		for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
			if l != "" {
				out = append(out, l)
			}
		}
		slices.Sort(out)
		return out
	}
	// ServiceLoader provider lists from both jars survive
	if got := sortedLines(find("META-INF/services/com.example.Svc")); !equalStrings(got, []string{"com.a.Provider", "com.b.Provider"}) {
		t.Errorf("services merge = %v", got)
	}
	// Spring Boot auto-configuration imports from both jars survive
	if got := sortedLines(find("META-INF/spring/org.springframework.boot.autoconfigure.AutoConfiguration.imports")); !equalStrings(got, []string{"com.a.AutoConfig", "com.b.AutoConfig"}) {
		t.Errorf("imports merge = %v", got)
	}
	// spring.factories: the shared key keeps every jar's values, none dropped
	if got := strings.TrimSpace(find("META-INF/spring.factories")); got != "com.example.Listener=com.a.L1,com.a.L2,com.b.L3" {
		t.Errorf("spring.factories merge = %q", got)
	}
	// a dependency manifest never leaks into ours
	manifests := 0
	for _, e := range entries {
		if e.Name == "META-INF/MANIFEST.MF" {
			manifests++
		}
	}
	if manifests != 1 {
		t.Errorf("dependency manifest leaked: %d MANIFEST.MF entries", manifests)
	}
}

func TestDefaultCompileDelegatesToJavac(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	src := writeFile(t, dir, "M.java", "package app; public class M { public static void main(String[] a) {} }")
	r := RunCompile(context.Background(), []string{src}, Options{OutDir: filepath.Join(dir, "dist"), Config: loadCfg(t, dir)})
	if !r.Success || len(r.Written) != 1 || r.Written[0] != filepath.Join(dir, "dist", "app", "M.class") {
		t.Fatalf("result = %+v", r)
	}
	bs, _ := os.ReadFile(r.Written[0])
	if len(bs) < 4 || bs[0] != 0xca || bs[1] != 0xfe || bs[2] != 0xba || bs[3] != 0xbe {
		t.Errorf("not a class file: % x", bs[:4])
	}
	jar := RunCompile(context.Background(), []string{src}, Options{OutDir: filepath.Join(dir, "dist2"), Output: "jar", Config: loadCfg(t, dir)})
	if !jar.Success {
		t.Fatalf("jar compile failed: %+v", jar)
	}
	jb, _ := os.ReadFile(jar.Written[0])
	if !strings.Contains(string(compiler.ReadZipEntries(jb)[0].Read()), "Main-Class: app.M") {
		t.Error("javac jar should carry Main-Class app.M")
	}
}

func TestDefaultCompileReleaseTargetsOlderVersion(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	writeFile(t, dir, "cappu.json", `{ "compilerOptions": { "release": 17 } }`)
	src := writeFile(t, dir, "R.java", "class R {}")
	r := RunCompile(context.Background(), []string{src}, Options{OutDir: dir, Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("compile failed: %+v", r)
	}
	bs, _ := os.ReadFile(r.Written[0])
	if major := int(bs[6])<<8 | int(bs[7]); major != 61 { // Java 17 -> 61
		t.Errorf("major version = %d, want 61", major)
	}
}

// compilerOptions.javacOptions reaches javac: -parameters makes it write the
// MethodParameters attribute, which a plain javac run leaves out.
func TestDefaultCompilePassesJavacOptions(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	writeFile(t, dir, "cappu.json", `{ "compilerOptions": { "javacOptions": ["-parameters"] } }`)
	src := writeFile(t, dir, "P.java", "class P { void m(int count) {} }")
	r := RunCompile(context.Background(), []string{src}, Options{OutDir: dir, Config: loadCfg(t, dir)})
	if !r.Success {
		t.Fatalf("compile failed: %+v", r)
	}
	bs, _ := os.ReadFile(r.Written[0])
	if !bytes.Contains(bs, []byte("MethodParameters")) {
		t.Error("-parameters did not reach javac: no MethodParameters attribute")
	}
}

func TestDefaultCompileSurfacesJavacDiagnostics(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	src := writeFile(t, dir, "B.java", `class B { void m() { int x = "s"; } }`)
	r := RunCompile(context.Background(), []string{src}, Options{OutDir: dir, Config: loadCfg(t, dir)})
	if r.Success || len(r.Diagnostics) == 0 {
		t.Fatalf("expected a javac diagnostic, got %+v", r)
	}
	d := r.Diagnostics[0]
	if d.File != src || d.Line != 1 || !strings.Contains(d.Message, "incompatible types") {
		t.Errorf("diagnostic = %+v", d)
	}
}

func contains(xs []string, x string) bool {
	for _, e := range xs {
		if e == x {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sortStrings(xs []string) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j-1] > xs[j]; j-- {
			xs[j-1], xs[j] = xs[j], xs[j-1]
		}
	}
}

// --- annotation processor e2e (port of processors.test.ts last case) --------

const processorSource = `
import java.io.Writer;
import java.util.Set;
import javax.annotation.processing.*;
import javax.lang.model.SourceVersion;
import javax.lang.model.element.TypeElement;

@SupportedAnnotationTypes("*")
@SupportedSourceVersion(SourceVersion.RELEASE_21)
public class GenProcessor extends AbstractProcessor {
  private boolean done;
  @Override
  public boolean process(Set<? extends TypeElement> annotations, RoundEnvironment env) {
    if (done) return false;
    done = true;
    try (Writer w = processingEnv.getFiler().createSourceFile("gen.Greeting").openWriter()) {
      w.write("package gen; public class Greeting { public static String text() { return \"generated!\"; } }");
    } catch (Exception e) {
      throw new RuntimeException(e);
    }
    return false;
  }
}
`

func buildProcessorJar(t *testing.T, into string) {
	t.Helper()
	work := t.TempDir()
	src := filepath.Join(work, "GenProcessor.java")
	if err := os.WriteFile(src, []byte(processorSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("javac", "-proc:none", "-d", work, src).Run(); err != nil {
		t.Fatalf("compile processor: %v", err)
	}
	classBytes, err := os.ReadFile(filepath.Join(work, "GenProcessor.class"))
	if err != nil {
		t.Fatal(err)
	}
	jar := compiler.WriteZip([]compiler.ZipEntryInput{
		{Name: "META-INF/services/javax.annotation.processing.Processor", Bytes: []byte("GenProcessor\n")},
		{Name: "GenProcessor.class", Bytes: classBytes},
	})
	if err := os.WriteFile(into, jar, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProcessorGeneratesSourceBothModes(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac not available")
	}
	project := t.TempDir()
	procDir := filepath.Join(project, ".cappu", "lib", "processors")
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		t.Fatal(err)
	}
	buildProcessorJar(t, filepath.Join(procDir, "gen.jar"))
	main := writeFile(t, project, "src/main/java/Main.java",
		"public class Main { public static void main(String[] a) { System.out.println(gen.Greeting.text()); } }")
	writeFile(t, project, "cappu.json", "{}")
	cfg := loadCfg(t, project)

	hasGreeting := func(written []string) bool {
		for _, f := range written {
			if strings.HasSuffix(f, filepath.Join("gen", "Greeting.class")) {
				return true
			}
		}
		return false
	}

	// default mode: one javac invocation runs the processor and compiles
	byJavac := RunCompile(context.Background(), []string{main}, Options{OutDir: filepath.Join(project, "dist"), Config: cfg})
	if !byJavac.Success || !hasGreeting(byJavac.Written) {
		t.Fatalf("javac mode = %+v", byJavac)
	}
	if _, err := os.Stat(filepath.Join(project, ".cappu", "generated-sources", "sources", "gen", "Greeting.java")); err != nil {
		t.Errorf("generated Greeting.java missing: %v", err)
	}

	// experimental mode: -proc:only generates, our compiler compiles both
	_ = os.RemoveAll(filepath.Join(project, "dist"))
	byOurs := RunCompile(context.Background(), []string{main}, Options{Experimental: boolp(true), OutDir: filepath.Join(project, "dist"), Config: cfg})
	if !byOurs.Success || !hasGreeting(byOurs.Written) {
		t.Fatalf("experimental mode = %+v", byOurs)
	}
}

// JavacArgs is what the build and the debug build of `cappu dap` both hand to
// javac: the release, the processors with their output directory, the
// classpath, the source paths that exist, and javacOptions last.
func TestJavacArgs(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, ".cappu/lib/processors/p.jar", "")
	writeFile(t, project, "src/main/java/M.java", "class M {}")
	writeFile(t, project, "lib/dep.jar", "")
	writeFile(t, project, "cappu.json", `{ "compilerOptions": {
  "release": 21, "sourcePaths": ["src/main/java", "missing"], "classPath": ["lib/dep.jar"], "javacOptions": ["-parameters"] } }`)
	cfg := loadCfg(t, project)
	out := filepath.Join(project, "out")
	generated := filepath.Join(project, ".cappu", "generated-sources", "sources")
	want := []string{
		"-d", out, "-encoding", "UTF-8", "--release", "21",
		"-processorpath", filepath.Join(project, ".cappu", "lib", "processors", "p.jar"), "-s", generated,
		"-cp", filepath.Join(project, "lib", "dep.jar"),
		"-sourcepath", filepath.Join(project, "src", "main", "java"),
		"-parameters",
	}
	if got := JavacArgs(cfg, out); !slices.Equal(got, want) {
		t.Errorf("JavacArgs =\n%q, want\n%q", got, want)
	}
	if _, err := os.Stat(generated); err != nil {
		t.Errorf("the generated sources directory javac writes to is missing: %v", err)
	}
}

func TestParseJavacDiagnostics(t *testing.T) {
	out := ParseJavacDiagnostics("A.java:3: error: cannot find symbol\n  int x = y;\n          ^\n1 error\n")
	if len(out) != 1 {
		t.Fatalf("got %d diagnostics, want 1: %+v", len(out), out)
	}
	if out[0].File != "A.java" || out[0].Line != 3 || out[0].Column != 11 || out[0].Severity != "error" || out[0].Message != "cannot find symbol" {
		t.Errorf("parsed = %+v", out[0])
	}
}

// The column is read off the caret line javac prints under the source line: a
// tab before the caret stays a tab there, and a character outside the Basic
// Multilingual Plane takes two places, as Java counts chars (UTF-16 code
// units). javac wrote "?" for the non-ASCII characters of the source line
// itself (a C locale); the caret line does not depend on it. A diagnostic
// without a caret line has no column.
func TestParseJavacDiagnosticsColumn(t *testing.T) {
	out := ParseJavacDiagnostics("A.java:2: error: incompatible types: String cannot be converted to int\r\n" +
		"\tint x = \"s\";\r\n\t        ^\r\n" +
		"A.java:3: error: cannot find symbol\n  String s = \"??\"; int y = zz;\n                            ^\n" +
		"  symbol:   variable zz\n  location: class A\n" +
		"A.java:1: warning: [serial] serializable class A has no definition of serialVersionUID\n" +
		"2 errors\n1 warning\n")
	var columns []int
	for _, d := range out {
		columns = append(columns, d.Column)
	}
	if want := []int{10, 29, 0}; !slices.Equal(columns, want) {
		t.Errorf("columns = %v, want %v (%+v)", columns, want, out)
	}
}

// A cancelled compile stops before anything reaches the output directory, on
// both the javac and the experimental path.
func TestRunCompileCancelledWritesNothing(t *testing.T) {
	if !hasJDK() {
		t.Skip("javac not available")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, experimental := range []bool{false, true} {
		dir := t.TempDir()
		src := writeFile(t, dir, "M.java", "package app; public class M { public static void main(String[] a) {} }")
		out := filepath.Join(dir, "out")
		r := RunCompile(ctx, []string{src}, Options{OutDir: out, Experimental: boolp(experimental), Config: loadCfg(t, dir)})
		if r.Success || len(r.Written) != 0 {
			t.Errorf("experimental %v: result = %+v", experimental, r)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Errorf("experimental %v: the output directory was created: %v", experimental, err)
		}
	}
}

// A cancelled compile returns soon even when javac is a wrapper whose child
// keeps stderr open (#56 review): killing the wrapper leaves the child holding
// the pipe, and only WaitDelay keeps Wait from waiting for it.
func TestRunCompileCancelDoesNotWaitForAWrapperChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	dir := t.TempDir()
	javac := writeFile(t, dir, "javac.sh", "#!/bin/sh\nsleep 8\necho done >&2\n")
	if err := os.Chmod(javac, 0o755); err != nil {
		t.Fatal(err)
	}
	src := writeFile(t, dir, "M.java", "package app; public class M {}")
	cfg := loadCfg(t, dir)
	cfg.CompilerOptions.Javac = javac
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	r := RunCompile(ctx, []string{src}, Options{OutDir: filepath.Join(dir, "out"), Experimental: boolp(false), Config: cfg})
	if elapsed := time.Since(start); elapsed > 5*time.Second || r.Success {
		t.Errorf("RunCompile took %v: %+v", elapsed, r)
	}
}

// A javac build that succeeds returns javac's warnings as diagnostics (the
// CLI prints them, the build server publishes them); its notes are none.
func TestRunCompileJavacWarnings(t *testing.T) {
	if !hasJDK() {
		t.Skip("no JDK")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "M.java")
	if err := os.WriteFile(src, []byte("import java.util.*;\nclass M {\n  List l;\n  @Deprecated void old() {}\n  void f() { new M().old(); }\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cappu.json"), []byte(`{"compilerOptions":{"javacOptions":["-Xlint:rawtypes"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	result := RunCompile(context.Background(), []string{src}, Options{OutDir: filepath.Join(dir, "out"), Output: "classes", Config: cfg})
	if !result.Success {
		t.Fatalf("compile failed: %+v", result.Diagnostics)
	}
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Severity != "warning" || result.Diagnostics[0].Line != 3 || !strings.Contains(result.Diagnostics[0].Message, "raw type") {
		t.Errorf("diagnostics %+v, want the raw type warning on line 3", result.Diagnostics)
	}
}
