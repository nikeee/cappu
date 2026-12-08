package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/jdks"
	"github.com/nikeee/cappu/internal/lockfile"
	"github.com/nikeee/cappu/internal/processors"
	"github.com/nikeee/cappu/internal/testing"
)

// debugBuildDir is the tree `cappu dap` compiles the debuggee into (its
// classes dir is dapserver.DebugClassesDir). Spelled out rather than imported:
// dapserver imports cli (for cli.SelectMainClass).
// TestCleanTargetsCoverCappuPathsInSources keeps the two in step.
const debugBuildDir = ".cappu/debug-build"

// RunClean handles `cappu clean`: delete the project's build output
// (CleanTargets) and list what was removed.
func RunClean(cfg *config.Config) int {
	removed, err := CleanProject(cfg)
	for _, dir := range removed {
		fmt.Fprintf(os.Stdout, "removed %s\n", dir)
	}
	if err != nil {
		// errors.Join puts one failed target per line.
		for _, line := range strings.Split(err.Error(), "\n") {
			fmt.Fprintf(os.Stderr, "cappu: %s\n", line)
			emitAnnotation("error", line, AnnotationLocation{})
		}
		return 1
	}
	if len(removed) == 0 {
		fmt.Fprintln(os.Stderr, "nothing to clean")
	}
	return 0
}

// CleanTargets are the project's derived build trees, as absolute paths that
// may not exist: the output directory and the build trees under .cappu/ (the
// test, run and debug class dirs, the annotation-processor output and any
// staging dir of it an interrupted build left behind). Installed dependencies
// (.cappu/lib), provisioned JDKs (.cappu/jdks), the lockfile and everything
// else are not on it. `cappu clean` deletes exactly this list, and so should
// the build server's buildTarget/cleanCache: call CleanProject.
func CleanTargets(cfg *config.Config) []string {
	cfg = withAbsBaseDir(cfg)
	generated := processors.GeneratedRoot(cfg)
	targets := []string{
		cfg.ResolvePath(config.DefaultOutputDir),
		filepath.Dir(testing.MainClassesDir(cfg)),    // .cappu/test-build
		filepath.Dir(cfg.ResolvePath(runClassesDir)), // .cappu/run-build
		cfg.ResolvePath(debugBuildDir),
		generated,
	}
	// RunAnnotationProcessing stages the next generation in a sibling
	// <generated>.next-* dir and only removes it itself if the process survives.
	parent, prefix := filepath.Dir(generated), filepath.Base(generated)+".next-"
	if entries, err := os.ReadDir(parent); err == nil {
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
				targets = append(targets, filepath.Join(parent, e.Name()))
			}
		}
	}
	return targets
}

// CleanProject deletes CleanTargets(cfg) and returns the targets that existed
// and were removed. It prints nothing, so the build server can call it too.
// Without a cappu.json there is no project, and the defaults would make the
// working directory one, so it refuses instead.
func CleanProject(cfg *config.Config) ([]string, error) {
	if !cfg.FromFile {
		return nil, errors.New("no cappu.json found - run `cappu init` first")
	}
	return removeCleanTargets(cfg, CleanTargets(cfg))
}

// withAbsBaseDir is cfg with an absolute BaseDir, so that no path is resolved
// twice against a relative one.
func withAbsBaseDir(cfg *config.Config) *config.Config {
	abs, err := filepath.Abs(cfg.BaseDir)
	if err != nil || abs == cfg.BaseDir {
		return cfg
	}
	c := *cfg
	c.BaseDir = abs
	return &c
}

