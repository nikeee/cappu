package mcp

// MCP server over stdio. Exposes the Java semantic engine to agents as tools.
// Mirrors the LSP server (internal/lspserver) but speaks the Model Context
// Protocol: newline-delimited JSON-RPC 2.0. Tool logic lives in tools.go,
// files.go and project.go (pure, tested); this module owns config-aware workspace loading,
// disk freshness and transport. Port of src/services/mcpServer.ts.
//
// Tool calls run concurrently, each on its own goroutine. Everything that
// touches the programs runs under Server.mu, one call at a time (the compiler
// front end is not goroutine-safe, see GO-PATTERNS.md); the project tools,
// which wait on the network, run outside it, so a slow `audit` holds up
// neither the language tools nor each other.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/format"
	buildmeta "github.com/nikeee/cappu/internal/meta"
	"github.com/nikeee/cappu/internal/processors"
	"github.com/nikeee/cappu/internal/services"
	jtest "github.com/nikeee/cappu/internal/testing"
)

// instructions are surfaced to the host in the initialize response.
const instructions = `cappu server read-only. Look at Java code, dependency tree, and the source of
a dependency class or jar (decompile). Never write file, never compile, never run code.

Need write disk or run JVM? Use cappu CLI in shell:
  - Build (.class / jar / fat-jar in ./dist):  cappu compile
  - Run JUnit test:                            cappu test
  - Rewrite files formatted:                   cappu format --write
rename_symbol give you edits, format give you text. You apply them. Server not write them.

Config file = cappu.json. Want schema? Run: cappu config-schema
All commands: cappu help`

// supportedProtocolVersions are the protocol revisions the server speaks,
// oldest first. A client that asks for one of them gets it back; any other
// request gets the newest, as the lifecycle spec asks (the TS SDK negotiates
// the same way), and a client that cannot speak that one disconnects.
var supportedProtocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

// structuredOutputVersion is the protocol version that brought outputSchema
// and structuredContent; clients on an older one get the text block alone.
const structuredOutputVersion = "2025-06-18"

// progressInterval is how often a running tool call reports progress to a
// client that passed a progressToken. A variable so tests need not wait.
var progressInterval = time.Second

// Server is the MCP stdio server.
type Server struct {
	// mu guards the fields down to registry and every use of the compiler
	// front end: a tool call holds it from its refresh to its result, unless
	// it is a project tool, which lets go before it turns to the network.
	mu sync.Mutex
	// program is what the tools answer from. With test sources it holds them
	// and the test classpath next to the main sources; mainProgram is then the
	// same without both, for what a main source itself may resolve (see
	// Tools.main), and nil otherwise.
	program     *compiler.Program
	mainProgram *compiler.Program
	checker     *compiler.Checker
	tools       *Tools
	// project is nil without a cappu.json: the project tools are then not
	// listed (see visible). projectDeps is what it is built with (tests inject
	// sources).
	project     *ProjectTools
	projectDeps ProjectToolDeps
	config      *config.Config

	mtimes map[string]int64
	// cpFingerprint/configMtime detect classpath and cappu.json changes
	// between tool calls (see refresh).
	cpFingerprint map[string]int64
	configMtime   int64
	// discoverError is the last failure to load a cappu.json that appeared
	// after start, so it is logged once and not on every call.
	discoverError string

	registry []toolDef

	w   io.Writer
	wmu sync.Mutex
	// structured is set once the client negotiated structuredOutputVersion.
	structured atomic.Bool
	// calls are the tool calls in flight, by request id, with what cancels
	// each (notifications/cancelled); pending lets Run wait for them at EOF.
	callsMu sync.Mutex
	calls   map[string]context.CancelFunc
	pending sync.WaitGroup
}

type toolDef struct {
	name        string
	description string
	inputSchema map[string]any
	// usesProgram requires a workspace refresh before the call.
	usesProgram bool
	handler     func(args json.RawMessage) (any, error)
	// project is set instead of handler by a project tool. It gets the
	// ProjectTools of the moment the call started and runs outside Server.mu.
	project func(p *ProjectTools, args json.RawMessage) (any, error)
}

// NewServer builds the MCP server from the project config (may be nil).
func NewServer(cfg *config.Config) *Server {
	s := &Server{calls: map[string]context.CancelFunc{}}
	s.rebuild(cfg)
	s.registerTools()
	return s
}

