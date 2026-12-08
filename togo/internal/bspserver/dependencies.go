package bspserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/install"
	"github.com/nikeee/cappu/internal/lockfile"
	"github.com/nikeee/cappu/internal/lsp"
	"github.com/nikeee/cappu/internal/packages"
	"github.com/nikeee/cappu/internal/sources"
)

// errRequestCancelled is JSON-RPC's (LSP's) RequestCancelled error code.
const errRequestCancelled = -32800

// dependency is a locked package on a target's classpath: the Maven scope of
// its cappu configuration, the source that resolved it and the jar `cappu
// install` put into .cappu/lib.
type dependency struct {
	coords packages.Coordinates
	source packages.SourceName
	scope  string
	jar    string
}

// dependencies are the packages cappu-lock.json puts on a target's classpath,
// in configuration order: for main the dependencies (scope compile),
// compileOnly (provided) and runtimeOnly (runtime) ones, for test those, the
// testImplementation ones (test) and the testRuntimeOnly ones (runtime: the
// tests do not compile against them, which is what the scope tells an IDE
// inside the test target). Processors are on neither classpath. None without
// a lockfile: the lock is what `cappu install` installed.
func dependencies(cfg *config.Config, name string) []dependency {
	lock := lockfile.Read(cfg)
	if lock == nil || name == "" {
		return nil
	}
	type configuration struct {
		dir, scope string
		packages   []lockfile.LockedPackage
	}
	configurations := []configuration{
		{config.DefaultClassPath, "compile", lock.Packages},
		{config.DefaultCompileOnlyPath, "provided", lock.CompileOnlyPackages},
		{config.DefaultRuntimeOnlyPath, "runtime", lock.RuntimeOnlyPackages},
	}
	if name == "test" {
		configurations = append(configurations,
			configuration{config.DefaultTestClassPath, "test", lock.TestPackages},
			configuration{config.DefaultTestRuntimeOnlyPath, "runtime", lock.TestRuntimeOnlyPackages})
	}
	var deps []dependency
	for _, conf := range configurations {
		for _, pkg := range conf.packages {
			c := pkg.Coords()
			if c.PomOnly() {
				continue // no jar
			}
			deps = append(deps, dependency{c, packages.SourceName(pkg.Source), conf.scope, filepath.Join(cfg.ResolvePath(conf.dir), c.ArtifactJarName())})
		}
	}
	return deps
}

// onDependencyModules answers buildTarget/dependencyModules (nikeee/cappu#54):
// each dependency as a "maven" module whose artifact is the installed jar.
func (s *Server) onDependencyModules(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		name := s.targetName(id)
		if name == "" {
			continue
		}
		modules := []map[string]any{}
		for _, d := range dependencies(s.cfg, name) {
			artifact := map[string]any{"uri": pathToURI(d.jar)}
			if d.coords.Classifier != "" {
				artifact["classifier"] = string(d.coords.Classifier)
			}
			modules = append(modules, map[string]any{
				"name":     string(d.coords.Key()),
				"version":  string(d.coords.Version),
				"dataKind": "maven",
				"data": map[string]any{
					"organization": string(d.coords.GroupID),
					"name":         string(d.coords.ArtifactID),
					"version":      string(d.coords.Version),
					"scope":        d.scope,
					"artifacts":    []map[string]any{artifact},
				},
			})
		}
		items = append(items, map[string]any{"target": id, "modules": modules})
	}
	return map[string]any{"items": items}, nil
}

// onDependencySources answers buildTarget/dependencySources (nikeee/cappu#54)
// with the -sources.jar of each dependency, which install.SourcesJar takes
// from the package store or fetches into it from the package sources (the
// one that resolved the package first). This request is the only one that
// fetches, and only because the client asked: a package without a sources
// jar is left out, and asked for once per session (noSources, until a
// reload). After a source's transport error the request asks no source again
// and takes the rest from the store only, logging the error. It runs off the
// read loop, as fetching takes time, and outside the locks: it reads the
// config it started with (a reload swaps the pointer, it never changes a
// loaded config). A cancel answers at once, even during a fetch.
func (s *Server) onDependencySources(ctx context.Context, params json.RawMessage) (any, *lsp.ResponseError) {
	type target struct {
		id   targetID
		deps []dependency
	}
	var targets []target
	s.stateMu.RLock()
	cfg := s.cfg
	for _, id := range decode(params).Targets {
		if name := s.targetName(id); name != "" {
			targets = append(targets, target{id, dependencies(cfg, name)})
		}
	}
	s.stateMu.RUnlock()
	srcs := sources.Configured(cfg)
	items := []map[string]any{}
	for _, t := range targets {
		jars := []string{}
		for _, d := range t.deps {
			s.sourcesMu.Lock()
			missing := s.noSources[d.coords]
			s.sourcesMu.Unlock()
			if missing {
				continue
			}
			jar, err := install.SourcesJar(ctx, srcs, d.source, d.coords)
			if ctx.Err() != nil {
				return nil, &lsp.ResponseError{Code: errRequestCancelled, Message: "request cancelled"}
			}
			switch {
			case err != nil:
				s.log("", 2, "dependency sources of "+d.coords.Label()+": "+err.Error()+"; the others only from the package store")
				srcs = nil
			case jar == "" && srcs != nil:
				s.sourcesMu.Lock()
				if s.noSources == nil {
					s.noSources = map[packages.Coordinates]bool{}
				}
				s.noSources[d.coords] = true
				s.sourcesMu.Unlock()
			case jar != "" && !slices.Contains(jars, pathToURI(jar)):
				jars = append(jars, pathToURI(jar))
			}
		}
		items = append(items, map[string]any{"target": t.id, "sources": jars})
	}
	return map[string]any{"items": items}, nil
}
