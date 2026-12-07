package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/lockfile"
	"github.com/nikeee/cappu/internal/packages"
)

// SourcesJar fetches the -sources.jar into the store through a temporary file
// and a rename, records its SHA-256 beside it, and answers a store hit without
// asking any source. A source without one gives ("", nil), and so does a
// SNAPSHOT, which the store never keeps.
func TestSourcesJar(t *testing.T) {
	store, repo := t.TempDir(), t.TempDir()
	t.Setenv("CAPPU_PACKAGE_STORE", store)
	data := []byte("PK sources of lib")
	for _, version := range []string{"1.0", "2.0-SNAPSHOT"} {
		jar := filepath.Join(repo, "com/example/lib", version, "lib-"+version+"-sources.jar")
		if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jar, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srcs := []packages.PackageSource{packages.NewFileRepositorySource(repo, "./repo")}
	lib := packages.NewCoordinates("com.example", "lib", "1.0")
	want := filepath.Join(store, "com/example/lib/1.0/lib-1.0-sources.jar")

	path, err := SourcesJar(context.Background(), srcs, "./repo", lib.WithClassifier("natives"))
	if err != nil || path != want {
		t.Fatalf("SourcesJar = %q, %v; want %q", path, err, want)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
		t.Errorf("stored %q, %v", got, err)
	}
	if sum, err := os.ReadFile(path + ".sha256"); err != nil || string(sum) != string(lockfile.Sha256Of(data)) {
		t.Errorf("sidecar %q, %v", sum, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"lib-1.0-sources.jar", "lib-1.0-sources.jar.sha256"}) {
		t.Errorf("store dir holds %v (a temporary file left behind?)", names)
	}

	if path, err := SourcesJar(context.Background(), nil, "", lib); err != nil || path != want {
		t.Errorf("store hit without sources = %q, %v", path, err)
	}
	if path, err := SourcesJar(context.Background(), srcs, "./repo", packages.NewCoordinates("com.example", "none", "1.0")); err != nil || path != "" {
		t.Errorf("no sources jar = %q, %v", path, err)
	}
	if path, err := SourcesJar(context.Background(), srcs, "./repo", packages.NewCoordinates("com.example", "lib", "2.0-SNAPSHOT")); err != nil || path != "" {
		t.Errorf("SNAPSHOT = %q, %v", path, err)
	}
}

// SourcesJar returns when ctx ends although the fetch, which takes no context,
// is still running, and it reports a source's transport failure as an error.
func TestSourcesJarCancelAndFailure(t *testing.T) {
	t.Setenv("CAPPU_PACKAGE_STORE", t.TempDir())
	lib := packages.NewCoordinates("com.example", "lib", "1.0")
	release := make(chan struct{})
	defer close(release)
	blocking := packages.NewMavenRepositorySourceWithFetchers("https://repo.invalid/a", "", nil, func(string) ([]byte, bool, error) {
		<-release
		return nil, false, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if path, err := SourcesJar(ctx, []packages.PackageSource{blocking}, "", lib); path != "" || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("cancelled SourcesJar = %q, %v after %v", path, err, time.Since(start))
	}

	failing := packages.NewMavenRepositorySourceWithFetchers("https://repo.invalid/b", "", nil, func(string) ([]byte, bool, error) {
		return nil, false, errors.New("connection reset")
	})
	if path, err := SourcesJar(context.Background(), []packages.PackageSource{failing}, "", lib); path != "" || err == nil {
		t.Errorf("failing source: %q, %v", path, err)
	}
}