// removeCleanTargets checks every target before it deletes any: one that is
// the project directory, lies outside it, is or is reached through a link, or
// would take the project's inputs or installed state with it refuses the whole
// clean. A target that fails to delete does not stop the others. The deletes
// go through an os.Root of the project, so a link swapped in after the checks
// still cannot lead them outside.
func removeCleanTargets(cfg *config.Config, targets []string) ([]string, error) {
	cfg = withAbsBaseDir(cfg)
	project := cfg.BaseDir
	protected := cleanProtected(cfg)
	var existing []string
	for _, target := range targets {
		// Abs also cleans: the string checked is the string removed.
		abs, err := filepath.Abs(cfg.ResolvePath(target))
		if err != nil {
			return nil, err
		}
		exists, err := checkCleanTarget(project, protected, abs)
		if err != nil {
			return nil, err
		}
		if exists {
			existing = append(existing, abs)
		}
	}
	if len(existing) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	var removed []string
	var errs []error
	for _, target := range existing {
		rel, err := filepath.Rel(project, target)
		if err == nil {
			err = root.RemoveAll(rel)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("deleting %s: %w", target, err))
			continue
		}
		removed = append(removed, target)
	}
	return removed, errors.Join(errs...)
}

// protectedPath is a path no clean target may be or contain.
type protectedPath struct {
	path, what string
	// resolved is where path really is, "" when it cannot be resolved.
	resolved string
}

// cleanProtected are the project's inputs and installed state (cfg has an
// absolute BaseDir), each resolved once from the path cappu reads it at
// (cfg.ResolvePath).
func cleanProtected(cfg *config.Config) []protectedPath {
	var paths []protectedPath
	add := func(what string, entries ...string) {
		for _, p := range entries {
			abs := cfg.ResolvePath(filepath.FromSlash(p))
			resolved, err := resolveLinks(abs)
			if err != nil {
				resolved = ""
			}
			paths = append(paths, protectedPath{filepath.Clean(abs), what, resolved})
		}
	}
	if cfg.ConfigPath != "" {
		// Relative to the working directory, not to BaseDir.
		if abs, err := filepath.Abs(cfg.ConfigPath); err == nil {
			add("cappu.json", abs)
		}
	}
	add("cappu-lock.json", lockfile.Path(cfg))
	add("provisioned JDKs", jdks.ProjectDir(cfg, "")) // no spec: the dir of every spec
	add("sourcePaths", cfg.CompilerOptions.SourcePaths...)
	add("resourcePaths", cfg.CompilerOptions.ResourcePaths...)
	add("test sources", config.DefaultTestSourcePath)
	add("test resources", config.DefaultTestResourcePath)
	add("classPath", cfg.CompilerOptions.ClassPath...)
	add("installed dependencies", config.DefaultCompileOnlyPath, config.DefaultRuntimeOnlyPath,
		config.DefaultTestClassPath, config.DefaultProcessorPath,
		config.DefaultTestRuntimeOnlyPath, config.DefaultTestProcessorPath)
	for _, s := range cfg.PackageSources {
		if s.IsLocal() {
			add("packageSources", s.LocalDir(cfg))
		}
	}
	return paths
}

// checkCleanTarget reports whether target exists, and refuses one that
// os.RemoveAll could not delete safely. RemoveAll follows a link anywhere in
// the parent path, so target must lie lexically inside the project with
// nothing but plain directories in between. A link at target would only be
// unlinked, but it is the user's, not build output, so it is refused too.
// Links are judged with Lstat (isLink) rather than filepath.EvalSymlinks,
// which since Go 1.23 no longer resolves Windows junctions.
func checkCleanTarget(project string, protected []protectedPath, target string) (bool, error) {
	if same, below := relation(project, target); same {
		return false, fmt.Errorf("refusing to delete %s: it is the project directory", target)
	} else if !below {
		return false, fmt.Errorf("refusing to delete %s: it is outside the project directory %s", target, project)
	}
	link, missing, err := linkBetween(project, target)
	if err != nil {
		return false, fmt.Errorf("checking %s: %w", target, err)
	}
	if missing {
		return false, nil // nothing to delete, so nothing to refuse
	}
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil // ENOTDIR: a link in between leads to a file
	}
	if err != nil {
		return false, fmt.Errorf("checking %s: %w", target, err)
	}
	if link != "" {
		return false, fmt.Errorf("refusing to delete %s: %s is a link, which may lead outside the project directory", target, link)
	}
	if isLink(info.Mode()) {
		return false, fmt.Errorf("refusing to delete %s: it is a link; remove it or what it points to yourself", target)
	}
	for _, p := range protected {
		if protects(p, target, info) {
			return false, fmt.Errorf("refusing to delete %s: it would take %s (%s) with it", target, p.path, p.what)
		}
	}
	return true, nil
}