// rebuild replaces the whole semantic state from cfg. A classpath or config
// change cannot be patched incrementally (LoadClassPath never removes stubs
// for classes that disappeared), so program, checker and tools are rebuilt
// from scratch exactly like at startup. Tool handlers read s.tools at call
// time and are handed s.project, so registerTools need not re-run. The project tools exist only
// for a config read from a cappu.json.
func (s *Server) rebuild(cfg *config.Config) {
	s.config = cfg
	s.program = compiler.NewProgram()
	compiler.InstallJdkTypes(s.program, cfg)
	s.mainProgram = nil
	s.mtimes = map[string]int64{}
	if cfg != nil {
		if hasTestSources(cfg) {
			s.mainProgram = compiler.NewProgram()
			compiler.InstallJdkTypes(s.mainProgram, cfg)
			compiler.LoadClassPath(s.mainProgram, mainClassPath(cfg))
		}
		compiler.LoadClassPath(s.program, s.classPath())
		s.syncSources()
	}
	s.resetChecker()
	s.project = nil
	if cfg != nil && cfg.FromFile {
		s.project = NewProjectTools(cfg, s.projectDeps)
	}
	s.cpFingerprint = nil
	s.configMtime = 0
	s.discoverError = ""
	if cfg != nil {
		s.cpFingerprint = classpathFingerprint(s.classPath())
		if cfg.ConfigPath != "" {
			if info, err := os.Stat(cfg.ConfigPath); err == nil {
				s.configMtime = info.ModTime().UnixNano()
			}
		}
	}
}

// resetChecker replaces the checker (and the tools over it). A checker caches
// the types of nodes and symbols and the resolver the symbol of every name,
// and neither invalidates them, so after a source change an untouched file
// would keep resolving through a type that changed or disappeared; every
// change of the program therefore starts from fresh ones.
func (s *Server) resetChecker() {
	compiler.ClearResolutionLinks()
	s.checker = compiler.NewChecker(s.program)
	// Language-level features are fixed by the configured release; recomputed on
	// each rebuild so a cappu.json release change takes effect.
	var release *int
	layout := format.ImportOrderOptions{Style: "google"}
	if s.config != nil {
		release = s.config.CompilerOptions.Release
		layout = format.ImportOrderOptions{
			Style:       s.config.FormatterOptions.Style,
			ImportOrder: s.config.FormatterOptions.ImportOrder,
		}
	}
	features := services.NewLanguageFeatures(release)
	s.tools = NewToolsLayout(s.program, s.checker, features, layout)
	if s.mainProgram != nil {
		s.tools.main = NewToolsLayout(s.mainProgram, compiler.NewChecker(s.mainProgram), features, layout)
	}
}

// Serve runs the MCP server over stdio.
func Serve(cfg *config.Config) error {
	return NewServer(cfg).Run(os.Stdin, os.Stdout)
}

func sj(args json.RawMessage, v any) {
	if len(args) > 0 {
		_ = json.Unmarshal(args, v)
	}
}

