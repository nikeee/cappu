package cli

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/processors"
)

// cleanFixture is a project dir with the given cappu.json, loaded like the CLI does.
func cleanFixture(t *testing.T, configJSON string) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	writeCleanFile(t, filepath.Join(dir, "cappu.json"), configJSON)
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

func writeCleanFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertExists(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s should survive: %v", p, err)
		}
	}
}

func assertGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be deleted (lstat: %v)", p, err)
		}
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// runCleanCaptured runs RunClean and returns its exit code, stdout and stderr,
// with CI annotations off (cappu's own CI sets GITHUB_ACTIONS=true).
func runCleanCaptured(t *testing.T, cfg *config.Config) (code int, stdout, stderr string) {
	t.Helper()
	return runCaptured(t, func() int { return RunClean(cfg) })
}

// runCaptured runs a command and returns its exit code, stdout and stderr,
// with CI annotations off.
func runCaptured(t *testing.T, run func() int) (code int, stdout, stderr string) {
	t.Helper()
	for _, v := range []string{"GITHUB_ACTIONS", "FORGEJO_ACTIONS", "GITEA_ACTIONS"} {
		t.Setenv(v, "")
	}
	drain := func(r *os.File) <-chan string {
		done := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(r)
			done <- string(b)
		}()
		return done
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outDone, errDone := drain(outR), drain(errR)
	oldOut, oldErr := os.Stdout, os.Stderr
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	os.Stdout, os.Stderr = outW, errW
	code = run()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = outW.Close()
	_ = errW.Close()
	return code, <-outDone, <-errDone
}

func TestCleanProjectRemovesBuildOutputOnly(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	at := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }

	derived := []string{
		"dist/app.jar",
		"dist/test-results/TEST-AppTest.xml",
		".cappu/test-build/classes/App.class",
		".cappu/test-build/test-classes/AppTest.class",
		".cappu/run-build/classes/App.class",
		".cappu/debug-build/classes/App.class",
		".cappu/generated-sources/sources/Gen.java",
		".cappu/generated-sources/classes/META-INF/services/x",
		// A staging dir an interrupted annotation-processing run left behind.
		".cappu/generated-sources.next-123/sources/Gen.java",
	}
	kept := []string{
		"cappu-lock.json",
		"src/main/java/App.java",
		"src/test/java/AppTest.java",
		"src/main/resources/app.properties",
		".cappu/lib/classes/gson.jar",
		".cappu/lib/test-classes/junit.jar",
		".cappu/lib/processors/lombok.jar",
		".cappu/jdks/21/bin/java",
		".cappu/notes.txt",
		".cappu/generated-sources.next-notes.txt", // a file, not a staging dir
		"lib/manual.jar",
		".bsp/cappu.json",
	}
	for _, rel := range append(slices.Clone(derived), kept...) {
		writeCleanFile(t, at(rel), "x")
	}

	removed, err := CleanProject(cfg)
	if err != nil {
		t.Fatalf("CleanProject: %v", err)
	}
	want := []string{
		at("dist"),
		at(".cappu/test-build"),
		at(".cappu/run-build"),
		at(".cappu/debug-build"),
		at(".cappu/generated-sources"),
		at(".cappu/generated-sources.next-123"),
	}
	sort.Strings(removed)
	sort.Strings(want)
	if !slices.Equal(removed, want) {
		t.Errorf("removed = %v\nwant      %v", removed, want)
	}
	for _, rel := range derived {
		assertGone(t, at(rel))
	}
	assertGone(t, want...)
	assertExists(t, at("cappu.json"))
	for _, rel := range kept {
		assertExists(t, at(rel))
	}

	// A second run finds nothing.
	removed, err = CleanProject(cfg)
	if err != nil || len(removed) != 0 {
		t.Errorf("second CleanProject = %v, %v; want nothing removed", removed, err)
	}
}

