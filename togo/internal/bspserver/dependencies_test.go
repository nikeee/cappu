package bspserver

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// sourcesJar writes a -sources.jar holding one .java file.
func sourcesJar(t *testing.T, path, class string) {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	f, err := w.Create(class + ".java")
	if err == nil {
		_, err = f.Write([]byte("public class " + filepath.Base(class) + " {}"))
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, b.String())
}

// dependencyProject is a project with an installed lockfile over a local
// package source ./repo: lib 1.0 (compile, with sources), tool 2.0
// (compileOnly, no sources jar anywhere), rt 3.0 (runtimeOnly, with sources),
// junit-ish x 5.0 (test, with sources), engine 6.0 (testRuntimeOnly, scope
// runtime in the test target, no sources jar) and proc 7.0 (testAnnotationProcessor, on no classpath). The
// package store is a fresh dir.
func dependencyProject(t *testing.T) (dir, store string) {
	dir, store = t.TempDir(), t.TempDir()
	t.Setenv("CAPPU_PACKAGE_STORE", store)
	write(t, filepath.Join(dir, "cappu.json"), `{ "packageSources": ["./repo"] }`)
	write(t, filepath.Join(dir, "src/test/java/app/T.java"), "package app; class T {}")
	write(t, filepath.Join(dir, "cappu-lock.json"), `{
  "version": 2,
  "roots": {},
  "packages": [{ "coordinates": { "groupId": "com.example", "artifactId": "lib", "version": "1.0" }, "source": "./repo", "sha256": "" }],
  "compileOnlyPackages": [{ "coordinates": { "groupId": "com.example", "artifactId": "tool", "version": "2.0" }, "source": "./repo", "sha256": "" }],
  "runtimeOnlyPackages": [{ "coordinates": { "groupId": "com.example", "artifactId": "rt", "version": "3.0" }, "source": "./repo", "sha256": "" }],
  "testPackages": [{ "coordinates": { "groupId": "org.example", "artifactId": "x", "version": "5.0" }, "source": "./repo", "sha256": "" }],
  "testRuntimeOnlyPackages": [{ "coordinates": { "groupId": "org.example", "artifactId": "engine", "version": "6.0" }, "source": "./repo", "sha256": "" }],
  "testProcessorPackages": [{ "coordinates": { "groupId": "org.example", "artifactId": "proc", "version": "7.0" }, "source": "./repo", "sha256": "" }]
}`)
	for jar, lib := range map[string]string{"lib-1.0.jar": "classes", "tool-2.0.jar": "compile-only", "rt-3.0.jar": "runtime-only", "x-5.0.jar": "test-classes",
		"engine-6.0.jar": "test-runtime-only", "proc-7.0.jar": "test-processors"} {
		emptyJar(t, filepath.Join(dir, ".cappu/lib", lib, jar))
	}
	sourcesJar(t, filepath.Join(dir, "repo/com/example/lib/1.0/lib-1.0-sources.jar"), "com/example/Lib")
	sourcesJar(t, filepath.Join(dir, "repo/com/example/rt/3.0/rt-3.0-sources.jar"), "com/example/Rt")
	sourcesJar(t, filepath.Join(dir, "repo/org/example/x/5.0/x-5.0-sources.jar"), "org/example/X")
	return dir, store
}

type mavenModule struct {
	Organization string `json:"organization"`
	Name         string `json:"name"`
	Version      string `json:"version"`
	Scope        string `json:"scope"`
	Artifacts    []struct {
		URI        string `json:"uri"`
		Classifier string `json:"classifier"`
	} `json:"artifacts"`
}

type dependencyModule struct {
	Name     string      `json:"name"`
	Version  string      `json:"version"`
	DataKind string      `json:"dataKind"`
	Data     mavenModule `json:"data"`
}

