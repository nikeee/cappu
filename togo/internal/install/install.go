package install

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/copyfile"
	"github.com/nikeee/cappu/internal/lockfile"
	"github.com/nikeee/cappu/internal/packages"
	"github.com/nikeee/cappu/internal/sources"
)

// How many jars to download/verify at once. Bounded so a large tree does not
// open hundreds of sockets; the network, not the CPU, is the limit here. Port
// of src/install.ts DOWNLOAD_CONCURRENCY.
const downloadConcurrency = 6

// Options tunes a run. OnProgress is called per materialized package; OnResolve
// per package while resolving (no lockfile); both name the package by its
// display label (Coordinates.Label). UpdateLock forces a re-resolve and
// lockfile rewrite (used by `cappu add`).
type Options struct {
	UpdateLock bool
	OnProgress func(done, total int, current string)
	OnResolve  func(current string)
}

// Result is the print-free outcome of installDependencies; the CLI renders it.
type Result struct {
	Installed           []string
	InstalledByCategory Categories
	NoArtifact          []string
	Resolution          packages.Resolution
	TargetDir           string
	FromLock            bool
	LockStale           bool
	IntegrityFailures   []string
	FromStore           []string
}

// Categories splits the written jar paths by configuration.
type Categories struct {
	Compile         []string
	CompileOnly     []string
	RuntimeOnly     []string
	Processor       []string
	Test            []string
	TestRuntimeOnly []string
	TestProcessor   []string
}

// pending is a package queued for download (sha256/licenses known when locked).
type pending struct {
	coordinates packages.Coordinates
	source      packages.SourceName
	sha256      lockfile.Sha256 // empty when not locked
	hasSha      bool
	licenses    []packages.License
}

type outcome struct {
	locked     *lockfile.LockedPackage
	installed  string
	noArtifact string
	integrity  string
	fromStore  string
	err        error // transport/disk failure: fatal, like the TS build's throw
}

// CheckLocked reports whether cappu-lock.json is consistent with cappu.json for
// `cappu install --locked` (the CI guarantee, like `uv --locked` /
// `cargo --locked`). Checked before any download: a lock resolved from a
// different dependencies section is stale; declared dependencies with no lock at
// all are missing. Returns ok=true (reason "") when consistent. Port of
// checkLocked.
func CheckLocked(cfg *config.Config) (ok bool, reason string) {
	lock := lockfile.Read(cfg)
	if lock == nil {
		d := cfg.Dependencies
		if len(d.Platform) > 0 || len(d.API) > 0 || len(d.Implementation) > 0 ||
			len(d.CompileOnly) > 0 || len(d.RuntimeOnly) > 0 ||
			len(d.AnnotationProcessor) > 0 || len(d.TestImplementation) > 0 ||
			len(d.TestRuntimeOnly) > 0 || len(d.TestAnnotationProcessor) > 0 {
			return false, "no cappu-lock.json found; run `cappu install` to create it"
		}
		return true, ""
	}
	if !lock.Matches(cfg) {
		return false, "cappu.json and cappu-lock.json disagree; run `cappu install` to re-resolve"
	}
	return true, ""
}

