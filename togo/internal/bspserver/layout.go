package bspserver

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/nikeee/cappu/internal/cli"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lsp"
	"github.com/nikeee/cappu/internal/testing"
)

// onResources answers buildTarget/resources (nikeee/cappu#54): the
// resourcePaths for main, src/test/resources for test.
func (s *Server) onResources(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		var dirs []string
		switch s.targetName(id) {
		case "main":
			dirs = s.cfg.CompilerOptions.ResourcePaths
		case "test":
			dirs = []string{config.DefaultTestResourcePath}
		default:
			continue
		}
		resources := []string{}
		for _, d := range dirs {
			resources = append(resources, pathToURI(s.cfg.ResolvePath(d))+"/")
		}
		items = append(items, map[string]any{"target": id, "resources": resources})
	}
	return map[string]any{"items": items}, nil
}

// onOutputPaths answers buildTarget/outputPaths (nikeee/cappu#54), which an
// IDE leaves out of its index: for main .cappu, everything cappu derives or
// installs there (class dirs, generated sources, dependency jars, provisioned
// JDKs), and dist; for test its class dir. The generated sources root below
// .cappu stays a source root, like Maven's target/generated-sources.
func (s *Server) onOutputPaths(params json.RawMessage) (any, *lsp.ResponseError) {
	items := []map[string]any{}
	for _, id := range decode(params).Targets {
		var dirs []string
		switch s.targetName(id) {
		case "main":
			dirs = []string{s.cfg.ResolvePath(".cappu"), s.cfg.ResolvePath(config.DefaultOutputDir)}
		case "test":
			dirs = []string{testing.TestClassesDir(s.cfg)}
		default:
			continue
		}
		paths := []map[string]any{}
		for _, d := range dirs {
			// OutputPathItemKind 2 = directory
			paths = append(paths, map[string]any{"uri": pathToURI(d) + "/", "kind": 2})
		}
		items = append(items, map[string]any{"target": id, "outputPaths": paths})
	}
	return map[string]any{"items": items}, nil
}

// onInverseSources answers buildTarget/inverseSources (nikeee/cappu#54): the
// targets one of whose source roots (sourceRoots) holds the file.
func (s *Server) onInverseSources(params json.RawMessage) (any, *lsp.ResponseError) {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	_ = json.Unmarshal(params, &p)
	file := uriToPath(p.TextDocument.URI)
	names := []string{"main"}
	if s.hasTests() {
		names = append(names, "test")
	}
	targets := []targetID{}
	for _, name := range names {
		for _, root := range s.sourceRoots(name) {
			if rel, err := filepath.Rel(root.dir, file); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				targets = append(targets, s.id(name))
				break
			}
		}
	}
	return map[string]any{"targets": targets}, nil
}

// onCleanCache answers buildTarget/cleanCache (nikeee/cappu#54) with what
// `cappu clean` does, cli.CleanProject, whichever of the targets it names: the
// targets share that output (main's classes are on the test classpath, both
// class dirs sit in .cappu/test-build, the processors' output feeds main), so
// one cleaned alone would leave the other building against a half-deleted
// tree, and the project has one definition of its build output. It runs under
// buildMu, never beside a build. The message lists what was removed.
func (s *Server) onCleanCache(_ context.Context, params json.RawMessage) (any, *lsp.ResponseError) {
	own := false
	for _, id := range decode(params).Targets {
		own = own || s.targetName(id) != ""
	}
	if !own {
		return map[string]any{"cleaned": false, "message": "no cappu build target named"}, nil
	}
	removed, err := cli.CleanProject(s.cfg)
	var lines []string
	for _, dir := range removed {
		lines = append(lines, "removed "+dir)
	}
	if len(removed) > 0 {
		s.stateMu.Lock()
		s.mainWritten = nil // the classes the last compile wrote are gone
		s.stateMu.Unlock()
	}
	if err != nil {
		lines = append(lines, err.Error())
	}
	if len(lines) == 0 {
		lines = []string{"nothing to clean"}
	}
	return map[string]any{"cleaned": err == nil, "message": strings.Join(lines, "\n")}, nil
}

// uriToPath converts a file:// URI to a filesystem path ("" for another
// scheme).
func uriToPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	return filepath.FromSlash(u.Path)
}
