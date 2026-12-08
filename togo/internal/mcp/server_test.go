package mcp

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	buildmeta "github.com/nikeee/cappu/internal/meta"
)

// An in-process newline-delimited JSON-RPC round-trip over the MCP server, to
// verify transport + tool dispatch (the TS build has no mcpServer test; the tool
// logic is covered by tools_test/project_test).

type mcpTestClient struct {
	in  *io.PipeWriter
	out *bufio.Reader
	id  int
	// responses read while waiting for another one (calls are concurrent), and
	// the notifications the server sent, in order.
	responses     map[int]map[string]any
	notifications []map[string]any
	// done is closed when the server's Run returns.
	done chan struct{}
}

func startMcpTestServer(t *testing.T, cfg *config.Config) *mcpTestClient {
	t.Helper()
	return serveMcpTestServer(t, NewServer(cfg))
}

func serveMcpTestServer(t *testing.T, server *Server) *mcpTestClient {
	t.Helper()
	cin, sin := io.Pipe()
	sout, cout := io.Pipe()
	done := make(chan struct{})
	go func() { _ = server.Run(cin, cout); close(done) }()
	t.Cleanup(func() { _ = sin.Close(); _ = sout.Close() })
	return &mcpTestClient{in: sin, out: bufio.NewReader(sout), responses: map[int]map[string]any{}, done: done}
}

func (c *mcpTestClient) write(t *testing.T, msg map[string]any) {
	t.Helper()
	msg["jsonrpc"] = "2.0"
	body, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
}