// buildTarget/dependencyModules reports the locked packages on each target's
// classpath as maven modules (#54), with the Maven scope of their cappu
// configuration and the installed jar as the artifact.
func TestDependencyModules(t *testing.T) {
	dir, _ := dependencyProject(t)
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	got := items[struct {
		Target  targetID           `json:"target"`
		Modules []dependencyModule `json:"modules"`
	}](t, c, "buildTarget/dependencyModules", main, test)
	type flat struct{ name, version, kind, org, artifact, scope, jar string }
	flatten := func(modules []dependencyModule) []flat {
		var out []flat
		for _, m := range modules {
			if len(m.Data.Artifacts) != 1 || m.Data.Artifacts[0].Classifier != "" {
				t.Errorf("artifacts of %s: %+v", m.Name, m.Data.Artifacts)
				continue
			}
			out = append(out, flat{m.Name, m.Version, m.DataKind, m.Data.Organization, m.Data.Name + ":" + m.Data.Version, m.Data.Scope, m.Data.Artifacts[0].URI})
		}
		return out
	}
	lib := func(sub, jar string) string { return pathToURI(filepath.Join(dir, ".cappu/lib", sub, jar)) }
	wantMain := []flat{
		{"com.example:lib", "1.0", "maven", "com.example", "lib:1.0", "compile", lib("classes", "lib-1.0.jar")},
		{"com.example:tool", "2.0", "maven", "com.example", "tool:2.0", "provided", lib("compile-only", "tool-2.0.jar")},
		{"com.example:rt", "3.0", "maven", "com.example", "rt:3.0", "runtime", lib("runtime-only", "rt-3.0.jar")},
	}
	if g := flatten(got[0].Modules); !reflect.DeepEqual(g, wantMain) || got[0].Target != main {
		t.Errorf("main modules:\n got %+v\nwant %+v", g, wantMain)
	}
	wantTest := append(slices.Clone(wantMain),
		flat{"org.example:x", "5.0", "maven", "org.example", "x:5.0", "test", lib("test-classes", "x-5.0.jar")},
		flat{"org.example:engine", "6.0", "maven", "org.example", "engine:6.0", "runtime", lib("test-runtime-only", "engine-6.0.jar")})
	if g := flatten(got[1].Modules); !reflect.DeepEqual(g, wantTest) {
		t.Errorf("test modules:\n got %+v\nwant %+v", g, wantTest)
	}
}

// buildTarget/dependencySources (#54) fetches each package's -sources.jar into
// the package store, from the source that resolved it, and answers the store
// paths. A package without one is left out, not an error; a jar already in the
// store is not fetched again.
func TestDependencySources(t *testing.T) {
	dir, store := dependencyProject(t)
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	inStore := func(path string) string { return pathToURI(filepath.Join(store, path)) }
	wantMain := []string{inStore("com/example/lib/1.0/lib-1.0-sources.jar"), inStore("com/example/rt/3.0/rt-3.0-sources.jar")}
	wantTest := append(slices.Clone(wantMain), inStore("org/example/x/5.0/x-5.0-sources.jar"))
	type item struct {
		Target  targetID `json:"target"`
		Sources []string `json:"sources"`
	}
	got := items[item](t, c, "buildTarget/dependencySources", main, test)
	if !slices.Equal(got[0].Sources, wantMain) || got[0].Target != main || !slices.Equal(got[1].Sources, wantTest) {
		t.Fatalf("dependencySources: %+v", got)
	}
	want, _ := os.ReadFile(filepath.Join(dir, "repo/com/example/lib/1.0/lib-1.0-sources.jar"))
	if fetched, err := os.ReadFile(filepath.Join(store, "com/example/lib/1.0/lib-1.0-sources.jar")); err != nil || !bytes.Equal(fetched, want) {
		t.Errorf("the store holds %d bytes (%v), want the repository's %d", len(fetched), err, len(want))
	}

	if err := os.RemoveAll(filepath.Join(dir, "repo")); err != nil {
		t.Fatal(err)
	}
	if got := items[item](t, c, "buildTarget/dependencySources", main); !slices.Equal(got[0].Sources, wantMain) {
		t.Errorf("from the store: %+v", got)
	}
}