// Dependencies resolves and downloads the cappu.json dependencies. An existing
// lock is installed exactly as written (every download verified against its
// locked hash); resolution runs only to bootstrap a missing lock, or when
// UpdateLock asks for a rewrite. Port of installDependencies.
func Dependencies(cfg *config.Config, srcs []packages.PackageSource, opts Options) (Result, error) {
	if srcs == nil {
		srcs = sources.Configured(cfg)
	}
	var lock *lockfile.Lockfile
	if !opts.UpdateLock {
		lock = lockfile.Read(cfg)
	}
	fromLock := lock != nil
	lockStale := lock != nil && !lock.Matches(cfg)

	var resolution packages.Resolution
	var toInstall, compileOnlyInstall, runtimeOnlyInstall, processorInstall, testInstall, testRuntimeOnlyInstall, testProcessorInstall []pending
	if lock != nil {
		toInstall = fromLocked(lock.Packages)
		compileOnlyInstall = fromLocked(lock.CompileOnlyPackages)
		runtimeOnlyInstall = fromLocked(lock.RuntimeOnlyPackages)
		processorInstall = fromLocked(lock.ProcessorPackages)
		testInstall = fromLocked(lock.TestPackages)
		testRuntimeOnlyInstall = fromLocked(lock.TestRuntimeOnlyPackages)
		testProcessorInstall = fromLocked(lock.TestProcessorPackages)
	} else {
		managed, err := sources.ManagedVersions(cfg, srcs)
		if err != nil {
			return Result{}, err
		}
		resolveOpts := packages.ResolveOptions{Managed: managed, OnResolve: func(c packages.Coordinates) {
			if opts.OnResolve != nil {
				opts.OnResolve(c.Label())
			}
		}}
		// api/implementation, compileOnly and runtimeOnly form ONE graph (like
		// Maven's compile/provided/runtime scopes): nearest wins across them,
		// then each package lands in the lib dir its scope says.
		main, err := packages.ResolveTransitive(sources.MainRoots(cfg), srcs, resolveOpts)
		if err != nil {
			return Result{}, err
		}
		classes, compileOnly, runtimeOnly := partitionScopes(main, sources.CompileRoots(cfg), sources.CompileOnlyRoots(cfg), sources.RuntimeOnlyRoots(cfg))
		processors, err := resolveIfAny(sources.ProcessorRoots(cfg), srcs, resolveOpts)
		if err != nil {
			return Result{}, err
		}
		// testImplementation and testRuntimeOnly are one graph the same way.
		tests, err := resolveIfAny(sources.TestGraphRoots(cfg), srcs, resolveOpts)
		if err != nil {
			return Result{}, err
		}
		testClasses, _, testRuntimeOnly := partitionScopes(tests, sources.TestRoots(cfg), nil, sources.TestRuntimeOnlyRoots(cfg))
		testProcessors, err := resolveIfAny(sources.TestProcessorRoots(cfg), srcs, resolveOpts)
		if err != nil {
			return Result{}, err
		}
		resolution = packages.Resolution{
			Packages:  concat(main.Packages, processors.Packages, tests.Packages, testProcessors.Packages),
			Conflicts: concat(main.Conflicts, processors.Conflicts, tests.Conflicts, testProcessors.Conflicts),
			Missing:   concat(main.Missing, processors.Missing, tests.Missing, testProcessors.Missing),
		}
		toInstall = fromResolved(classes)
		compileOnlyInstall = fromResolved(compileOnly)
		runtimeOnlyInstall = fromResolved(runtimeOnly)
		processorInstall = fromResolved(processors.Packages)
		testInstall = fromResolved(testClasses)
		testRuntimeOnlyInstall = fromResolved(testRuntimeOnly)
		testProcessorInstall = fromResolved(testProcessors.Packages)
	}

	targetDir := cfg.ResolvePath(config.DefaultClassPath)
	total := len(toInstall) + len(compileOnlyInstall) + len(runtimeOnlyInstall) + len(processorInstall) + len(testInstall) +
		len(testRuntimeOnlyInstall) + len(testProcessorInstall)

	result := Result{TargetDir: targetDir, FromLock: fromLock, LockStale: lockStale}
	progressed := 0
	// fetchOne runs concurrently (see materialize); the progress counter and the
	// OnProgress callback (a non-reentrant CLI progress bar) are the only shared
	// state, so serialize them.
	var progressMu sync.Mutex
	fetchOne := func(pkg pending, dir string) outcome {
		id := pkg.coordinates.Label()
		bytes, cached, found, ferr := artifactFrom(srcs, pkg.source, pkg.coordinates)
		progressMu.Lock()
		progressed++
		if opts.OnProgress != nil {
			opts.OnProgress(progressed, total, id)
		}
		progressMu.Unlock()
		if ferr != nil {
			return outcome{err: ferr}
		}
		if !found {
			return outcome{noArtifact: id}
		}
		digest := lockfile.Sha256Of(bytes)
		// A snapshot's bytes change by design: the lock records them but a
		// locked install takes whatever the source serves now.
		if pkg.hasSha && pkg.sha256 != digest && !pkg.coordinates.IsSnapshot() {
			// A locked install must produce the locked bytes: do not write, and
			// evict the bad copy from the store (store-first, so it would
			// otherwise re-fail every install).
			if stored, ok := StorePathFor(pkg.coordinates); ok {
				_ = os.Remove(stored)
				_ = os.Remove(stored + ".sha256")
			}
			return outcome{integrity: id}
		}
		file := filepath.Join(dir, pkg.coordinates.ArtifactJarName())
		// CoW-clone/hardlink from the store instead of writing a second copy
		// (nikeee/cappu#35); fall back to the in-hand bytes when the store entry
		// is missing (read-only or full store).
		stored, storeOK := StorePathFor(pkg.coordinates)
		if _, err := os.Stat(stored); storeOK && err == nil {
			if err := copyfile.Materialize(stored, file); err != nil {
				return outcome{err: err}
			}
		} else if err := os.WriteFile(file, bytes, 0o644); err != nil {
			return outcome{err: err}
		}
		locked := lockfile.NewLockedPackage(pkg.coordinates, string(pkg.source), digest, pkg.licenses)
		o := outcome{locked: &locked, installed: file}
		if cached {
			o.fromStore = id
		}
		return o
	}

	materialize := func(set []pending, dir string) ([]outcome, error) {
		if len(set) == 0 {
			return nil, nil
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		// Each package is independent, so the set is fetched with bounded
		// concurrency; results are written by index to keep input order
		// (the lock and result lists stay deterministic). A transport or disk
		// failure is fatal for the whole install, like the TS build's throw.
		outcomes := make([]outcome, len(set))
		var g errgroup.Group
		g.SetLimit(downloadConcurrency)
		for i, pkg := range set {
			g.Go(func() error {
				outcomes[i] = fetchOne(pkg, dir)
				return nil
			})
		}
		_ = g.Wait()
		for _, o := range outcomes {
			if o.err != nil {
				return nil, o.err
			}
		}
		return outcomes, nil
	}

	mainOut, err := materialize(toInstall, targetDir)
	if err != nil {
		return Result{}, err
	}
	compileOnlyOut, err := materialize(compileOnlyInstall, cfg.ResolvePath(config.DefaultCompileOnlyPath))
	if err != nil {
		return Result{}, err
	}
	runtimeOnlyOut, err := materialize(runtimeOnlyInstall, cfg.ResolvePath(config.DefaultRuntimeOnlyPath))
	if err != nil {
		return Result{}, err
	}
	procOut, err := materialize(processorInstall, cfg.ResolvePath(config.DefaultProcessorPath))
	if err != nil {
		return Result{}, err
	}
	testOut, err := materialize(testInstall, cfg.ResolvePath(config.DefaultTestClassPath))
	if err != nil {
		return Result{}, err
	}
	testRuntimeOnlyOut, err := materialize(testRuntimeOnlyInstall, cfg.ResolvePath(config.DefaultTestRuntimeOnlyPath))
	if err != nil {
		return Result{}, err
	}
	testProcOut, err := materialize(testProcessorInstall, cfg.ResolvePath(config.DefaultTestProcessorPath))
	if err != nil {
		return Result{}, err
	}

	mainLocked := result.assemble(mainOut, &result.InstalledByCategory.Compile)
	compileOnlyLocked := result.assemble(compileOnlyOut, &result.InstalledByCategory.CompileOnly)
	runtimeOnlyLocked := result.assemble(runtimeOnlyOut, &result.InstalledByCategory.RuntimeOnly)
	procLocked := result.assemble(procOut, &result.InstalledByCategory.Processor)
	testLocked := result.assemble(testOut, &result.InstalledByCategory.Test)
	testRuntimeOnlyLocked := result.assemble(testRuntimeOnlyOut, &result.InstalledByCategory.TestRuntimeOnly)
	testProcLocked := result.assemble(testProcOut, &result.InstalledByCategory.TestProcessor)

	// Sort each set by coordinate so the lock is deterministic regardless of
	// install/download order, keeping diffs minimal across runs.
	for _, set := range [][]lockfile.LockedPackage{mainLocked, compileOnlyLocked, runtimeOnlyLocked, procLocked, testLocked, testRuntimeOnlyLocked, testProcLocked} {
		sortLocked(set)
	}

	// The lock pins what was VERIFIABLY materialized: written only when the
	// whole set arrived and resolution was complete.
	if !fromLock && cfg.FromFile && len(resolution.Missing) == 0 && len(result.NoArtifact) == 0 {
		if mainLocked == nil {
			// "packages": null reads back as no lock (lockfile.Read), which a
			// project with test dependencies only would otherwise write.
			mainLocked = []lockfile.LockedPackage{}
		}
		newLock := &lockfile.Lockfile{
			Version:                 2,
			Roots:                   cfg.Dependencies,
			PlatformOrder:           cfg.Dependencies.PlatformKeys(),
			Packages:                mainLocked,
			CompileOnlyPackages:     compileOnlyLocked,
			RuntimeOnlyPackages:     runtimeOnlyLocked,
			ProcessorPackages:       procLocked,
			TestPackages:            testLocked,
			TestRuntimeOnlyPackages: testRuntimeOnlyLocked,
			TestProcessorPackages:   testProcLocked,
		}
		if err := lockfile.Write(cfg, newLock); err != nil {
			return Result{}, err
		}
	}
	result.Resolution = resolution
	return result, nil
}

// sortLocked orders a locked set by coordinate string so the lockfile is
// deterministic regardless of download order.
func sortLocked(pkgs []lockfile.LockedPackage) {
	slices.SortFunc(pkgs, func(a, b lockfile.LockedPackage) int {
		return cmp.Compare(a.Coords().Label(), b.Coords().Label())
	})
}

// assemble collects outcomes into the result lists and returns the locked set
// for one group, appending its installed paths to groupInstalled.
func (r *Result) assemble(outcomes []outcome, groupInstalled *[]string) []lockfile.LockedPackage {
	var locked []lockfile.LockedPackage
	for _, o := range outcomes {
		switch {
		case o.noArtifact != "":
			r.NoArtifact = append(r.NoArtifact, o.noArtifact)
		case o.integrity != "":
			r.IntegrityFailures = append(r.IntegrityFailures, o.integrity)
		}
		if o.fromStore != "" {
			r.FromStore = append(r.FromStore, o.fromStore)
		}
		if o.installed != "" {
			r.Installed = append(r.Installed, o.installed)
			*groupInstalled = append(*groupInstalled, o.installed)
		}
		if o.locked != nil {
			locked = append(locked, *o.locked)
		}
	}
	return locked
}

// artifactFrom returns a package's jar bytes: the store first (no network),
// then the sources (the one that resolved it first). cached reports a store
// hit. A transport error aborts immediately (the TS build's getArtifact throw
// propagates) instead of being misreported as "source provided no jar".
func artifactFrom(srcs []packages.PackageSource, preferred packages.SourceName, c packages.Coordinates) (bytes []byte, cached bool, found bool, err error) {
	storePath, storeOK := StorePathFor(c)
	// A SNAPSHOT is mutable by definition (a local `mvn install` rewrites it):
	// never serve or keep it from the store, always go to the source.
	if c.IsSnapshot() {
		storeOK = false
	}
	if storeOK {
		if data, rerr := os.ReadFile(storePath); rerr == nil {
			return data, true, true, nil
		}
	}
	ordered := orderPreferred(srcs, preferred)
	for _, source := range ordered {
		data, gerr := source.GetArtifact(c)
		if gerr != nil {
			return nil, false, false, gerr
		}
		if data != nil {
			if storeOK {
				if err := os.MkdirAll(filepath.Dir(storePath), 0o755); err == nil {
					_ = os.WriteFile(storePath, data, 0o644) // a read-only store never fails the install
					// A sidecar SHA-256 of the cached jar, so a future
					// `cappu cache verify` can check the store on disk.
					_ = os.WriteFile(storePath+".sha256", []byte(lockfile.Sha256Of(data)), 0o644)
				}
			}
			return data, false, true, nil
		}
	}
	return nil, false, false, nil
}

// SourcesJar returns the store path of the -sources.jar of c, fetching it from
// srcs (preferred first) when the store does not hold it yet. It is ("", nil)
// when no source has one or the store cannot keep it (unsafe coordinates, a
// SNAPSHOT, a read-only store): a missing sources jar is no error. The error
// is a source's transport failure, or ctx's once it ends: the fetch takes no
// context, so it is left to finish in the background and its result dropped.
// The jar is written under a temporary name and renamed, so a file at the
// store path is always complete. For the build server's
// buildTarget/dependencySources.
func SourcesJar(ctx context.Context, srcs []packages.PackageSource, preferred packages.SourceName, c packages.Coordinates) (string, error) {
	sources := c.GAV().WithClassifier("sources")
	path, ok := StorePathFor(sources)
	if !ok || sources.IsSnapshot() {
		return "", nil
	}
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	for _, source := range orderPreferred(srcs, preferred) {
		type fetched struct {
			data []byte
			err  error
		}
		done := make(chan fetched, 1)
		go func() {
			data, err := source.GetArtifact(sources)
			done <- fetched{data, err}
		}()
		var f fetched
		select {
		case f = <-done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if f.err != nil {
			return "", f.err
		}
		if f.data == nil {
			continue
		}
		if WriteStoreFile(path, f.data) != nil {
			return "", nil // the store cannot keep it
		}
		_ = WriteStoreFile(path+".sha256", []byte(lockfile.Sha256Of(f.data)))
		return path, nil
	}
	return "", nil
}

// WriteStoreFile writes data to path through a temporary file in the same
// directory and a rename, so path never holds a partial file. A failed rename
// onto a file that is there succeeds: on Windows it fails while a JVM has the
// file open, which another write of it renamed into place, whole.
func WriteStoreFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644)
	}
	if err == nil {
		if err = renameFile(tmp.Name(), path); err != nil {
			if info, serr := os.Stat(path); serr == nil && info.Mode().IsRegular() {
				err = nil
			}
		}
	}
	_ = os.Remove(tmp.Name()) // gone after a rename
	return err
}