// protects reports whether deleting target (a directory or file that is no
// link, with Lstat info) would delete the protected path p: p is target or
// lies below it, by name or - through a link into target or a
// case-insensitive alias - by file identity.
func protects(p protectedPath, target string, info fs.FileInfo) bool {
	if same, below := relation(target, p.path); same || below {
		return true
	}
	if p.resolved == "" {
		return false // missing: nothing to lose; unresolvable: the name check above stands
	}
	for dir := p.resolved; ; dir = filepath.Dir(dir) {
		if st, err := os.Stat(dir); err == nil && os.SameFile(st, info) {
			return true
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

// linkBetween returns the first directory between project and target's parent
// that is a link, or "" when there is none. missing reports a component that
// does not exist or is no directory: target cannot exist then.
func linkBetween(project, target string) (link string, missing bool, err error) {
	rel, err := filepath.Rel(project, filepath.Dir(target))
	if err != nil || rel == "." {
		return "", false, err
	}
	dir := project
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return "", true, nil
		}
		if err != nil {
			return "", false, err
		}
		if isLink(info.Mode()) {
			return dir, false, nil
		}
		if !info.IsDir() {
			return "", true, nil
		}
	}
	return "", false, nil
}

// isLink reports a symlink or another kind of link. On Windows, Lstat reports
// a junction (any name-surrogate reparse point) as ModeIrregular without
// ModeDir, while reparse directories that are no links (cloud placeholders)
// keep ModeDir. A reparse file that is no link (a WOF-compressed file) is
// ModeIrregular too: it counts as a link here, which only ever refuses more.
func isLink(mode fs.FileMode) bool {
	return mode&fs.ModeSymlink != 0 || mode&fs.ModeIrregular != 0 && !mode.IsDir()
}

// resolveLinks is filepath.EvalSymlinks that also follows junctions, for an
// absolute p. It walks one component at a time with one link budget
// for the whole walk: ".." steps back from the resolved path, as the OS does,
// and a link's target is spliced in front of the components still to walk.
func resolveLinks(p string) (string, error) {
	sep := string(filepath.Separator)
	vol := filepath.VolumeName(p)
	dest := vol + sep
	todo := strings.Split(p[len(vol):], sep)
	links := 0
	for len(todo) > 0 {
		part := todo[0]
		todo = todo[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			dest = filepath.Dir(dest)
			continue
		}
		next := filepath.Join(dest, part)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		var target string
		if isLink(info.Mode()) {
			target, err = os.Readlink(next)
			if err != nil && info.Mode()&fs.ModeSymlink != 0 {
				return "", err
			}
		}
		if target == "" {
			// No link, or a reparse point Readlink cannot follow (a
			// WOF-compressed file): a plain entry.
			if !info.IsDir() && len(todo) > 0 {
				return "", syscall.ENOTDIR
			}
			dest = next
			continue
		}
		links++
		if links > 255 {
			return "", fmt.Errorf("%s: too many links", p)
		}
		target = filepath.FromSlash(target)
		if v := filepath.VolumeName(target); v != "" || strings.HasPrefix(target, sep) {
			if v == "" {
				v = filepath.VolumeName(dest) // \x on Windows: the current volume
			}
			dest = v + sep
			target = target[len(filepath.VolumeName(target)):]
		}
		// A relative target continues from dest, the link's directory.
		todo = append(strings.Split(target, sep), todo...)
	}
	return dest, nil
}

// relation reports whether p is dir itself or lies strictly inside it.
func relation(dir, p string) (same, below bool) {
	rel, err := filepath.Rel(dir, p)
	if err != nil || filepath.IsAbs(rel) {
		return false, false
	}
	if rel == "." {
		return true, false
	}
	return false, rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