// CleanTargets is the one list `cappu clean` and the build server share, so
// every path the build code names under .cappu/ has to be on it or be one of
// the trees that survive. Scanning the sources catches a new tree no one
// remembered to add.
func TestCleanTargetsCoverCappuPathsInSources(t *testing.T) {
	cfg, _ := cleanFixture(t, "{}")
	targets := CleanTargets(cfg)
	kept := []string{".cappu/lib", ".cappu/jdks"}
	quoted := regexp.MustCompile(`"(?:\./)?(\.cappu/[^"]+)"`)
	joined := regexp.MustCompile(`filepath\.Join\("\.cappu",\s*"([^"]+)"`)
	found := 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var named []string
		for _, m := range quoted.FindAllStringSubmatch(string(src), -1) {
			named = append(named, m[1])
		}
		for _, m := range joined.FindAllStringSubmatch(string(src), -1) {
			named = append(named, ".cappu/"+m[1])
		}
		for _, rel := range named {
			found++
			if slices.ContainsFunc(kept, func(k string) bool { return rel == k || strings.HasPrefix(rel, k+"/") }) {
				continue
			}
			p := cfg.ResolvePath(filepath.FromSlash(rel))
			if !slices.ContainsFunc(targets, func(target string) bool {
				same, below := relation(target, p)
				return same || below
			}) {
				t.Errorf("%s names %s, which is neither a clean target nor kept", path, rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("found no .cappu/ path in the sources: the scan is broken")
	}
}

// The staging dir annotation processing generates into must be a target
// while it exists, or a killed build leaves it behind for good.
func TestCleanTargetsCoverProcessorStagingDir(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	writeCleanFile(t, filepath.Join(dir, ".cappu", "lib", "processors", "p.jar"), "x")
	staged := false
	processors.RunAnnotationProcessing(cfg, nil, func(_ string, args []string) processors.ExecResult {
		if i := slices.Index(args, "-s"); i >= 0 {
			staged = slices.Contains(CleanTargets(cfg), filepath.Dir(args[i+1]))
		}
		status := 1
		return processors.ExecResult{Status: &status}
	})
	if !staged {
		t.Error("the annotation-processing staging dir is not a clean target")
	}
}

// Every target is checked before anything is deleted: a target that is or
// reaches outside the project, or that would take the project's inputs or
// installed state with it, fails the whole clean. Targets are given relative
// to cappu.json, or absolute.
func TestCleanRefusesDangerousTargets(t *testing.T) {
	sep := string(filepath.Separator)
	cases := []struct {
		name   string
		target func(dir, outside string) string
		want   string
	}{
		{"dot", func(string, string) string { return "." }, "is the project directory"},
		{"dot, unclean absolute", func(dir, _ string) string { return dir + sep + "." }, "is the project directory"},
		{"project root, absolute", func(dir, _ string) string { return dir }, "is the project directory"},
		{"empty", func(string, string) string { return "" }, "is the project directory"},
		{"dot dot", func(string, string) string { return ".." }, "outside the project directory"},
		{"dot dot, unclean absolute", func(dir, _ string) string {
			return dir + sep + "dist" + sep + ".." + sep + ".."
		}, "outside the project directory"},
		{"absolute path outside", func(_, outside string) string { return outside }, "outside the project directory"},
		{"filesystem root", func(dir, _ string) string { return filepath.VolumeName(dir) + sep }, "outside the project directory"},
		{"parent of the sources", func(string, string) string { return "./src" }, "sourcePaths"},
		{"parent of the main sources", func(string, string) string { return "src/main" }, "sourcePaths"},
		{"a source path", func(string, string) string { return "src/main/java" }, "sourcePaths"},
		{"test sources", func(string, string) string { return "src/test" }, "test sources"},
		{"resources", func(string, string) string { return "src/main/resources" }, "resourcePaths"},
		{".cappu itself", func(string, string) string { return ".cappu" }, "provisioned JDKs"},
		{"installed dependencies", func(string, string) string { return ".cappu/lib" }, "classPath"},
		{"provisioned JDKs", func(string, string) string { return ".cappu/jdks" }, "provisioned JDKs"},
		{"user jars", func(string, string) string { return "lib" }, "classPath"},
		{"cappu.json", func(string, string) string { return "cappu.json" }, "(cappu.json)"},
		{"lockfile", func(string, string) string { return "cappu-lock.json" }, "(cappu-lock.json)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := cleanFixture(t, "{}")
			outside := t.TempDir()
			sentinels := []string{
				filepath.Join(dir, "cappu-lock.json"),
				filepath.Join(dir, "src", "main", "java", "App.java"),
				filepath.Join(dir, "src", "test", "java", "AppTest.java"),
				filepath.Join(dir, "src", "main", "resources", "app.properties"),
				filepath.Join(dir, ".cappu", "lib", "classes", "gson.jar"),
				filepath.Join(dir, ".cappu", "jdks", "21", "bin", "java"),
				filepath.Join(dir, "lib", "manual.jar"),
				filepath.Join(outside, "precious.txt"),
			}
			for _, s := range sentinels {
				writeCleanFile(t, s, "x")
			}
			// A legitimate target alongside: refusing one deletes nothing.
			dist := filepath.Join(dir, "dist", "app.jar")
			writeCleanFile(t, dist, "x")

			removed, err := removeCleanTargets(cfg, []string{config.DefaultOutputDir, tc.target(dir, outside)})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "refusing") {
				t.Fatalf("err = %v, want a refusal mentioning %q", err, tc.want)
			}
			if len(removed) != 0 {
				t.Errorf("removed = %v, want nothing", removed)
			}
			assertExists(t, append(sentinels, dist, filepath.Join(dir, "cappu.json"))...)
		})
	}
}

