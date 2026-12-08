package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/audit"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/packages"
)

// The protocol side of the server (issue #67): tool titles and annotations,
// structured output, concurrent calls with cancellation and progress, and a
// cappu.json that appears after start.

// networkTools are the tools that reach the package sources or OSV.
var networkTools = []string{"audit", "licenses", "search_packages", "outdated", "latest_version", "dependency_tree"}

// listTools returns the tools/list entries by name.
func listTools(t *testing.T, c *mcpTestClient) map[string]map[string]any {
	t.Helper()
	resp := c.request(t, "tools/list", nil)
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", resp)
	}
	tools := map[string]map[string]any{}
	for _, tool := range result["tools"].([]any) {
		entry := tool.(map[string]any)
		tools[entry["name"].(string)] = entry
	}
	return tools
}

func TestMcpToolTitlesAndAnnotations(t *testing.T) {
	_, cfg := writeProject(t, nil)
	server := NewServer(cfg)
	for _, tool := range server.registry {
		if meta, ok := toolMetas[tool.name]; !ok || meta.title == "" || meta.output == nil {
			t.Errorf("tool %s has no title or output type in toolMetas", tool.name)
		}
	}
	if len(toolMetas) != len(server.registry) {
		t.Errorf("toolMetas has %d entries for %d tools", len(toolMetas), len(server.registry))
	}
	c := serveMcpTestServer(t, server)
	tools := listTools(t, c)
	if len(tools) != len(server.registry) {
		t.Fatalf("tools/list has %d tools, want %d", len(tools), len(server.registry))
	}
	for name, tool := range tools {
		if title, _ := tool["title"].(string); title == "" {
			t.Errorf("%s has no title", name)
		}
		annotations, _ := tool["annotations"].(map[string]any)
		if annotations["title"] != tool["title"] {
			t.Errorf("%s annotations.title = %v, want the title", name, annotations["title"])
		}
		if annotations["readOnlyHint"] != true || annotations["destructiveHint"] != false || annotations["idempotentHint"] != true {
			t.Errorf("%s annotations = %v, want readOnlyHint and idempotentHint, not destructiveHint", name, annotations)
		}
		if annotations["openWorldHint"] != slices.Contains(networkTools, name) {
			t.Errorf("%s openWorldHint = %v", name, annotations["openWorldHint"])
		}
		// No client asked for 2025-06-18 yet.
		if _, ok := tool["outputSchema"]; ok {
			t.Errorf("%s has an outputSchema before the client negotiated %s", name, structuredOutputVersion)
		}
	}
}

// checkSchema reports where value does not match schema, for the JSON Schema
// subset schemaOf writes. An object property the schema does not name is a
// mismatch too, so a result that grew a field fails until its type says so.
func checkSchema(path string, schema map[string]any, value any) []string {
	var types []string
	switch declared := schema["type"].(type) {
	case string:
		types = []string{declared}
	case []any:
		for _, name := range declared {
			types = append(types, name.(string))
		}
	case nil:
		return nil // unconstrained
	}
	var actual string
	switch v := value.(type) {
	case nil:
		actual = "null"
	case string:
		actual = "string"
	case bool:
		actual = "boolean"
	case float64:
		actual = "number"
		if v == float64(int64(v)) && slices.Contains(types, "integer") {
			actual = "integer"
		}
	case []any:
		actual = "array"
	case map[string]any:
		actual = "object"
	}
	if !slices.Contains(types, actual) {
		return []string{fmt.Sprintf("%s: is %s, want %v", path, actual, types)}
	}
	var problems []string
	switch v := value.(type) {
	case []any:
		items, _ := schema["items"].(map[string]any)
		for i, item := range v {
			problems = append(problems, checkSchema(fmt.Sprintf("%s[%d]", path, i), items, item)...)
		}
	case map[string]any:
		if required, ok := schema["required"].([]any); ok {
			for _, key := range required {
				if _, has := v[key.(string)]; !has {
					problems = append(problems, fmt.Sprintf("%s: missing %s", path, key))
				}
			}
		}
		properties, declared := schema["properties"].(map[string]any)
		additional, _ := schema["additionalProperties"].(map[string]any)
		for key, item := range v {
			switch property, ok := properties[key].(map[string]any); {
			case ok:
				problems = append(problems, checkSchema(path+"."+key, property, item)...)
			case declared:
				problems = append(problems, fmt.Sprintf("%s: undeclared property %s", path, key))
			default:
				problems = append(problems, checkSchema(path+"."+key, additional, item)...)
			}
		}
	}
	return problems
}