func (s *Server) registerTools() {
	str := map[string]any{"type": "string"}
	strArray := map[string]any{"type": "array", "items": str}
	objSchema := func(props map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	refTool := func(name, desc string, h func(args json.RawMessage) (any, error)) {
		s.registry = append(s.registry, toolDef{name: name, description: desc, inputSchema: objSchema(map[string]any{"ref": str}, "ref"), usesProgram: true, handler: h})
	}

	s.registry = append(s.registry, toolDef{
		name:        "diagnostics",
		description: "Java syntax, binding and type diagnostics. Omit `files` to check the whole workspace.",
		inputSchema: objSchema(map[string]any{"files": strArray}),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				Files []string `json:"files"`
			}
			sj(args, &a)
			return map[string]any{"diagnostics": s.tools.Diagnostics(a.Files)}, nil
		},
	})
	s.registry = append(s.registry, toolDef{
		name:        "deprecated_uses",
		description: "Find uses of @Deprecated methods and types, with each declaration's since/forRemoval. Omit `files` to scan the whole workspace.",
		inputSchema: objSchema(map[string]any{"files": strArray}),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				Files []string `json:"files"`
			}
			sj(args, &a)
			return map[string]any{"deprecatedUses": s.tools.DeprecatedUses(a.Files)}, nil
		},
	})
	s.registry = append(s.registry, toolDef{
		name:        "outline",
		description: "Top-level type/member outline of one Java file.",
		inputSchema: objSchema(map[string]any{"file": str}, "file"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				File string `json:"file"`
			}
			sj(args, &a)
			return map[string]any{"symbols": s.tools.Outline(a.File)}, nil
		},
	})
	s.registry = append(s.registry, toolDef{
		name:        "search_symbols",
		description: "Find indexed Java types whose fully-qualified name contains `query`.",
		inputSchema: objSchema(map[string]any{"query": str}, "query"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				Query string `json:"query"`
			}
			sj(args, &a)
			return map[string]any{"matches": s.tools.SearchSymbols(a.Query)}, nil
		},
	})
	refTool("describe_symbol", "Describe a symbol (kind, signature, Javadoc, definition). `ref` is a type FQN or simple name, or `Type#member` (e.g. `java.util.List#add`).", func(args json.RawMessage) (any, error) {
		return map[string]any{"matches": s.tools.DescribeSymbol(refArg(args))}, nil
	})
	refTool("find_definition", "Locate where a symbol is declared. `ref` as in describe_symbol.", func(args json.RawMessage) (any, error) {
		return map[string]any{"definitions": s.tools.FindDefinition(refArg(args))}, nil
	})
	refTool("find_references", "Find every use of a symbol across the workspace. `ref` as in describe_symbol.", func(args json.RawMessage) (any, error) {
		return s.tools.FindReferences(refArg(args)), nil
	})
	refTool("find_implementations", "For an interface/class: its subtypes. For a method: the overrides in those subtypes. `ref` as in describe_symbol.", func(args json.RawMessage) (any, error) {
		return s.tools.FindImplementations(refArg(args)), nil
	})
	refTool("list_members", "List a type's members (fields/methods/...), declared and inherited, each flagged. `ref` is a type FQN or simple name.", func(args json.RawMessage) (any, error) {
		return s.tools.ListMembers(refArg(args)), nil
	})
	refTool("find_callers", "Find the call sites of a method (call hierarchy). `ref` as in describe_symbol.", func(args json.RawMessage) (any, error) {
		return s.tools.FindCallers(refArg(args)), nil
	})
	refTool("type_hierarchy", "Supertypes (extends/implements, walked up) and subtypes of a type. `ref` as in describe_symbol.", func(args json.RawMessage) (any, error) {
		return s.tools.TypeHierarchy(refArg(args)), nil
	})
	s.registry = append(s.registry, toolDef{
		name:        "resolve_import",
		description: `Fully-qualified import candidates for an unqualified type name (e.g. "List").`,
		inputSchema: objSchema(map[string]any{"name": str}, "name"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				Name string `json:"name"`
			}
			sj(args, &a)
			return map[string]any{"imports": s.tools.ResolveImport(a.Name)}, nil
		},
	})
	s.registry = append(s.registry, toolDef{
		name:        "rename_symbol",
		description: "The workspace edits a rename would make (returned for you to apply; nothing is written). `ref` as in describe_symbol.",
		inputSchema: objSchema(map[string]any{"ref": str, "newName": str}, "ref", "newName"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				Ref     string `json:"ref"`
				NewName string `json:"newName"`
			}
			sj(args, &a)
			return s.tools.RenameSymbol(a.Ref, a.NewName), nil
		},
	})
	s.registry = append(s.registry, toolDef{
		name:        "organize_imports",
		description: "Sort and group a file's imports, dropping unused ones (the edit is returned for you to apply; nothing is written). Follows the project's formatterOptions, so the result matches `cappu format`.",
		inputSchema: objSchema(map[string]any{"file": str}, "file"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				File string `json:"file"`
			}
			sj(args, &a)
			return s.tools.OrganizeImports(a.File), nil
		},
	})
	num := map[string]any{"type": "integer"}
	s.registry = append(s.registry, toolDef{
		name:        "code_actions",
		description: "The refactorings and quick fixes offered for a selection in a file (edits returned for you to apply; nothing is written). Positions are 1-based; endLine/endColumn default to the start.",
		inputSchema: objSchema(map[string]any{"file": str, "startLine": num, "startColumn": num, "endLine": num, "endColumn": num}, "file", "startLine", "startColumn"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				File        string `json:"file"`
				StartLine   int    `json:"startLine"`
				StartColumn int    `json:"startColumn"`
				EndLine     *int   `json:"endLine"`
				EndColumn   *int   `json:"endColumn"`
			}
			sj(args, &a)
			return s.tools.CodeActions(a.File, a.StartLine, a.StartColumn, a.EndLine, a.EndColumn), nil
		},
	})

	// File tools work on one file (or one class on the classPath) without the
	// Java program; they read s.config (classPath, formatterOptions), which is
	// reloaded before every call.
	boolean := map[string]any{"type": "boolean"}
	s.registry = append(s.registry, toolDef{
		name:        "decompile",
		description: "Reconstruct Java source from a `.class` file (`file`, absolute or relative to the server's working directory), or from a class by binary name (`className`, e.g. `com.acme.Foo$Bar`): on the project's classPath, or in any jar file given as `jar`. `jar` without a `className` lists the classes of the jar (`name`, `kind`, `access`); a pattern as `className` narrows the list (`com.acme.*`, `com.acme.**` with the packages below), which a large jar needs: the list is not cut short. `outline` leaves every body out (`/* left out */`): the declaration, fields and member signatures, far fewer tokens than the full source. `member` (or `className` as `Type#method`) returns only the methods of that name; `name(int, String)` or a descriptor `name(ILjava/lang/String;)V` picks one overload (erased parameter types, simple or qualified, as the outline prints them). `disasm` gives the bytecode in `javap -c -p` layout instead, also for one `member`. A method the decompiler cannot reconstruct is left as a commented disassembly.",
		inputSchema: objSchema(map[string]any{"file": str, "className": str, "jar": str, "member": str, "outline": boolean, "disasm": boolean}),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a DecompileArgs
			sj(args, &a)
			var classPath []string
			if s.config != nil {
				classPath = s.classPath()
			}
			return DecompileTool(s.config, classPath, a)
		},
	})
	s.registry = append(s.registry, toolDef{
		name:        "format",
		description: "The file (absolute or relative to the server's working directory) as `cappu format --write` would leave it: returned, nothing is written. Follows the project's formatterOptions; `changed` is false when the file is already formatted.",
		inputSchema: objSchema(map[string]any{"file": str}, "file"),
		usesProgram: true,
		handler: func(args json.RawMessage) (any, error) {
			var a struct {
				File string `json:"file"`
			}
			sj(args, &a)
			return FormatTool(s.formatOptions(), a.File)
		},
	})

	emptySchema := map[string]any{"type": "object", "properties": map[string]any{}}
	s.registry = append(s.registry,
		toolDef{name: "audit", description: "Scan the project's resolved dependencies (transitive) for known vulnerabilities (OSV).", inputSchema: emptySchema, project: func(p *ProjectTools, _ json.RawMessage) (any, error) { return p.Audit() }},
		toolDef{name: "licenses", description: "List every resolved dependency and the license it ships under (best-effort SPDX).", inputSchema: emptySchema, project: func(p *ProjectTools, _ json.RawMessage) (any, error) {
			rows, err := p.Licenses()
			return map[string]any{"licenses": rows}, err
		}},
		toolDef{name: "search_packages", description: "Search the configured package sources; returns group:artifact:version coords.", inputSchema: objSchema(map[string]any{"query": str}, "query"), project: func(p *ProjectTools, args json.RawMessage) (any, error) {
			var a struct {
				Query string `json:"query"`
			}
			sj(args, &a)
			matches, err := p.SearchPackages(a.Query)
			return map[string]any{"matches": matches}, err
		}},
		toolDef{name: "outdated", description: "Declared dependencies with a newer conflict-free stable version available (preview of `cappu update`; writes nothing).", inputSchema: emptySchema, project: func(p *ProjectTools, _ json.RawMessage) (any, error) {
			outdated, err := p.Outdated()
			return map[string]any{"outdated": outdated}, err
		}},
		toolDef{name: "latest_version", description: "The newest published version of a `group:artifact` across the sources.", inputSchema: objSchema(map[string]any{"coord": str}, "coord"), project: func(p *ProjectTools, args json.RawMessage) (any, error) {
			var a struct {
				Coord string `json:"coord"`
			}
			sj(args, &a)
			return p.LatestVersion(a.Coord)
		}},
		toolDef{name: "dependency_tree", description: "The resolved transitive dependency graph, or - with `coord` (group:artifact:version) - the path that pulls it onto the classpath.", inputSchema: objSchema(map[string]any{"coord": str}), project: func(p *ProjectTools, args json.RawMessage) (any, error) {
			var a struct {
				Coord string `json:"coord"`
			}
			sj(args, &a)
			return p.DependencyTree(a.Coord)
		}},
	)
}