// An absolute target inside the project is as good as a relative one.
func TestCleanAcceptsAbsoluteTargetInsideProject(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	out := filepath.Join(dir, "out")
	writeCleanFile(t, filepath.Join(out, "App.class"), "x")
	removed, err := removeCleanTargets(cfg, []string{out})
	if err != nil || !slices.Equal(removed, []string{out}) {
		t.Fatalf("removeCleanTargets = %v, %v; want [%s]", removed, err, out)
	}
	assertGone(t, out)
}

// A local package source is an input like the sources.
func TestCleanRefusesLocalPackageSourceInTarget(t *testing.T) {
	cfg, dir := cleanFixture(t, `{"packageSources": ["./dist/m2"]}`)
	pom := filepath.Join(dir, "dist", "m2", "g", "a", "1", "a-1.pom")
	writeCleanFile(t, pom, "x")
	if _, err := CleanProject(cfg); err == nil || !strings.Contains(err.Error(), "packageSources") {
		t.Fatalf("err = %v, want a refusal naming packageSources", err)
	}
	assertExists(t, pom)
}

// A link in a target's parent path is followed by os.RemoveAll, so the clean is
// refused, wherever the link points.
func TestCleanRefusesLinkedParent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outside bool
	}{{"to outside the project", true}, {"to inside the project", false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, dir := cleanFixture(t, "{}")
			store := filepath.Join(dir, "cache")
			if tc.outside {
				store = t.TempDir()
			}
			keep := filepath.Join(store, "test-build", "keep.txt")
			writeCleanFile(t, keep, "x")
			symlinkOrSkip(t, store, filepath.Join(dir, ".cappu"))
			writeCleanFile(t, filepath.Join(dir, "dist", "app.jar"), "x")

			removed, err := CleanProject(cfg)
			if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, ".cappu")+" is a link") {
				t.Fatalf("err = %v, want a refusal naming the link", err)
			}
			if len(removed) != 0 {
				t.Errorf("removed = %v, want nothing", removed)
			}
			assertExists(t, keep, filepath.Join(dir, "dist", "app.jar"))
		})
	}
}

// A linked .cappu without build trees behind it, or linked to a file, has
// nothing to refuse.
func TestCleanIgnoresLinkedParentWithNothingBehindIt(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	writeCleanFile(t, file, "x")
	for name, store := range map[string]string{"empty dir": t.TempDir(), "file": file} {
		t.Run(name, func(t *testing.T) {
			cfg, dir := cleanFixture(t, "{}")
			symlinkOrSkip(t, store, filepath.Join(dir, ".cappu"))
			writeCleanFile(t, filepath.Join(dir, "dist", "app.jar"), "x")
			removed, err := CleanProject(cfg)
			if err != nil || len(removed) != 1 {
				t.Fatalf("CleanProject = %v, %v; want dist removed", removed, err)
			}
		})
	}
}