// renameFile is os.Rename; a test stands in a rename that fails.
var renameFile = os.Rename

func orderPreferred(srcs []packages.PackageSource, preferred packages.SourceName) []packages.PackageSource {
	ordered := make([]packages.PackageSource, 0, len(srcs))
	for _, s := range srcs {
		if s.Name() == preferred {
			ordered = append(ordered, s)
		}
	}
	for _, s := range srcs {
		if s.Name() != preferred {
			ordered = append(ordered, s)
		}
	}
	return ordered
}

func resolveIfAny(roots []packages.DependencyDeclaration, srcs []packages.PackageSource, opts packages.ResolveOptions) (packages.Resolution, error) {
	if len(roots) == 0 {
		return packages.Resolution{}, nil
	}
	return packages.ResolveTransitive(roots, srcs, opts)
}

// partitionScopes splits one resolved graph into what goes to lib/classes,
// lib/compile-only and lib/runtime-only, Maven style: a package declared as a
// compileOnly or runtimeOnly root keeps that scope even when the compile graph
// reaches it too (the nearest declaration decides), and everything reachable
// from the compile roots without passing through such a root is a compile
// package. The rest is compile-only and/or runtime-only by which roots reach
// it; a package both reach (and the compile graph does not) goes to both dirs.
func partitionScopes(res packages.Resolution, compileRoots, compileOnlyRoots, runtimeOnlyRoots []packages.DependencyDeclaration) (classes, compileOnly, runtimeOnly []packages.ResolvedPackage) {
	keysOf := func(roots []packages.DependencyDeclaration) []packages.PackageKey {
		keys := make([]packages.PackageKey, 0, len(roots))
		for _, r := range roots {
			keys = append(keys, r.Key())
		}
		return keys
	}
	children := map[packages.PackageKey][]packages.PackageKey{}
	for _, p := range res.Packages {
		for _, parent := range append([]packages.Coordinates{p.RequestedBy}, p.AlsoRequestedBy...) {
			if parent != (packages.Coordinates{}) {
				children[parent.Key()] = append(children[parent.Key()], p.Coordinates.Key())
			}
		}
	}
	reach := func(from []packages.PackageKey, stop map[packages.PackageKey]bool) map[packages.PackageKey]bool {
		seen := map[packages.PackageKey]bool{}
		queue := slices.Clone(from)
		for len(queue) > 0 {
			key := queue[0]
			queue = queue[1:]
			if seen[key] || stop[key] {
				continue
			}
			seen[key] = true
			queue = append(queue, children[key]...)
		}
		return seen
	}
	scopedRoots := map[packages.PackageKey]bool{}
	compileKeys := map[packages.PackageKey]bool{}
	for _, k := range keysOf(compileRoots) {
		compileKeys[k] = true
	}
	for _, k := range concat(keysOf(compileOnlyRoots), keysOf(runtimeOnlyRoots)) {
		if !compileKeys[k] { // declared under a compile configuration too: that wins
			scopedRoots[k] = true
		}
	}
	inClasses := reach(keysOf(compileRoots), scopedRoots)
	inCompileOnly := reach(keysOf(compileOnlyRoots), nil)
	inRuntimeOnly := reach(keysOf(runtimeOnlyRoots), nil)
	for _, p := range res.Packages {
		key := p.Coordinates.Key()
		switch {
		case inClasses[key]:
			classes = append(classes, p)
		default:
			if inCompileOnly[key] {
				compileOnly = append(compileOnly, p)
			}
			if inRuntimeOnly[key] {
				runtimeOnly = append(runtimeOnly, p)
			}
		}
	}
	return classes, compileOnly, runtimeOnly
}

func fromResolved(pkgs []packages.ResolvedPackage) []pending {
	out := make([]pending, 0, len(pkgs))
	for _, p := range pkgs {
		if p.Coordinates.PomOnly() {
			continue // nothing to download or lock; its dependencies are in pkgs
		}
		out = append(out, pending{coordinates: p.Coordinates, source: p.Source, licenses: p.Metadata.Licenses})
	}
	return out
}

func fromLocked(pkgs []lockfile.LockedPackage) []pending {
	out := make([]pending, 0, len(pkgs))
	for _, p := range pkgs {
		out = append(out, pending{coordinates: p.Coords(), source: packages.SourceName(p.Source), sha256: p.Sha256, hasSha: true, licenses: p.Licenses})
	}
	return out
}

func concat[T any](slices ...[]T) []T {
	var out []T
	for _, s := range slices {
		out = append(out, s...)
	}
	return out
}