// formatOptions is the project's formatterOptions (google without a config),
// as the LSP and `cappu format` read them.
func (s *Server) formatOptions() format.FormatOptions {
	if s.config == nil {
		return format.FormatOptions{Style: "google"}
	}
	return format.FormatOptions{
		Style:       s.config.FormatterOptions.Style,
		ImportOrder: s.config.FormatterOptions.ImportOrder,
	}
}

func refArg(args json.RawMessage) string {
	var a struct {
		Ref string `json:"ref"`
	}
	sj(args, &a)
	return a.Ref
}

// reloadConfig keeps the config current with cappu.json, before every tool
// call and tools/list. An edit reloads it and rebuilds everything (malformed
// edits keep the last good config, logged once). A server started without a
// cappu.json looks for one where the CLI did at start (the working directory
// and upward), so `cappu init` in a running session takes effect: the project
// tools appear and the client is told that the tool list changed. Once a
// cappu.json is loaded the server stays with that file: one disappearing, or
// another one appearing closer to the working directory, is deliberately not
// handled.
func (s *Server) reloadConfig() {
	if s.config == nil {
		return
	}
	hadProject := s.project != nil
	if s.config.ConfigPath != "" {
		if info, err := os.Stat(s.config.ConfigPath); err == nil {
			if mtime := info.ModTime().UnixNano(); mtime != s.configMtime {
				// Record first: a broken file logs once, not per call, and is
				// retried only when it changes again.
				s.configMtime = mtime
				next, lerr := config.Load(s.config.ConfigPath, s.config.BaseDir)
				if lerr != nil {
					fmt.Fprintf(os.Stderr, "cappu: %s (keeping previous config)\n", lerr)
				} else {
					s.rebuild(next)
				}
			}
		}
	} else if next, lerr := config.Load("", s.config.BaseDir); lerr != nil {
		if message := lerr.Error(); message != s.discoverError {
			s.discoverError = message
			fmt.Fprintf(os.Stderr, "cappu: %s (keeping the defaults)\n", lerr)
		}
	} else if next.ConfigPath != "" {
		s.rebuild(next)
	}
	if (s.project != nil) != hadProject {
		s.notify("notifications/tools/list_changed", nil)
	}
}