// A config loaded with a relative BaseDir (what `-c sub/cappu.json` gives
// when the working directory is unknown) cleans and protects the right paths.
func TestCleanWithRelativeBaseDir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	writeCleanFile(t, filepath.Join(sub, "cappu.json"), "{}")
	writeCleanFile(t, filepath.Join(sub, "cappu-lock.json"), "{}")
	writeCleanFile(t, filepath.Join(sub, "dist", "app.jar"), "x")
	writeCleanFile(t, filepath.Join(sub, "sub", "dist", "keep.jar"), "x")
	t.Chdir(root)
	cfg, err := config.Load(filepath.Join("sub", "cappu.json"), ".")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseDir != "sub" {
		t.Fatalf("BaseDir = %q, want the relative sub", cfg.BaseDir)
	}
	for target, what := range map[string]string{"cappu-lock.json": "(cappu-lock.json)", "cappu.json": "(cappu.json)"} {
		if _, err := removeCleanTargets(cfg, []string{target}); err == nil || !strings.Contains(err.Error(), what) {
			t.Fatalf("err = %v, want a refusal naming %s", err, what)
		}
	}
	removed, err := CleanProject(cfg)
	if want := []string{filepath.Join(sub, "dist")}; err != nil || !slices.Equal(removed, want) {
		t.Fatalf("CleanProject = %v, %v; want %v", removed, err, want)
	}
	assertExists(t, filepath.Join(sub, "cappu-lock.json"), filepath.Join(sub, "sub", "dist", "keep.jar"))
}

// A target that is itself a link is the user's (dist on a ramdisk, say): it
// is neither followed nor unlinked.
func TestCleanRefusesLinkedTarget(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	outside := t.TempDir()
	writeCleanFile(t, filepath.Join(outside, "app.jar"), "x")
	symlinkOrSkip(t, outside, filepath.Join(dir, "dist"))
	if _, err := CleanProject(cfg); err == nil || !strings.Contains(err.Error(), "it is a link") {
		t.Fatalf("err = %v, want a refusal naming the link", err)
	}
	assertExists(t, filepath.Join(dir, "dist"), filepath.Join(outside, "app.jar"))
}

// Links inside a target are unlinked, never followed.
func TestCleanUnlinksSymlinksInsideTargets(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	outside := t.TempDir()
	writeCleanFile(t, filepath.Join(outside, "precious.txt"), "x")
	writeCleanFile(t, filepath.Join(dir, "src", "main", "java", "App.java"), "x")
	symlinkOrSkip(t, outside, filepath.Join(dir, ".cappu", "test-build", "escape"))
	symlinkOrSkip(t, filepath.Join(dir, "src"), filepath.Join(dir, ".cappu", "run-build", "src"))

	removed, err := CleanProject(cfg)
	if err != nil {
		t.Fatalf("CleanProject: %v", err)
	}
	if len(removed) != 2 {
		t.Errorf("removed = %v, want .cappu/test-build and .cappu/run-build", removed)
	}
	assertGone(t, filepath.Join(dir, ".cappu", "test-build"), filepath.Join(dir, ".cappu", "run-build"))
	assertExists(t, filepath.Join(outside, "precious.txt"), filepath.Join(dir, "src", "main", "java", "App.java"))
}