// Every tool declares an outputSchema to a 2025-06-18 client and returns a
// structuredContent that matches it and says what the text block says.
func TestMcpStructuredOutputMatchesSchema(t *testing.T) {
	dir, cfg := writeProject(t, map[string]string{
		"src/main/java/app/Foo.java": "package app;\n/** A foo. */\npublic class Foo implements Runnable {\n" +
			"  @Deprecated public static int bar() { return 1; }\n  public void run() { String s = bar(); }\n}\n",
		"src/main/java/app/Sub.java": "package app;\nimport java.util.List;\nclass Sub extends Foo { int x = Foo.bar(); }\n",
	})
	lib := filepath.Join(dir, ".cappu", "lib", "classes")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, utilJarPath(t), filepath.Join(lib, "util.jar"))
	cfg.Dependencies = configWith("org.a:a:1.0").Dependencies
	foo := filepath.Join(dir, "src", "main", "java", "app", "Foo.java")
	sub := filepath.Join(dir, "src", "main", "java", "app", "Sub.java")

	server := NewServer(cfg)
	server.projectDeps = ProjectToolDeps{
		Sources: []packages.PackageSource{packages.NewInMemoryPackageSource("test", []packages.PackageMetadata{
			meta("org.a:a:1.0", func(m *packages.PackageMetadata) {
				m.Dependencies = []packages.DependencyDeclaration{dep("org.b:b:1")}
				m.Licenses = []packages.License{{Name: "Apache-2.0", URL: "https://apache.org/licenses/LICENSE-2.0"}}
				m.LicenseNormalized = []packages.SpdxID{"Apache-2.0"}
			}),
			meta("org.a:a:1.1", nil),
			meta("org.b:b:1", nil),
		})},
		AuditSource: fakeAuditSource{advisories: map[string][]audit.Advisory{
			"org.b:b:1": {{ID: "GHSA-1", Aliases: []string{"CVE-1"}, Severity: audit.SeverityHigh, Summary: "bad", FixedVersions: []string{"2"}, URL: "https://osv.dev/GHSA-1"}},
		}},
	}
	server.rebuild(cfg)
	c := serveMcpTestServer(t, server)
	c.request(t, "initialize", map[string]any{"protocolVersion": structuredOutputVersion})
	tools := listTools(t, c)

	calls := []struct {
		name string
		args map[string]any
	}{
		{"diagnostics", map[string]any{}},
		{"deprecated_uses", map[string]any{}},
		{"outline", map[string]any{"file": foo}},
		{"search_symbols", map[string]any{"query": "app."}},
		{"search_symbols", map[string]any{"query": "no such type"}},
		{"describe_symbol", map[string]any{"ref": "app.Foo"}},
		{"describe_symbol", map[string]any{"ref": "app.Foo#bar"}},
		{"find_definition", map[string]any{"ref": "app.Foo"}},
		{"find_references", map[string]any{"ref": "app.Foo#bar"}},
		{"find_references", map[string]any{"ref": "Nope"}},
		{"find_implementations", map[string]any{"ref": "app.Foo"}},
		{"list_members", map[string]any{"ref": "app.Sub"}},
		{"find_callers", map[string]any{"ref": "app.Foo#bar"}},
		{"type_hierarchy", map[string]any{"ref": "app.Foo"}},
		{"resolve_import", map[string]any{"name": "List"}},
		{"rename_symbol", map[string]any{"ref": "app.Foo#bar", "newName": "baz"}},
		{"rename_symbol", map[string]any{"ref": "app.Foo#bar", "newName": "not valid"}},
		{"organize_imports", map[string]any{"file": sub}},
		{"code_actions", map[string]any{"file": sub, "startLine": 3, "startColumn": 7}},
		{"decompile", map[string]any{"className": "lib.Util"}},
		{"format", map[string]any{"file": foo}},
		{"audit", map[string]any{}},
		{"licenses", map[string]any{}},
		{"search_packages", map[string]any{"query": "org"}},
		{"outdated", map[string]any{}},
		{"latest_version", map[string]any{"coord": "org.a:a"}},
		{"dependency_tree", map[string]any{}},
		{"dependency_tree", map[string]any{"coord": "org.b:b:1"}},
	}
	called := map[string]bool{}
	for _, call := range calls {
		called[call.name] = true
		schema, _ := tools[call.name]["outputSchema"].(map[string]any)
		if schema["type"] != "object" {
			t.Errorf("%s outputSchema = %v, want an object schema", call.name, schema)
			continue
		}
		resp := c.request(t, "tools/call", map[string]any{"name": call.name, "arguments": call.args})
		result, _ := resp["result"].(map[string]any)
		if result == nil || result["isError"] == true {
			t.Errorf("%s(%v) failed: %v", call.name, call.args, resp)
			continue
		}
		structured, ok := result["structuredContent"].(map[string]any)
		if !ok {
			t.Errorf("%s(%v) has no structuredContent: %v", call.name, call.args, result)
			continue
		}
		for _, problem := range checkSchema(call.name, schema, structured) {
			t.Errorf("%s(%v): %s", call.name, call.args, problem)
		}
		var fromText map[string]any
		text := result["content"].([]any)[0].(map[string]any)["text"].(string)
		if err := json.Unmarshal([]byte(text), &fromText); err != nil || !reflect.DeepEqual(fromText, structured) {
			t.Errorf("%s(%v): structuredContent %v differs from the text %s", call.name, call.args, structured, text)
		}
	}
	for name := range tools {
		if !called[name] {
			t.Errorf("no call checks the outputSchema of %s", name)
		}
	}
	// The fixture is meant to fill the results, or the check proves little.
	for name, wantKey := range map[string]string{"audit": "GHSA-1", "licenses": "Apache-2.0", "outdated": "org.a:a", "deprecated_uses": "bar"} {
		if text, _ := callTool(t, c, name, map[string]any{}); !strings.Contains(text, wantKey) {
			t.Errorf("%s = %s, want it to mention %s", name, text, wantKey)
		}
	}

	// A failed call has no structuredContent (it would not match the schema).
	resp := c.request(t, "tools/call", map[string]any{"name": "format", "arguments": map[string]any{"file": filepath.Join(dir, "Nope.java")}})
	result := resp["result"].(map[string]any)
	if _, has := result["structuredContent"]; has || result["isError"] != true {
		t.Errorf("failed format = %v, want isError without structuredContent", result)
	}
}