// refresh keeps tool results current with on-disk changes between calls, after
// reloadConfig: a classpath change (jar added/removed/replaced, e.g. by `cappu
// install`) rebuilds everything, and so does the first test source appearing
// or the last one going away. Source .java files are synced individually (see
// syncSources).
func (s *Server) refresh() {
	if s.config == nil {
		return
	}
	if hasTestSources(s.config) != (s.mainProgram != nil) || !maps.Equal(classpathFingerprint(s.classPath()), s.cpFingerprint) {
		s.rebuild(s.config)
	}
	if s.syncSources() {
		s.resetChecker()
	}
}

// syncSources brings the project files of the programs in line with the .java
// files under the source directories: new and changed ones (by mtime) are
// (re)read, and one that disappeared is removed, so its types leave the index.
// Test sources go into s.program alone. It reports whether anything changed.
func (s *Server) syncSources() bool {
	changed := false
	seen := map[string]bool{}
	programs := []*compiler.Program{s.program}
	if s.mainProgram != nil {
		programs = append(programs, s.mainProgram)
	}
	sync := func(base string, into []*compiler.Program) {
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".java") {
				return nil
			}
			// Stat, not d.Info: a symlink counts by its target, so a dangling
			// one is gone and an edited target is re-read.
			info, ierr := os.Stat(path)
			if ierr != nil {
				return nil
			}
			seen[path] = true
			mtime := info.ModTime().UnixNano()
			if known, ok := s.mtimes[path]; ok && known == mtime {
				return nil
			}
			text, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			for _, program := range into {
				program.AddProjectFile(pathToURI(filepath.ToSlash(path)), string(text))
			}
			s.mtimes[path] = mtime
			changed = true
			return nil
		})
	}
	for _, base := range sourceDirs(s.config) {
		sync(base, programs)
	}
	if s.mainProgram != nil {
		sync(testSourceDir(s.config), programs[:1])
	}
	for path := range s.mtimes {
		if !seen[path] {
			for _, program := range programs {
				program.RemoveProjectFile(pathToURI(filepath.ToSlash(path)))
			}
			delete(s.mtimes, path)
			changed = true
		}
	}
	return changed
}

// classpathFingerprint maps every .jar/.class file reachable from the
// classpath entries to its mtime - exactly the set LoadClassPath reads. Map
// inequality means the classpath changed (add, remove, replace); directory
// mtimes are deliberately not used (unreliable for nested changes).
// Port of src/workspace.ts classpathFingerprint.
func classpathFingerprint(entries []string) map[string]int64 {
	fp := map[string]int64{}
	stat := func(path string) {
		if info, err := os.Stat(path); err == nil {
			fp[path] = info.ModTime().UnixNano()
		}
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry, ".jar") {
			stat(entry)
			continue
		}
		_ = filepath.WalkDir(entry, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, ".jar") || strings.HasSuffix(path, ".class") {
				stat(path)
			}
			return nil
		})
	}
	return fp
}