// A protected path linked into a target lives in it: deleting the target
// would delete it. The link may get there through another link and "..",
// which applies to the resolved path, not to the text.
func TestCleanRefusesProtectedPathLinkedIntoTarget(t *testing.T) {
	sep := string(filepath.Separator)
	for name, link := range map[string]string{
		"direct":          "dist" + sep + "libs",
		"through dot dot": "x" + sep + ".." + sep + "libs", // x -> dist/sub, so x/.. is dist (not filepath.Join: it would clean the .. away)
	} {
		t.Run(name, func(t *testing.T) {
			cfg, dir := cleanFixture(t, "{}")
			jar := filepath.Join(dir, "dist", "libs", "manual.jar")
			writeCleanFile(t, jar, "x")
			if err := os.MkdirAll(filepath.Join(dir, "dist", "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlinkOrSkip(t, filepath.Join("dist", "sub"), filepath.Join(dir, "x"))
			symlinkOrSkip(t, link, filepath.Join(dir, "lib")) // ./lib is a default classPath entry
			if _, err := CleanProject(cfg); err == nil || !strings.Contains(err.Error(), "classPath") {
				t.Fatalf("err = %v, want a refusal naming classPath", err)
			}
			assertExists(t, jar)
		})
	}
}

// A configured entry is protected where cappu reads it: a relative one is
// cleaned first (cfg.ResolvePath), an absolute one is passed on as spelled, so
// the OS applies its ".." after resolving the link before it.
func TestCleanRefusesConfiguredPathWithDotDot(t *testing.T) {
	for name, entry := range map[string]func(dir string) string{
		"relative": func(string) string { return "./x/../vendor" },                          // read as ./vendor -> dist/jars
		"absolute": func(dir string) string { return filepath.ToSlash(dir) + "/x/../jars" }, // x -> dist/sub, so x/.. is dist
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeCleanFile(t, filepath.Join(dir, "cappu.json"), `{"compilerOptions": {"classPath": ["`+entry(dir)+`"]}}`)
			cfg, err := config.Load("", dir)
			if err != nil {
				t.Fatal(err)
			}
			jar := filepath.Join(dir, "dist", "jars", "dep.jar")
			writeCleanFile(t, jar, "x")
			if err := os.MkdirAll(filepath.Join(dir, "dist", "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlinkOrSkip(t, filepath.Join("dist", "sub"), filepath.Join(dir, "x"))
			symlinkOrSkip(t, filepath.Join("dist", "jars"), filepath.Join(dir, "vendor"))
			if _, err := CleanProject(cfg); err == nil || !strings.Contains(err.Error(), "classPath") {
				t.Fatalf("err = %v, want a refusal naming classPath", err)
			}
			assertExists(t, jar)
		})
	}
}

// A target that is a file is protected like a directory: an input linked to
// it is deleted with it.
func TestCleanRefusesFileTargetAnInputLinksTo(t *testing.T) {
	cfg, dir := cleanFixture(t, `{"compilerOptions": {"classPath": ["./app.jar"]}}`)
	dist := filepath.Join(dir, "dist")
	writeCleanFile(t, dist, "a jar")
	symlinkOrSkip(t, "dist", filepath.Join(dir, "app.jar"))
	if _, err := CleanProject(cfg); err == nil || !strings.Contains(err.Error(), "classPath") {
		t.Fatalf("err = %v, want a refusal naming classPath", err)
	}
	assertExists(t, dist)
}

func TestIsLink(t *testing.T) {
	for _, tc := range []struct {
		mode fs.FileMode
		want bool
	}{
		{0o644, false},
		{fs.ModeDir | 0o755, false},
		{fs.ModeSymlink | 0o777, true},
		{fs.ModeIrregular, true},               // a Windows junction
		{fs.ModeIrregular | fs.ModeDir, false}, // a Windows reparse dir that is no link
		{fs.ModeSymlink | fs.ModeDir, true},    // never set by Lstat, still a link
		{fs.ModeNamedPipe | 0o644, false},
	} {
		if got := isLink(tc.mode); got != tc.want {
			t.Errorf("isLink(%v) = %v, want %v", tc.mode, got, tc.want)
		}
	}
}

// resolveLinks follows symlinks exactly like filepath.EvalSymlinks (it only
// adds junctions, which Linux and macOS do not have).
func TestResolveLinksMatchesEvalSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("EvalSymlinks does not follow junctions there, which is why resolveLinks exists")
	}
	d := t.TempDir()
	writeCleanFile(t, filepath.Join(d, "real", "f"), "x")
	if err := os.MkdirAll(filepath.Join(d, "real", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, "real", filepath.Join(d, "rel"))
	symlinkOrSkip(t, filepath.Join(d, "real"), filepath.Join(d, "abs"))
	symlinkOrSkip(t, "rel", filepath.Join(d, "chain"))
	symlinkOrSkip(t, "real/sub", filepath.Join(d, "deep"))
	symlinkOrSkip(t, "/", filepath.Join(d, "root"))
	symlinkOrSkip(t, "../"+filepath.Base(d)+"/real", filepath.Join(d, "back"))
	symlinkOrSkip(t, "loop2", filepath.Join(d, "loop1"))
	symlinkOrSkip(t, "loop1", filepath.Join(d, "loop2"))
	symlinkOrSkip(t, "real/f", filepath.Join(d, "file"))
	for _, rel := range []string{
		"real/f", "rel", "rel/f", "abs/f", "chain/f", "deep", "deep/../f", "deep/./../sub/..//f",
		"root" + d + "/real/f", "back/f", "back/../real", "file", "file/", "file/x", "real/f/x",
		"real/f/", "real/f/..", "loop1", "loop1/x", "missing", "missing/x", "rel/missing", ".", "real/..",
	} {
		p := d + "/" + rel
		got, gotErr := resolveLinks(p)
		want, wantErr := filepath.EvalSymlinks(p)
		if got != want || (gotErr == nil) != (wantErr == nil) ||
			errors.Is(gotErr, fs.ErrNotExist) != errors.Is(wantErr, fs.ErrNotExist) ||
			errors.Is(gotErr, syscall.ENOTDIR) != errors.Is(wantErr, syscall.ENOTDIR) {
			t.Errorf("%s: resolveLinks = %q, %v; EvalSymlinks = %q, %v", rel, got, gotErr, want, wantErr)
		}
	}
}

// Resolving a protected path has one link budget for the whole walk, so a
// chain whose expansion doubles with every link cannot stall the clean.
func TestCleanResolvesLinkChainsInBoundedTime(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	writeCleanFile(t, filepath.Join(dir, "dist", "app.jar"), "x")
	symlinkOrSkip(t, ".", filepath.Join(dir, "L1"))
	for k := 2; k <= 30; k++ {
		prev := "L" + strconv.Itoa(k-1)
		symlinkOrSkip(t, prev+string(filepath.Separator)+prev, filepath.Join(dir, "L"+strconv.Itoa(k)))
	}
	symlinkOrSkip(t, "L30", filepath.Join(dir, "lib"))
	done := make(chan error, 1)
	go func() {
		_, err := CleanProject(cfg)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CleanProject: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("CleanProject did not finish")
	}
}

// On a case-insensitive file system, an input spelled in another case is
// still the same directory.
func TestCleanRefusesCaseAliasOfProtectedPath(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	writeCleanFile(t, filepath.Join(dir, "src", "main", "java", "App.java"), "x")
	if _, err := os.Lstat(filepath.Join(dir, "SRC")); err != nil {
		t.Skip("case-sensitive file system")
	}
	if _, err := removeCleanTargets(cfg, []string{"SRC"}); err == nil || !strings.Contains(err.Error(), "sourcePaths") {
		t.Fatalf("err = %v, want a refusal naming sourcePaths", err)
	}
	assertExists(t, filepath.Join(dir, "src", "main", "java", "App.java"))
}

// A project reached through a symlinked path cleans normally.
func TestCleanProjectThroughSymlinkedDir(t *testing.T) {
	realDir := t.TempDir()
	writeCleanFile(t, filepath.Join(realDir, "cappu.json"), "{}")
	writeCleanFile(t, filepath.Join(realDir, "dist", "app.jar"), "x")
	link := filepath.Join(t.TempDir(), "project")
	symlinkOrSkip(t, realDir, link)
	cfg, err := config.Load("", link)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := CleanProject(cfg)
	if err != nil || len(removed) != 1 {
		t.Fatalf("CleanProject = %v, %v; want dist removed", removed, err)
	}
	assertGone(t, filepath.Join(realDir, "dist"))
	assertExists(t, filepath.Join(realDir, "cappu.json"))
}

// A target that cannot be deleted does not keep the others.
func TestCleanContinuesPastAFailedTarget(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	cfg, dir := cleanFixture(t, "{}")
	var lockedDirs []string
	for _, tree := range []string{"dist", ".cappu/run-build"} {
		locked := filepath.Join(dir, filepath.FromSlash(tree), "locked")
		writeCleanFile(t, filepath.Join(locked, "app.jar"), "x")
		if err := os.Chmod(locked, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		lockedDirs = append(lockedDirs, locked)
	}
	writeCleanFile(t, filepath.Join(dir, ".cappu", "test-build", "classes", "App.class"), "x")

	code, stdout, stderr := runCleanCaptured(t, cfg)
	if code != 1 {
		t.Errorf("RunClean = %d, want 1", code)
	}
	if want := "removed " + filepath.Join(dir, ".cappu", "test-build") + "\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	// One prefixed line per failed target.
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "cappu: deleting "+filepath.Join(dir, "dist")+": ") ||
		!strings.HasPrefix(lines[1], "cappu: deleting "+filepath.Join(dir, ".cappu", "run-build")+": ") ||
		!strings.Contains(stderr, "permission denied") {
		t.Errorf("stderr = %q, want two prefixed permission errors naming the targets", stderr)
	}
	assertGone(t, filepath.Join(dir, ".cappu", "test-build"))
	for _, locked := range lockedDirs {
		assertExists(t, filepath.Join(locked, "app.jar"))
	}
}

// Without a cappu.json there is no project to clean: the defaults would make
// whatever directory the command runs in the project.
func TestRunCleanNeedsAProject(t *testing.T) {
	dir := t.TempDir()
	writeCleanFile(t, filepath.Join(dir, "dist", "app.jar"), "x")
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FromFile {
		t.Skip("a cappu.json above the temp dir makes this a project")
	}
	// The shared function refuses too, so the build server cannot skip it.
	if removed, err := CleanProject(cfg); err == nil || len(removed) != 0 {
		t.Errorf("CleanProject = %v, %v; want a refusal", removed, err)
	}
	code, _, stderr := runCleanCaptured(t, cfg)
	if code != 1 || stderr != "cappu: no cappu.json found - run `cappu init` first\n" {
		t.Errorf("RunClean = %d, stderr %q; want 1 and the missing cappu.json", code, stderr)
	}
	assertExists(t, filepath.Join(dir, "dist", "app.jar"))
}

func TestRunClean(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	writeCleanFile(t, filepath.Join(dir, "dist", "app.jar"), "x")
	code, stdout, _ := runCleanCaptured(t, cfg)
	if want := "removed " + filepath.Join(dir, "dist") + "\n"; code != 0 || stdout != want {
		t.Errorf("RunClean = %d, stdout %q; want 0 and %q", code, stdout, want)
	}
	assertGone(t, filepath.Join(dir, "dist"))

	// Nothing left to clean is still a success.
	code, stdout, stderr := runCleanCaptured(t, cfg)
	if code != 0 || stdout != "" || stderr != "nothing to clean\n" {
		t.Errorf("second RunClean = %d, stdout %q, stderr %q; want 0 and \"nothing to clean\"", code, stdout, stderr)
	}
}

func TestRunCleanRefusal(t *testing.T) {
	cfg, dir := cleanFixture(t, "{}")
	writeCleanFile(t, filepath.Join(dir, "dist", "app.jar"), "x")
	outside := t.TempDir()
	writeCleanFile(t, filepath.Join(outside, "test-build", "keep.txt"), "x")
	symlinkOrSkip(t, outside, filepath.Join(dir, ".cappu"))
	code, stdout, stderr := runCleanCaptured(t, cfg)
	if code != 1 || stdout != "" || !strings.Contains(stderr, "cappu: refusing to delete") {
		t.Errorf("RunClean = %d, stdout %q, stderr %q; want 1 and a refusal", code, stdout, stderr)
	}
	assertExists(t, filepath.Join(dir, "dist", "app.jar"))
}