// A client on an older protocol version gets neither.
func TestMcpNoStructuredOutputBefore20250618(t *testing.T) {
	c := startMcpTestServer(t, nil)
	c.request(t, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	for name, tool := range listTools(t, c) {
		if _, ok := tool["outputSchema"]; ok {
			t.Errorf("%s has an outputSchema on 2025-03-26", name)
		}
	}
	resp := c.request(t, "tools/call", map[string]any{"name": "search_symbols", "arguments": map[string]any{"query": "String"}})
	if _, has := resp["result"].(map[string]any)["structuredContent"]; has {
		t.Errorf("structuredContent on 2025-03-26: %v", resp)
	}
}

// A revision the server speaks is answered as asked; any other gets the
// newest one, so a client on a later revision (2026-07-28 falling back to the
// handshake) is not set back to 2024-11-05 and keeps the structured output.
func TestMcpProtocolVersionNegotiation(t *testing.T) {
	for requested, want := range map[string]string{
		"2024-11-05": "2024-11-05",
		"2025-03-26": "2025-03-26",
		"2025-06-18": "2025-06-18",
		"2025-11-25": "2025-11-25",
		"2026-07-28": "2025-11-25",
		"2024-10-07": "2025-11-25",
		"":           "2025-11-25",
	} {
		c := startMcpTestServer(t, nil)
		params := map[string]any{}
		if requested != "" {
			params["protocolVersion"] = requested
		}
		result, _ := c.request(t, "initialize", params)["result"].(map[string]any)
		if result["protocolVersion"] != want {
			t.Errorf("asked for %q: protocolVersion = %v, want %s", requested, result["protocolVersion"], want)
		}
		_, structured := listTools(t, c)["search_symbols"]["outputSchema"]
		if structured != (want >= structuredOutputVersion) {
			t.Errorf("asked for %q: outputSchema listed = %v", requested, structured)
		}
	}
}

// Arguments a tool's inputSchema rejects come back as a tool execution error
// the model can read and correct (2025-11-25 says so, for every revision
// here); arguments that are not an object, which the CallToolRequest schema
// already rules out, and an unknown tool stay protocol errors.
func TestMcpInvalidArgumentsAreToolErrors(t *testing.T) {
	c := startMcpTestServer(t, nil)
	c.request(t, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
	for _, args := range []map[string]any{
		{},             // query missing
		{"query": 3},   // not a string
		{"query": nil}, // null is not a string either
	} {
		resp := c.request(t, "tools/call", map[string]any{"name": "search_symbols", "arguments": args})
		result, _ := resp["result"].(map[string]any)
		if result == nil || result["isError"] != true || result["structuredContent"] != nil {
			t.Errorf("search_symbols(%v) = %v, want a tool error without structuredContent", args, resp)
			continue
		}
		if text := result["content"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, "invalid arguments for search_symbols") || !strings.Contains(text, "query") {
			t.Errorf("search_symbols(%v) says %s, want the argument named", args, text)
		}
	}
	for _, params := range []map[string]any{
		{"name": "search_symbols", "arguments": "query"},
		{"name": "search_symbols", "arguments": []any{"query"}},
		{"name": "nope", "arguments": map[string]any{}},
	} {
		resp := c.request(t, "tools/call", params)
		if failure, _ := resp["error"].(map[string]any); failure["code"] != -32602.0 {
			t.Errorf("tools/call(%v) = %v, want a -32602 protocol error", params, resp)
		}
	}
}

// blockingSource is a package source whose search waits until released, like
// a slow repository. entered receives once per search that started.
type blockingSource struct {
	packages.PackageSource
	entered chan struct{}
	release chan struct{}
}

func (b blockingSource) Search(string) ([]packages.SearchHit, error) {
	b.entered <- struct{}{}
	<-b.release
	return nil, nil
}

// waitIdle waits until no tool call is in flight, so everything the server
// writes for the calls sent so far is written.
func waitIdle(t *testing.T, server *Server) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		server.callsMu.Lock()
		running := len(server.calls)
		server.callsMu.Unlock()
		if running == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d calls still running", running)
		}
	}
}