// mainClassPath are the resolved classpath entries main code compiles against.
func mainClassPath(cfg *config.Config) []string {
	var entries []string
	for _, p := range cfg.CompileClassPath() {
		entries = append(entries, cfg.ResolvePath(p))
	}
	return entries
}

// classPath are the entries s.program is loaded from: the main classpath and,
// with test sources, what `cappu test` compiles them against (the runtimeOnly
// and testImplementation dependencies), so JUnit types resolve too. Like that
// compile it leaves out the testRuntimeOnly dependencies and the test
// resources, which LoadClassPath would search for fixture jars and classes
// that no compile sees. The main class output directory is left out, as the
// sources themselves are loaded, and so is a jar under a directory entry,
// which LoadClassPath walks anyway.
func (s *Server) classPath() []string {
	entries := mainClassPath(s.config)
	if s.mainProgram == nil {
		return entries
	}
	covered := map[string]bool{jtest.MainClassesDir(s.config): true}
	for _, entry := range entries {
		covered[entry] = true
	}
	for _, entry := range jtest.TestCompileClassPath(s.config) {
		if covered[entry] || (strings.HasSuffix(entry, ".jar") && covered[filepath.Dir(entry)]) {
			continue
		}
		covered[entry] = true
		entries = append(entries, entry)
	}
	return entries
}

func testSourceDir(cfg *config.Config) string {
	return cfg.ResolvePath(config.DefaultTestSourcePath)
}

// hasTestSources reports whether the test source directory holds a .java
// file. `cappu init` creates the directory, and without a test in it the
// second program would cost its memory for nothing.
func hasTestSources(cfg *config.Config) bool {
	found := false
	_ = filepath.WalkDir(testSourceDir(cfg), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".java") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// sourceDirs are the directories whose .java files make up the project: the
// config's sourcePaths plus .cappu/generated-sources/sources
// (annotation-processor output), an implicit extra source path that is absent
// until the first processing compile. Port of loadConfiguredPaths in
// src/compiler/compiler.ts (as used by src/services/mcpServer.ts).
func sourceDirs(cfg *config.Config) []string {
	dirs := make([]string, 0, len(cfg.CompilerOptions.SourcePaths)+1)
	for _, p := range cfg.CompilerOptions.SourcePaths {
		dirs = append(dirs, cfg.ResolvePath(p))
	}
	return append(dirs, processors.GeneratedSourcesDir(cfg))
}

// --- transport (newline-delimited JSON-RPC 2.0) ------------------------------

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// Run reads newline-delimited JSON-RPC requests and serves them until EOF,
// then waits for the calls still running, so piped-in requests are all
// answered.
func (s *Server) Run(reader io.Reader, writer io.Writer) error {
	s.w = writer
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req mcpRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		s.dispatch(req)
	}
	s.pending.Wait()
	return scanner.Err()
}

