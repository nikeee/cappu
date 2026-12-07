package bspserver

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// targetChange is one BuildTargetEvent: kind 1 created, 2 changed, 3 deleted.
type targetChange struct {
	Target targetID `json:"target"`
	Kind   int      `json:"kind"`
}

// didChanges collects the buildTarget/didChange events among notifications.
func didChanges(t *testing.T, notes []msg) []targetChange {
	t.Helper()
	var changes []targetChange
	for _, n := range notes {
		if n.Method != "buildTarget/didChange" {
			continue
		}
		var p struct {
			Changes []targetChange `json:"changes"`
		}
		if err := json.Unmarshal(n.Params, &p); err != nil {
			t.Fatalf("didChange: %v: %s", err, n.Params)
		}
		changes = append(changes, p.Changes...)
	}
	return changes
}

// sourceRoots returns the hand-written source URIs buildTarget/sources
// reports for a target.
func sourceRoots(t *testing.T, c *client, target targetID) []string {
	t.Helper()
	res, _ := c.call("buildTarget/sources", map[string]any{"targets": []targetID{target}})
	var r struct {
		Items []struct {
			Sources []struct {
				URI       string `json:"uri"`
				Generated bool   `json:"generated"`
			} `json:"sources"`
		} `json:"items"`
	}
	_ = json.Unmarshal(res, &r)
	if len(r.Items) != 1 {
		t.Fatalf("sources: %s", res)
	}
	var uris []string
	for _, s := range r.Items[0].Sources {
		if !s.Generated {
			uris = append(uris, s.URI)
		}
	}
	return uris
}

func dirURI(path string) string { return pathToURI(path) + "/" }

// workspace/reload reads cappu.json again (#55): buildTarget/sources follows a
// changed compilerOptions.sourcePaths, and a didChange for main says so before
// the reload is answered. A reload that changes nothing sends no didChange.
func TestReloadSeesChangedSourcePaths(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	c := start(t, dir)
	res, _ := c.call("build/initialize", map[string]any{})
	var init struct {
		Capabilities struct {
			CanReload                  bool `json:"canReload"`
			BuildTargetChangedProvider bool `json:"buildTargetChangedProvider"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(res, &init)
	if !init.Capabilities.CanReload || !init.Capabilities.BuildTargetChangedProvider {
		t.Errorf("capabilities: %s", res)
	}
	main := targetID{URI: pathToURI(dir) + "?id=main"}
	if got, want := sourceRoots(t, c, main), []string{dirURI(filepath.Join(dir, "src/main/java")), dirURI(filepath.Join(dir, "src/generated/java"))}; !slices.Equal(got, want) {
		t.Fatalf("sources before: %v, want %v", got, want)
	}

	_, notes := c.call("workspace/reload", nil)
	if changes := didChanges(t, notes); len(changes) != 0 {
		t.Errorf("a reload without a change sent %+v", changes)
	}

	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "sourcePaths": ["src/app"] } }`)
	res, notes = c.call("workspace/reload", nil)
	if string(res) != "null" {
		t.Errorf("reload result: %s", res)
	}
	if changes := didChanges(t, notes); !slices.Equal(changes, []targetChange{{main, 2}}) {
		t.Errorf("didChange: %+v", changes)
	}
	if got, want := sourceRoots(t, c, main), []string{dirURI(filepath.Join(dir, "src/app"))}; !slices.Equal(got, want) {
		t.Errorf("sources after the reload: %v, want %v", got, want)
	}
}

// The test target appears when src/test/java is created and goes when it is
// removed; a jar installed into .cappu/lib changes the classpath of both.
func TestReloadReportsCreatedChangedDeletedTargets(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	c.call("workspace/buildTargets", nil) // the session has started

	write(t, filepath.Join(dir, "src/test/java/app/T.java"), "package app; class T {}")
	_, notes := c.call("workspace/reload", nil)
	if changes := didChanges(t, notes); !slices.Equal(changes, []targetChange{{test, 1}}) {
		t.Errorf("src/test/java created: %+v", changes)
	}
	res, _ := c.call("workspace/buildTargets", nil)
	var targets struct {
		Targets []struct {
			ID targetID `json:"id"`
		} `json:"targets"`
	}
	_ = json.Unmarshal(res, &targets)
	if len(targets.Targets) != 2 || targets.Targets[1].ID != test {
		t.Errorf("buildTargets after the reload: %s", res)
	}

	emptyJar(t, filepath.Join(dir, ".cappu/lib/classes/dep.jar"))
	_, notes = c.call("workspace/reload", nil)
	if changes := didChanges(t, notes); !slices.Equal(changes, []targetChange{{main, 2}, {test, 2}}) {
		t.Errorf("a jar installed: %+v", changes)
	}

	if err := os.RemoveAll(filepath.Join(dir, "src/test")); err != nil {
		t.Fatal(err)
	}
	_, notes = c.call("workspace/reload", nil)
	if changes := didChanges(t, notes); !slices.Equal(changes, []targetChange{{test, 3}}) {
		t.Errorf("src/test/java removed: %+v", changes)
	}
}

// A reload that deletes the test target clears the diagnostics published for
// it and forgets them (#55 review): a later test target starts clean.
func TestReloadClearsTheDiagnosticsOfADeletedTarget(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	src := filepath.Join(dir, "src/test/java/app/T.java")
	write(t, src, "package app; class T { broken }")
	c := start(t, dir)
	test := targetID{URI: pathToURI(dir) + "?id=test"}
	type published struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		BuildTarget targetID          `json:"buildTarget"`
		Diagnostics []json.RawMessage `json:"diagnostics"`
		Reset       bool              `json:"reset"`
	}
	diagnostics := func(notes []msg) []published {
		var out []published
		for _, n := range notes {
			if n.Method == "build/publishDiagnostics" {
				var p published
				_ = json.Unmarshal(n.Params, &p)
				out = append(out, p)
			}
		}
		return out
	}
	_, notes := c.call("buildTarget/compile", map[string]any{"targets": []targetID{test}})
	if d := diagnostics(notes); len(d) != 1 || d[0].TextDocument.URI != pathToURI(src) || len(d[0].Diagnostics) == 0 {
		t.Fatalf("compile of the broken test: %+v", d)
	}

	if err := os.RemoveAll(filepath.Join(dir, "src/test")); err != nil {
		t.Fatal(err)
	}
	_, notes = c.call("workspace/reload", nil)
	d := diagnostics(notes)
	if len(d) != 1 || d[0].TextDocument.URI != pathToURI(src) || d[0].BuildTarget != test || len(d[0].Diagnostics) != 0 || !d[0].Reset {
		t.Errorf("reload deleting the test target: %+v", d)
	}
	if changes := didChanges(t, notes); !slices.Equal(changes, []targetChange{{test, 3}}) {
		t.Errorf("didChange: %+v", changes)
	}

	write(t, filepath.Join(dir, "src/test/java/app/U.java"), "package app; class U {}")
	c.call("workspace/reload", nil)
	if _, notes = c.call("buildTarget/compile", map[string]any{"targets": []targetID{test}}); len(diagnostics(notes)) != 0 {
		t.Errorf("the new test target got the old target's diagnostics: %+v", diagnostics(notes))
	}
}

