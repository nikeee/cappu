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
// (compileOnly, no sources jar anywhere), rt 3.0 (runtimeOnly, with sources)
// and junit-ish x 5.0 (test, with sources). The package store is a fresh dir.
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
  "testPackages": [{ "coordinates": { "groupId": "org.example", "artifactId": "x", "version": "5.0" }, "source": "./repo", "sha256": "" }]
}`)
	for jar, lib := range map[string]string{"lib-1.0.jar": "classes", "tool-2.0.jar": "compile-only", "rt-3.0.jar": "runtime-only", "x-5.0.jar": "test-classes"} {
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
	wantTest := append(slices.Clone(wantMain), flat{"org.example:x", "5.0", "maven", "org.example", "x:5.0", "test", lib("test-classes", "x-5.0.jar")})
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

// A $/cancelRequest stops buildTarget/dependencySources between two jars: the
// package source, a local HTTP server, holds the first fetch until the server
// has read the cancel, and the second jar is never asked for.
func TestDependencySourcesCancel(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	hits, release := make(chan string, 8), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.URL.Path
		<-release
		http.NotFound(w, r)
	}))
	releaseFetch := sync.OnceFunc(func() { close(release) })
	t.Cleanup(server.Close)
	t.Cleanup(releaseFetch) // runs first: lets server.Close return
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "packageSources": ["`+server.URL+`"] }`)
	write(t, filepath.Join(dir, "cappu-lock.json"), `{ "version": 2, "roots": {}, "packages": [
  { "coordinates": { "groupId": "com.example", "artifactId": "a", "version": "1.0" }, "source": "`+server.URL+`", "sha256": "" },
  { "coordinates": { "groupId": "com.example", "artifactId": "b", "version": "1.0" }, "source": "`+server.URL+`", "sha256": "" }
] }`)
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
	c.send(map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": 5}})
	c.call("workspace/buildTargets", nil) // answered after the read loop handled the cancel
	releaseFetch()
	reply, _ := c.response("5")
	var e struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(reply.Error, &e); err != nil || e.Code != -32800 {
		t.Errorf("cancelled dependencySources: result %s, error %s", reply.Result, reply.Error)
	}
	select {
	case path := <-hits:
		t.Errorf("fetched %s after the cancel", path)
	default:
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