func (s *Server) dispatch(req mcpRequest) {
	switch req.Method {
	case "initialize":
		// Echo a supported client protocolVersion (the TS SDK's negotiation);
		// anything else gets the newest.
		version := supportedProtocolVersions[len(supportedProtocolVersions)-1]
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		sj(req.Params, &init)
		if slices.Contains(supportedProtocolVersions, init.ProtocolVersion) {
			version = init.ProtocolVersion
		}
		// Revisions are dates (YYYY-MM-DD), so a later one sorts after.
		s.structured.Store(version >= structuredOutputVersion)
		s.reply(req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo":      map[string]any{"name": "cappu", "version": buildmeta.Version},
			"instructions":    instructions,
		})
	case "notifications/initialized", "initialized":
		// notification: no response
	case "ping":
		s.reply(req.ID, map[string]any{})
	case "notifications/cancelled":
		var cancelled struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		sj(req.Params, &cancelled)
		s.callsMu.Lock()
		if cancel, ok := s.calls[callKey(cancelled.RequestID)]; ok {
			cancel()
		}
		s.callsMu.Unlock()
	case "tools/list":
		// Off the read loop like a tool call: it waits for the lock, and a ping
		// must not wait with it.
		s.pending.Go(func() { s.handleToolsList(req) })
	case "tools/call":
		// Registered before the next line is read, so a cancellation that
		// follows at once finds the call.
		ctx, cancel := context.WithCancel(context.Background())
		key := callKey(req.ID)
		s.callsMu.Lock()
		_, running := s.calls[key]
		if !running {
			s.calls[key] = cancel
		}
		s.callsMu.Unlock()
		if running {
			// Two calls under one id could not be told apart, neither by the
			// client nor by a cancellation.
			cancel()
			s.replyError(req.ID, -32600, "a request with this id is still running")
			return
		}
		s.pending.Go(func() {
			s.handleToolCall(ctx, req)
			s.callsMu.Lock()
			delete(s.calls, key)
			s.callsMu.Unlock()
			cancel()
		})
	default:
		if len(req.ID) > 0 {
			s.replyError(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

// callKey names a request by its id as sent (a number or a string).
func callKey(id json.RawMessage) string {
	return string(bytes.TrimSpace(id))
}

// visible reports whether a tool is on offer: the project tools only with a
// cappu.json.
func (s *Server) visible(t toolDef) bool {
	return t.project == nil || s.project != nil
}

func (s *Server) handleToolsList(req mcpRequest) {
	s.mu.Lock()
	s.reloadConfig()
	tools := []map[string]any{}
	for _, t := range s.registry {
		if !s.visible(t) {
			continue
		}
		meta := toolMetas[t.name]
		tool := map[string]any{
			"name":        t.name,
			"title":       meta.title,
			"description": t.description,
			"inputSchema": t.inputSchema,
			// The server never writes or runs anything, so every tool is
			// read-only; openWorldHint defaults to true and is spelled out.
			// destructiveHint and idempotentHint mean something only next to
			// readOnlyHint false and default to true and false, the wrong way
			// round for a client that reads them anyway. The title is
			// repeated where a 2025-03-26 client looks for it.
			"annotations": map[string]any{"title": meta.title, "readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": meta.openWorld},
		}
		if s.structured.Load() {
			tool["outputSchema"] = schemaOf(reflect.TypeOf(meta.output), nil)
		}
		tools = append(tools, tool)
	}
	s.mu.Unlock()
	s.reply(req.ID, map[string]any{"tools": tools})
}

// handleToolCall runs one tool call and answers it, unless the client
// cancelled it meanwhile: then it gets no response. A cancelled call that
// still waits for the lock does no work, and a project tool is let go at once
// (see callTool); a language tool that is already running finishes (the
// checker cannot be interrupted) and its result is dropped.
func (s *Server) handleToolCall(ctx context.Context, req mcpRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	sj(req.Params, &params)
	stopProgress := s.reportProgress(ctx, params.Meta.ProgressToken, params.Name)
	result, err := s.callTool(ctx, params.Name, params.Arguments)
	// Decided once, for the last progress report and the response alike.
	answered := ctx.Err() == nil
	stopProgress(answered)
	switch {
	case !answered:
	case err != nil:
		s.replyError(req.ID, -32602, err.Error())
	default:
		s.reply(req.ID, result)
	}
}

// callTool is the result of a tool call, or the error of a call that is
// invalid as a request (unknown tool, arguments that are no object).
func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage) (map[string]any, error) {
	s.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.Unlock()
		}
	}
	defer unlock()
	if ctx.Err() != nil {
		return nil, nil
	}
	s.reloadConfig()
	for _, t := range s.registry {
		if t.name != name || !s.visible(t) {
			continue
		}
		if malformed, err := validateArgs(t, args); malformed {
			return nil, err
		} else if err != nil {
			// An argument the inputSchema rejects is a tool execution error
			// from 2025-11-25 on, so the model sees it and can correct the
			// call; clients on an older revision take such a result as well.
			return toolText(map[string]any{"error": err.Error()}, true), nil
		}
		var data any
		var err error
		if t.project != nil {
			project := s.project
			unlock()
			// A reload can take long; a call cancelled meanwhile does no work.
			if ctx.Err() != nil {
				return nil, nil
			}
			// The package sources take no context. Like install.SourcesJar
			// for BSP, the call waits for the tool or the cancellation,
			// whichever comes first, and a cancelled tool finishes in the
			// background, its result dropped: neither the client nor Run at
			// EOF waits for a request nobody reads the answer of.
			type outcome struct {
				data any
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				data, err := t.project(project, args)
				done <- outcome{data, err}
			}()
			select {
			case o := <-done:
				data, err = o.data, o.err
			case <-ctx.Done():
				return nil, nil
			}
		} else {
			if t.usesProgram {
				s.refresh()
			}
			// So can a reload and a refresh; a call cancelled meanwhile does
			// no work.
			if ctx.Err() != nil {
				return nil, nil
			}
			data, err = t.handler(args)
		}
		if err != nil {
			return toolText(map[string]any{"error": err.Error()}, true), nil
		}
		result := toolText(data, false)
		if s.structured.Load() {
			result["structuredContent"] = data
		}
		return result, nil
	}
	return nil, errors.New("unknown tool: " + name)
}