// send writes a request and returns its id without waiting for the response.
func (c *mcpTestClient) send(t *testing.T, method string, params any) int {
	t.Helper()
	c.id++
	msg := map[string]any{"id": c.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	c.write(t, msg)
	return c.id
}

// read takes the next message off the wire: a response goes to c.responses, a
// notification to c.notifications.
func (c *mcpTestClient) read(t *testing.T) {
	t.Helper()
	line, err := c.out.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var msg map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if id, ok := msg["id"].(float64); ok {
		c.responses[int(id)] = msg
		return
	}
	c.notifications = append(c.notifications, msg)
}

// await returns the response to the request with the given id.
func (c *mcpTestClient) await(t *testing.T, id int) map[string]any {
	t.Helper()
	for c.responses[id] == nil {
		c.read(t)
	}
	resp := c.responses[id]
	delete(c.responses, id)
	return resp
}

func (c *mcpTestClient) request(t *testing.T, method string, params any) map[string]any {
	t.Helper()
	return c.await(t, c.send(t, method, params))
}

func TestMcpInitialize(t *testing.T) {
	c := startMcpTestServer(t, nil)
	resp := c.request(t, "initialize", map[string]any{"protocolVersion": "2024-11-05"})
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	if result["protocolVersion"] != "2024-11-05" {
		t.Errorf("protocolVersion = %v", result["protocolVersion"])
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "cappu" {
		t.Errorf("serverInfo.name = %v", info["name"])
	}
	if info["version"] != buildmeta.Version {
		t.Errorf("serverInfo.version = %v, want %s", info["version"], buildmeta.Version)
	}
	capabilities, _ := result["capabilities"].(map[string]any)
	if tools, _ := capabilities["tools"].(map[string]any); tools["listChanged"] != true {
		t.Errorf("capabilities = %v, want tools.listChanged", capabilities)
	}
	if !strings.Contains(result["instructions"].(string), "read-only") {
		t.Error("instructions should describe the read-only server")
	}
}

func TestMcpToolsList(t *testing.T) {
	c := startMcpTestServer(t, nil)
	resp := c.request(t, "tools/list", nil)
	result := resp["result"].(map[string]any)
	tools := result["tools"].([]any)
	// Without a config the project tools are absent: the 14 semantic and 2 file
	// tools remain.
	names := map[string]bool{}
	for _, tl := range tools {
		names[tl.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"diagnostics", "outline", "search_symbols", "describe_symbol", "find_references", "rename_symbol", "type_hierarchy", "organize_imports", "decompile", "format"} {
		if !names[want] {
			t.Errorf("tools/list missing %q", want)
		}
	}
	if names["audit"] {
		t.Error("project tools should be absent without a config")
	}
}

func TestMcpToolCall(t *testing.T) {
	c := startMcpTestServer(t, nil)
	resp := c.request(t, "tools/call", map[string]any{
		"name":      "search_symbols",
		"arguments": map[string]any{"query": "String"},
	})
	result := resp["result"].(map[string]any)
	content := result["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "java.lang.String") {
		t.Errorf("search_symbols result = %s, want it to contain java.lang.String", text)
	}
}

// describeSymbol calls the describe_symbol tool and returns its text content.
func describeSymbol(t *testing.T, c *mcpTestClient, ref string) string {
	t.Helper()
	resp := c.request(t, "tools/call", map[string]any{
		"name":      "describe_symbol",
		"arguments": map[string]any{"ref": ref},
	})
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	content := result["content"].([]any)
	return content[0].(map[string]any)["text"].(string)
}

func TestMcpClasspathTypesResolve(t *testing.T) {
	jar, err := filepath.Abs(filepath.Join("..", "compiler", "testdata", "classfiles", "util.jar"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BaseDir: t.TempDir()}
	cfg.CompilerOptions.ClassPath = []string{jar}
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, "classpath:///lib/Util.java") {
		t.Errorf("describe_symbol(lib.Util) = %s, want the classpath type to resolve", text)
	}
}

func TestMcpGeneratedSourcesLoaded(t *testing.T) {
	dir := t.TempDir()
	gen := filepath.Join(dir, ".cappu", "generated-sources", "sources", "pkg")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "Gen.java"), []byte("package pkg;\npublic class Gen {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{}
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)
	if text := describeSymbol(t, c, "pkg.Gen"); !strings.Contains(text, "class Gen") {
		t.Errorf("describe_symbol(pkg.Gen) = %s, want the generated source to resolve", text)
	}
	// A generated source that goes away (issue #66) leaves the index as well.
	if err := os.Remove(filepath.Join(gen, "Gen.java")); err != nil {
		t.Fatal(err)
	}
	if text := describeSymbol(t, c, "pkg.Gen"); strings.Contains(text, "class Gen") {
		t.Errorf("describe_symbol(pkg.Gen) = %s, want the deleted generated source gone", text)
	}
}

// copyFile copies src to dst (small test fixtures only).
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func utilJarPath(t *testing.T) string {
	t.Helper()
	jar, err := filepath.Abs(filepath.Join("..", "compiler", "testdata", "classfiles", "util.jar"))
	if err != nil {
		t.Fatal(err)
	}
	return jar
}

const utilStubURI = "classpath:///lib/Util.java"

func TestMcpClasspathJarAppears(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{"lib"}
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)
	if text := describeSymbol(t, c, "lib.Util"); strings.Contains(text, utilStubURI) {
		t.Fatalf("lib.Util resolved before the jar exists: %s", text)
	}
	copyFile(t, utilJarPath(t), filepath.Join(lib, "util.jar"))
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want the new jar to be picked up", text)
	}
}

func TestMcpClasspathJarRemoved(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	jar := filepath.Join(lib, "util.jar")
	copyFile(t, utilJarPath(t), jar)
	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{"lib"}
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
		t.Fatalf("lib.Util should resolve while the jar exists: %s", text)
	}
	if err := os.Remove(jar); err != nil {
		t.Fatal(err)
	}
	if text := describeSymbol(t, c, "lib.Util"); strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want the stale stub gone after jar removal", text)
	}
}