// A session that started on the defaults picks up a cappu.json created in the
// project directory since.
func TestReloadReadsANewCappuJSON(t *testing.T) {
	dir := t.TempDir()
	c := start(t, dir)
	main := targetID{URI: pathToURI(dir) + "?id=main"}
	c.call("workspace/buildTargets", nil)
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "sourcePaths": ["src/app"] } }`)
	_, notes := c.call("workspace/reload", nil)
	if changes := didChanges(t, notes); !slices.Equal(changes, []targetChange{{main, 2}}) {
		t.Errorf("didChange: %+v", changes)
	}
	if got := sourceRoots(t, c, main); !slices.Equal(got, []string{dirURI(filepath.Join(dir, "src/app"))}) {
		t.Errorf("sources: %v", got)
	}
}

// A cappu.json that does not load fails the reload and keeps the config.
func TestReloadOfABrokenConfigKeepsTheOldOne(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "sourcePaths": ["src/app"] } }`)
	c := start(t, dir)
	main := targetID{URI: pathToURI(dir) + "?id=main"}
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "sourcePaths": `)
	c.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "workspace/reload"})
	reply, notes := c.response("1")
	if len(reply.Error) == 0 || len(didChanges(t, notes)) != 0 {
		t.Fatalf("reload of a broken cappu.json: result %s, error %s, notifications %+v", reply.Result, reply.Error, notes)
	}
	c.nextID = 1
	if got := sourceRoots(t, c, main); !slices.Equal(got, []string{dirURI(filepath.Join(dir, "src/app"))}) {
		t.Errorf("sources after the failed reload: %v", got)
	}
}

// A reload waits for the build that runs (#55): while javac is busy the
// targets still report the old config, and once the compile ends the reload
// applies, both requests are answered and the change is announced.
func TestReloadWaitsForTheRunningBuild(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M {}")
	marker, release := blockingProcessor(t, dir)
	c := start(t, dir)
	main := targetID{URI: pathToURI(dir) + "?id=main"}

	c.send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "buildTarget/compile", "params": map[string]any{"targets": []targetID{main}}})
	c.awaitFile(marker)
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "sourcePaths": ["src/main/java", "src/app"] } }`)
	c.send(map[string]any{"jsonrpc": "2.0", "id": 8, "method": "workspace/reload"})
	c.nextID = 100
	if got := sourceRoots(t, c, main); slices.Contains(got, dirURI(filepath.Join(dir, "src/app"))) {
		t.Fatalf("the reload applied while the compile ran: %v", got)
	}

	write(t, release, "")
	answered := map[string]json.RawMessage{}
	var changes []targetChange
	for len(answered) < 2 {
		m := c.read()
		if m.Method != "" {
			changes = append(changes, didChanges(t, []msg{m})...)
			continue
		}
		answered[string(m.ID)] = m.Result
	}
	if string(answered["8"]) != "null" || !slices.Equal(changes, []targetChange{{main, 2}}) {
		t.Errorf("reload: %s, didChange %+v", answered["8"], changes)
	}
	if got := sourceRoots(t, c, main); !slices.Contains(got, dirURI(filepath.Join(dir, "src/app"))) {
		t.Errorf("sources after the compile: %v", got)
	}
}