// lockedProject is a project whose lockfile pins the given com.example
// artifacts (version 1.0) to the package source at url, with a test target.
func lockedProject(t *testing.T, url string, artifacts ...string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "packageSources": ["`+url+`"] }`)
	write(t, filepath.Join(dir, "src/test/java/app/T.java"), "package app; class T {}")
	var packages []string
	for _, a := range artifacts {
		packages = append(packages, `{ "coordinates": { "groupId": "com.example", "artifactId": "`+a+`", "version": "1.0" }, "source": "`+url+`", "sha256": "" }`)
	}
	write(t, filepath.Join(dir, "cappu-lock.json"), `{ "version": 2, "roots": {}, "packages": [`+strings.Join(packages, ",")+`] }`)
	return dir
}

// A $/cancelRequest answers buildTarget/dependencySources at once, while the
// package source, a local HTTP server, still holds the fetch (#54 review);
// the next jar is never asked for.
func TestDependencySourcesCancel(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	hits, release := make(chan string, 8), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.URL.Path
		<-release
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // runs first: lets server.Close return
	dir := lockedProject(t, server.URL, "a", "b")
	c := start(t, dir)
	main := targetID{URI: pathToURI(dir) + "?id=main"}

	c.send(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "buildTarget/dependencySources", "params": map[string]any{"targets": []targetID{main}}})
	select {
	case path := <-hits:
		if path != "/com/example/a/1.0/a-1.0-sources.jar" {
			t.Fatalf("first fetch: %s", path)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("no fetch within two minutes")
	}
	cancelled := time.Now()
	c.send(map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": 5}})
	reply, _ := c.response("5")
	var e struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(reply.Error, &e); err != nil || e.Code != -32800 || time.Since(cancelled) > 10*time.Second {
		t.Errorf("cancelled dependencySources after %v: result %s, error %s", time.Since(cancelled), reply.Result, reply.Error)
	}
	select {
	case path := <-hits:
		t.Errorf("fetched %s after the cancel", path)
	default:
	}
}

// After a transport error dependencySources asks no source again in that
// request (#54 review): the remaining sources jars come from the store only,
// and the failure is logged rather than failing the request.
func TestDependencySourcesStopsFetchingAfterATransportError(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CAPPU_PACKAGE_STORE", store)
	var mu sync.Mutex
	var hits []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close() // the connection drops: a transport error
		}
	}))
	t.Cleanup(server.Close)
	dir := lockedProject(t, server.URL, "a", "b", "c")
	sourcesJar(t, filepath.Join(store, "com/example/c/1.0/c-1.0-sources.jar"), "com/example/C")
	c := start(t, dir)
	main := targetID{URI: pathToURI(dir) + "?id=main"}

	res, notes := c.call("buildTarget/dependencySources", map[string]any{"targets": []targetID{main}})
	if want := `{"items":[{"sources":["` + pathToURI(filepath.Join(store, "com/example/c/1.0/c-1.0-sources.jar")) + `"],"target":{"uri":"` + main.URI + `"}}]}`; string(res) != want {
		t.Errorf("dependencySources: %s\nwant %s", res, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(hits, []string{"/com/example/a/1.0/a-1.0-sources.jar"}) {
		t.Errorf("asked the source for %v", hits)
	}
	logged := false
	for _, n := range notes {
		logged = logged || n.Method == "build/logMessage" && strings.Contains(string(n.Params), "com.example:a:1.0")
	}
	if !logged {
		t.Errorf("the transport error was not logged: %+v", notes)
	}
}

// A package no source has a sources jar for is asked for once per session,
// whichever targets list it, until a reload (#54 review).
func TestDependencySourcesRemembersMisses(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	var mu sync.Mutex
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	dir := lockedProject(t, server.URL, "a")
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return hits
	}
	type item struct {
		Sources []string `json:"sources"`
	}
	for range 2 {
		if got := items[item](t, c, "buildTarget/dependencySources", main, test); len(got[0].Sources)+len(got[1].Sources) != 0 {
			t.Errorf("sources: %+v", got)
		}
	}
	if n := count(); n != 1 {
		t.Errorf("asked %d times, want once", n)
	}
	c.call("workspace/reload", nil)
	items[item](t, c, "buildTarget/dependencySources", main)
	if n := count(); n != 2 {
		t.Errorf("asked %d times after the reload, want twice", n)
	}
}

// Without a lockfile there are no dependencies to report.
func TestDependenciesWithoutLockfile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	c := start(t, dir)
	main := targetID{URI: pathToURI(dir) + "?id=main"}
	if got := items[struct {
		Modules []any `json:"modules"`
	}](t, c, "buildTarget/dependencyModules", main); got[0].Modules == nil || len(got[0].Modules) != 0 {
		t.Errorf("modules: %+v", got)
	}
	if got := items[struct {
		Sources []string `json:"sources"`
	}](t, c, "buildTarget/dependencySources", main); got[0].Sources == nil || len(got[0].Sources) != 0 {
		t.Errorf("sources: %+v", got)
	}
}