// startBlockingServer serves a project whose search_packages blocks.
func startBlockingServer(t *testing.T) (*mcpTestClient, blockingSource, *Server) {
	t.Helper()
	_, cfg := writeProject(t, map[string]string{"src/main/java/app/Foo.java": fooSource})
	source := blockingSource{
		PackageSource: packages.NewInMemoryPackageSource("test", nil),
		entered:       make(chan struct{}, 8),
		release:       make(chan struct{}),
	}
	server := NewServer(cfg)
	server.projectDeps = ProjectToolDeps{Sources: []packages.PackageSource{source}}
	server.rebuild(cfg)
	return serveMcpTestServer(t, server), source, server
}

func searchPackagesCall(meta map[string]any) map[string]any {
	params := map[string]any{"name": "search_packages", "arguments": map[string]any{"query": "x"}}
	if meta != nil {
		params["_meta"] = meta
	}
	return params
}

// A slow network tool blocks neither the language tools nor another network
// tool nor a ping.
func TestMcpSlowToolDoesNotBlockOthers(t *testing.T) {
	c, source, _ := startBlockingServer(t)
	slow := c.send(t, "tools/call", searchPackagesCall(nil))
	<-source.entered
	second := c.send(t, "tools/call", searchPackagesCall(nil))
	<-source.entered

	if resp := c.request(t, "ping", nil); resp["result"] == nil {
		t.Errorf("ping = %v", resp)
	}
	if text, _ := callTool(t, c, "search_symbols", map[string]any{"query": "app.Foo"}); !strings.Contains(text, "app.Foo") {
		t.Errorf("search_symbols = %s while search_packages is running", text)
	}
	if tools := listTools(t, c); tools["search_packages"] == nil {
		t.Error("tools/list should answer while search_packages is running")
	}
	if len(c.responses) != 0 {
		t.Fatalf("the blocked calls answered early: %v", c.responses)
	}
	close(source.release)
	for _, id := range []int{slow, second} {
		if resp := c.await(t, id); resp["result"] == nil {
			t.Errorf("search_packages = %v", resp)
		}
	}
}