// reportProgress sends notifications/progress for a call whose client passed
// a progressToken: progress 0 when the call starts, one more every
// progressInterval until the call is cancelled or the returned stop is
// called, and for a call that is answered a last one with the total, which
// stop sends before the response (a token is only valid while its request
// runs). No tool knows how far along it is, so the progress counts the
// reports: a sign of life that lets the client keep a slow `audit` from
// timing out.
func (s *Server) reportProgress(ctx context.Context, token json.RawMessage, name string) (stop func(answered bool)) {
	if len(token) == 0 || string(token) == "null" {
		return func(bool) {}
	}
	// A report goes out only while the call is not cancelled, checked under
	// the write lock. The read loop cancels a call before it reads the next
	// line, so no report follows what the server writes after it handled the
	// cancellation (a ping's answer, say), and the progress of a call the
	// client dropped never reaches it.
	report := func(params map[string]any) {
		params["progressToken"] = token
		s.writeWhile(ctx, map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": params})
	}
	done := make(chan struct{})
	progress := 0
	var reporter sync.WaitGroup
	// The start report and the heartbeat go out from a goroutine of their
	// own, so a client that is slow to read holds up none of the call's work;
	// the last report is written by stop, after the work.
	reporter.Go(func() {
		report(map[string]any{"progress": 0, "message": name + " started"})
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				progress++
				report(map[string]any{"progress": progress, "message": name + " is running"})
			}
		}
	})
	return func(answered bool) {
		close(done)
		reporter.Wait()
		if answered {
			progress++
			report(map[string]any{"progress": progress, "total": progress, "message": name + " finished"})
		}
	}
}

// validateArgs enforces the tool's declared required fields and property
// types; the TS SDK zod-validates the same schemas, so a missing arg errors
// instead of silently becoming "", and a `"true"` is not a boolean (nor is
// null an absent optional). malformed reports arguments that are no JSON
// object at all, which the CallToolRequest schema already rules out.
func validateArgs(t toolDef, args json.RawMessage) (malformed bool, err error) {
	var m map[string]any
	if len(args) > 0 {
		if err := json.Unmarshal(args, &m); err != nil {
			return true, fmt.Errorf("invalid arguments for %s: %w", t.name, err)
		}
	}
	required, _ := t.inputSchema["required"].([]string)
	for _, key := range required {
		if _, ok := m[key]; !ok {
			return false, fmt.Errorf("invalid arguments for %s: missing %s", t.name, key)
		}
	}
	properties, _ := t.inputSchema["properties"].(map[string]any)
	for key, value := range m {
		schema, _ := properties[key].(map[string]any)
		want, _ := schema["type"].(string)
		ok := true
		switch want {
		case "string":
			_, ok = value.(string)
		case "boolean":
			_, ok = value.(bool)
		case "integer":
			_, ok = value.(float64)
		case "array":
			_, ok = value.([]any)
		}
		if !ok {
			return false, fmt.Errorf("invalid arguments for %s: %s is not a %s", t.name, key, want)
		}
	}
	return false, nil
}

func toolText(data any, isError bool) map[string]any {
	// Like the TS JSON.stringify: no HTML escaping (List<String>, not
	// List\u003cString\u003e).
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(data)
	text := strings.TrimRight(buf.String(), "\n")
	result := map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
	if isError {
		result["isError"] = true
	}
	return result
}

func (s *Server) reply(id json.RawMessage, result any) {
	if len(id) == 0 {
		return // notification
	}
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *Server) replyError(id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		return // notification
	}
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func (s *Server) notify(method string, params any) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	s.write(msg)
}

func (s *Server) write(msg any) {
	s.writeWhile(context.Background(), msg)
}

// writeWhile writes msg unless ctx is done, which it checks under the write
// lock: once ctx is cancelled, msg cannot follow anything written after that.
func (s *Server) writeWhile(ctx context.Context, msg any) {
	body, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if ctx.Err() == nil {
		_, _ = s.w.Write(append(body, '\n'))
	}
}
