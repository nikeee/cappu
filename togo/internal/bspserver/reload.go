package bspserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lsp"
)

// BuildTargetEventKind values of buildTarget/didChange.
const (
	targetCreated = 1
	targetChanged = 2
	targetDeleted = 3
)

// onReload answers workspace/reload (nikeee/cappu#55): it reads cappu.json
// again and sends buildTarget/didChange for the targets a client now sees
// differently, before the answer; a deleted target's diagnostics are cleared
// (an empty reset per file it reported). It runs under buildMu like a build, so a
// reload sent while a compile, test or run is going waits for it to end: the
// build keeps the config it started with, and until then the other requests
// answer from that config too. A cappu.json that does not load fails the
// reload and keeps the config. Nothing watches the files: a client reloads
// when it wants the changes seen.
func (s *Server) onReload(context.Context, json.RawMessage) (any, *lsp.ResponseError) {
	cfg, err := s.reloadConfig()
	if err != nil {
		return nil, &lsp.ResponseError{Code: lsp.ErrRequestFailed, Message: err.Error()}
	}
	s.stateMu.Lock()
	s.cfg = cfg
	s.stateMu.Unlock()
	s.sourcesMu.Lock()
	s.noSources = nil // the package sources, or what they hold, may have changed
	s.sourcesMu.Unlock()
	views := s.targetViews()
	var changes []map[string]any
	for _, name := range []string{"main", "test"} {
		before, was := s.views[name]
		after, is := views[name]
		kind := 0
		switch {
		case is && !was:
			kind = targetCreated
		case was && !is:
			kind = targetDeleted
			s.publish(name, "", nil) // clears what the target reported
			delete(s.reported, name)
		case before != after:
			kind = targetChanged
		}
		if kind != 0 {
			changes = append(changes, map[string]any{"target": s.id(name), "kind": kind})
		}
	}
	s.views = views
	if len(changes) > 0 {
		_ = s.conn.Notify("buildTarget/didChange", map[string]any{"changes": changes})
	}
	return nil, nil
}

// reloadConfig reads the cappu.json the session loaded, else the one that may
// since have been created in the project directory (the defaults stay while
// there is none). The project directory, and with it the target ids, stays.
func (s *Server) reloadConfig() (*config.Config, error) {
	path := s.cfg.ConfigPath
	if path == "" {
		path = filepath.Join(s.cfg.BaseDir, config.DefaultConfigName)
		if _, err := os.Stat(path); err != nil {
			return s.cfg, nil
		}
	}
	return config.Load(path, s.cfg.BaseDir)
}

// targetViews renders, per existing target, what a client learns about it from
// the server as JSON: its workspace/buildTargets entry and its answers to the
// requests that describe it. The run environment's main classes count only as
// configured: the ones detected follow the last compile, not the project.
func (s *Server) targetViews() map[string]string {
	views := map[string]string{}
	for _, target := range s.buildTargets() {
		id := target["id"].(targetID)
		params, _ := json.Marshal(targetsParams{Targets: []targetID{id}})
		view := []any{target}
		for _, describe := range []lsp.RequestHandler{s.onSources, s.onResources, s.onOutputPaths, s.onJavacOptions, s.onDependencyModules, s.onJvmTestEnvironment} {
			result, _ := describe(params)
			view = append(view, result)
		}
		if s.targetName(id) == "main" {
			view = append(view, s.jvmEnvironment(id, runClassPath(s.cfg), s.cfg.RunOptions.JvmArgs, s.cfg.RunOptions.Env), s.cfg.CompilerOptions.MainClass)
		}
		text, _ := json.Marshal(view)
		views[s.targetName(id)] = string(text)
	}
	return views
}