// writeConfigFile writes a cappu.json with the given classPath entry and a
// distinct mtime, so the per-call config stat sees every rewrite.
func writeConfigFile(t *testing.T, dir, classPath string, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, "cappu.json")
	body := `{"compilerOptions":{"classPath":["` + classPath + `"],"sourcePaths":[]}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMcpConfigReloadChangesClasspath(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"libA", "libB"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(t, utilJarPath(t), filepath.Join(dir, "libB", "util.jar"))
	base := time.Now().Add(-time.Hour)
	path := writeConfigFile(t, dir, "libA", base)
	cfg, err := config.Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	c := startMcpTestServer(t, cfg)
	if text := describeSymbol(t, c, "lib.Util"); strings.Contains(text, utilStubURI) {
		t.Fatalf("lib.Util resolved with libA on the classpath: %s", text)
	}
	writeConfigFile(t, dir, "libB", base.Add(time.Minute))
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want the rewritten cappu.json picked up", text)
	}
}

func TestMcpMalformedConfigKeepsState(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), filepath.Join(dir, "lib", "util.jar"))
	base := time.Now().Add(-time.Hour)
	path := writeConfigFile(t, dir, "lib", base)
	cfg, err := config.Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	c := startMcpTestServer(t, cfg)
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
		t.Fatalf("lib.Util should resolve before the broken edit: %s", text)
	}
	if err := os.WriteFile(path, []byte("{ nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, base.Add(time.Minute), base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // logged once, old state kept on every later call
		if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
			t.Errorf("describe_symbol(lib.Util) = %s, want the last good config kept", text)
		}
	}
}

func TestMcpUnknownTool(t *testing.T) {
	c := startMcpTestServer(t, nil)
	resp := c.request(t, "tools/call", map[string]any{"name": "nope", "arguments": map[string]any{}})
	if resp["error"] == nil {
		t.Errorf("unknown tool should error, got %v", resp)
	}
}

// callTool calls a tool and returns its text content and isError flag.
func callTool(t *testing.T, c *mcpTestClient, name string, args map[string]any) (string, bool) {
	t.Helper()
	resp := c.request(t, "tools/call", map[string]any{"name": name, "arguments": args})
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	content := result["content"].([]any)
	isError, _ := result["isError"].(bool)
	return content[0].(map[string]any)["text"].(string), isError
}

func TestMcpDecompileTool(t *testing.T) {
	dir := t.TempDir()
	jar := filepath.Join(dir, "lib", "util.jar")
	if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), jar)
	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{"lib"} // a directory holding the jar
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)

	text, isError := callTool(t, c, "decompile", map[string]any{"className": "lib.Util"})
	if isError || !strings.Contains(text, "package lib;") || !strings.Contains(text, "class Util") {
		t.Errorf("decompile(className) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"className": "lib.Util", "disasm": true})
	if isError || !strings.Contains(text, "Code:") {
		t.Errorf("decompile(disasm) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"className": "lib.Missing"})
	if !isError || !strings.Contains(text, "class lib.Missing not found on the classPath") {
		t.Errorf("decompile(missing) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"file": filepath.Join(dir, "nope.class")})
	if !isError || !strings.Contains(text, "nope.class: no such file or directory") {
		t.Errorf("decompile(missing file) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{})
	if !isError || !strings.Contains(text, "give exactly one of file or className") {
		t.Errorf("decompile() = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"file": "", "className": "lib.Util"})
	if isError || !strings.Contains(text, "class Util") {
		t.Errorf("decompile(empty file, className) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"file": jar, "className": "lib.Util"})
	if !isError || !strings.Contains(text, "give exactly one of file or className") {
		t.Errorf("decompile(file, className) = %s, isError=%v", text, isError)
	}
	// A jar is not a class file; the error names what was read.
	text, isError = callTool(t, c, "decompile", map[string]any{"file": jar})
	if !isError || !strings.Contains(text, "util.jar: not a class file") {
		t.Errorf("decompile(jar as file) = %s, isError=%v", text, isError)
	}
	// Arguments are typed, as the TS SDK's zod schemas are.
	resp := c.request(t, "tools/call", map[string]any{"name": "decompile", "arguments": map[string]any{"className": "lib.Util", "disasm": "true"}})
	if resp["error"] == nil {
		t.Errorf("a string disasm should be rejected, got %v", resp)
	}
	resp = c.request(t, "tools/call", map[string]any{"name": "decompile", "arguments": map[string]any{"file": nil, "className": "lib.Util"}})
	if resp["error"] == nil {
		t.Errorf("a null file should be rejected, got %v", resp)
	}
}

// The classPath is searched in order: a jar entry, then a directory entry
// holding the `.class` at its binary-name path or jars anywhere below it (in
// path order). Nested classes are named as in the bytecode.
func TestMcpDecompileToolClasspathOrder(t *testing.T) {
	dir := t.TempDir()
	nested, err := filepath.Abs(filepath.Join("..", "compiler", "testdata", "classfiles", "nested"))
	if err != nil {
		t.Fatal(err)
	}
	classes := filepath.Join(dir, "classes", "lib")
	if err := os.MkdirAll(classes, 0o755); err != nil {
		t.Fatal(err)
	}
	// The same class under two entries, and under two jars of one directory:
	// the first entry wins, and among jars the first in path order.
	util := utilJarPath(t)
	for _, entry := range compiler.ReadZipEntries(mustRead(t, util)) {
		if entry.Name == "lib/Util.class" {
			if err := os.WriteFile(filepath.Join(classes, "Util.class"), entry.Read(), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	jars := filepath.Join(dir, "jars")
	if err := os.MkdirAll(filepath.Join(jars, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, util, filepath.Join(jars, "b", "util.jar"))
	copyFile(t, util, filepath.Join(jars, "zz.jar"))

	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{nested, util, "classes", "jars"}
	cfg.CompilerOptions.SourcePaths = []string{}
	c := startMcpTestServer(t, cfg)
	text, isError := callTool(t, c, "decompile", map[string]any{"className": "lib.Outer$Builder"})
	if isError || !strings.Contains(text, "class Outer$Builder") {
		t.Errorf("decompile(Outer$Builder) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"className": "lib.Util"})
	if isError || !strings.Contains(text, "class Util") {
		t.Errorf("decompile(lib.Util) = %s, isError=%v", text, isError)
	}
	// Drop the jar entry: the `.class` under the directory serves it.
	cfg.CompilerOptions.ClassPath = []string{"classes", "jars"}
	c = startMcpTestServer(t, cfg)
	if text, isError = callTool(t, c, "decompile", map[string]any{"className": "lib.Util"}); isError {
		t.Errorf("decompile(lib.Util from classes) = %s", text)
	}
	// Only jars under a directory: `b/util.jar` sorts before `zz.jar`, so a
	// class only in the latter is still found, and one in both comes from b/.
	cfg.CompilerOptions.ClassPath = []string{"jars"}
	c = startMcpTestServer(t, cfg)
	if text, isError = callTool(t, c, "decompile", map[string]any{"className": "lib.Util"}); isError {
		t.Errorf("decompile(lib.Util from jars) = %s", text)
	}
}

func TestMcpDecompileToolFileAndNoConfig(t *testing.T) {
	dir := t.TempDir()
	class := filepath.Join(dir, "Util.class")
	for _, entry := range compiler.ReadZipEntries(mustRead(t, utilJarPath(t))) {
		if entry.Name == "lib/Util.class" {
			if err := os.WriteFile(class, entry.Read(), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	c := startMcpTestServer(t, nil)
	text, isError := callTool(t, c, "decompile", map[string]any{"file": class})
	if isError || !strings.Contains(text, "class Util") {
		t.Errorf("decompile(file) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "decompile", map[string]any{"className": "lib.Util"})
	if !isError || !strings.Contains(text, "className needs a project config") {
		t.Errorf("decompile(className, no config) = %s, isError=%v", text, isError)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMcpFormatTool(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "A.java")
	if err := os.WriteFile(file, []byte("class A {int x;}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := startMcpTestServer(t, nil)
	text, isError := callTool(t, c, "format", map[string]any{"file": file})
	if isError {
		t.Fatalf("format = %s", text)
	}
	var got FormatResult
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.Formatted != "class A {\n  int x;\n}\n" || !got.Changed {
		t.Errorf("format = %+v", got)
	}
	// Nothing was written.
	if b := mustRead(t, file); string(b) != "class A {int x;}\n" {
		t.Errorf("format wrote the file: %q", b)
	}
	if err := os.WriteFile(file, []byte(got.Formatted), 0o644); err != nil {
		t.Fatal(err)
	}
	text, _ = callTool(t, c, "format", map[string]any{"file": file})
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.Changed {
		t.Error("an already formatted file should not be changed")
	}
	if err := os.WriteFile(file, []byte("class A {\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text, isError = callTool(t, c, "format", map[string]any{"file": file})
	if !isError || !strings.Contains(text, "A.java: unsupported syntax") {
		t.Errorf("format(broken) = %s, isError=%v", text, isError)
	}
	text, isError = callTool(t, c, "format", map[string]any{"file": filepath.Join(dir, "B.java")})
	if !isError || !strings.Contains(text, "B.java: no such file or directory") {
		t.Errorf("format(missing) = %s, isError=%v", text, isError)
	}
	// The project's formatterOptions are followed.
	if err := os.WriteFile(file, []byte("class A {int x;}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BaseDir: dir}
	cfg.CompilerOptions.ClassPath = []string{}
	cfg.CompilerOptions.SourcePaths = []string{}
	cfg.FormatterOptions.Style = "aosp"
	text, _ = callTool(t, startMcpTestServer(t, cfg), "format", map[string]any{"file": file})
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if got.Formatted != "class A {\n    int x;\n}\n" {
		t.Errorf("format(aosp) = %+v", got)
	}
}

// writeProject writes a cappu.json (`{}`) and the given files (paths relative
// to the project root) into a fresh directory and loads its config.
func writeProject(t *testing.T, files map[string]string) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	for rel, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(dir, "cappu.json")
	if err := os.WriteFile(configPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath, dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, cfg
}

// Issue #66: a source file deleted between two tool calls leaves the index.
func TestMcpDeletedSourceLeavesIndex(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/Gone.java": "package app;\npublic class Gone { public static int value() { return 1; } }\n",
		// The checker stays silent about an unresolved type, so a type mismatch
		// through Gone shows whether it still resolves.
		"src/main/java/app/Uses.java": "package app;\nclass Uses { String s = Gone.value(); }\n",
	})
	gone := filepath.Join(dir, "src", "main", "java", "app", "Gone.java")
	c := startMcpTestServer(t, cfg)
	if text, _ := callTool(t, c, "search_symbols", map[string]any{"query": "Gone"}); !strings.Contains(text, "app.Gone") {
		t.Fatalf("search_symbols(Gone) = %s, want app.Gone before the delete", text)
	}
	if text, _ := callTool(t, c, "diagnostics", map[string]any{}); !strings.Contains(text, "Incompatible types") {
		t.Fatalf("diagnostics = %s, want Gone to resolve before the delete", text)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if text, _ := callTool(t, c, "search_symbols", map[string]any{"query": "Gone"}); strings.Contains(text, "app.Gone") {
		t.Errorf("search_symbols(Gone) = %s, want the deleted type gone", text)
	}
	for tool, args := range map[string]map[string]any{
		"find_references": {"ref": "app.Gone"},
		"rename_symbol":   {"ref": "app.Gone#value", "newName": "other"},
	} {
		text, isError := callTool(t, c, tool, args)
		if isError || strings.Contains(text, ".java") {
			t.Errorf("%s = %s (isError=%v), want no location once the type is gone", tool, text, isError)
		}
	}
	if text, _ := callTool(t, c, "diagnostics", map[string]any{}); strings.Contains(text, "Incompatible types") {
		t.Errorf("diagnostics = %s, want the deleted type to resolve no longer", text)
	}
	// A file that comes back is indexed again.
	if err := os.WriteFile(gone, []byte("package app;\npublic class Gone {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, _ := callTool(t, c, "search_symbols", map[string]any{"query": "Gone"}); !strings.Contains(text, "app.Gone") {
		t.Errorf("search_symbols(Gone) = %s, want the recreated type back", text)
	}
}

const (
	fooSource     = "package app;\npublic class Foo { public static int bar() { return 1; } }\n"
	fooTestSource = "package app;\nclass FooTest { int x = Foo.bar(); }\n"
)

// Issue #65 (its repro): test sources are indexed, so a rename reaches them.
func TestMcpRenameReachesTestSources(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/Foo.java":     fooSource,
		"src/test/java/app/FooTest.java": "package app;\nclass FooTest extends Foo { int x = Foo.bar(); }\n",
	})
	fooTest := filepath.Join(dir, "src", "test", "java", "app", "FooTest.java")
	c := startMcpTestServer(t, cfg)
	text, _ := callTool(t, c, "rename_symbol", map[string]any{"ref": "app.Foo#bar", "newName": "baz"})
	var renamed RenameSymbolResult
	if err := json.Unmarshal([]byte(text), &renamed); err != nil {
		t.Fatal(err)
	}
	files := map[string]int{}
	for _, edit := range renamed.Edits {
		files[filepath.Base(edit.File)]++
	}
	if len(renamed.Edits) != 2 || files["Foo.java"] != 1 || files["FooTest.java"] != 1 {
		t.Errorf("rename_symbol edits = %s, want one in Foo.java and one in FooTest.java", text)
	}
	for tool, args := range map[string]map[string]any{
		"find_references": {"ref": "app.Foo#bar"},
		"find_callers":    {"ref": "app.Foo#bar"},
		"outline":         {"file": fooTest},
		"search_symbols":  {"query": "FooTest"},
		"type_hierarchy":  {"ref": "app.Foo"},
	} {
		if text, _ := callTool(t, c, tool, args); !strings.Contains(text, "FooTest") {
			t.Errorf("%s = %s, want it to see FooTest", tool, text)
		}
	}
	// A deleted test source leaves the index like a main one (issue #66); it
	// was the last one, so the test directory going away is covered too.
	if err := os.RemoveAll(filepath.Join(dir, "src", "test")); err != nil {
		t.Fatal(err)
	}
	if text, _ := callTool(t, c, "find_references", map[string]any{"ref": "app.Foo#bar"}); strings.Contains(text, "FooTest") {
		t.Errorf("find_references = %s, want the deleted test source gone", text)
	}
}

// A cross-file code action on a main source reaches the tests as well: the
// accessor call in the test follows the record conversion.
func TestMcpCodeActionEditsTestSources(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/P.java": "package app;\npublic final class P {\n  private final int x;\n" +
			"  public P(int x) { this.x = x; }\n  public int getX() { return x; }\n}\n",
		"src/test/java/app/PTest.java": "package app;\nclass PTest { int v = new P(1).getX(); }\n",
	})
	c := startMcpTestServer(t, cfg)
	text, _ := callTool(t, c, "code_actions", map[string]any{
		"file": filepath.Join(dir, "src", "main", "java", "app", "P.java"), "startLine": 2, "startColumn": 20,
	})
	if !strings.Contains(text, "record") || !strings.Contains(text, "PTest.java") {
		t.Errorf("code_actions = %s, want the record conversion to edit PTest.java", text)
	}
}

// diagnosticFiles is the base name of the file of each diagnostic in a
// diagnostics result.
func diagnosticFiles(t *testing.T, text string) []string {
	t.Helper()
	var result struct {
		Diagnostics []McpDiagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatal(err)
	}
	files := []string{}
	for _, d := range result.Diagnostics {
		if !strings.Contains(d.Message, "Incompatible types") {
			t.Errorf("unexpected diagnostic %+v", d)
		}
		files = append(files, filepath.Base(d.File))
	}
	return files
}

// Issue #65: tests see the main sources and the test classpath, but main code
// still resolves neither a test source nor a test-only dependency. The checker
// stays silent about an unresolved name, so each use is a type mismatch that
// is only reported when the name resolves.
func TestMcpMainDoesNotResolveTestSymbols(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/Foo.java": fooSource,
		"src/main/java/app/Bad.java": "package app;\nclass Bad {\n  String a = FooTest.one();\n  String b = lib.Util.triple(1);\n}\n",
		"src/test/java/app/FooTest.java": "package app;\nclass FooTest {\n  static int one() { return 1; }\n" +
			"  String a = Foo.bar();\n  String b = lib.Util.triple(1);\n}\n",
	})
	testLib := filepath.Join(dir, ".cappu", "lib", "test-classes")
	if err := os.MkdirAll(testLib, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), filepath.Join(testLib, "util.jar"))
	bad := filepath.Join(dir, "src", "main", "java", "app", "Bad.java")
	fooTest := filepath.Join(dir, "src", "test", "java", "app", "FooTest.java")
	c := startMcpTestServer(t, cfg)

	text, _ := callTool(t, c, "diagnostics", map[string]any{"files": []string{bad}})
	if files := diagnosticFiles(t, text); len(files) != 0 {
		t.Errorf("diagnostics(Bad.java) = %s, want main code not to resolve test-only symbols", text)
	}
	text, _ = callTool(t, c, "diagnostics", map[string]any{"files": []string{fooTest}})
	if files := diagnosticFiles(t, text); len(files) != 2 {
		t.Errorf("diagnostics(FooTest.java) = %s, want Foo and the test classpath to resolve", text)
	}
	text, _ = callTool(t, c, "diagnostics", map[string]any{})
	if files := diagnosticFiles(t, text); len(files) != 2 || files[0] != "FooTest.java" || files[1] != "FooTest.java" {
		t.Errorf("diagnostics() = %s, want the two in FooTest.java only", text)
	}
	// The symbol tools do see the test classpath.
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want the test dependency to resolve", text)
	}
	// A test dependency that goes away (or arrives) after start is noticed.
	if err := os.Remove(filepath.Join(testLib, "util.jar")); err != nil {
		t.Fatal(err)
	}
	if text := describeSymbol(t, c, "lib.Util"); strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want the removed test dependency gone", text)
	}
	copyFile(t, utilJarPath(t), filepath.Join(testLib, "util.jar"))
	if text := describeSymbol(t, c, "lib.Util"); !strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want the new test dependency to resolve", text)
	}
	// A jar among the test resources is a fixture, not a dependency.
	fixtures := filepath.Join(dir, "src", "test", "resources")
	if err := os.MkdirAll(fixtures, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(testLib, "util.jar")); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), filepath.Join(fixtures, "util.jar"))
	if text := describeSymbol(t, c, "lib.Util"); strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want a jar in the test resources ignored", text)
	}
	// Nor is a testRuntimeOnly jar: tests do not compile against it (#80).
	testRuntimeOnly := filepath.Join(dir, ".cappu", "lib", "test-runtime-only")
	if err := os.MkdirAll(testRuntimeOnly, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), filepath.Join(testRuntimeOnly, "util.jar"))
	if text := describeSymbol(t, c, "lib.Util"); strings.Contains(text, utilStubURI) {
		t.Errorf("describe_symbol(lib.Util) = %s, want a testRuntimeOnly jar ignored", text)
	}
}

// An empty test source directory (as `cappu init` leaves it) costs no second
// program.
func TestMcpEmptyTestDirKeepsOneProgram(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{"src/main/java/app/Foo.java": fooSource})
	if err := os.MkdirAll(filepath.Join(dir, "src", "test", "java"), 0o755); err != nil {
		t.Fatal(err)
	}
	if s := NewServer(cfg); s.mainProgram != nil {
		t.Error("an empty src/test/java should not load a second program")
	}
}

// Test sources that appear after the server started are picked up.
func TestMcpTestSourcesAppear(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{"src/main/java/app/Foo.java": fooSource})
	c := startMcpTestServer(t, cfg)
	if text, _ := callTool(t, c, "find_references", map[string]any{"ref": "app.Foo#bar"}); strings.Contains(text, "FooTest") {
		t.Fatalf("find_references = %s before the test source exists", text)
	}
	fooTest := filepath.Join(dir, "src", "test", "java", "app", "FooTest.java")
	if err := os.MkdirAll(filepath.Dir(fooTest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fooTest, []byte(fooTestSource), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, _ := callTool(t, c, "find_references", map[string]any{"ref": "app.Foo#bar"}); !strings.Contains(text, "FooTest") {
		t.Errorf("find_references = %s, want the new test source", text)
	}
}

// A file deleted after startup but before the first tool call is dropped too.
func TestMcpSourceDeletedBeforeFirstCall(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/Gone.java": "package app;\npublic class Gone {}\n",
	})
	c := startMcpTestServer(t, cfg)
	if err := os.Remove(filepath.Join(dir, "src", "main", "java", "app", "Gone.java")); err != nil {
		t.Fatal(err)
	}
	if text, _ := callTool(t, c, "search_symbols", map[string]any{"query": "Gone"}); strings.Contains(text, "app.Gone") {
		t.Errorf("search_symbols(Gone) = %s, want the deleted type gone", text)
	}
}