// A cancelled call gets no response and no more progress, and the server
// keeps serving.
func TestMcpCancelledCallIsNotAnswered(t *testing.T) {
	previous := progressInterval
	progressInterval = 2 * time.Millisecond
	t.Cleanup(func() { progressInterval = previous })

	c, source, server := startBlockingServer(t)
	cancelled := c.send(t, "tools/call", searchPackagesCall(map[string]any{"progressToken": 7}))
	<-source.entered
	kept := c.send(t, "tools/call", searchPackagesCall(nil))
	<-source.entered
	c.write(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": cancelled, "reason": "test"}})
	// Requests are read in order, so the cancellation is in once this answers.
	c.request(t, "ping", nil)
	time.Sleep(10 * progressInterval) // a report already on its way
	c.request(t, "ping", nil)
	reported := len(c.notifications)
	time.Sleep(10 * progressInterval)
	c.request(t, "ping", nil)
	if len(c.notifications) != reported {
		t.Errorf("progress after the cancellation: %v", c.notifications[reported:])
	}

	// An id that is still running cannot be used again.
	c.write(t, map[string]any{"id": kept, "method": "tools/call", "params": searchPackagesCall(nil)})
	if resp := c.await(t, kept); resp["error"] == nil {
		t.Errorf("a second call under a running id = %v, want an error", resp)
	}

	close(source.release)
	if resp := c.await(t, kept); resp["result"] == nil {
		t.Errorf("the call that was not cancelled = %v", resp)
	}
	waitIdle(t, server)
	c.request(t, "ping", nil)
	if resp, answered := c.responses[cancelled]; answered {
		t.Errorf("the cancelled call was answered: %v", resp)
	}
}

// A cancelled project tool is let go at once although its package source still
// waits, so Run returns at EOF without waiting for the network.
func TestMcpCancelledProjectCallLetsGo(t *testing.T) {
	c, source, server := startBlockingServer(t)
	t.Cleanup(func() { close(source.release) })
	cancelled := c.send(t, "tools/call", searchPackagesCall(nil))
	<-source.entered
	c.write(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": cancelled}})
	c.request(t, "ping", nil)
	waitIdle(t, server)
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run still waits at EOF for the cancelled call")
	}
}

// No progress report follows the server's handling of a cancellation: the
// read loop cancels before it reads the next line, so a ping sent right behind
// the cancellation is answered after the last report of the cancelled call,
// its start report included. Many calls at once, as one would rarely lose the
// race.
func TestMcpNoProgressAfterCancellation(t *testing.T) {
	previous := progressInterval
	progressInterval = time.Millisecond
	t.Cleanup(func() { progressInterval = previous })

	_, cfg := writeProject(t, map[string]string{"src/main/java/app/Foo.java": fooSource})
	const calls = 100
	source := blockingSource{
		PackageSource: packages.NewInMemoryPackageSource("test", nil),
		entered:       make(chan struct{}, calls),
		release:       make(chan struct{}),
	}
	t.Cleanup(func() { close(source.release) })
	server := NewServer(cfg)
	server.projectDeps = ProjectToolDeps{Sources: []packages.PackageSource{source}}
	server.rebuild(cfg)

	// The call with id n is cancelled and followed by the ping with id
	// calls+n; every second call waits a little first, so some are cancelled
	// while running and some before they start.
	in, input := io.Pipe()
	var output strings.Builder
	done := make(chan struct{})
	go func() { _ = server.Run(in, &output); close(done) }()
	line := func(msg string, args ...any) {
		if _, err := fmt.Fprintf(input, msg+"\n", args...); err != nil {
			t.Fatal(err)
		}
	}
	for id := 1; id <= calls; id++ {
		line(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"search_packages","arguments":{"query":"x"},"_meta":{"progressToken":%d}}}`, id, id)
		if id%2 == 0 {
			time.Sleep(time.Duration(id%5) * progressInterval)
		}
		line(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`, id)
		line(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, calls+id)
	}
	_ = input.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}

	// Run has returned, so nothing writes to output any more.
	answeredAt := map[int]int{}
	var progress []struct{ at, token int }
	for at, text := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var msg struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
			Params struct {
				ProgressToken int `json:"progressToken"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(text), &msg); err != nil {
			t.Fatalf("line %d: %v: %s", at, err, text)
		}
		switch {
		case msg.ID != nil:
			answeredAt[*msg.ID] = at
		case msg.Method == "notifications/progress":
			progress = append(progress, struct{ at, token int }{at, msg.Params.ProgressToken})
		}
	}
	for id := 1; id <= calls; id++ {
		if _, answered := answeredAt[id]; answered {
			t.Errorf("the cancelled call %d was answered", id)
		}
	}
	late := 0
	for _, report := range progress {
		if ping, ok := answeredAt[calls+report.token]; !ok || report.at > ping {
			late++
		}
	}
	if late > 0 {
		t.Errorf("%d of %d progress reports came after the ping that followed their call's cancellation", late, len(progress))
	}
}

// A call that is cancelled while it waits for the server lock does no work.
func TestMcpCancelledWhileQueuedDoesNotRun(t *testing.T) {
	server := NewServer(nil)
	var runs atomic.Int32
	server.registry = append(server.registry, toolDef{name: "probe", inputSchema: map[string]any{}, handler: func(json.RawMessage) (any, error) {
		runs.Add(1)
		return map[string]any{}, nil
	}})
	c := serveMcpTestServer(t, server)
	server.mu.Lock()
	queued := c.send(t, "tools/call", map[string]any{"name": "probe", "arguments": map[string]any{}})
	c.write(t, map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": queued}})
	c.request(t, "ping", nil)
	server.mu.Unlock()
	if resp := c.request(t, "tools/call", map[string]any{"name": "probe", "arguments": map[string]any{}}); resp["result"] == nil {
		t.Errorf("probe = %v", resp)
	}
	waitIdle(t, server)
	c.request(t, "ping", nil)
	if _, answered := c.responses[queued]; answered {
		t.Error("the cancelled call was answered")
	}
	if n := runs.Load(); n != 1 {
		t.Errorf("the probe ran %d times, want once (the call that was not cancelled)", n)
	}
}

// With a progressToken the client hears from a running call, with a growing
// progress value, and never after the response.
func TestMcpProgressNotifications(t *testing.T) {
	previous := progressInterval
	progressInterval = 2 * time.Millisecond
	t.Cleanup(func() { progressInterval = previous })

	c, source, _ := startBlockingServer(t)
	call := c.send(t, "tools/call", searchPackagesCall(map[string]any{"progressToken": "tok-1"}))
	<-source.entered
	for len(c.notifications) < 3 {
		c.read(t)
	}
	last := -1.0
	for _, n := range c.notifications {
		params, _ := n["params"].(map[string]any)
		progress, _ := params["progress"].(float64)
		if n["method"] != "notifications/progress" || params["progressToken"] != "tok-1" || progress <= last {
			t.Fatalf("notification = %v after progress %v", n, last)
		}
		if message, _ := params["message"].(string); !strings.Contains(message, "search_packages") {
			t.Errorf("progress message = %q", message)
		}
		last = progress
	}
	close(source.release)
	c.await(t, call)
	seen := len(c.notifications)
	time.Sleep(10 * progressInterval)
	c.request(t, "ping", nil)
	if len(c.notifications) != seen {
		t.Errorf("progress was reported after the response: %v", c.notifications[seen:])
	}

	// Without a token there is none.
	c.notifications = nil
	callTool(t, c, "search_symbols", map[string]any{"query": "app.Foo"})
	time.Sleep(10 * progressInterval)
	c.request(t, "ping", nil)
	if len(c.notifications) != 0 {
		t.Errorf("progress without a token: %v", c.notifications)
	}
}

// With a progressToken a call reports its start at once and its end, with the
// total, right before the response, however short it is.
func TestMcpProgressStartAndFinish(t *testing.T) {
	previous := progressInterval
	progressInterval = time.Hour
	t.Cleanup(func() { progressInterval = previous })

	c := startMcpTestServer(t, nil)
	c.request(t, "tools/call", map[string]any{
		"name":      "search_symbols",
		"arguments": map[string]any{"query": "java.lang.String"},
		"_meta":     map[string]any{"progressToken": 3},
	})
	// Both went out before the response, so both are read by now.
	if len(c.notifications) != 2 {
		t.Fatalf("notifications = %v, want a start and a finish", c.notifications)
	}
	start, _ := c.notifications[0]["params"].(map[string]any)
	finish, _ := c.notifications[1]["params"].(map[string]any)
	if start["progressToken"] != 3.0 || start["progress"] != 0.0 || start["total"] != nil || !strings.Contains(start["message"].(string), "search_symbols") {
		t.Errorf("start = %v", start)
	}
	if finish["progressToken"] != 3.0 || finish["progress"] != 1.0 || finish["total"] != 1.0 || !strings.Contains(finish["message"].(string), "search_symbols") {
		t.Errorf("finish = %v", finish)
	}
}

// Issue #67: a cappu.json created after start (`cappu init` mid-session) is
// loaded on the next call, the project tools appear and the client is told.
func TestMcpConfigCreatedAfterStart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "A.java")
	if err := os.WriteFile(file, []byte("class A {int x;}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("", dir)
	if err != nil || cfg.FromFile {
		t.Fatalf("config.Load = %+v, %v, want the defaults of a directory without cappu.json", cfg, err)
	}
	c := startMcpTestServer(t, cfg)
	if tools := listTools(t, c); tools["audit"] != nil || tools["diagnostics"] == nil {
		t.Fatalf("tools without a cappu.json = %v, want the language tools alone", tools)
	}
	resp := c.request(t, "tools/call", map[string]any{"name": "audit", "arguments": map[string]any{}})
	if resp["error"] == nil {
		t.Errorf("audit without a cappu.json = %v, want an unknown tool", resp)
	}

	// A broken file changes nothing (and is retried once it is fixed).
	configPath := filepath.Join(dir, "cappu.json")
	if err := os.WriteFile(configPath, []byte("{ nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if tools := listTools(t, c); tools["audit"] != nil || len(c.notifications) != 0 {
		t.Errorf("a malformed cappu.json registered the project tools: %v", c.notifications)
	}

	if err := os.WriteFile(configPath, []byte(`{"formatterOptions":{"style":"aosp"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	text, isError := callTool(t, c, "format", map[string]any{"file": file})
	if isError || !strings.Contains(text, `    int x;`) {
		t.Errorf("format = %s, want the new cappu.json (aosp) followed", text)
	}
	if len(c.notifications) != 1 || c.notifications[0]["method"] != "notifications/tools/list_changed" {
		t.Errorf("notifications = %v, want one tools/list_changed", c.notifications)
	}
	tools := listTools(t, c)
	for _, name := range networkTools {
		if tools[name] == nil {
			t.Errorf("tools/list misses %s after cappu.json appeared", name)
		}
	}
	// Told once, not on every call.
	callTool(t, c, "format", map[string]any{"file": file})
	if len(c.notifications) != 1 {
		t.Errorf("notifications = %v, want no second tools/list_changed", c.notifications)
	}
}

// Requests piped in before EOF are all answered, although calls run on their
// own goroutines.
func TestMcpAnswersEverythingBeforeEOF(t *testing.T) {
	var input, output strings.Builder
	for id := 1; id <= 20; id++ {
		fmt.Fprintf(&input, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"search_symbols","arguments":{"query":"java.lang.String"}}}`+"\n", id)
	}
	if err := NewServer(nil).Run(strings.NewReader(input.String()), &output); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(output.String(), "\n"); lines != 20 {
		t.Errorf("%d responses for 20 requests", lines)
	}
}
