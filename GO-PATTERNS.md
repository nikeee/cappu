# GO-PATTERNS.md

Migration patterns for the TypeScript -> Go port of cappu (see issue #18). The
Go build lives in `./togo`. Patterns here are drawn from the `tsgo`
(Microsoft's TypeScript-Go) study plus decisions made for this project.
**Amend this file whenever a new pattern is found.**

**`src/...` paths are provenance, not a place to look.** The port is finished
and the TypeScript tree is gone; the last commit that still had it is `23e4b51`.
Every `src/...` path in this file, and every `// Port of src/...` comment in the
Go source, names where a behaviour came from so the reasoning stays traceable -
`git show 23e4b51:src/...` reads it.

## Project layout

Mirror tsgo: a thin `cmd/` entry point and all real code under `internal/` so
the import surface stays private.

```
togo/
  go.mod                module github.com/nikeee/cappu  (go 1.27)
  cmd/cappu/main.go     arg parse + dispatch (mirrors src/cli/main.ts)
  internal/
    cli/        one file per subcommand (rage.go, cache.go, version.go, ...) + stubs.go
    config/     cappu.json load/validate (config.go), JSONC edits (edit.go), SPDX (spdx.go)
    cache/      per-user download cache dir
    semver/     npm-style version bumping
    packages/   Maven coordinate domain types + sources (search path so far)
    lockfile/   cappu-lock.json model + verify
    meta/       version / issue-tracker constants (come from package.json in Node)
  .golangci.yml  .editorconfig  Makefile
```

tsgo reference: `cmd/tsgo`, `internal/*`, `go.mod` (module
`github.com/microsoft/typescript-go`, `go 1.26`) in
https://github.com/microsoft/typescript-go.

## Library / builtin mapping

The first migration step (issue #18) is to replace bespoke code with a stdlib
or common library. Current decisions:

| TypeScript (Node) | Go replacement | Status |
|---|---|---|
| `comment-json` (round-trip edit) | shared hand-rolled span editor (`internal/config/edit.go`, reverse-ported to `src/cli/jsoncEdit.ts`) + `tidwall/jsonc` (read) | done (2026-07: replaced sjson; both builds edit byte-identically) |
| `zod` (validate + JSON-Schema gen) | `encoding/json` + struct defaults + hand validation; the schema (`internal/config/cappu.schema.json`, go:embed) is hand-maintained and drift-guarded by `TestJSONSchemaCoversEveryConfigField` (internal/config) | done (2026-07: replaced invopop reflection for byte parity; 2026-10: zod and `schema:write` are gone, the schema stands on its own) |
| `fast-xml-parser` (POM / maven-metadata) | `encoding/xml` (stdlib) | done (M2) |
| `cli-progress` | `schollz/progressbar/v3` | later (install) |
| `@inquirer/prompts` | `charmbracelet/huh` | later (`init`) |
| `vscode-languageserver` | TBD (`go.lsp.dev/protocol` vs roll-our-own like tsgo) | later (lsp) |
| `testcontainers` (JS) | `testcontainers-go` | later (publish e2e) |
| in-house `zipReader.ts` / `zipWriter.ts` | `archive/zip` (stdlib) | later (compile) |
| sha256 / glob / semver | `crypto/sha256`, `path/filepath.WalkDir`, hand semver | M1 where touched |
| in-house `mapPool` bounded download pool | `p-limit` (TS) / `golang.org/x/sync/errgroup` `SetLimit` (Go) | done |

### comment-json has no Go equivalent

`comment-json` round-trips comments **and** formatting through a programmatic
edit; no Go library does this. The chosen stand-in: read with `tidwall/jsonc`
(strips comments + trailing commas to plain JSON for `encoding/json`), and write
edits with `tidwall/sjson`, which rewrites only the targeted value's byte span
and leaves the surrounding bytes - comments included - intact. See
`internal/config/edit.go` and its test asserting a comment survives a
`version` bump. This works for the flat top-level edits cappu makes
(`version`, dependency map entries); a structural rewrite would need a real CST.

Known divergence: sjson *replaces* existing values in place (formatting kept),
but *inserts* a new key compactly (`,"k":"v"}` with no surrounding whitespace).
So `cappu add`'s newly-added dependency line is not re-indented like the Node
build's comment-json output - it stays valid JSONC with comments intact, just
compact. `cappu update` (which only overwrites existing values) is unaffected.
Pretty-printing a freshly inserted key would require reimplementing
comment-json's CST, which is deferred.

### semver libraries evaluated and rejected (keep the hand bump)

The version bump (`internal/semver/semver.go`, `src/version.ts`) stays
hand-rolled. npm `semver`'s `inc()` does not match our behaviour - on a
prerelease it strips without incrementing (`inc('1.2.3-rc1','patch')` ->
`1.2.3`), whereas we drop prerelease *and* bump (-> `1.2.4`). And
`golang.org/x/mod/semver` has no increment function at all (parse/compare/
canonical only), so the Go side would still hand-write the bump. Two deps for a
behaviour change on one side and nothing on the other: not worth it.

## Branded types -> Go named types (NOT aliases)

The TS code uses type-only brands (`type GroupId = string & {__brand}`). Issue
#18 guessed "type aliases"; tsgo does use aliases (`type Expression = Node`).
**We deviate**: brands become real Go *named types* (`type GroupID string`,
`type Sha256 string`, `type Offset int`), because aliases give zero nominal
safety while named types make the compiler refuse to mix a `GroupID` with an
`ArtifactID` - matching the project's "always brand new domain primitives" rule.

- Conversions are explicit at the producing boundary: `GroupID(s)`,
  `string(g)`. Keep a single constructor (`NewCoordinates`) as the cast point.
- Use Go initialism casing: `GroupID`, not `GroupId` (staticcheck ST1003).
- Examples: `internal/packages/types.go`, `internal/lockfile/lockfile.go` (`Sha256`).

tsgo uses aliases because its "brands" are *semantic groupings of one shared
`Node` type* (Expression/Statement are all `*ast.Node`), where a named type
would break assignability. Our brands wrap distinct primitives, so named types
fit. Reach for tsgo's alias pattern only when porting the compiler AST.

## XML: fast-xml-parser -> encoding/xml (+ custom map unmarshal)

POMs parse into Go structs with `xml:"..."` tags matching local element names
(namespaces ignored). The one place stdlib `encoding/xml` cannot map directly is
`<properties>`, whose child element names are arbitrary keys: implement
`UnmarshalXML` on a `map[string]string` named type that walks tokens and
`DecodeElement`s each child into the map. See `internal/packages/maven.go`
(`xmlProperties`). The effective-POM logic (parent-chain merge, `${...}`
interpolation, `<dependencyManagement>` fill, scope=import BOMs) ports
straight across as plain Go - see `effectiveMetadata` / `importedManaged`.

Determinism note: Go `map` iteration is unordered, so anything whose output
order is observable sorts its keys first - `sources.rootsOf` sorts dependency
keys, and `InMemoryPackageSource` keeps an insertion-order key slice for
`Search` (the Node build relied on `Map`/object insertion order).

## Codegen JSON for fixed on-disk schemas (easyjson)

cappu-lock.json has a fixed schema we own, so its marshalers are generated by
`easyjson` (reflection-free) rather than hand-written or reflected. The tagged
types (`//easyjson:json` on `Lockfile`/`LockedPackage`/`coordinates`) drive
`//go:generate easyjson lockfile.go`, producing `lockfile_easyjson.go`. The
generated `MarshalJSON`/`UnmarshalJSON` satisfy the stdlib interfaces, so
`json.Marshal`/`json.Unmarshal`/`MarshalIndent` pick them up transparently - no
call-site changes, byte-identical output.

easyjson writes a map in Go's random map order, so a map on disk would make
the output differ from run to run. A type holding maps gets a `MarshalJSON`
that runs encoding/json (which sorts map keys) over a method-less copy of
itself, and the generated code calls it instead of encoding the maps inline:
`config.Dependencies`, the lock's `roots`, does that.

Rules:
- **Commit the generated file** (Go never auto-runs `go generate`; uncommitted
  generators break `go build`/`go get`). golangci-lint and vet skip it via its
  `DO NOT EDIT` header.
- A CI step (`make generate-check`) regenerates and fails on any diff, so a
  struct change without a matching regenerate cannot land.
- This is reserved for fixed schemas we own. cappu.json stays on stdlib +
  tidwall/jsonc (it needs comment-tolerant reading and sjson edits, not speed).
- A nil slice in a field without `omitempty` encodes as `null`, like the
  stdlib. `Lockfile.Packages` must never be nil when written: `lockfile.Read`
  takes `"packages": null` for no lock at all (a project with test
  dependencies only once wrote one and re-resolved on every install).

Considered and deferred: codegen for the POM parser. There is no easyjson-style
codegen marshaler for XML in common use (`encoding/xml` is reflection-based; the
XSD->struct generators emit structs, not faster parsers). Generating from the
Maven POM XSD would bloat a struct with hundreds of fields when we read ~8, and
POM parsing is network-bound cold-path - so it would hurt maintainability for no
perf gain. The hand-written subset in `maven.go` stays.

## Config: zod schema -> struct + manual defaults/validation

zod does parse-time defaults + refinements. In Go:
- Model each section as a struct with `json` tags (`internal/config/config.go`).
- A nil slice/map after `json.Unmarshal` means the key was absent (matches
  zod's `.default()` firing only on `undefined`); apply defaults in
  `applyDefaults()`. Present-but-empty (`[]`) is preserved, like zod.
- Booleans that default to `true` use `*bool` so unset != false.
- Port regex/refinements (`MavenID`, `Semver`, SPDX) into `validate()`.
- Do NOT set `DisallowUnknownFields`: an unknown key (e.g. `$schema`) is
  ignored, matching zod.

## CLI: kong (declarative) + per-command exit codes

Arg parsing is **kong** (`alecthomas/kong`): the whole command surface is one
`CLI` struct in `cmd/cappu/main.go`, one field per subcommand, flags/args/help
as struct tags. kong parses `os.Args` into it and generates `--help`/`--version`,
so neither a parse loop nor a `USAGE` string is hand-maintained. There is no
good *codegen* CLI parser in Go; declarative struct tags are the idiomatic
"schema-based" equivalent (reflection at startup, negligible for a CLI).

The Node handlers call `process.exit` with specific codes (0/1/2). Here each
`cli.RunX` still returns an `int`; a command's `Run` wraps a non-zero code in a
`cmdErr` so `main` can recover it with `errors.As` (kong wraps the returned
error, so a bare type assertion misses it) and `os.Exit` with the right code.
Config loads lazily via `appState.config()` so the pre-config commands (init,
cache, self-upgrade, rage) never touch a possibly-broken cappu.json.

A repeatable flag is a `[]string` field, and kong splits each value at commas
unless the tag says `sep:"none"`. The `cappu test` flags all set it, so one
occurrence is one value: a value can contain a comma
(`--method 'FooTest#bar(int,java.lang.String)'`), and an empty one
(`--class "$UNSET"`) arrives as `[""]` for the handler to reject, where the
default would drop it and run everything.

Accepted divergences from the Node CLI (we let kong own formatting): `--help`
layout differs, and kong exits usage errors with its own code (80) rather than
the Node build's 2. Command behaviour, stdout, and the 0/1/2 codes our own
handlers return are unchanged.

## Env-gated CI annotations (GitHub workflow commands)

Issue #21: when running under a GitHub-Actions-compatible runner, every
error/warning that already goes to stderr is *also* echoed as a workflow command
(`::error file=...,line=...::msg`) so it surfaces as an inline annotation.

- **Detection is an injected env lookup, not a global read** -
  `AnnotationsEnabled(env func(string) string)` (Go) / `annotationsEnabled(env)`
  (TS), mirroring the existing `ColorEnabled`/`colorEnabled` split so it stays
  unit-testable without mutating the real environment. Triggers on any of
  `GITHUB_ACTIONS`/`FORGEJO_ACTIONS`/`GITEA_ACTIONS` == `"true"` (Forgejo/Gitea
  Actions speak the same syntax); bare `CI=true` is deliberately not a trigger.
- **The annotation is additive, never a replacement.** Each emission site keeps
  its existing `Fprintf(os.Stderr, ...)` and adds one `emitAnnotation(...)` call
  right after; the single `renderDiagnostics` chokepoint covers compile/test/
  publish diagnostics, the rest are location-less `emitAnnotation("error"|...)`.
- **Escaping is two-tier** (`strings.NewReplacer`): message *data* escapes
  `% \r \n`; property *values* (file/line/col) additionally escape `: ,`.
- **`emitAnnotation` is unexported; one exported `EmitErrorAnnotation` wrapper**
  exists only for the config-load error path in package `main` (the lazy
  `appState.config()` lives outside package `cli`).
- **E2E test trap:** cappu's own CI sets `GITHUB_ACTIONS=true`, which inherits
  into the cappu processes the example tests spawn and (since Go captures
  `CombinedOutput()`) leaks annotation lines into exact-output assertions. The
  fix is a `childEnv()` helper in `cmd/cappu/examples_test.go` that strips the
  three markers from `os.Environ()` before spawning. (The TS e2e tests read only
  stdout, where annotations never go, so no scrub is needed there.)

## Static linking / build

Per issue #18 the binary must run on any platform regardless of libc. Build
with cgo off and stripped, exactly like tsgo (`Herebyfile.mjs` sets
`CGO_ENABLED=0`, `-ldflags=-s -w`, `-trimpath`):

```
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o dist/cappu ./cmd/cappu
```

`file dist/cappu` reports "statically linked"; `ldd` says "not a dynamic
executable". Cross-compile targets (mirroring the Node SEA targets): linux
amd64/arm64, darwin arm64, windows amd64 - see `Makefile` `build-all`.

## Per-OS strategy via build tags (syscalls)

When a feature needs a different syscall per platform (issue #35: clonefile on
macOS, hardlink on Linux, plain copy elsewhere), don't branch on `runtime.GOOS`
at runtime - split the implementation across `//go:build`-tagged files so each
binary compiles exactly one path (the Go analogue of the TS "strategy chosen at
startup"). See `internal/copyfile`: a shared `copyfile.go` (rm-then-chmod
wrapper + `plainCopy` fallback) plus `copyfile_darwin.go`
(`unix.Clonefile`), `copyfile_linux.go` (`os.Link`), and `copyfile_other.go`
(`//go:build !darwin && !linux`), each exporting the same `materializeImpl`.

`golang.org/x/sys/unix` (for `Clonefile`) is pure syscall wrappers, so it stays
`CGO_ENABLED=0`-compatible - static linking is unaffected. Adding it promotes
`golang.org/x/sys` from indirect to a direct require (`go mod tidy`).

## Tooling

- **Format**: `gofmt` (standard tooling). CI fails if `gofmt -l .` is non-empty.
- **Lint**: `golangci-lint` v2 (`.golangci.yml`). tsgo's custom AST linters
  (`_tools/customlint`) are dropped - they are TypeScript-AST specific.
- **Vet**: `go vet ./...`.
- **Test**: `go test ./...`, table-driven; every Node `*.test.ts` gets a Go
  equivalent. Network is faked with `httptest` (see `packages/maven_test.go`).
  `testcontainers-go` mirrors the Node testcontainers e2e: `publish`'s
  round-trip (`internal/publish/e2e_test.go`) spins a Reposilite container,
  publishes a javac-built jar, and installs it back. It self-skips when Docker
  or javac is missing, so CI without them still passes; the Go CI installs both.

## javac-delegation jar build (internal/build)

`cappu publish` (and later `cappu compile`'s default path) build a jar by
delegating to `javac` and zipping the `.class` output with `archive/zip` and a
minimal manifest - the Node build's non-experimental compile path. It lives in
`internal/build` (`BuildJar`/`SourceJavaFiles`) so the eventual `compile` port
extends it rather than duplicating it. Requires javac on PATH; the experimental
in-house compiler is a separate, later effort.

## Compiler front end (internal/compiler)

The Java front end (scanner → parser → binder → checker → services) is ported
step by step, each step with its tests. Patterns in use:

- **SyntaxKind**: `type SyntaxKind int` + `iota` in the exact order of
  `src/compiler/types.ts`, so numeric values (and baselines) match the Node
  build. stringer can't be used because the `First*/Last*` range markers alias
  real kinds (duplicate values), so `String()` reads a hand-written name table
  (`syntaxKindNames`, markers excluded); a test asserts `len == kindCount`.
- **Scanner** (tsgo structure): a `Scanner` struct with methods (the TS original
  is a closure), reporting via an `ErrorCallback` rather than panicking.
  `LookAhead`/`TryScan` are generic free functions (`func[T any](*Scanner, func() T) T`)
  since Go methods can't be generic; `TryScan` restores on a falsy (zero) result.
- **Positions are byte offsets** (tsgo's model), not the TS scanner's UTF-16
  `charCodeAt` units. All fixtures are ASCII, so they match the Node build's
  offsets; `charCodeAt(i)` returns -1 past end (mirroring JS NaN comparisons).
  Non-ASCII identifier bytes (>0x7f) all pass `isIdentifierStart`, so UTF-8
  identifiers scan correctly; the UTF-16 boundary (if ever needed) is an LSP
  concern, as in tsgo.

## Patterns to fill in later (parser / checker)

Seeded from tsgo; not yet exercised here.

- **Enums / SyntaxKind**: see above (done for the front end).
- **Tagged unions**: one `Node` struct with a `Kind` discriminator + an
  interface `data` field + generated `As*()` casts; union "types" as aliases to
  the base struct. tsgo: `internal/ast/ast.go`, `ast_generated.go`.
- **Arena allocator**: batch node allocation via a backing slice, not
  `sync.Pool`. tsgo: `internal/core/arena.go`.
- **Node factory + visitor**: arena-backed factory methods with update-if-changed
  structural sharing; callback `ForEachChild`/`VisitEachChild`. tsgo:
  `internal/ast/visitor.go`. (Issue #18: no multi-threading yet.)

## Binder / resolver / checker (semantic front end)

- **Symbols on the Node struct**: the binder attaches `Symbol *Symbol` and
  `Locals SymbolTable` directly to the shared `Node` struct (the TS build sets
  `node.symbol` / `node.locals` ad hoc). `SymbolTable` is `map[string]*Symbol`;
  `SymbolFlags` is a bitset (`type SymbolFlags int` + `1 << iota`).
- **Module-level state -> struct or package var**: the TS binder uses module-level
  `let file/parent/container`; ported as a `binder` struct threaded through the
  walk. The resolver's TS module-level `WeakMap` memos and `resolvingSupertypes`
  guard become package-level maps keyed by `*Node`/`*Symbol` (faithful to the TS
  module scope; safe because keys are pointer-identity and reparses make fresh
  nodes). The checker instead holds its caches on a `Checker` struct (it is
  per-program, created by `NewChecker`).
- **Neither memo is ever invalidated, and the package-level ones are not
  goroutine-safe**: the nodes of a file that was NOT reparsed keep their links
  and cached types after another file changed or was removed. A long-lived
  host that mutates the program between queries (the MCP server) calls
  `compiler.ClearResolutionLinks()` and builds a fresh `NewChecker` after every
  change (`resetChecker` in `internal/mcp/server.go`), and because the link
  maps are process-wide it serialises every use of the front end behind one
  lock, even across separate `Program`s.
- **WeakMap -> map keyed by pointer**: `WeakMap<Node, X>` becomes `map[*Node]X`.
  A "null = resolved to nothing" sentinel becomes a small `{val, computed bool}`
  entry struct so a cached nil is distinct from "not yet computed".
- **The Type model is a tagged union like Node**: one `Type` struct with a
  `TypeKind` discriminator and per-kind fields (`checker_types.go`), not an
  interface hierarchy - mirrors the AST `Node`/`data` choice. `errorType` /
  `nullType` are shared singletons; primitives are interned in a package map.
- **Duck-typed field reads -> explicit kind switches**: the TS checker reads
  `declaration as {typeParameters?, extendsType?, ...}` generically; Go ports
  these as helper funcs (`nodeTypeParameters`, `checkerSuperTypeNodes`,
  `nodeModifiers`, `declarationParameters`) that switch on `node.Kind` and call
  the typed `As*()` accessor.
- **Closures returning an object -> struct with methods**: `createChecker`
  returns an object capturing locals; ported as a `Checker` struct whose ~40
  closures become methods, with the shared `program`/caches as fields.
- **JDK stub**: `jdkstub.go` is generated from `jdkStub.ts` - the synthetic JDK
  Java sources are copied verbatim into Go raw-string consts and registered as
  project files via `LoadJdkStub`. Regenerate by re-running the conversion if the
  TS stub changes.
- **services/nodeAtPosition**: lives in the compiler package for now (it is a
  pure AST utility the resolver/checker tests need); it can move when the
  language-services layer is ported.

## Language services + LSP server

- **LSP types are hand-rolled** (`internal/lsp`), like tsgo - no external LSP
  library. `protocol.go` mirrors the vscode-languageserver request/response
  shapes with `encoding/json` struct tags; `omitempty`/pointer fields reproduce
  the "absent vs present" distinction the TS optional properties carry.
- **JSON-RPC connection** (`internal/lsp/conn.go`): a `Content-Length`-framed
  reader/writer with `OnRequest`/`OnNotification` handler maps, single-threaded
  dispatch (issue #18 defers concurrency). Handlers return `(any, *ResponseError)`;
  a nil result marshals to JSON `null` (matching the TS `return null`).
- **Services take the compiler types directly**: the `services` package operates
  on `*compiler.Node` / `*compiler.Checker` / `*compiler.Program` and returns
  offset-based, position-free results (`TextChange{Start,End,NewText}`,
  `SemanticTokenEntry{Offset,...}`); the server converts offsets to LSP
  line/character at the boundary via `compiler.ComputeLineStarts`. This keeps the
  service logic pure and unit-testable, exactly as `src/services/*` split it.
- **Closures-returning-handlers -> methods on a Server struct**: `startServer`'s
  closure state (program, checker, config, inlay settings, dep-lens cache)
  becomes `Server` fields; each `connection.onX` closure becomes an `onX` method
  registered in `register()`.
- **Ported-from-TS exports**: when a service needs an internal compiler helper
  (`typeToString`, `skipTrivia`, `entityNameToString`, `isValidIdentifier`),
  export a thin `PascalCase` wrapper rather than duplicating it - keeps the one
  implementation authoritative.
- **In-process server test**: the TS build has no server test (the services are
  tested directly), but the Go port adds one - two `io.Pipe`s with a background
  drain goroutine so the synchronous pipe never blocks the server's diagnostic
  writes; it drives a real initialize/hover/completion/rename round-trip.
- **Type / call hierarchy re-resolve from the item, not a data payload**: the
  hierarchy requests are split into a pure service module (`type_hierarchy.go`,
  `call_hierarchy.go`) like the others; rather than stashing symbol identity in
  the LSP item's opaque `data`, the supertypes/subtypes/incoming/outgoing calls
  re-resolve the symbol from the identifier at the item's `selectionRange` start.
  `TypeHierarchyItem` / `CallHierarchyItem` are hand-rolled in `internal/lsp` like
  the rest. Both backends do this identically.
- **Mutable server state: TS closures capture bindings, Go uses struct fields.**
  For the config/classpath live reload, the Go servers rebuild by reassigning
  `s.program`/`s.checker`; the TS mirror only needs `const` -> `let` on the same
  bindings - every closure reads the binding at call time, so no holder object
  or re-registration is required. Same shape both sides, one-line diff in TS.
- **"Needs the unported X" comments rot**: when a port lands out of order, any
  workaround written against a then-missing piece (and its comment) must be
  revisited once that piece lands. The MCP/LSP servers skipped classpath loading
  "because the classfile reader is unported" long after `compiler.LoadClassPath`
  existed (issue #40). After porting a subsystem, grep for "unported" and rewire
  the callers that degraded around it.
- **LSP columns: code points inside, UTF-16 on the wire where it bites.** The
  server's columns count code points (`compiler/linemap.go`), while clients
  count UTF-16 code units (the protocol default; no other encoding is
  negotiated). The two differ only past the Basic Multilingual Plane, but where
  the server rewrites text that difference corrupts it, so those paths speak
  UTF-16: incremental `didChange` ranges are read in UTF-16 (`utf16Offset`),
  and formatting edits are cut at line starts (column 0 in any encoding) with
  only the end of an unterminated last line given in UTF-16 units - a client
  counting code points gets a larger value and clamps it to the line end, as
  LSP's Position allows. Prefer edits at line boundaries when a feature can.
  Known gap: everything else (request positions, diagnostics, rename and
  code-action edits) still counts code points, wrong on a line with a
  character past the BMP.
- **Partial formatting: let the formatter judge.** Range formatting diffs the
  whole file against the formatter's output and keeps the hunks on the range,
  but a hunk is not always independent: the diff shows a moved line (a sorted
  import, an annotation joined onto its declaration) as a deletion here and an
  insertion there. So `lspserver/formatting.go` grows the chosen hunks until
  both the text with only them applied and the text with only the rest
  applied format to the same output; a split move fails one side (lost code,
  or a repeat the formatter may silently drop, as it does for imports). A
  sweep over the formatter fixtures with a range at every line checks it.
- **Completion: what only a typed prefix selects.** The types of packages a
  file does not import (the items that add their import) are the whole index
  without a filter, so `services.GetCompletions` offers them only behind a
  typed prefix (the simple name starts with it, case ignored). A list asked
  for at a blank leaves them out and says `Incomplete` (`isIncomplete`), so
  the client asks again once a letter is typed; a list for a prefix is
  complete, since typing on only narrows it, unless more than 100 types
  match: it then holds the exact matches (case ignored) and after them the
  first by simple name, 100 in all, and says `Incomplete` too. The services
  layer always
  renders snippets (a call with a placeholder per parameter, the templates);
  the server drops them, and the templates with them, for a client without
  `snippetSupport`.
- **Only a public type is imported, and a stub says which are.** The types
  to import and the add-import quick fix keep to the types declared
  `public` (`services.isPublicType`). A class file stub is Java source the
  reader writes, so it has to keep a top-level class's access: public only
  with `ACC_PUBLIC`, package-private otherwise (a nested stub stays
  public). The synthetic JDK stub (`jdk:` file names)
  writes most of its types without `public` and counts as public API whole.
- **Is the cursor in text? Rescan, do not ask the tree.** Comments are
  trivia (no node) and an unterminated literal runs to the line or file end,
  so `GetNodeAtPosition` cannot tell. `inCommentOrLiteral` scans the file
  with the compiler's own scanner: the comments in the gap between a token's
  full start and its start, then the token if it is a string, character or
  text block literal (`Unterminated` says whether its end counts). A
  hand-written scan would have to get escapes, text blocks and `//` inside
  strings right once more. Completion asks it before anything but the
  resource paths of a `getResource("|")` string, before even a dot
  (`"see www.|"` is no member access).
- **Overloads in completion: a member hides only what it overrides.** One
  item per method declaration, the type's own first, then its supertypes';
  a supertype's declaration is left out when a kept one of another type has
  the same parameter types (raw, resolved: a class's method implements an
  interface's that way too, JLS 8.4.8), or when the kept one's type is a
  subtype of its type and has a reference type where it has a type variable
  of its type (completion substitutes no type arguments, so
  `String.compareTo(String)` hides `Comparable.compareTo(T)`, but `put(int)`
  does not hide `Box<T>.put(T)`). A method's own type variable counts as its
  erasure, an unresolved type matches nothing, a private method of a
  supertype is no member, and every item reads its own `@Deprecated`.
- **A code lens command is the client's.** The server only names it
  (`cappu.run`, `cappu.debug`, `cappu.runTest`, `cappu.debugTest`,
  `cappu.showReferences`) with
  plain JSON arguments (the document URI first); the VS Code extension
  registers and contributes each, turning the arguments into what VS Code
  wants (a `cappu` launch configuration, a task running `cappu test`: a
  terminal started on a process closes when the process exits, output and
  all, a task's terminal stays). A
  test in `vscode-extension/` reads every `"cappu.*"` string of the non-test
  `lspserver` sources and fails when one is not contributed or registered.
  Another client has no such commands, so the server sends the run lenses
  only when `initializationOptions.runLenses` asks for them (the extension
  sets it).
- **A document's project is the nearest `cappu.json` above it.** The
  server's config is the one of the directory `cappu lsp` started in
  (`config.Load("", cwd)`, defaults when there is no file, never nil), and
  the VS Code extension starts it in the cappu repo, not in the user's
  project. So whatever depends on the document's project (where the run
  lenses go: its `sourcePaths`, its `src/test/java`) loads the config from
  the document's own directory upwards, and compares paths with their
  symlinks resolved (`realPath`, which also copes with a file not on disk).
  A test builds the server config with `config.Load("", otherDir)`, as
  `main.go` does, never with a config of the document's project.
- **A type's name is two symbols.** The binder merges every member named like
  its type into one member symbol: the constructors, and a method, field, enum
  constant or record component (with its accessor) of that name. Constructor
  declarations resolve to it, and so does the type's simple name used as an
  expression qualifier in its body or a subtype's (`Foo.N`, `Foo.this`,
  `Foo::new`: the scope lookup meets the member before the type, though
  constructors are not inherited and the `Foo` in a subtype may be another
  type), the `Foo` of `import static p.Foo.*`, and labels, case labels and
  annotation elements of that name in the type's body. Anything that edits
  every use of a type (`lspserver/rename_files.go`, `resolveForRename`) must
  sort that member's uses by what they name (constructor, method, variable, a
  type: resolve that one again as a type, with its qualifier; or nothing) and
  take the right ones along. The root fix belongs in the resolver (JLS 6.5.2
  tries variables, then types; only a type may precede `.this`, `.super` and
  `::new`).

## Emitter-domain library pieces (without the bytecode emitter)

The bytecode emitter (`bytecode.ts`, ~294KB) stays a stub per issue #18, but its
self-contained helpers port independently:

- **Zip read/write -> `archive/zip`** (`internal/compiler/zip.go`). The TS build
  hand-rolls stored-only entries to avoid a write-side `node:zlib` dependency;
  Go has `archive/zip` in the standard library, so `WriteZip` uses `zip.Store`
  (reproducible) and `ReadZipEntries` returns `nil` for non-zip bytes (the TS
  `undefined`). Lazy `ZipEntry.Read()` mirrors the TS lazy `read()`.
- **Classfile reader** (`internal/compiler/classfile_reader.go`, port of
  `classfileReader.ts`): a constant-pool/header/member parser plus a
  `signatureReader` (JVMS 4.7.9 generic signatures) that regenerates a Java stub
  source. It depends only on the zip reader and `Program.AddProjectFile` - not on
  emission - so it ports cleanly. The descriptor/signature scanners are written
  with bounds-safe `charAt` (returns 0 past the end, like TS `?? ""`) so a
  truncated/hostile signature terminates instead of looping (cappu#70).
- **Testing emitter-domain readers with no JDK at runtime**: the TS test feeds
  the reader bytes from *our* emitter (so no JDK). With the emitter stubbed, the
  Go test instead reads committed `.class` fixtures compiled once with `javac`
  into `internal/compiler/testdata/classfiles/` - the test itself needs no JDK.
  Where the TS test re-emits a consumer to prove the stub resolves, the Go test
  checks the stub registers in the global index and the consumer type-checks with
  zero `GetSemanticDiagnostics` (the emitter is not involved).

## Bytecode emitter (bytecode.ts -> bytecode.go)

The 7,917-line JVM bytecode backend is ported and produces **byte-identical**
output to the TS reference (verified against the committed `.class` baselines in
`test-fixtures/emitter/emit-baselines`, no JDK needed).

- **generateBody -> a `bodyGen` struct.** The TS `generateBody` is one giant
  function whose ~40 nested closures share mutable state (the `code` buffer, the
  typed operand `stack`, `locals`, `assigned`, `activeLocals`, label fixups,
  break/continue/finally stacks). In Go that shared state becomes the fields of a
  `bodyGen` struct and every closure becomes a method on it. A top-level
  `generateBody(method, cp, program, checker, thisInternalName, opts)` builds the
  struct, runs the body, backpatches branches, and serializes the StackMapTable.
- **Optional/positional TS params -> a `bodyGenOptions` struct.** generateBody's
  dozen optional trailing parameters (ctorSuper, fieldInits, lambdaSpec, enumCtor,
  ctorPrologue, ctorLeading, ...) map to fields of one options struct; "" / nil /
  false stand in for `undefined`.
- **`throw new UnsupportedEmit()` -> `panic(unsupportedEmit{})` + recover.** The
  degrade path (emit a verifiable placeholder for an unhandled construct) is a
  `defer`/`recover` that only swallows `unsupportedEmit` and re-panics anything
  else - the exact semantics of the TS `catch (e) { if (!(e instanceof ...)) throw }`.
- **Insertion-ordered maps where javac's order is observable.** `computeInnerClassInfo`
  returns an `innerClassMap` (slice of keys + map) because the InnerClasses
  attribute order depends on declaration order, which a Go `map` would randomize.
- **Float/long bit layout:** `math.Float32bits`/`Float64bits` and
  `uint64(int64)` reinterpretation reproduce the TS `DataView.setFloat32` /
  `BigInt.asIntN` constant-pool encoding exactly. Modified-UTF-8 iterates UTF-16
  code units (`utf16.Encode`) to match the TS `charCodeAt` loop byte-for-byte.
- **Synthetic AST nodes** (a `<clinit>`, a default/compact constructor) are built
  with `&NodeFactory{}` (`NewMethodDeclaration`/`NewConstructorDeclaration`/
  `newToken`) rather than faked - generateBody reads real `.Kind`/`.Body` fields.
- **Name clashes with existing package symbols:** the emitter's `methodBody`,
  `numericCat`, `isStringType` collided with test helpers / checker functions;
  renamed to `compiledMethod`, `numericCat` (the unused brand type was removed),
  and `exprIsString`. Access flags (`accPublic`...) are shared with
  classfile_reader.go.
- **Multi-class emit results.** Where one TS emit function returns several classes
  (`emitEnum` now returns the enum plus one `E$N` per constant body), the Go twin
  returns `[]EmittedClass` and the driver spreads it (`append(result, emitEnum(...)...)`).
  Enum constant bodies reuse the anonymous-class machinery (`emitSynthCtor` with an
  added `accessFlags` arg for the private forwarding ctor; the shared `bodyClassName`
  numbers anonymous classes and enum bodies in one per-enclosing-type counter).
- **Annotations (`annotations.go`).** The element-value encoder (JVMS 4.7.16.1)
  ports directly; the only adaptations are Go-isms: reuse the existing
  `parseIntLiteral` (returns `uint64` - wrap to `int32`/`int64` and apply the sign
  yourself) and `lastSegment` rather than redeclaring them, and resolve an enum
  element's type via `ResolveTypeEntityName(receiver, ...)` instead of fabricating a
  TypeReference node. Optional TS params (the class-level `annotations?: {...}`
  bag) become an `*annotationSource` struct passed to `buildClassAttributes`, nil
  for synthetic classes. Element-value tags are picked from the element's declared
  type (resolved from the source `@interface`) with a literal-form fallback, so
  `byte`/`short`/`char` vs `int` and the enum/`Class`/annotation reference cases
  byte-match javac. Verified by emitting the shared `AnnAll` baseline byte-for-byte.

## Debug adapter: JDWP client + DAP server (services/dap -> internal/dapserver)

`cappu dap` bridges the Debug Adapter Protocol to JDWP (the JVM debugger wire
protocol). Both wire protocols are hand-rolled on both sides (no
`@vscode/debugadapter`, no `google/go-dap`, no JDWP library) so the two builds
stay byte-comparable, like the LSP pair.

- **8-byte binary IDs: TS `bigint` -> Go `uint64`.** JDWP sizes its reference IDs
  (objectID/methodID/...) per the VM's `IDSizes` reply (up to 8 bytes). The TS
  codec reads them as `bigint`; Go uses `uint64` (simpler, no boxing). The
  ID-size-aware reader/writer (`internal/jdwp/idcodec.go`) loops byte-by-byte
  rather than `binary.BigEndian.Uint64` because the width is dynamic.
- **DAP transport = the LSP transport.** `internal/dap/conn.go` is
  `internal/lsp/conn.go` retyped to DAP's envelope (`seq`/`type`/`request_seq`/
  `command`/`event` instead of JSON-RPC `id`/`jsonrpc`); same `Content-Length`
  framer and `readMessage`. Handlers return `(any, error)`; a returned error
  becomes a `success:false` response carrying `err.Error()`.
- **TS single event loop -> Go mutex + event goroutine (the key concurrency
  trap).** In TS, DAP request handlers and JDWP event callbacks both run on the
  one event loop, so they never race. In Go they run on different goroutines (the
  DAP read loop vs the JDWP read goroutine). Serialize them with one `sync.Mutex`
  on the `Session` **plus** a buffered event channel: the JDWP `OnEvent` callback
  only does `s.eventCh <- data` (never takes the lock), and a dedicated
  `processEvents` goroutine drains the channel and handles each event under the
  mutex. This avoids the deadlock where a request handler holds the lock while
  awaiting a JDWP reply and the JDWP read goroutine blocks in a lock-taking event
  callback (so the reply is never delivered). The channel decouples them.
- **`initialized` after the response:** the DAP `initialize` reply must precede
  the `initialized` event. TS used `setImmediate`. A `go s.conn.SendEvent(...)`
  does not guarantee it (the goroutine can win the write), so the handler asks
  for it with `conn.AfterResponse(...)`, which `dispatch` runs once the response
  is written.
- **Resume only after the VM's start event.** With `suspend=y` the JVM suspends
  itself with its `VMStart` event, some time after the JDWP handshake. A
  `VirtualMachine.Resume` sent before that is lost and the program never runs
  (seen as a 30s test timeout under load). The session remembers the request
  (`resumeAtStart`) and resumes when the event arrives; the JDWP client keeps
  events that arrive before `OnEvent` is registered. The same goes for a
  `configurationDone` that arrives before `launch`. `terminated` is sent only
  by the wait on the process, after the output is drained, never on `VMDeath`.
- **Attach: a running VM sends no start event and needs no resume.** A JVM
  started with `suspend=y` sends `VMStart` after the handshake, like a
  launched one; one started with `suspend=n` and attached to later sends
  none. The session does not tell them apart: `configurationDone` waits for
  the start event as after a launch, which for a running VM never comes. A
  resume there would be wrong anyway: it is VM-wide and would take away the
  suspension of a breakpoint hit between the attach and `configurationDone`.
  `disconnect` sends `VirtualMachine.Dispose` in place of `Exit`: the agent
  clears the event requests and resumes the threads the debugger suspended,
  as often as needed. The dial and the handshake get a deadline, since a port
  that accepts but does not speak JDWP leaves the handshake read waiting
  forever. That wait runs off the request loop (`RespondLater`), which
  handles one request at a time: a `disconnect` meanwhile cancels its
  context, which ends the dial and, through `context.AfterFunc`, the
  handshake read (a deadline of now). A connection that lands all the same
  gets what the disconnect asked for: `Dispose`, or `Exit` for
  `terminateDebuggee`. `terminated` follows `Client.Done`, as
  for a program in a terminal.
- **A test launch builds like `cappu test`, in a tree of its own.** `cappu
  test`, the Run test lens and the build server wipe `.cappu/test-build`
  (`CompileTests` removes `test-classes` first) while a debuggee would run
  from it, so the test launch passes `DebugTestConfig(cfg)`, a copy of the
  config whose `TestBuildDir` (no JSON field) is `test-build` in the
  session's tree (below); every path of the `testing` package follows it,
  and `cappu clean` removes it with `debug-build`. The main
  classes go to its `classes` through `compile.RunCompile` (resources and
  annotation processors as for `cappu test`), with `Options.DebugInfo`, which
  also forces javac like every debug build; the test classes through
  `testing.CompileTests` with `-g:source,lines,vars` in front. Frames of test
  classes find their source because `sourcePathForClass` looks in
  `src/test/java` after the `sourcePaths`.
- **Every debug session builds in a tree of its own.** A build server opens
  a session per `debugSession/start`, and a second `cappu dap` may run next
  to the first: with one `.cappu/debug-build` the second launch rebuilt the
  classes the first one's program ran from, and the debug compile wrote the
  annotation processors' output to `.cappu/generated-sources`, as the build
  server's own compile did at the same time. `Run`/`RunLaunch` hand the
  session `sessionConfig(cfg)`, a copy whose `DebugBuildDir` is a directory
  `os.MkdirTemp` makes below `.cappu/debug-build` (`session-*`; a name from
  the pid is not unique: another PID namespace, a reused pid) and whose
  `GeneratedDir` (both no JSON field, like `TestBuildDir`) is that tree's
  `generated-sources`; `processors.GeneratedRoot` follows the latter, so
  every path of the compile does. `Session.end` removes the tree, after the
  launched program is gone (Windows keeps the files a process runs from)
  and before the disconnect is answered: VS Code never closes the adapter's
  stdin, it ends the adapter right after that answer (SIGTERM, `taskkill /F`
  on Windows), so a cleanup after `conn.Run` never ran there. `cappu dap`
  also turns the first SIGTERM, SIGINT or SIGHUP into the end of its input
  (`endOnSignal`, an `io.Pipe` in front of stdin or the TCP connection), so
  a signal without a disconnect ends the session as a closed input does:
  the launched program ends and its tree goes. It then exits with 128 plus
  the signal's number, as a shell reports a process the signal ended; VS
  Code treats that like the null exit code a SIGTERM kill gave before (any
  code but 0 is an adapter that did not exit by itself). The session
  keeps the path it made and removes nothing without one (an empty path
  would resolve to the project). A per-session tree, not the build server's
  build lock: `buildTarget/run` and `buildTarget/test` hold that lock while
  their program runs, so a debug launch would wait for them to end. Debug
  builds no longer refresh `.cappu/generated-sources` for the LSP (`cappu
  compile` and the build server's compile do). Source lookup keeps the
  project's `.cappu/generated-sources/sources` as a root next to the
  session's, for the classes of an attached VM.
- **`StdoutPipe`/`Wait` ordering:** the debuggee's stdout/stderr are pumped to DAP
  `output` events by two goroutines; a `sync.WaitGroup` waits for both to hit EOF
  **before** `cmd.Wait()` (Go forbids `Wait` before pipe reads complete). EOF
  comes when every writer is gone, and a process the program started with
  its output (`inheritIO`) is one: after killing the program, `Session.end`
  closes the read ends itself, so the pumps end and the wait for the program
  ends once it is reaped, not when that process ends.
- **A reverse request cannot be awaited on the read goroutine.** `runInTerminal`
  goes from the adapter to the client, and the client's response is read by
  `Conn.Run`, the goroutine every handler runs on: a handler that waits for it
  waits forever. `conn.SendRequest` blocks and is for other goroutines; the
  `launch` handler takes its own response with `conn.RespondLater()`, returns,
  and a goroutine sends the reverse request, waits, and answers the launch.
  That goroutine must not hold the session mutex while it waits, or the next
  request (`setBreakpoints`) blocks the read goroutine on the mutex and the
  response is never read. Requests therefore do arrive during such a launch:
  breakpoints are kept for the attach, a `configurationDone` is remembered, a
  `disconnect` closes the listener and sets a flag the launch checks.
- **A program in the client's terminal: the adapter listens, the JVM
  connects.** Its stdout is the terminal's, so the "Listening ... at address"
  line cannot be read. The adapter opens a loopback listener and passes its
  port in `-agentlib:jdwp=transport=dt_socket,server=n,address=127.0.0.1:<port>`;
  `jdwp.Attach` on the accepted connection handshakes as usual (the debugger
  writes `JDWP-Handshake` first either way). The process is not our child, so
  that connection is also the only way to see it end (`Client.Done`) and to end
  it (`VirtualMachine.Exit`): a run without debugging in a terminal gets the
  agent too, with `suspend=n` and no event requests. There is no exit code.
- **Step filters: `ClassExclude` on the step request, and a second step for
  what JDWP cannot filter.** `dapOptions.stepFilters` become `ClassExclude`
  modifiers of the `SingleStep` request, so the VM itself runs through the JDK.
  The exclusion is per location, not per call: code a filtered class calls is
  stopped in unless it is filtered too (drop `jdk.*` and a `stepIn` on
  `Integer.parseInt` ends in `jdk.internal.util.Preconditions`). JDWP has no
  filter for synthetic methods, so a step that ends in one (a bridge method)
  is requested again with the same depth and the VM resumed, without a
  `stopped` event. `lambda$...` methods are synthetic too and are the user's
  code: they are exempt. A step that ends at a location without a line (a step
  leaving a lambda's body returns into the hidden `Outer$$Lambda` class the JVM
  spun, or into a `-g:none` dependency that called the lambda) is requested
  again as a step **out**: without line numbers JDWP ends a line step after
  every bytecode instruction, so "the same depth again" costs a round trip per
  instruction of whatever loop that frame runs. A step ends after a return at
  the instruction following the call, which is the next line when the call
  was the line's last instruction, so the step out needs no step after it. A
  step request lives until it is cleared, also when a breakpoint inside the
  method it steps over (in a filtered class too) stopped the thread first:
  then it ends later, after a `continue`, with a `stopped` nobody asked for.
  So a stop of the stepping thread (`stepThread`), and a `pause`, clear it;
  another thread's stop leaves it under way.
- **DAP lines and columns are the client's.** `initialize`'s `linesStartAt1`
  and `columnsStartAt1` (true when absent) set `firstLine` and `firstColumn`.
  A breakpoint's line is converted on the way in and on the way out
  (`clientLine`), as is a frame's; an unknown line (0) stays 0, and
  `Breakpoint.line` has no `omitempty`, since 0 is a line for such a client.
- **`-g` loses to `-g:none`, `-g:source,lines,vars` does not.** javac treats
  `-g` and `-g:<kinds>` as two options, and `-g:none` or `-g:lines` among
  `javacOptions` beats a plain `-g` in either order. The debug build passes
  the spelled-out form, which wins in either order.
- **A frame outside the project gets a `sourceReference`.** `sourcePathForClass`
  finds files under the source roots (the source paths, `src/test/java` and
  the processors' generated sources), by package path or, since javac does
  not insist on it, by file name and `package` declaration (an index of the
  roots built once); for anything else `librarySourceOf` hands out one
  reference per text and session (a file of a sources jar or `src.zip`, or a
  top-level class decompiled) that the frames of its classes share, and the
  text is read lazily. The top-level class of a nested, local or anonymous
  one is the one the classes' own `InnerClasses` entries and
  `EnclosingMethod` lead to (`outermostClass`), not the name before a `$`,
  which a top-level class's name can have too. A class in one of the project's own class directories (the
  debug build's, the test launch's, `cappu test`'s and `cappu run`'s, compared
  with symlinks resolved) is never decompiled: when its file is not found it
  has no source, not a stand-in with other lines. After an attach the class
  path is the entries of the VM's (`VirtualMachine.ClassPaths`, relative
  entries below its `user.dir`) that exist here when the host is a loopback
  one, which a container's forwarded port or an ssh tunnel also is, then the
  project's test class path. The first jar holding a class is the one it
  loads from; a later jar's sources jar serves only when that jar's entry for
  the class has the first's CRC32 (a fat jar copies the class unchanged,
  another version of the dependency does not), else the first jar's class is
  decompiled. The adapter's JDK serves JDK sources only when its `release`
  file's `JAVA_VERSION` is the version `VirtualMachine.Version` reports,
  which is `java.version`, not `java.vm.version` (both cut at the first `+`
  or `-`). JDK 8 has neither `lib/src.zip` nor `jmods/`: its frames get no
  source. The class's jars come from an index of every class-path jar's
  entries and their CRC32s, built once (`zip.OpenReader` reads only the
  central directory), not from opening jars per frame. A jar maps to its
  locked package by the path `cappu install` gives it, the package to its
  sources jar by `install.StorePathFor` with the `sources` classifier;
  nothing is fetched. A JDK's `src.zip` keeps each file below its module's
  directory since JDK 9, so its entries are indexed by the path after a
  dot-named first segment. The class reader and the decompiler run on
  whatever a jar holds, and `dap.Conn` recovers no handler's panic: one while
  reading the text is the `source` request's error, one while finding it (in
  `stackTrace`) means no source (`recover` in `librarySource.read` and
  `findLibrarySource`), as in the MCP `decompile` tool.
- **A decompiled text's lines are the ones its frames, breakpoints and steps
  speak (#78).** `librarySource.load` reads the text and its `LineMap` from
  one `cli.DecompileToSourceMapped` call with the siblings the served text is
  decompiled with, and keeps both. A frame's line is the text line of its
  LineNumberTable line, else of the closest instruction before it in the code
  (not the closest line above: a for loop's update is compiled after its body) whose
  line the map has, else 0 (`textLine`). A `setBreakpoints` by
  `sourceReference` turns each method's line table into text lines
  (`textLines`, dropping the lines the map lacks) and then binds as in a file:
  one location per method on the line, the move to a later line by
  `sourceScopes` of the decompiled text, the classes the map names bound as
  they load (a ClassPrepare by name each). Bridge methods are skipped: their
  line is the class's (a decompiled text writes some bridges, whose lines
  then bind nothing). A step in a decompiled frame goes on (`continueStep`)
  while it is in the frame it began in (method and stack depth) on the text
  line it began on (`textStep`): JDWP stops at every line of the class's own
  source, which the text can show on one.
- **A stack trace decompiles outside the session's lock, at once, and the
  process keeps the texts.** `onStackTrace` takes the frames of the requested
  window under `s.mu` (`stackFrames`), loads their distinct decompiled texts
  concurrently without it (`loadTexts`, up to `GOMAXPROCS` at a time; each
  `librarySource` guards its loaded fields with a mutex of its own), then
  maps their lines under the lock again. A text and its `LineMap` are kept
  process-wide in `decompiledTexts` (a `sync.Once` each, at most 1000) by
  `librarySource.cacheKey`: the jar's path, size, mtime and the release it is
  read for, or a class directory's top class file's path, size and mtime, or
  the JDK home and the CRC32 of its `release` file, plus the top-level class.
  A jar is read once per session (`classesOfJar`; `compiler.Jar.Read` is safe
  for concurrent use), and the session's one reader of the JDK image takes
  one class at a time (`jdkClasses`; `JdkImage` is not safe for concurrent
  use). What is left is the biggest text: picocli's `CommandLine` in the
  JUnit console launcher (818 KB of text) takes about a second to decompile
  and format, several under `-race`.
- **A decompiled text is the class file's it was decompiled from, not every
  class of that name.** Another class loader can load other code under it:
  `isTextClass` checks that each method with code of the class file is there
  as loaded, by name and signature, with the same lines in the order of the
  code (`lineOrder`: the line table sorted by code index, without duplicate
  entries); a method JDWP has no table for (ABSENT_INFORMATION) matches only
  one without a LineNumberTable. Not the code indexes or the code length: a
  java agent that instruments the class (JaCoCo, an inline mock maker, an APM
  agent) moves the code, not its lines. A class that fails gets no source for
  its frames (the reference is kept per class) and `bindClasses` skips it;
  the same bytes in two loaders pass in both.
- **`setBreakpoints` answers one `Breakpoint` per requested one**, which DAP
  pairs by index: a request that cannot bind any (a `-sources.jar` or
  `src.zip` text, an unknown `sourceReference`, a `source.name` that is not
  the reference's text) gets that many unverified ones with a `message`.
- **`ThreadReference.Frames` rejects a range past the stack** (INVALID_INDEX, INVALID_LENGTH),
  so `stackTrace` paging asks `FrameCount` first and clamps `startFrame` /
  `levels` to it; the count is also `totalFrames`.
- **`dapserver` imports `cli`** (`SelectMainClass` / `DetectMainClasses`, like
  `bspserver`), so `cli` must not import `dapserver`: `cappu dap` is wired in
  `cmd/cappu`, and `cli/clean.go` spells the debug build's path out.
- **`ResolveJava` parity fix.** The Go `testing.ResolveJava` only matched the
  javac sibling when javac contained a slash; the TS `resolveJava` realpaths a
  bare `javac` via PATH first. Reconciled (PATH lookup + `EvalSymlinks` + sibling
  `java`) so a system whose `javac` (JDK 25) and default `java` (JDK 21) differ
  runs the debuggee with the compiling JDK - otherwise the JVM throws a
  `LinkageError`/`UnsupportedClassVersionError`. The debugger surfaced a latent
  `cappu test` divergence.
- **A source file is many classes; bind breakpoints per class, by source
  name.** Nested, anonymous and local classes and secondary top-level types are
  class files of their own that load later. `bindSource` asks for a
  `ClassPrepare` with a `SourceNameMatch` modifier (the file's base name; HotSpot
  has `canUseSourceNameFilters`, the class name patterns are only the fallback)
  and binds every loaded class whose package and `SourceFile` attribute match.
  Register the request **before** `AllClasses` so a class loading in between is
  not lost, and resume **once per composite**: a class matching two
  `ClassPrepare` requests yields two events in one composite that suspended the
  VM once.
- **Line tables cannot say which method a line is in; the parser can.** A
  method header or blank line has no line table entry, so "move the breakpoint
  to the next line of the same method" needs the source: `sourcescopes.go`
  parses the file with `compiler.ParseSourceFile` and compares the innermost
  method/lambda/class body around each line. `Node.Pos` includes leading trivia;
  `compiler.SkipTrivia` gives the first token. A line that starts in a method
  can still hold a nested class's code, so a moved breakpoint also checks the
  JVM method name against the declaration (`<init>`, `lambda$...`) and, among
  the methods left (a lambda in a lambda), takes the one whose line table spans
  the most lines: the enclosing one.
- **JDWP values: tagged or untagged depends on the command.** `StackFrame`
  get/set and the `GetValues` replies are tagged; `ObjectReference.SetValues` /
  `ClassType.SetValues` and primitive array regions are untagged (the width
  comes from the field or the region's one tag). The VM does **not** type-check
  an object written with `SetValues`, so the adapter must (a `String` into a
  `Point` field is accepted and corrupts the heap). `javac -g` records `this`
  as local slot 0: drop it from the locals when showing
  `StackFrame.ThisObject`. Never reuse a `variablesReference` number after a
  stop: a stale one would name (and `setVariable` would write) another object.
- **`InvokeMethod` un-suspends a thread; four things follow** (`invoke.go`).
  (1) The reply comes when the method returns, which with
  `INVOKE_SINGLE_THREADED` it may never do (a suspended thread holds the lock
  it needs), and an invocation cannot be cancelled: send it with
  `Client.SendAsync` and bound the wait. The reply still comes some day; the
  VM suspends the thread again **before** it sends it, so if the client has
  resumed the program meanwhile, a `ThreadReference.Resume` on that late reply
  is what keeps the thread from staying suspended forever. (2) The method's
  events (a `ClassPrepare` with `SuspendAll` for a class it loads, a
  breakpoint in it) arrive while the handler holds the session mutex for the
  wait, and the method does not go on before they are handled and the VM is
  resumed: the wait selects on a notify channel and drains the event queue
  itself, and `processEvents` takes events off the queue only under the mutex.
  A `VirtualMachine.Resume` is right for them: it takes one suspension off
  every thread, the invoking one runs, the others keep the one of the stop.
  (3) The thread's `frameID`s are dead afterwards (INVALID_FRAMEID, error 30):
  a frame handle keeps its depth and is re-read (`freshFrame`). (4) The VM does
  not type-check invocation arguments any more than `SetValues` values, and
  an object only the debugger holds (a result, a `CreateString`) can be
  collected by the next invocation: check argument types against the
  parameter signatures, and `DisableCollection` such objects until the resume.
- **Every event with `SuspendAll` adds a suspension to every thread, and an
  invocation takes off one.** Two threads that hit breakpoints at the same
  moment each report their event, so both end up suspended twice, the second
  time whenever the VM gets to the second event: before, during or after an
  `InvokeMethod` for the first one's condition, which then never starts
  (timeout) or stops half way. Asking `ThreadReference.SuspendCount` first
  cannot be right: the answer does not say whether the second event's
  suspension is in it. The session counts instead (`Session.held`: +1 per
  `SuspendAll` composite it handles, -1 per `VirtualMachine.Resume`), takes
  `held - 1` suspensions off the thread before the call and one more for
  every other thread's composite that is queued or comes in during the wait
  (`ThreadReference.Resume`, right whether the method has not started, is
  half way or has returned), and puts them all back after it
  (`ThreadReference.Suspend`). Those composites stay queued until the call is
  over; handling one in the wait would answer it with a VM resume that
  resumes the invoking thread a second time, and the `Suspend` that puts its
  share back then holds a running thread for good (seen as a program that
  never ends, once in 15 runs). An event that stops nothing (a false
  condition, a logpoint, a caught exception the JDK handles) is answered with
  exactly one `VirtualMachine.Resume`.
- **A stop holds every other suspending event back until the client
  resumes.** The other thread's event that a call lets in (the `size()` of a
  summary is enough) is no stop of its own while the client looks at the
  first: handled, it took the first stop's frames away, sent a second
  `stopped`, and the one `continue` the client sends then took off one of two
  suspensions: the VM stayed suspended for good. So from a `stopped` (`Session.inStop`) such composites
  stay at the head of the queue (`Session.waiting`), the invocation code
  takes their shares off a calling thread as for any queued composite, and
  `continue`/a step resumes until `held` is 0 (a `pause` on top of a stop
  included) and hands them to `processEvents` with `conn.AfterResponse`: a
  `stopped` of one of them before the `continue` response would be overtaken
  by the client's own "continued". A held composite is matched against the
  breakpoints and filters in effect when it is handled, by its location and
  the kind of exception, not by its request id: the client sends a file's
  breakpoints again whenever one of them changes, which gives them new
  requests, and only a hit with no breakpoint left at its location passes. A
  step event passes when its request is not the one in effect: one step at a
  time, and the next one drops a step that another thread's stop came
  before, which would otherwise stop on every line. The late return of a call
  given up on sets the thread's suspend count (`ThreadReference.SuspendCount`)
  to `held` plus the queued composites that suspended the VM, what every
  thread has: a counter of releases missed the composites the call had taken
  off, which became stops later. The caveat of the bullet before holds there:
  a composite the VM has sent and that is not queued yet is in the count, and
  the thread is resumed once too often. That window is short and the path
  rare; without the count, the thread ran during every such later stop.
- **A hit count of `== n` is a JDWP `Count` modifier** on the breakpoint
  request (the VM stays silent for the first n-1 hits and the request expires
  after the n-th); every other form, and any hit count next to a condition, is
  counted in the adapter, because only it knows whether the condition held.
- **An exception event comes at the throw, so the thread's stack is the
  exception's stack trace.** `exceptionInfo` builds it from
  `ThreadReference.Frames` and reads the message from `Throwable.detailMessage`
  with `GetValues`; nothing has to be invoked.
- **A summary may only invoke what cannot block or reach user code.** The
  variables view renders every value on every stop, so `size()` runs only for
  an allowlist of JDK classes by exact runtime class name (`sizeInvocable`:
  no lock taken, no delegation to a wrapped collection, no user subclass),
  only when reading fields did not give the size, and only on a thread an
  event suspended. The thread to run on travels with the request in
  `Session.summaryThread` (0 for a hover) and with each `varNode`, because an
  object's children are asked for without a frame.
- **A Java expression is parsed as a field initializer.** The parser has no
  entry point for an expression, so the evaluator parses
  `class C{Object v=<text>\n;}` with `compiler.ParseSourceFile` and takes the
  one field's initializer; anything else in the tree (a second member from
  `1; int x = 2`) or any parse diagnostic rejects the text. The newline keeps
  a trailing `//` comment from eating the `;}`.
- **A class's methods in JDWP include javac's bridge methods; one overload
  is its name and parameters, not its signature.** An override with a
  covariant return type (`StringBuilder.append(Object)` returns
  `StringBuilder`, `AbstractStringBuilder`'s returns that) comes with a bridge
  (`ModBitBridge`) that has the parameters and the old return type. Told apart
  by the whole signature, the two looked like two overloads, each as specific
  as the other: every call of such a method was "ambiguous". The evaluator
  keys overloads by the parameter part and takes the first in the type chain,
  a non-bridge before a bridge.
- **JDWP "Listening" line is on stdout, not stderr.** `-agentlib:jdwp=...,server=y`
  prints `Listening for transport dt_socket at address: NNNNN` to **stdout**; both
  `launch.go`s parse it off stdout, then forward the rest of stdout as program
  output (safe because `suspend=y` means no program output until resumed).

## Build server: BSP rides the LSP connection (internal/bspserver)

BSP is JSON-RPC 2.0 with the same `Content-Length` framing as LSP, so the build
server reuses `internal/lsp.Conn` as is (no third transport next to
`internal/wire`). Its payloads stay `map[string]any`: the server only answers a
handful of methods, and typed structs for each would be the larger part of the
package. stdout is the protocol channel, so nothing the server calls may print
there - it uses the print-free `compile`/`testing` layers, never `cli.Run*`, and
a child process's output is split into lines as it arrives and sent as
notifications (`build/logMessage` for the JUnit run, `run/printStdout` /
`run/printStderr` for `buildTarget/run`). `bspserver` imports `cli` for
`SelectMainClass` / `DetectMainClasses`, so `cli` must not import `bspserver`:
`cappu bsp --install` lives in `cmd/cappu` and calls
`bspserver.WriteConnectionFile`. compile / test / run register with
`lsp.Conn.OnRequestAsync`: each runs on its own goroutine with a context that
`$/cancelRequest` (or the end of `Run`) cancels, so the read loop stays free to
deliver `run/readStdin` to the running program. They share the output tree and
the diagnostics bookkeeping, so a server mutex still runs them one at a time;
async buys responsiveness, not parallel builds. A cancelled request answers
normally with StatusCode 3 (BSP's Cancelled) rather than a JSON-RPC error, and
the child is killed through `exec.CommandContext`. That includes javac:
`compile.RunCompile` and `testing.CompileTests` take the request's context
(callers without one pass `context.Background()`), and a killed javac must
leave nothing a later build trusts. The main compile's classes get that for
free, since javac writes them into a temp dir that is copied out only after a
run that was not cancelled; the test compile writes in place, so it removes its
class dir when cancelled. One exception: with annotation processors javac
writes the generated sources (`-s`) in place, so a kill can leave them
partial. javac does not read them back in that run and the next processing
run regenerates them, but the language server may show them meanwhile.
`exec.CommandContext` kills only the direct child: a javac wrapper script's
own child keeps running and keeps stderr open, and `Wait` would wait for it,
so every javac command sets `cmd.WaitDelay`. That closes the pipe a second
after the kill, and it turns a run that exited 0 but left such a child behind
into `exec.ErrWaitDelay`, which counts as success. Testing a cancel needs javac to be provably busy: an annotation
processor (built by the test) that creates a marker file and then waits for a
release file never ends on its own, so a response proves the kill.

Structured reports (`build/taskStart` / `build/taskFinish` with
`compile-task` / `compile-report`, `test-task` / `test-start` /
`test-finish` / `test-report`) come from what the build already has, not
from a second channel. Per-test results are the JUnit launcher's legacy
junit-XML (`--reports-dir`, parsed by `testing.ReadReports`) read after the
run: live results would need a Java `TestExecutionListener` shipped and put
on the test classpath plus a channel back from the test JVM, and the
console output is meant for people. So test-start / test-finish arrive
together once the run ends, and the XML decides what BSP can tell apart: a
`<skipped>` with a stack trace is an aborted test (TestStatus skipped),
without one a disabled test (ignored), and a test's display name is the
`display-name:` line the launcher writes into each testcase's first
`<system-out>` (the `name` attribute is the legacy `param(int)[2]`; with
output capture on, later `<system-out>` elements hold what the test
printed). A
cancelled task finishes with
StatusCode 3 and no report (the killed launcher writes none), and a test
run takes its status once, before reading the reports, for both the
test-task and the answer, so a late cancel cannot answer 3 after a
test-report. Task ids are a per-session counter; a test's location is a
text match of its method in `src/test/java`, like `buildTarget/scalaTestClasses`.

`debugSession/start` serves `dapserver` on a loopback listener of its own,
one per request: it answers with `tcp://127.0.0.1:<port>`, accepts one
connection (a deadline, `debugAcceptTimeout`, closes the listener when none
comes) and runs `dapserver.RunLaunch` on it in a goroutine. The server keeps
each listener and connection (`debugSessions`) and, when `Run` ends, closes
them and waits: a session whose connection closes without a `disconnect`
ends like a disconnect would (a launched program ends, an attached one is
detached from), so no suspended JVM it launched outlives the server. The
listener has no authentication, the first connection gets the session, the
same exposure as a JDWP port or Bloop's adapter. What runs is decided by the
BSP request, not by the client's DAP `launch`, which Bloop's adapter also
treats as "start" (only `noDebug` is read). `RunLaunch` carries the
request's launch into the session, which replaces the client's arguments
with it. Metals is not such a client for Java: it sends
`debugSession/start` only when `debugProvider.languageIds` contains
`scala` (or the server is sbt), and otherwise runs its own adapter from
`jvmRunEnvironment` / `jvmTestEnvironment`; cappu keeps `["java"]`, since
advertising `scala` would claim a language it does not build. The handler is
`shared` (it only reads the config) and holds no build mutex: the session
compiles into a tree of its own (see the debugger's per-session trees), which
no build of the server writes.

`workspace/reload` swaps the session's `*config.Config`, so the config is
shared state too. The reload is one more build request (async, under the
build mutex): a build never sees the config change halfway through, and a
reload sent during a long `buildTarget/run` simply waits for it. The requests
answered on the read loop (buildTargets, sources, javacOptions, ...) take a
`sync.RWMutex` for reading; a reload or compile takes it for writing while
already holding the build mutex, so a build request can read the config with
the build mutex alone. Which targets a reload changed is a text diff: the
server keeps, per target, the JSON of its `workspace/buildTargets` entry plus
its answers to the describing requests, taken at start and after each reload,
and sends `buildTarget/didChange` only for targets whose text differs
(created / deleted when the target itself appears or goes). A snapshot taken
at reload time would miss what changed on disk (a created `src/test/java`, a
jar installed into `.cappu/lib`), since both sides would read the same files.
A new describing request belongs in that list (`targetViews`), and nothing in
it may depend on the last compile, or a reload after a compile would report
a change the project did not make. Nor may it fetch: `dependencySources` is
left out, since it downloads the `-sources.jar` files the client asks for.

A request that takes long without touching the build tree
(`buildTarget/dependencySources` fetching sources jars) runs async but not
under the build mutex, and holds the read lock only to take the `*Config`
pointer: a reload replaces the pointer and never changes a loaded config, so
the request can keep reading its snapshot unlocked. Holding the read lock
through the downloads would stall the read loop as soon as a reload waits for
the write lock (`sync.RWMutex` lets no new reader in past a waiting writer).
`PackageSource.GetArtifact` takes no context, so `install.SourcesJar` runs the
fetch on a goroutine and selects on it and `ctx.Done()`: a cancel answers at
once and the fetch finishes in the background, its result dropped. The jar
goes into the store under a temporary name and is renamed into place, so a
file at a store path is always complete. A miss is remembered for the session
(a reload forgets it) and a transport error makes the rest of the request
store-only, so a client re-importing does not re-ask every source for every
package.

javac prints no column, only a caret line under the source line; javac writes a
tab there for each tab before the caret and a space for every other char, so
the caret's index is the column in Java chars: UTF-16 code units, the unit BSP
(and LSP) positions use, whatever the console encoding did to the source line
itself. `javacdiag` reads it into `CompileDiagnostic.Column`; cappu's own
compiler counts code points there, which differs past the Basic Multilingual
Plane.

## MCP server: protocol (internal/mcp)

MCP is newline-delimited JSON-RPC 2.0 (no `Content-Length` framing), so the
server reads lines itself instead of using `internal/lsp.Conn`; payloads stay
`map[string]any` as in BSP.

Version negotiation: `supportedProtocolVersions` lists the revisions the
server speaks, oldest first. A requested one is echoed, anything else gets the
newest (the lifecycle spec's SHOULD, and what the TS SDK does). Answering an
unknown version with the oldest instead set every client on a later revision
back to 2024-11-05 and cost it the structured output. Adding a revision to the
list means reading its changelog for what a tools-only stdio server must do.
For 2025-11-25, the last revision with the handshake, that was one thing: an
argument the inputSchema rejects is a tool execution error (`isError`, so the
model sees it and can correct the call), not a protocol error. Arguments that
are no JSON object, which the CallToolRequest schema rules out, and an unknown
tool stay -32602. The server answers that way on every revision, since an
older client takes a tool result as well. The rest of 2025-11-25 is optional
for such a server (icons, tasks and `execution.taskSupport`,
`Implementation.description`) or holds already (JSON Schema 2020-12 as the
default dialect reads our schemas the same way, the tool names follow the
naming rules). A feature tied to a revision compares the
negotiated string (`version >= structuredOutputVersion`): revisions are
`YYYY-MM-DD`, so they sort as text. The 2026-07-28 revision drops the
handshake for per-request `_meta` and `server/discover`. A dual-era client
(one that also speaks the handshake revisions) probes with `server/discover`,
takes our `method not found` for a legacy server and falls back to
`initialize`; a client that speaks only 2026-07-28 cannot use this server.

A tool's title, its open-world flag and its output type live in
`toolmeta.go`, keyed by name, apart from the registrations in `server.go`; the
annotations that are the same for every tool (read-only, not destructive,
idempotent) are written in `handleToolsList`. The `outputSchema` is
derived by reflection from a zero value of the result type (`schemaOf`),
following what `encoding/json` writes: tag names, `omitempty` / `omitzero`
fields optional, embedded structs flattened, a nil slice, map or pointer
allowed as null, a type that contains itself (`lsp.DocumentSymbol`) left an
open object. Unlike `cappu.schema.json`, which is written by hand and checked
by a drift test, this schema cannot drift from its type. What can drift is the
handler, which may return something other than the declared type, so the test
calls every tool on a fixture that fills the results and validates
`structuredContent` against the schema, an undeclared property counting as a
mismatch. A failed call (`isError`) carries no `structuredContent`. Every
tool is `readOnlyHint`, and `destructiveHint: false` / `idempotentHint: true`
are spelled out although the spec gives them meaning only next to
`readOnlyHint: false`: their defaults are the wrong way round for a client
that reads them anyway. `openWorldHint` is true for the six project tools,
`dependency_tree` included, since it resolves from the package sources.

Tool calls run on goroutines of their own, and so does `tools/list`, which
waits for the lock that a ping must not wait for. `Server.mu` covers
everything that touches the programs, as the compiler front end is not
goroutine-safe; a project tool takes the `ProjectTools` pointer under it and
does its network work outside. The read loop registers a call by id before it
reads the next line, so a `notifications/cancelled` right behind it finds the
call; a second call under an id that is still running is refused (-32600),
since neither the client nor a cancellation could tell the two apart. A
cancelled call is never answered. One that still waits for the lock does no
work, and neither does one cancelled while it reloads `cappu.json` or
refreshes the sources, both of which can take long: the context is checked
again after them (the tests hold a call in that window with a named pipe in
place of the file it reads). A language tool already running finishes (the
checker cannot be interrupted) and its result is dropped. A project tool waits on the network,
which takes no context: as `install.SourcesJar` does for BSP, it runs on a
goroutine of its own and the call selects on it and `ctx.Done()`, so a
cancelled one is let go at once and its fetch finishes in the background.
Otherwise `Run`, which waits at EOF for the calls in flight so that piped-in
requests are all answered, would wait for an answer nobody reads, as long as
the `httpx` transport timeouts allow. With a `progressToken` the call reports
progress 0 when it starts, one more every `progressInterval` (no tool knows how
far along it is, so the count is a heartbeat that keeps a client's timeout
from firing on a slow `audit`), and a last one with `total` set to it right
before the response. The start report and the heartbeat go out from a
goroutine of their own: written from the call's goroutine, a client that
reads late (an `io.Pipe` in the tests reads nothing until asked) would hold
up the call. The last report is written by the call itself once its work is
done, after the heartbeat stopped. Whether a call is answered is decided once,
when it returns (`ctx.Err() == nil`), and that one decision sends or skips
both the last report and the response, so no report follows a response. No
report follows the server's handling of a cancellation either, which the
spec makes a MUST (progress only for operations in progress) and the TS SDK
turns into an error for an unknown token: every report checks the call's
context under the write lock (`writeWhile`), and the read loop cancels a call
before it reads the next line, so whatever the server writes after a
cancellation (the answer to a ping right behind it) comes after the call's
last report. Checking before taking the lock is not enough: a heartbeat whose
tick and the cancellation are both ready is picked at random by `select`, and
the start report raced the cancellation of a call that had not started yet.

A server started without a `cappu.json` looks for one before every
`tools/call` and `tools/list` (`config.Load`'s upward search, a few stats).
One that appears rebuilds the state like an edited one, the project tools
become visible and `notifications/tools/list_changed` goes out, once, from
under the lock, so it precedes the answer that already lists them
(`capabilities.tools.listChanged` is declared). Once a `cappu.json` is loaded
the server stays with that file. `cmd/cappu/mcp_test.go` drives the built
binary over stdio through all of this; its slow call is a `latest_version`
against a local `httptest` repository that answers nothing until the test
ends, so it needs no network and proves that a cancelled call no longer
keeps the process alive at EOF.

## Source formatter (src/format -> internal/format)

The google-java-format-compatible formatter (nikeee/cappu#24) is a Wadler/Leijen
Doc IR plus an AST->Doc lowering. Porting notes:
- **Doc IR is a tagged struct, not an interface.** The TS `Doc` union includes
  bare `string`; Go has no untagged union, so `Doc` is one struct with a `kind`
  field and a `text()` helper wraps string literals. The printer builds many
  small Docs, so a struct (value type, no boxing) beats an interface. `concat`
  is variadic (`concat(a, b, c)`); a built `[]Doc` slice is spread with
  `concat(parts...)`.
- **JS `String.slice(from, to)` tolerates `from > to` (returns ""); Go panics.**
  `blankBeforePos` slices `text[from:pos]`; comment-bookkeeping can leave
  `prevEnd > pos`, which is a no-op in JS but an out-of-range panic in Go. Guard
  with `if from >= pos { return false }`. Watch for this in every ported
  `.slice()`/`.substring()` over computed offsets.
- **`tokenToString` had to be exported.** The printer needs operator/keyword
  spellings; added `compiler.TokenToString` (wrapper over the private
  `tokenToString`). It returns `""` (not nil) for non-token kinds, so the
  fallback is `if s := ...; s != "" { ... } else { raw }`, mirroring TS `?? raw`.
- **Tests share the fixtures.** `internal/format/format_test.go` reads the same
  `test-fixtures/format` golden `.input`/`.output` files as the TS suite (no JDK
  needed at test time), so the Go port is asserted byte-identical to the
  google-java-format baselines and to the TS build at once.
- **Ignore globs: no glob dep.** `formatterOptions.ignore` matching uses a tiny
  `globToRegexp` (`*`, `**`, `?`) in `internal/build/jar.go` instead of adding a
  minimatch-style dependency for Node's `path.matchesGlob`.
- **Javadoc reflow port (gjf's `javadoc/` package).** Faithful port of gjf's
  comment-reflow engine to `internal/format/javadoc/` (charStream, token, lexer,
  nestingStack, writer, formatter) plus `comment_rewrite.go`. Gotchas:
  - **No sticky regex.** TS uses `/.../y` (sticky) to match only at the cursor;
    Go's RE2 has no sticky flag, so `charStream.tryConsumeRegex` anchors patterns
    with `^` and slices the input from the cursor (`input[position:]`) so `^`
    binds there. Every lexer pattern is `^`-anchored.
  - **No negative lookahead.** TS `MISSING_SPACE_PREFIX` uses `(?!noinspection|...)`;
    RE2 has no lookahead, so it splits into `missingSpacePrefix` + a separate
    `allowedNoSpace` guard checked with `&&`.
  - **DOTALL** = `(?s)` inline flag (HTML-comment and literal patterns).
  - The reflow hook is generic: `doc.go` gained a `reflowDoc` leaf and a
    `commentRewriter(raw, column)` field on `printOptions`; the writer tracks the
    running column and calls the rewriter at write time, so `doc.go` stays
    Java/javadoc-agnostic (mirrors how gjf calls `CommentsHelper.rewrite`).
- **Line-wrapping engine port (gjf's Doc algorithm).** When `doc.ts` was rewritten
  to gjf's Level/Break/FillMode break algorithm, the Go `Doc` became an `interface`
  with pointer concrete types (`*token`/`*concatDoc`/`*brkDoc`/`*levelDoc`) because
  the algorithm mutates a Level's break decisions in place during compute - value
  structs would copy. TS uses `string` as a Doc leaf; Go can't, so `text()` wraps
  every literal in a `*token` (and `concat` stays variadic). The shared `line`/
  `hardline` are package-level singleton `*brkDoc`s, safe to reuse only because a
  break's per-occurrence decision lives in the controlling Level's parallel
  `broken[]`/`newIndent[]` arrays, not on the break (gjf mints a fresh Break each
  time). The Printer now carries the indent multiplier so the method-chain
  "small receiver" threshold is decided at build time. The shared
  `test-fixtures/format` golden test asserts the Go output byte-identical to the
  TS build and to real gjf across every wrapping fixture.

## Concurrency: per-level prefetch into caches (resolver)

The TS build is single-threaded, so its `Promise.all` prefetch of a BFS level
(`src/packages/resolver.ts`) is race-free by construction. The Go port mirrors
it with bounded goroutines (`prefetchLevel` in `internal/packages/resolver.go`,
semaphore channel, cap 8) but keeps the OUTPUT semantics identical by only
*warming caches* concurrently: the nearest-wins bookkeeping loop stays strictly
sequential and re-reads everything through the (now hot) caches. Anything those
goroutines touch must be goroutine-safe: `MavenRepositorySource` guards its
cache maps with a `sync.Mutex` (fetches happen outside the lock; a duplicate
concurrent fetch is tolerated instead of single-flighted), and the on-disk
metadata cache is safe because concurrent writers only ever write the same
bytes to the same path. When porting other "loop of awaits" hot paths, prefer
this warm-the-cache shape over restructuring the sequential logic.

## Reverse ports: shared byte-exact algorithms (jsoncEdit)

Usually the TS build is the reference and Go mirrors it. When the GO side has
the better design, port it back: the surgical JSONC editor started as Go's
sjson usage, but sjson's insert formatting (compact glue, no indent inference)
could never match a hand-formatted file, so a shared span-editing algorithm was
written once and implemented twice - `src/cli/jsoncEdit.ts` (reference) and
`internal/config/edit.go` (port, with a `// Port of src/cli/jsoncEdit.ts`
header). The contract is byte-identical output for the same edit, enforced by
mirrored test files (`src/cli/jsoncEdit.test.ts` <-> `internal/config/edit_test.go`)
whose cases are copied verbatim. Same pattern for generated artifacts: rather
than reimplementing zod's JSON-Schema generation, the generated file was checked
in (`internal/config/cappu.schema.json`) and embedded via go:embed. Once the
generator went away with the TypeScript build, the checked-in file became the
source of truth: it is edited by hand and drift-guarded from the Go side by
`TestJSONSchemaCoversEveryConfigField` (internal/config), which fails when a
config field has no schema entry. Exempt such byte-exact fixtures from
formatters (.oxfmtrc.json ignorePatterns) - oxfmt rewriting the schema was
caught by the drift test. The shell completion scripts followed the same route
and ended the same way: `internal/cli/completion/cappu.{bash,zsh}` (go:embed)
are hand-maintained, guarded by `TestCompletionScriptsListEveryCommand`
(togo/cmd/cappu/completion_guard_test.go).

## UTF-16 strings (JS) vs UTF-8 strings (Go): class-file text

A JS string is a sequence of UTF-16 code units and can hold an unpaired
surrogate; a Go string is bytes and `[]rune`/`string(rune)` silently turns a
surrogate into U+FFFD. Class files carry modified UTF-8 (JVMS 4.4.7), where a
supplementary character is stored *as* a surrogate pair, so the two builds only
agree if the Go side keeps surrogates out of the rune round trip:

- Decode to `[]uint16` first, pair the surrogates yourself, and encode the
  result *byte by byte* (`decodeModifiedUTF8` / `encodeUTF16` in
  `internal/compiler/classfile.go`). Do NOT go through `[]rune` /
  `string(runes)`: that converts every surrogate half to U+FFFD before any
  caller can see it, which silently kills the next bullet.
- Keep an *unpaired* surrogate as its three WTF-8 bytes and detect that byte
  pattern (`0xed`, second byte `>= 0xa0`) where the text is rendered
  (`escapeString` in `disasm.go`, which prints javap's `?` for it).
- The writing side already does this: `byteBuffer.utf8` encodes
  `utf16.Encode([]rune(s))`, one 3-byte sequence per code unit.

The same asymmetry bites Java `\uXXXX` escapes in *source* text: cappu's Go
lexer materializes them into a Go string, so a surrogate-pair escape
(`"😀"`) collapses to two U+FFFDs while the TS lexer keeps it. Write
such test fixtures with the literal character, not the escape pair.

## Java number formatting (Float.toString / Double.toString)

`javap` prints float and double constants exactly as `Float.toString` /
`Double.toString` would, and neither `strconv.FormatFloat` nor JS
`Number.prototype.toString` matches it. Both builds implement the same search
(`shortestDigits` in `disasm.ts` / `disasm.go`): take 40 exact significant
digits, then for each length try *both* bracketing candidates (truncate and
truncate+1), keep one that parses back to the same value, and on a tie prefer
the digit-even one. Two Java-specific rules on top: the plain/scientific
switch is at `1e-3`/`1e7` (not JS's `1e21` or Go's `%g` heuristics), and a
subnormal never renders with a single significant digit. Verified against 18k
values printed by a real JVM - keep the two implementations in step, they are
line-for-line the same algorithm.

## Throw-to-bail (TS) -> sentinel error type + `errors.As` (Go)

The decompiler (`decompile.ts` / `decompile.go`) uses an exception to abandon
one method's reconstruction from deep inside the stack interpreter and fall back
to a placeholder body. In TS that is a `class NotDecompilable extends Error`
caught at the method boundary; in Go every step returns `error` and the boundary
uses `errors.As(err, &reason)` on a `*notDecompilable` - **not** a type
assertion, which `golangci-lint`'s errorlint rejects (it fails on wrapped
errors). Keep the two boundaries at the same place, otherwise a bail in one
build becomes a hard failure in the other.

Related layering rule: `internal/format` imports `internal/compiler`, so
compiler-side code can never import the formatter. Anything that produces Java
text (the decompiler) returns rough source and the *CLI* runs `FormatSource`
over it - `src/compiler/decompile.ts` and `src/cli/decompile.ts` are split the
same way, so the two builds format at the same point and their text baselines
match byte for byte.

## Nested statement blocks: array identity (TS) -> `*[]stmt` (Go)

Reconstructed statements are a tree, not a flat list, until the method is done -
a local's type is often only known at its *use*, and the rewrite has to reach a
statement already placed inside an `if`. TS gets this for free: `Stmt[]` nested
inside `Stmt[]` shares the array, so an edit through a kept reference is visible
in the tree. Go slices are values, so the same shape needs pointers on both
sides: a nested block is `stmt{Nested: *[]stmt}` and every edit site keeps a
`*[]stmt` plus an index (`localWrite`, `localDeclaration`). Appending through
`*d.current = append(*d.current, ...)` keeps the pointer valid because the slice
header lives in the struct field, not in a local.

The corollary: never `append(parent, child...)` a nested block into its parent
before the rewrites are done - that copies, and the edit lands on a detached
slice. Flatten once, at the end (`flattenStatements`).

## Speculative recursion: try/rollback (TS) -> an `undo` closure (Go)

Folding a short-circuit tries a merge, then puts everything back when the
outcomes do not line up. TS can snapshot and restore inline; the Go port returns
`(jump, found bool, undo func(), error)` from `chainFrom` and the caller calls
`undo()` on the path that does not take the fold. Anything the speculation
mutates (the stack, the folded set, the list of consumed blocks) has to be
restored *there*, so keep the closure next to the mutation instead of unwinding
at the caller.

A mutation the closures cannot take back - folding an assignment into a test
hoists its declaration and records a write on the variable - is guarded by a
counter instead: `bodyDecompiler.speculating` goes up around every speculative
call (`chainFrom`'s deeper test, `tryTernary`, `trySwitchExpression`,
`conditionTernary`), and the irreversible step is not taken while it is above
zero. Whoever adds a speculative path raises the counter around it; nothing
else has to learn what the path might mutate.

One kind of mutation is neither undone nor guarded: what a speculative run
learns about the type of a local (`retype`, `settle`, `usedAsNumber` and
`usedAsArray`, the `Type`, `Open`, `Tentative`, `Asked`, `AskedObject`,
`Numeric` and `Pinned` they set, the declaration and assignments `retype`
rewrites, and the `Reads` count, which only errs high).
It is a fact about the instructions themselves, and a speculative run only
runs blocks nothing else reaches - `chainFrom` (and `conditionTernary` through
it) a block whose only predecessors are the chain it folds, `tryTernary` and
`trySwitchExpression` the arms their branch dominates - with no store folded
under the counter: the run that writes the block for good learns the same about
the same variable. Everything here rests on that invariant: a future
speculative path that runs a block with a predecessor outside what it folds or
dominates learns from a stack that block does not always see, and breaks it.
Journalling it back would mean every one of those writes and rewrites. What
it does break is text built against the older type, so that text is rendered
as late as it can be - `renderCondition` at the `if` and again on every
retype, for the arms of a conditional too, and for a condition or conditional
stored in any variable - and refused where nothing can reach it any more
(`frozenCondition`). New state a speculation
mutates is still undone or guarded; this is the one exception.

A TS `T | undefined` return that is not an error becomes `(T, bool, error)` in
Go, since `error` is already spoken for by the bail path.

## Refusing part of a body: a second pass, not a rollback

A refusal used to refuse the whole body. Taking back only the statement that
refused would mean undoing everything structuring changed while writing it,
and most of that is never undone (see above): types, declarations,
hoisting. So the refusal is not taken back. It names the innermost statement
it came out of: `statementAt` wraps every statement `structureFrom` writes
and sets `notDecompilable.cut`, unless a speculation is under way. Then
`writtenAround` runs the whole body again, with new locals, and the statement
in `bodyDecompiler.cuts`. That pass never runs the statement's instructions, so
it learns nothing from them and has nothing to undo. At the statement,
`cutAt` writes the bytecode in a comment and a throw. Whether the rest can be
written around that is decided on the graph, before anything is written: one
entry, one way on, nothing on the stack, no variable read after the statement
that it stores first, and no `try` around it that catches the throw (a clause
for UnsupportedOperationException or a supertype, the catch-all of a
`finally` that cannot complete normally, or a `finally` that calls
System.exit, Runtime.exit or Runtime.halt before its rethrow): the program
would go on in the handler, where the original never went, and compute a wrong
value with no word of it. A `finally` exits through a method of another class
as well: `exitsTheProgram` follows a few calls deep into whatever class the
siblings read, to every method the call may run: the one of the class or a
superclass, or else every default or abstract one of their interfaces (the
JVM runs the most specific; following the others too is only louder). A call
past the bound, and an abstract method, count as exiting (loud). An override
of a concrete method is not followed. A call into a class the siblings do not
read is taken to return, and so is one into the JDK's (`jdkClass`: java/,
jdk/, sun/ and the packages of the JDK's table in its newest release; a
library may live under javax/ or com/sun/ as well, also in a package the JDK
has dropped, such as `javax.annotation`), unless it is the class's own: the
JDK seldom ends the program but through the three above, and where the
siblings read it (the sweep, a debugger's JDK sources) its call chains would
only run into the bound and refuse more. That holds for an abstract method of
the JDK's as well, though a class implementing it may exit. Which classes
count depends on the caller, so it is decided before the read ones are looked
up, and what is followed once is the method a call reaches, not the call: the
order of the calls changes at most whether a chain runs into the bound, which
refuses, never whether an exit is seen. `caughtAround` sees only the method
itself: a caller that catches RuntimeException around a call of a body refused
whole or in part swallows the throw just the same, so there the refusal is
silent too. When the answer is no, the refusal is raised again for the
statement around it, and the next pass leaves that one out instead. A `try`
around the part still has to throw what its clauses catch: javac refuses a
clause for a checked exception its body cannot throw, and the part throws an
unchecked one. Deciding whether the rest of the body still throws it takes
javac's rules (inner tries, rethrows, what several inherited methods declare)
over classes the file may not see; instead the part throws each class a `try`
around it catches in an `if (false)`, which javac counts and compiles to
nothing. Not where a clause throws what it caught again (`throw e;`, in the
clause or a try inside it): javac takes that to throw only what the body can
(precise rethrow), which the dead throw would widen, so unless the class is
unchecked, the method declares it (`throws Exception` only where the
superclasses the siblings read, or the JDK's, make it an Exception:
`throwableKind`) or a try around catches it, the part is refused
(`rethrownAround`) and the refusal climbs to the statements around, the try if
it can be cut. A lambda or a local or anonymous class that captures the
variable counts as a rethrow (`captures`): its body may throw the variable as
precisely. Captured is a variable loaded with nothing but the other captured
values after it, up to the invokedynamic, or up to the class's constructor,
among its last arguments, as many as its `val$` fields; an argument of the
superclass's constructor before them is not. The sweep sees these errors only
since it runs javac's flow analysis in spite of other errors. A constructor
whose left-out statement holds its `super(...)` is refused whole: only the
implicit `super()` would stand in for the call.

A body written around a part is held to more than one written whole: the
refusal it replaces compiled, so it may add no javac error. Gaps the whole
bodies still have (a local class named by its binary name, javac's accessors
that are not a plain access, a bare lambda where the callee has overloads this
file cannot see) would otherwise show up as new errors in the sweep. (A
body reading a static field of a local class, a local interface holding a
constant, or calling its static method, is refused whole, as one making a
local class is; so is one reading a static member of a class declared in a
local or an anonymous class, or making one. InnerClasses says which: a local
class has no outer class but a name, an anonymous one neither, and javac
lists the classes around each it names (`inLocalClass`). A file without it
names no nested class, unless an obfuscator stripped it: then only the name
tells, of a class of the file's nest (NestHost, or without one the file's
name up to a `$` and a digit, where it is local or anonymous itself; a
`Top$X`, top-level or a member class, is its own) the scope cannot name and not all digits
after the last `$`, which is javac's switch map. A class
literal of one, a cast to one, an `instanceof` of one and a parameter,
return or variable of its type are still written by the binary name.)
`writtenInPart` refuses such a body whole: one that names anything but the
class itself by a `$` name, or passes a lambda or method reference without
its interface, also in the body of a lambda it writes. JDK methods that take
a lambda in two overloads alike (`doPrivileged` and Subject's `doAs`:
PrivilegedAction and PrivilegedExceptionAction, both `T run()`) get it with
its interface, raw, wherever it is passed (`lambdaOverloaded`, a list of
those met, not of all): source named it in a cast javac compiles to nothing.

So did source to pick an overload: `pub((Object) "s")` beside `pub(String)` is
an `ldc` and a call of `pub(Object)`, and written `pub("s")` binds the other.
Where a method or constructor the file declares has an overload of as many
parameters there too, of another reference type at the argument's position
that may take it, as far as the siblings and the JDK's names tell
(`overloadedInThisFile`, `mayTake`; an array is a Cloneable and a Serializable
too), the argument is cast to the parameter its descriptor names unless it is
of that type. A variable is of the type it is declared, not of what was last
stored in it; one only tentatively of it may be declared narrower yet, after
the call is written, so which overloads take it is not known. A literal and a
value of a subclass are not of the type, nor a call that returns Object or
Object[], which may be a generic method's whose type javac infers
(`pub((Object) id("z"))`, `many((Object[]) Arrays.copyOf(a, 1))`); a `new` is
of the class it names (`expr.Allocated`), not a call on it. Where the argument
is known to be below the parameter, also a tentative variable, an overload of
a parameter above it, erased, does not count (`wider`): `m(Object)` never
binds instead of `m(Hidden)`. Nor is the argument cast to a type this class
may not name, a package-private one of another package, a protected nested one
of another package outside a subclass of the class around it and the classes
written in its text, or a private one of another top-level class
(`accessible`), which source could not have written either. An argument to a
method of a class read beside this one is cast the same where the called
method's signature gives no parameter a type variable (`overloadedBeside`; not
a private overload, which the call does not see, but one of the owner where
this file declares it, nor a package-private one of a class above in another
package, which the owner does not inherit): against one, the cast to its
erased parameter may not compile (`Box<Integer>.put((Object) x)`). The
overloads are those of the owner javac names, the receiver's type, and of
every class above it, this file's or one beside, as an inherited method is a
candidate as much as one declared (`new N().m((Object) x)` of an `N extends
Base` beside `Base.m(String)`); the called method is the first the superclass
chain declares, then the interfaces', as a class's method wins over an
interface's. No type variable narrows an overload where the text names a class
raw: a class this file writes, and every class above one but an anonymous
class, which names its superclass's type arguments (`extends Gen` of a `Use
extends Gen<StringBuilder>`); the owner's own generic class as a `new`, a
variable or a raw value source names it; and a constructor, as a `new` names
its class raw. An anonymous class's `new` names its type arguments, which its
constructor's descriptor has in: the constructor called is the one its
`super(..)` calls, erased (`new Gen2<StringBuilder>(sb, (CharSequence) "s")
{}` beside `Gen2(T, String)`), and an overload's type variable takes the
erasure of what they say, a class or an array (`new
GenC<StringBuilder>((CharSequence) sb) {}` beside `GenC(T)`, `new
GenL<int[]>(list) {}`), not of a class this file writes, erased, as its own
InnerClasses or EnclosingMethod tell, or the InnerClasses of the class it is
named for (`writtenHere`: a top-level `Use$Gen` beside `Use` is none, nor the
class around a nested class decompiled on its own),
nor where the superclass is an inner class of a
parameterized one, whose signature names the outer class's type arguments
first, not where a type argument names one (`new GenL<Box<String>.In>(..)
{}`). The overload counts as its erasure too, which the program written whole
writes for it (`GenB(T)` of a `GenB<T extends CharSequence>` is
`GenB(CharSequence)` there). Written whole, a `new` that takes an
overload whose type variable it narrows below its
erasure binds another one silently all the same
(`new GenC<StringBuilder>(sb) {}` takes `GenC(CharSequence)` beside
`GenC(Object)`): its cast would not compile beside the class read. The cast
names the parameter's type arguments (`(List<String>) l`), an
anonymous class's `new` too, where they name no type
variable: cast raw, the method takes the argument by
unchecked conversion only, javac erases its result, and a call on that binds
another way, or two overloads become ambiguous. A value goes through the raw
type first (`(Collection<String>) (Collection) List.of()`), as a cast types it
on its own, not by the parameter. The cast is raw where the parameter names a
class this class may not name, also one nested in a parameterized one
(`Api<String>.Priv`, which `signatureClasses` names `Api$Priv`), and where the
value is a call or a field the siblings read declared of a generic class
without type arguments (`ArrayList raw()`, `expr.Unchecked`, also one the
owner javac names inherits, `Sub.raw()`), as source declared it, not as the
text declares a member of a class this file writes, erased, which source
passed with its type arguments (`(List<String>) (List) this.names`): source
passed it by unchecked conversion, and javac erased the call's
result, which a cast with type arguments would not
(`String.valueOf(g(raw()).get(0))` takes `valueOf(Object)`, not
`valueOf(char[])`). The member is looked up as javac reaches it from this
class: the first of the superclass chain, where it is a field or a method not
abstract; else that abstract one, alone where a class above it declares one
not abstract, which javac takes to implement the interfaces'
(`Types.implementation`), and else beside the methods of the interfaces above
but one another of them overrides (`J extends I`), raw only where all are.
Through a supertype a class names raw (`implements G`, `extends Outer.In` of a
generic `Outer`), and one above that, a member not static of a class javac
takes as parameterized is erased (`Types.memberType`): one with type
parameters, or an inner class, not static, of a class javac takes as
parameterized (`In` above an `Outer.B` named raw, also two deep), as its
InnerClasses tell; so does a raw receiver of it, and a `new` of an inner
class, its constructors too, through an outer instance the text names raw
(`rawInText`: `own.new In(..)` of a field of this file, which it writes
erased; a variable or a `new` of a parameterized class; and any value, `this`
and `X.this` too, of a class whose superclass chain up to the outer class
names it raw as the text does, where a class this file writes names its
superclass erased, but an anonymous one written inside another, also where
the siblings do not read that superclass, whose type arguments the Signature
shows). Where the text names the instance with type arguments only beside the
original class files it is cast to the outer class, raw, which reads the same
in a whole program decompiled at once, which writes the classes the siblings
declare erased, their members too: through a class the siblings declare
(`Outer.make().new In(..)`, a variable of a `Sub extends Outer<String>`, cast
too where the siblings do not read Sub, also a `new Outer<String>() {..}`'s
own `this`), and through a generic method's call whose type argument javac
infers from nothing in the text, its bound, where a whole program returns
it raw (`H.<String>gen()`, written `((Outer) H.gen()).new In(..)`, also
as a receiver, `((Box) H.boxS()).put(..)`, `expr.CastRaw`). A `new` of an
inner class with type parameters of its own is raw: the text gives it none
(`o.new In()` of a `Plain.In<T>`), and an instance with type arguments
is cast raw for it, as javac takes a raw member class of a parameterized
one for no type (`((Outer) H.F).new In()`), not for a constructor's
`super(..)`, whose class's declaration names the type, nor for a checkcast,
which names the class raw already, nor where this class may not name the
outer class (a private one): there the instance is left as the original
class files name it. javac erases the members a class with type parameters
declares, reached through a raw type of it, what a method returns too,
not those a class or an interface above without type parameters declares
(`G<T> extends Base`, `Types.memberType`). Where the siblings read none
that declares it, it is taken as not erased: the JDK's table does not
say which of its classes declares a member. The text names a receiver raw
where it is a variable it declares erased, a `new`, an anonymous one only
where it names none (`new Gen() {}`), a cast that names none or a raw
value (`namedRaw`). So is what a call returns that takes an argument by
unchecked conversion (JLS 15.12.2.6), where the parameter, or the bound
of a type variable of the method's own, has type arguments other than `?`
or `? extends Object` alone (not `List<?>`): a class with type parameters
either returns is raw (`((Outer) H.gen()).in().put((Object) "s")`,
`W.wrap(((Outer) v).new In()).put((Object) "s")`), but for an argument
that is a generic method's call, which javac infers from the parameter. A
member of a class this file writes is of the type the text declares, erased
(`expr.Raw`). Not one the access does not reach: one
static where the access is not, or the other way, a private one above the
owner, an interface's static method, a package-private one where a class below
it is of another package, which does not inherit it, or of another package
than the caller's, nor a protected one of another package the caller is not
below. javac's lookup of a field stops at the first class that declares one of
the name, also one the access does not reach, and goes on to the interfaces of
the classes below it. A class of the chain neither the siblings nor the JDK's
table know may declare a method: then it is not taken as raw, before an
abstract one is found; a field there would be ambiguous beside an interface's,
which is taken. A member javac added has no Signature to tell: a bridge that
makes a method public is passed for the method it calls above, and a captured
`val$x` or a `this$0` is taken to have type arguments, but in a class
decompiled on its own, which declares them raw (`rawSynthetic`:
`final Outer this$0`), as a receiver or an outer instance: passed beside
overloads, they are cast to the parameter's type. Which classes are
generic the siblings say, or the JDK's table (`ArrayList<`). A class the file
names nowhere else is imported all the same (`ClassFile.castSignatures`): a
qualified `java.lang.Integer` in the text would keep `withSimpleNames` from
every `java` import. Which of them are member classes the class declaring the
method says (`learnNesting`, below). An overload whose signature gives the
parameter a type variable of its class counts even where it is wider, erased:
`put(T)` of a `Bag<StringBuilder>` is narrower than `put(CharSequence)`. Not
one in a type argument (`Collection<T>` is never below `List<String>`) or the
method's own, which is inferred from the argument, unless one of the class's
bounds it (`<X extends T>`); javac's signature of an inner class's constructor
leaves out the outer instance in front (`signatureParameter`). The file's own
classes are written erased with raw receivers, where a type variable narrows
nothing. Of a library's methods the overloads are not known. Still open: a
lambda or method reference passed beside an overload of another functional
interface, a field typed by a type variable read through a call, a variable
that has held only null retyped to an array after a call took it (`m(var1)` of
a `String[] var1` beside `m(Object)`), and a raw value source the siblings do
not tell (a variable, a library's call) or this does not read (a call on a raw
receiver, `raw.f()` of an `ArrayList<T> f()`, a conditional, a field read
through an `access$000`, a raw `Outer.Inner` of an `Outer` the siblings do not
read, taken as not generic, a captured
raw variable, a member above a class the siblings do not read in the middle of
the chain), which the cast with type arguments takes as if source had not
passed it by unchecked conversion; a parameter that names a protected class of
a library the siblings do not read, which the cast names and does not compile,
where source needed no cast; a top-level class with a `$` the siblings do not
read, named in a cast by a class without InnerClasses, which writes it as a
member class (`My.Item`); a generic call javac follows with a `checkcast`
(`s(id(l))`), which is of the parameter's raw type and gets no cast;
a variable of a generic class declared raw, as cappu declares every
local, reading no LocalVariableTypeTable, or a `val$x` or `this$0` a
class decompiled on its own declares raw, passed beside overloads that
take it by unchecked conversion only and neither of whose parameters is
below the other's (`GenR(Set<T>)` beside `GenR(Collection<Integer>)`,
for a `HashSet`), which javac finds ambiguous; a class a sibling names raw
above it (`GRaw extends Gen`, `RawSub extends Outer.In`), whose type variables
are taken to narrow the overloads of a call through the sibling; a cast to
a protected class that a class nested in a subclass, decompiled on its own,
may no longer write, which it then leaves out. Decompiled whole, the classes
beside are written erased, and a call of their `put(T)` then binds
`put(CharSequence)`; decompiled alone, it binds as source did, but through a
receiver the text names raw as a generic class below the owner or a cast,
where a type variable of a class above is taken to
narrow an overload, and above a class the siblings do not read, where the
overloads are not known; through `super.put(sb)` of a class this file writes
raw, as javac names the class above as the owner, the type
variable of the class above is taken to narrow an
overload too; an anonymous class's type arguments
are not put in for an overload's type variable on a call of its members (`new
Gen<Object>() {}.put((Object) sb)` loses its cast), nor is a type variable of
the called method its own told from one of its class (`<U> m(U)` beside
`m(CharSequence)` loses it, also one of the outer class, static or not, a
nested class decompiled on its own calls, which that class does not write); an
anonymous class's `new` whose parameter names a type variable of the
constructor (`<Y extends CharSequence> GenX(List<Y>)` beside
`GenX(Collection<Integer>)`), cast raw, or whose argument is an array
beside a varargs overload (`new List[] {l}` beside
`GenV(Collection<Integer>...)`), not cast, which javac finds ambiguous;
and the interfaces are walked breadth first, not
as one overrides another (`K`'s `m(Object)` of a `K extends J<Object>` is
taken after `J`'s `m(T)`), and an interface's static method, which is not
inherited, may be taken for the called one; what `get()` of a
`G<ArrayList<String>>` returns is cast raw; a raw method of an interface
beside a class the siblings do not read, taken as not raw; a generic method
not abstract above an abstract one (`T o()` above `ArrayList o()`), whose
descriptor is another, not seen; an interface the siblings do not read between
an abstract method and an interface's it overrides leaves the latter a
candidate, and a class of the JDK's in the chain is taken to declare nothing;
an anonymous class of a generic class's inner class, decompiled
on its own, which names it raw (`class Use$3 extends Outer.In`),
binds its calls of the members it inherits as through a raw one
(`this.put(arg0)`); a conditional of raw `new`s is not taken as raw
(`(c ? o.new In<SB>() : o2.new In<SB>()).put(sb)`), nor an array of a
class with type parameters a raw receiver returns (`raw.boxes()[0]`) or
the text passes by unchecked conversion; a member called through an
anonymous `new`, or a variable one types, whose type arguments the
text names, binds in a whole program, which erases them, as source
did not (`new Gen<Integer>() {}.bs().put("s")`, `var1.put(arg0)` of a
`Box<String> var1 = new Box<String>() {}`), which a cast of the instance raw
would mend; a member a class of the JDK's declares, reached through a raw
receiver, also a variable the text declares erased, is taken as not erased
(`var1.stream()` of a `List<String>`, `((ArrayList) H.genL()).stream()`);
an unchecked call of an interface's default method is taken as checked
where a class of the chain the siblings do not read, and neither jdkClass
nor the table in any release takes as the JDK's (a library's, or one of the
JDK's under com/sun/, where JNA's are too: `com.sun.net.httpserver.Filter`),
may declare the method; and a parameter of a type variable of the
class, which the receiver's type arguments give (`take(T)` of a
`Holder<Outer<String>.In>`), is not taken to have type arguments, where
the text casts the instance passed raw beside the original class files.
These do not compile: a package-private overload of a class above the owner,
which a caller of another package does not reach, taken to take the call
(`o.m((Object) sb)` beside a package-private `m(Object)` of `a.Base`, called
from `b`); an anonymous class of an inner class whose outer instance source
names (`o.new Inner(sb) {}`), written with that instance as an argument;
a local variable declared with type arguments, taken as raw where it is
an outer instance (`var1.new In().put((Object) "s")`); a parameter written
raw where source gave it type arguments, beside which two overloads become
ambiguous; and a call of `w`, where a library's class declares
`Box<String> w(List)` and an interface's default `w(List<String>)`, and
that class, in the chain the siblings do not read, is taken as the JDK's,
which `takesTypeArguments` takes to declare none of the methods it looks
for: the call, which needs no unchecked conversion, is taken to need one,
and its result as erased (`w(l).put((Object) "s")`). Such a library's
class is one jdkClass takes, under jdk/ or sun/ (`jdk.graal.compiler`)
or in a package of the JDK's (a library's class in `javax.xml.stream`,
which javac binds only for 8 or older), or, through the table, a copy
of a class the table lists of a package the JDK dropped, with more than
the JDK's copy has (a made-up `XmlAdapter` with `Box<String> w(List)`),
where javac binds the copy, not the JDK's, as for a class compiled for
11 or later, or for 8 or older without `--release` by javac from 11.

javac names the type of the instance source wrote as a member's owner, and a
package-private member is none of a subclass in another package, which may
declare one of its own of the name: `((AWTEvent) e).isPosted` on a FocusEvent
reads AWTEvent's, `e.isPosted` does not compile or reads the subclass's. A
private member is no subclass's at all, and a field of any access is hidden by
one of the name a class below the owner declares: `((A) b).x` reads A's, `b.x`
B's, also where only the decompiled variable is of B. A field or virtual call
whose owner (or the superclass it inherits the member from, as far as the
siblings say) declares it private or without an access modifier, and a field a
class from the instance's up to the owner hides (`hidden`, also an interface
constant of the name, which would make the read ambiguous), is reached through
an instance cast to the owner where the instance is of another type
(`qualified`). Through `this`, a field of this class's superclass is
`super.f`, which reaches a protected one of another package too; a method
keeps its cast, which still dispatches. A `new Iface() { .. }` is of the class
javac wrote for it (`Anonymous`), which no cast can name: its own members are
read off it as they are, and a member of the type it extends is cast to that
type where the body hides the field or the member is private or
package-private (`((Base) new Base() { int p = 3; }).p` reads Base's). Of an
anonymous owner the expression source wrote was of it, which the text has as
the type the class extends but for the `new` itself, also as the arm of a
conditional or a switch whose other values are null or conditionals
of nulls (`anonymousOf`), and `this` in the class: a `var`, also
one an inner class captured, or a conditional or an assignment of
one. An anonymous owner is one InnerClasses lists so, or, where
a file has lost them, one whose name ends in a `$` and digits and whose own
file keeps an EnclosingMethod (a top-level `Made$1` is none). A member the
class inherits or overrides binds the same through that type and is read as it
is (`r.run()`), with its arguments cast where an overload of the name above it
could take them (`o.m((Object) "x")` beside `m(String)`): the overloads a
class above declares count for an anonymous or a local class's methods too. An
anonymous class's `new` is cast for the overloads of the superclass
constructor its own `super(..)` calls, as that call loads the parameters javac
gives the class (`superConstructor`, `new B((Object) "x") {}`); a capture is
not passed on and is read back by name, nor is the enclosing instance where
the superclass takes none, which javac, for a release of 18 or later, hands
the class also where nothing reads it. Before nestmates (11) javac calls a
private constructor through one of its own that takes a null last, also for an
enum constant's body: that null is no argument. The enclosing instance javac
stores is passed on too where the superclass is an inner class of a class
above (`new BIn(..) {}` in a `Sub extends Base`). A call that loads anything
else is not read, and the `new` is not cast. A member the class declares apart
(`bindsApart`) is read through a cast to the binary name that does not
compile, rather than silently through that type: a field, a method that
overrides none above it, and one beside a method above it the call sees, not a
private one but of the type the text names in this nest, also of its own
descriptor, which the call then binds, nor a package-private one of another
package, that it may take instead (`overloadTakes`: one of as many parameters,
or a varargs one of as many or fewer before its array, each related to the
call's, `related`: an interface the siblings read to any class but a final one
they read, as a lambda fits two functional interfaces, a primitive to any
reference type), also where a supertype is the JDK's, which is otherwise taken
to have the method a public or protected one overrides. As the JDK's methods
are not known, and the call binds one of them where that guess is wrong
(`print(short)` beside a `PrintStream`, which takes it as `print(int)`), an
interface's static method counts too, also of the member's own descriptor,
though it is not inherited, and a primitive is related to any
reference type, wider than boxing reaches: cast
where source needed none, rather than bound to another method silently.
An override of a generic method counts as apart too: a whole program
decompiled at once writes that method erased, and the override is none
there. The cast is written once: an instance javac cast to the class
already keeps that cast (`castTo`: `id(new Sx() {..})`, also as an arm of
a conditional whose other arms are null or conditionals of nulls). That
one cast compiles beside the original class files where javac resolves the
binary name once: not a second `R$1`, nor one inside an argument of a call
or a `new` that is itself a call without type arguments, a conditional,
a parenthesized expression, a lambda, a method reference or a switch,
overloaded or not, nor in an arm of a conditional with a target type (an
assignment's, a return's, an argument's, a boolean one too) or that is a
condition (of an `if`, a loop, an `assert` or a conditional), which javac
attributes more than once (an argument that is a cast, a concatenation
or a call with type arguments, and a compound assignment, it attributes
once), nor where the value is of the class javac writes anew for the text
(`singletonList(new Object() {..}).get(0)`). Still open: a `var` declared
by `-g` as the anonymous type, which does not compile; an instance javac
cast to the class already that is a lambda's parameter, a variable, a
switch's arm or an assignment, cast again; a `new` beside a switch of nulls
in a conditional (`c ? new B() {..} : switch (k) { default -> null; }`),
which is cast and does not compile; the receiver of an accessor before
nestmates: javac rejects even one cast of it, and the text casts a `new`
of the class twice (`((R$1) (R$1) new R.B() {..}).own(1)`); a
public method of the class beside an overload of the name only a JDK supertype
has, taken to override it, which the call binds silently where no overload
above the siblings read is one `overloadTakes` counts: none of the name
(`print(short)` of a `PrintStream`), one of another number of parameters but a
varargs one of as many or fewer before its array, whatever its array
takes (`print(Act, int)`, but `print(String...)`
beside `print(Integer)` is counted), a private or
another package's package-private one, which the call does not see, and one of
a parameter type `related` does not relate (another primitive beside a
boolean, or a boolean beside one: `print(short)` beside `print(boolean)`; two
types below none of the other, neither an interface the siblings read, of the
JDK's, the siblings' or one of each, as the table takes a JDK interface for a
class: `print(Integer)` beside `print(String)` or `print(Runnable)`; an
interface the siblings read beside a final class they read; an array beside a
class but Object, Cloneable or Serializable, either way, or beside an array
where either element type is primitive or the two are unrelated:
`print(int[])` beside `print(Act)`, `print(long[])` or `print(String[])`); an
interface's static method above, or a reference type beside a primitive,
counted, which casts where source needed none (`read(byte[])` beside a static
`read(Object)` of an interface, `write(byte[])` beside a `write(int)` above,
`run()` of an `Rx extends Sr, Runnable` beside
`Sr`'s static `run()`, which overrides the JDK's),
also a static method of the interface the text names (`accept(int)` beside a
static `accept(long)` of an `Sk extends IntConsumer`, called as `accept(1)`),
which counts as the JDK's interface above it is not known: without the cast,
`accept((short) 1)` of an `accept(short)` the class declares binds the JDK's
`accept(int)`; an overload above it wider only erased (`read(T)` of a
`G<String>` beside a JDK `read(byte[])`), taken to take the call, which then
does not compile, also a varargs one of fewer parameters before its array
beside an override of a JDK method (`read(byte[], int...)` beside
`read(byte[])`), and one of another parameter type beside such an override
(`read(Object)`, also a private one, beside `read(byte[])`); a JDK class,
which the table does not tell from an interface or a final class, taken as
related to an interface the siblings read (`println(String)` beside a
`println(Act)` above), which casts where source needed none; interfaces the
siblings do not read, taken as unrelated, which a lambda or method reference
that returns a value passed beside them binds silently (`go(Runnable)` of the
class beside `go(Callable)` above); a block lambda written as an expression
(`() -> sb.append("x")`), which a `Callable` overload then takes over a
`Runnable` one; a variable of a guessed type an anonymous class captures,
which its `val$` field gives the type source declared (`Object x = "s"`, read
as a `String`); an anonymous class whose `super(..)` loads more than its
parameters, javac's null and the enclosing instance it stores (`new
In((Object) "x") {}` in an inner class `Mid` of the `O` that declares `In`,
which reads `Mid`'s `this$0`), whose `new` is not cast, where its body is not
refused; a local class named like an anonymous one (`In$1`) in a
file that lost its InnerClasses, which is taken
for one; a member class whose name has a `$` and digits of its own
(`Outer$In$1`), which a whole program leaves out of the class it is a member
of, and which the text names by its binary name where it is static, which does
not compile once javac reads that class; and an interface constant `hidden`
cannot read, a JDK interface's (`SwingConstants.TOP`) when a class below the
owner implements it.

The same bar holds for any rule that writes what used to be refused, since
the bodies it lets through bring every gap they hold into the sweep. A null
argument to a method of a call's result (or of a `new` of an inner class
through an instance, where a class around it out to the first static one
has type parameters, or is neither read nor in the JDK's table, which says
which have: `innerOfGeneric`) is written with the receiver cast to its raw
class (`ClassFile.rawReceivers`) only in a second pass of a body the first
pass refused for exactly that, and only when that pass writes the body whole
and `writtenInPart` lets it through; otherwise the first pass's refusal
stands. A library's class not read is taken to have type parameters, which
refuses a body that passes a lambda as it is beside such a `new`. A body the
first pass writes is never touched. The cast may name the class itself by its
binary name, even a local class's: a local class is never written inside its
method, only in a file of its own under that name.

A nested class reaches what only the class around it may (a protected member
of its superclass in another package, its superclass's method through
`super`, and before Java 11 its private members) through a static method
javac adds to the class around, `access$000`, which the text leaves out. A
call of one whose body is one access (the parameters loaded in order, one
field read or assigned or one method called, the value returned) is that
access (`accessor`): a field's is written as such (`accessField`), a
method's becomes the call of the method itself, its arguments coerced to the
method's parameters, and a `super` call is `Outer.super.m()` where the
instance handed over is `Outer.this`, as is a field of the superclass the
class around hides (`Outer.super.f`), also where an anonymous class reads
that instance through its enclosing instances (`this.this$1.this$0`,
`enclosingChain`); a `super` access on an instance read any other way is
refused, as the accessor is not declared in the text. An instance of another
type than the class around is cast to it, which the accessor took it as: a
subclass's own field or method would bind instead, and a private member is
none of a subclass's (`super.m()` of a private method before Java 11 is
`((Outer) this).m()`). Anything else, an increment (`access$008`), stays a
call, which a `super` one (`Hide.super.count++` from an anonymous class)
leaves undeclared: a gap.

Where a class's text sits is what `writes` records (`around`: the class
that declares it, or the one whose body creates it), not what its names say:
a class decompiled on its own (`Chain$Mid.class`) is inside nothing, the
classes written in it inside it alone, and a top-level `A$$B` has no
nesting to read off its name. `Outer.this` is written only inside Outer
(`writtenInside`).

## Line mapping: markers in comments, carried over the formatter

A debugger speaks the lines of the LineNumberTable of one method; the
decompiled text has others. The map is per method (`LineMap`, keyed by
`MethodKey`: class, name, descriptor), since a lambda, an anonymous class's
method and the outer method share a source line but not a table. Every `stmt`
notes the pc it was written at (`stmt.Pc`, one more than the pc, zero for a
brace - but the `}` of a `synchronized`, at the `goto` past its handler, since
javac puts the release on that line), a statement written after its body - an
`if`, a loop test, a `switch` - at the branch that opens it, a `break` or
`continue` at its `goto` (one that is a whole arm of an `if` at the `goto`
the condition lands on, or else at the branch: never where the arm before it
ended, `armPc`), and
`bodyDecompiler.pc` goes back with the stack wherever a speculation is undone.
`stmt.Upto` ends the tests folded into a condition, so every line of a
condition that goes on over several lines is the `if` or loop that holds it.
`attributeLines` gives each table line to the statement written at an
instruction of it; a line whose only code is a jump (`goto`, `athrow`) goes to
the statement before it, never to one that runs later in another branch.

In mark mode (`ClassFile.marks`, only `DecompileMarked` sets it; one registry
shared by the nested classes) the lines go into the text as comments,
`/*@2:3,4*/` (method 2, lines 3 and 4) in front of the statement, so they
survive everything that moves text around after the body is written -
hoisting, retyping, nesting a class into its outer one - and
`ExtractLineMarkers` takes them out again: the text that is left is exactly
the unmarked one. A marker counts wherever it stands on a line outside a
string literal, and where two claim the same line of a method the later one
wins: a statement that writes a lambda or an anonymous class claims their
lines coarsely, and the markers inside put them on their own lines. Block
lambdas and the methods of an anonymous class are marked inside; its
constructor and initializer blocks are not, since the heuristics that read
them back would see the markers. Enum constants carry the lines of `<clinit>`
that build them (a line several are built on, the first's), and so does an
interface's field, whose initializer is the statement of its `<clinit>` that
assigns it: an interface declares no static initializer, so one that assigns
its fields and nothing else is written as their initializers, and the markers
in front of each statement go in front of its value. (A value that names
nothing but literals is what javac folded an initializer to, `DEBUG ? f() : 0`
to `0`; written as it is, the field would be a constant variable whose reads
javac inlines and that no longer initialize the interface, so it is written
`true ? 0 : (Integer) null`, no constant and the same bytecode. Of `ON &&
false` javac leaves a test of ON for nothing, `if (ON) {}`, and then `false`,
and of `ON || true` the test `if (!ON) {}` and then `true`: test and constant
are the one initializer `ON && false`, or `!ON || true`, which read ON as
javac's did, and the test's markers go in front of it.) A body refused whole
maps every line to its throw, a refused part its lines to the part's throw,
and so do the lambdas and the local and anonymous classes created in them,
which the text writes nowhere (`madeLines`, following what those create in
turn; a top-level class named like one, `Made$1`, is none). A class's
supertypes are written raw, so a generic one's methods take the erased types,
which only javac's bridge overrides (`compareTo(Object)` beside
`compareTo(File)`): a bridge for a supertype the class names with type
arguments is written as a method of its own (`writtenBridge`); a raw type is
raw all the way up, so that is any bridge but one a supertype written as it is
(`File`, `Delayed`, an enum's interface) reaches: that one stays generic,
javac writes its bridges itself, and a written one would clash with them. What
reaches it is read through the siblings (`declaresAbove`): a method a subclass
inherits whose signature gives a parameter a type variable
(`takesTypeVariable`), as only such a one makes javac write a bridge; a plain
interface's `m(String)` asks for one instead, and a package-private method is
inherited only through classes of the class's own package, all the way up. Of
a type they do not read, the JDK's have their supertypes in `jdkNames`, though
not their type arguments: one reaches the method where it or a type above it
has one of the name and erased parameters that takes a type variable in the
class's release, as jdknames.txt lists them off ct.sym with the names
(`Comparable` above `Calendar`, `ArrayList`'s `addFirst` from 21 on,
`Comparator<Order>`, `Function<String[], Integer>`, `EnumMap.put(Enum,
Object)`), and not otherwise (`Runnable`, `Number`, `Supplier<String>` for a
`handle(String)`). A library's type, which is any `jdkNames` does not list
(`com.sun.*` and `jdk.*` among them), is taken to reach it where it or its
type arguments name the type the bridge narrows a parameter to, or an array of
it, which is what a plain type extends a generic one for. Gaps: a type
variable handed on through a sibling (`Q<T> extends Lib<T>`) is not
substituted, a library's plain type that names the narrowed type without being
generic (`Animal` behind `compareTo(Animal)`) keeps the bridge out, a
library's generic type that names a class the bridge narrows to for another
method does too (`TreeScanner<String, Void>` beside a `handle(String)`), and a
raw interface that needs the bridge beside a plain supertype that reaches a
generic method of the same erasure has no text that compiles, with the bridge
or without. That is the class compiled against the classes it was read beside:
a whole program decompiled at once writes those supertypes raw too, where the
bridges are then missing, for every generic method of the JDK's (an enum
implementing an interface that extends `Comparator<Order>`, classes
implementing ones that extend `Function<String[], Integer>` or
`ListIterator<String>`), a trade for the classes decompiled alone. Missing on
an interface, the text does not compile where the method above is abstract,
which a class below then lacks, but does where it is a default one, which a
call through the type above then takes (`go(String)` of a `J extends Mid`,
where `Mid extends Rd<String>` is written raw, beside `Rd`'s default
`go(T)`); missing on a class, it does not compile where the method
above is abstract (`unmarshal` of an `X extends BaseX`, where
`BaseX extends XmlAdapter<String, Integer>` is written raw, at 8), and
elsewhere compiles and runs differently: a call through the JDK's type
takes the JDK's method, not the override (`addFirst` of a `Q extends BaseQ`,
where `BaseQ extends ArrayDeque<String>` is written raw, called through a
`Deque<String>`). Writing a supertype's type arguments would serve both; the
bodies, written against erased types, do not take them yet. Not a bridge that
only narrows the return type, which source overrides as it is. One that hands
a parameter on uncast, to a wider one, calls a method of the superclass: where
the head writes that superclass raw, the argument is cast to it
(`tryAdvance((Object) c)` behind `tryAdvance(Consumer)`), as it is the virtual
call would take the bridge itself; where it writes it as it is, the method is
generic (`m(String)` of a `Base<String>` behind an interface's `m(String)`),
and javac writes the bridge - unless the type argument is not the erasure of
the interface's parameter (`Base<List<String>>` behind `m(List<T>)`), and a
bridge that casts to such a method's erased parameter (`m((CharSequence) o)`
for `Base<String>`'s `m(T extends CharSequence)`) still takes the bridge
itself: gaps too. The written bridge calls the method virtually (javac's calls
an inherited one with invokespecial, and a subclass that overrides it has a
bridge of its own, which the text does not write), has none of the annotations
javac copied onto it, its parameters' neither, and is no bridge to reflection
any more. Written, it maps the line javac gave it, the class's. A method the
text leaves out (any other bridge, one of an anonymous class too, `values`, a
record accessor, an implicit constructor) has no lines rather than a guess -
except an anonymous class's constructor, whose lines are the statement that
creates it (`classLines`, which skips the bridges and the other methods javac
made up, but not a lambda's).

The formatter counts a comment where it wraps a line, so formatting the marked
text gives other line breaks, and reflows string literals at other `" + "`
cuts, than formatting the plain one. `cli.DecompileToSourceMapped` formats both
and carries the lines over by the offset of each line's first non-blank
character in the text without whitespace and without those literal cuts
(`carryLines`): the result is DecompileToSourceWith's text. When the texts
differ in anything else, or the marked one does not format, the map is empty -
no lines is better than wrong ones.

## `Set` iteration order (TS) -> sorted slices (Go)

A JS `Set`/`Map` iterates in insertion order, so TS code that picks "the first
candidate that qualifies" is deterministic by accident. Go's map iteration is
randomized, so the same loop can pick a different block on every run and the two
builds drift - silently, since either answer is usually valid.

Wherever a choice is made by scanning a set (the immediate post-dominator among
the candidates, a loop's follow among its exits), collect into a slice and
`sort.Ints` it first, and make the TS side sort too rather than leaning on
insertion order. Sets that are only ever membership-tested (`body`, `visited`,
`folded`) need none of this.

## Test-helper defaults drift: debug info in emitted fixtures

`emitClass` (TS, `decompile.test.ts`) defaults `debugInfo` to **false**;
`emitClassBytes` (Go, `classfile_test.go`) passes **true**. So the same fixture
source yields different local names in the two builds - `arg0`/`var1` from the
descriptor in TS, the real parameter names from the `LocalVariableTable` in Go -
and a ported test that asserts on a name passes in one build and fails in the
other. Use `emitClassBytesNoDebug` on the Go side for any fixture that asserts
reconstructed *text*, and reach for `emitClassBytes` only when the debug table
is the thing under test. The two helpers are not each other's port despite the
matching names; check which one a test needs rather than translating the call.

## Textual guards: JS regexes and Go regexes agree, but prove it per guard

Several decompiler guards read a rendered expression's *text* rather than its
structure (`reads`, `increments`, `withoutLiterals`, `cannotThrow`), because a
flag on the value does not survive being nested into a bigger expression. The
two regex engines line up on everything those guards need, and it is worth
knowing exactly why:

- `\w` is `[0-9A-Za-z_]` in both, so `[\w$]` is the same character class.
- `$` anchors at end of text in both (JS without `/m`, Go without `(?m)`); Go's
  `$` does **not** match before a trailing newline the way some engines do.
- JS `/[.([]/.test(s)` is Go `strings.ContainsAny(s, ".([")`.
- A negated class stops at the delimiter in both, so `([^;]+);$` cannot cross a
  `;` inside a string literal - which is why these guards strip literals first
  and are conservative when they cannot.

Port such a guard by pairing it with a small differential table (feed both
implementations the same dozen strings and diff the booleans) rather than
reading the two regexes and calling them equal - a `;` or a `.` inside a string
literal is exactly where they would quietly disagree.

## Shared CLI helpers: `services/` may import `cli/` (TS) but `mcp` cannot import `cli` (Go)

In TS a module is only its own imports, so `src/services/mcpFiles.ts` imports
`decompileToSource` and `readErrorText` from `src/cli/decompile.ts` without a
cycle (`cli/main.ts -> services/mcpServer.ts -> cli/decompile.ts` is fine).
In Go a package is the unit: `internal/cli` imports `internal/mcp` (it wires
`cappu mcp`), so `internal/mcp` importing `internal/cli` is an import cycle.

The natural home for the shared pair, `internal/compiler`, is out too: it
formats the decompiler's output, and `internal/format` imports `compiler`.
So `togo/internal/mcp/files.go` carries a copy of both helpers with a comment
pointing at the original. Keep the copies in step when the CLI's change (the
error wording is asserted by both MCP test suites), or move the pair into a
small package below both once a third consumer appears.

## String-or-object JSON values (config.Dependency) and ordered keys

A cappu.json dependency entry is either the `"g:a": "version"` shorthand or an
object (`{ "version", "classifier", "exclude" }`). Go has no union type, so
`config.Dependency` carries both through custom marshalers:

- `UnmarshalJSON` peeks at the first byte: `"` decodes into `Version`, anything
  else decodes the object into `type plain Dependency` - a method-less alias of
  the same struct, so `json.Unmarshal` does not recurse into our own method.
- `MarshalJSON` writes the shorthand back when only `Version` is set, so a
  round trip (cappu-lock.json `roots`, `cappu add`) leaves plain entries plain.
- easyjson honours `json.Marshaler`/`json.Unmarshaler` on map values: the
  generated lockfile code delegates with `in.Raw()` + `(v).UnmarshalJSON(data)`
  and `out.Raw(v.MarshalJSON())`, so regenerating after the type change is all
  that is needed (no hand edits, `go run github.com/mailru/easyjson/easyjson`
  from the package dir works without installing the tool).
- The JSON Schema expresses the union as `additionalProperties: {"$ref":
  "#/$defs/dependency"}` with a `oneOf` of string and object; the drift test
  walks `$defs` like any other `properties`, so the object's fields still have
  to match the struct's json tags.
- Editing: `SetDependencyEntry` renders the object form on one line in house
  style; `SetDependency` (a version bump) checks whether the existing value
  starts with `{` and then targets the nested `version` member, so an object
  entry keeps its other fields. Reuse `setRawValue` when another member needs
  non-string JSON.

`config.PackageSource` (`"url"` string or `{ "url", "auth" }`) follows the same
shape; reuse it for any further "shorthand or object" field rather than
inventing a third encoding. Credentials never live in cappu.json: an `auth`
name selects env vars (`CAPPU_SOURCE_<NAME>_*`), resolved through
`httpx.ResolveAuth`, the one `Auth` type `cappu publish` and the package
sources share. A source whose credentials are missing is still constructed
(`packages.NewUnavailableSource`) so the failure surfaces when - and only
when - that repository is actually consulted, naming the variables.

A Go map also forgets key order, which matters where precedence is declaration
order (`dependencies.platform`: the first declared BOM wins, like Maven's first
import). `config.Load` recovers it with the JSONC walker already in
`edit.go` (`walk` + `parseObject`) into a `json:"-"` field
(`Dependencies.PlatformOrder`), `PlatformKeys()` merges it with any keys added
programmatically (sorted, lowest precedence), and the lockfile pins the order
in its own `platformOrder` field so a reorder is a stale lock. Do not put the
order into the roots struct itself: a `json:"-"` field is invisible to the
schema drift test and to easyjson, which is the point.

## Archives someone else packed (`compiler.OpenJar`)

A jar handed to `cappu decompile` or to the MCP `decompile` tool is untrusted,
unlike the jars cappu writes itself (`WriteZip`/`ReadZipEntries`). Three rules
came out of it, all in `internal/compiler/jar.go` and
`internal/cli/decompile_jar.go`:

- **A path on disk is never built from an entry's path.** A file under `--out`
  is placed by the name the class file itself carries, and that name is checked
  part by part (`classFilePath`: nothing empty, no `.`, `;`, `[`, `\`, `:` or
  control character, then `filepath.IsLocal`). `zip.ErrInsecurePath` from
  `zip.NewReader` is therefore not an error to stop at.
- **One reader, a problem list instead of an error.** `Jar.Classes()` returns
  the classes and a `[]JarProblem` for what could not be read (checksum, not a
  class file, a second class of one name, an entry inflating beyond
  `maxJarEntry` - the one limit, and it is reported by name). The caller reports each, goes on,
  and exits non-zero at the end; nothing is dropped without a line on stderr.
- **Multi-release is decided once, at open** (`OpenJar(data, release)`): only
  with `Multi-Release: true` in the manifest, the highest
  `META-INF/versions/<n>` not above the release, `0` for the newest. The CLI
  and the MCP tool both go through it, so they read a jar the same way.

## Deleting project files: never through a link

`cappu clean` (`internal/cli/clean.go`) deletes trees inside the project, and
the build server's `buildTarget/cleanCache` calls the same
`cli.CleanProject`, for whichever target it names: the targets share one
output tree. `os.RemoveAll(p)` follows a link anywhere in p's *parent*
path but unlinks a link at p (and every link below it) instead of following it.
So a target must lie lexically inside the project dir (`filepath.Abs` cleans
it: remove exactly the string you checked, and make BaseDir absolute first so
nothing is resolved twice) and every directory in between must be a plain one:
`Lstat` each and refuse a link. A link at the target itself is refused too: it
is the user's, not build output. Do not build this on `filepath.EvalSymlinks`:
since Go 1.23 it no longer resolves a Windows junction and fails on any path
through one. `Lstat` strips `ModeDir` from a junction (any name-surrogate
reparse point) and sets `ModeIrregular`, while reparse points that are no
links (cloud placeholders) keep `ModeDir`; so a link is `ModeSymlink`, or
`ModeIrregular` without `ModeDir` (`isLink`; a WOF-compressed file looks the
same, so treat an irregular entry `Readlink` cannot read as a plain one).
`resolveLinks` follows both one component at a time with one link budget for
the whole walk, like `EvalSymlinks` (a test compares the two): `..` steps back
from the resolved path, and a link target is spliced in uncleaned, since
cleaning `x/../y` as text before `x` is resolved lands somewhere else. A
configured path, though, is resolved from `cfg.ResolvePath`, which cleans a
relative one: that is the path cappu hands to javac. Inputs (sources,
resources, `cappu.json`, the lockfile, classPath, the `.cappu/lib` dirs, local
packageSources, `.cappu/jdks`) are resolved once and compared by absolute
name and by `os.SameFile` against the resolved input and its ancestors, which
also catches a link into the target and a case-insensitive alias (a mount
point inside a target is not detected). Check every target before deleting
any, then delete through `os.OpenRoot(project)` so a link swapped in after the
check cannot lead outside. `TestCleanTargetsCoverCappuPathsInSources` scans the
non-test sources for `".cappu/..."` and `filepath.Join(".cappu", ...)`
literals, so a new tree spelled either way is hard to forget.

## Facts about the JDK the binary cannot ask for: an embedded table

cappu runs without a JDK, and what it decompiles must not depend on the one a
machine happens to have. A fact it needs about the JDK's own classes - which
member classes and fields `java.util.AbstractMap` hands down, so that a simple
name is not written where an inherited one takes it, and which generic methods
it has, whose bridges javac writes itself - is therefore a table, generated
from `lib/ct.sym` of a JDK, checked in and embedded (`//go:embed`,
`togo/internal/compiler/jdknames.txt`, read once through `sync.OnceValue`).
ct.sym is javac's own record of the API of the releases `--release` takes, its
own perhaps not (JDK 21's holds 8 to 20), so one JDK writes the table for all
of them (JDK 25, 8 to 25), which the jmods of a few JDKs never did: what came
between them, or before the oldest, was guessed. Four rules keep such a table
honest. A fact one too many only costs a little, it holds for any release: a
name too many keeps a name qualified. A class is marked generic (`ArrayList<`)
where any release gives it type parameters (`javax.xml.crypto.NodeSetData` has
them from 9). A fact one too many is wrong about, it marks with the releases
that hold it: a class, and of a class a supertype or a generic method, is
listed with the releases that have it where not all do (`SequencedMap@21-25`,
`ScheduledExecutorService@25` above ForkJoinPool), and read for the release of
the class file asking (`jdkRelease`; an older one than the table's as its
oldest, a newer one as its newest). A class a release does not have is no
class of the JDK's for a class file of that release where the table tells what
it hands down (`handedDown`) or what is above it (`reaches`): a library's
`javax.xml.bind` after 10 is read as any library's type. Its generic methods,
which keep a bridge out (`declaresAbove`), are read as of another release
(`releaseOf`): the newest before that has it, whose API
jakarta.xml.bind-api 2.3.3 and jakarta.activation-api 1.2.2
have (jaxb-api 2.2.12 has 8's), or, of a class the
JDK gained later, which a class file compiled without `--release` names (or
against a library that has the class), its newest, as the JDK that compiled it
had the class. The lookup that tells whether a call is unchecked
(`takesTypeArguments`) takes a library's copy of a class the table lists,
which the siblings do not read, for a class file of any release, as
the JDK's, declaring none of the methods it looks for. The
table's test compares it with ct.sym of the JDK of the machine
(`javaHome`: JAVA_HOME, or the javac on PATH) for every release from 8
up to its newest that ct.sym holds, which the table has to know too (a subset
check for the names, an exact one both ways for the rest, so every leg of the
CI matrix with a JDK runs it, the legs with JDK 21 up to 20; the mark of type
parameters, which a class may gain in a release an older JDK's ct.sym lacks,
only where ct.sym holds every release the table lists the class in, so in
practice only on the leg with the newest JDK); a newer release is logged, as a
JDK newer than the table is no error. `UPDATE_BASELINES=1` writes it anew from
a JDK whose ct.sym holds every release it does; without a JDK, it is checked
to read back as it is written and to merge from its releases into itself
(`TestJdkNamesWriteAndReadBack`). And the code refuses to answer names from
it, but which of its classes are nested, for a class file newer than its
newest release, as it does for a class the table does not list; of its methods
it reads the newest, where a method that release lacks writes a bridge that
clashes rather than silently leaving one out. Still open: a library of a
package the JDK dropped whose class has a generic method the JDK's last one
lacks, whose bridge is then written and clashes; a class file of release 7 or
older reads 8, whose generic methods (`Map.getOrDefault`) keep out a bridge
the class file holds, which javac compiling for 7 does not write itself; JDK
25's ct.sym holds no release before 8; a class file compiled with `-target N`
but not `--release` reads N's API of a class N has (`AbstractElementVisitor8`
at 8, `ElementVisitor` at 11, which lacks `visitRecordComponent`), not that of
the JDK that compiled it, and one of a class the JDK gained later the newest,
where that JDK's was older (`ElementKindVisitor9` of JDK 11, which lacks
`visitTypeAsRecord`): a bridge the class file has is then written where javac
writes it too, which clashes, or left out where javac does not write it, which
does not compile, or, beside a default method of an interface, compiles and
calls another method: that default one, or, on a JDK that has one, the JDK's.

## Nested class names: from InnerClasses, never from the `$`

`$` is a legal character of any class name, so `lib/Lib$Gen` may be a
top-level class as well as a member of `Lib`. Only the InnerClasses attribute
tells them apart: javac lists there every nested class a class file names.
The decompiler writes a `$` as a `.` only before a class that list holds
(`sourceTypeText`, through the `typeScope` every type rendering takes), and
the simple-name pass cuts the top-level class out of a name at the same place
(`namedClasses`). The list is the one of the class file whose constant pool
holds the name: the supertypes of an anonymous class are listed in the
anonymous class's own, not in the one of the class that creates it, so its
`new Super() {` is written with both (`typeScope.with`). A cast with type
arguments to a parameter of a class read beside (`overloadedBeside`) names
classes the file need not list: the file takes the member classes among them
as the class declaring the method lists them (`learnNesting`), so that one
nested in a class the siblings do not read is not written by its binary name.

That list is not the whole answer (#96). javac writes no InnerClasses at all
into a class that names no nested class, so a file without one may well name
`$` classes, which are then top-level. And the spec asks for the entries of
the classes the class constants name only: a file may leave out a nested
class only its descriptors and signatures name, where javac would list it. So
a class the list does not hold is asked itself (`typeScope.topLevel`,
`typeScope.member`, `ClassFile.nestedClass`): a nested class lists itself in
its own InnerClasses, read through the siblings, or keeps an EnclosingMethod,
which only a local or an anonymous class has; and a member class of the
JDK's is among the names its outer class has in the table of the JDK's. The
whole name is asked first: a top-level `A$C$Ex` keeps every `$` though
`A$C`, which is no class, knows nothing. Then each `$` is asked of the name
up to it, also one before a digit or another `$` (`Top$1.X`, `A$.B`), and a
top-level class is created by its name, not written as an anonymous class's
body. A class written inside its outer one names itself by the same rule
(`selfName`): `Lib$Gen.X`. One nested in a local or an anonymous class has
no name source can write and keeps its binary one, which `writtenInPart`
lets no body name, not even its own. Only a class neither knows falls back
on the list: not in it is top-level, and with no list at all the `$` still
splits. Two gaps remain: a member class whose own simple name holds a `$`
(`A.B$C`) is written `A$B.C`, since the outer class an entry names is not
read; and a type annotation inside a nested name (`annotationSet.piece`)
still requires every `$` to be listed, so one on a top-level `$` class is
left out with a comment.

## Generic method heads: erased, also where the throws clause names a variable

The decompiler writes method heads erased: a generic method's parameters and
result are their erasures, and it declares no type parameters. That keeps
overriding intact, which a half-generic head would break: `<T> Object[]
toArray(Object[])` overrides neither `<T> T[] toArray(T[])` nor its erasure.
A throws clause that names a type variable of the method is erased too, to
its bound, so every caller has to catch the bound (#96). A head that declares
only the type parameters and throws the variable was tried and taken back.
It is half-generic, so it overrides no method of a raw or a generic
supertype (`name clash`). And with the parameters erased, X is only in the
throws clause and a call infers it from there alone, as RuntimeException for
a bound of Exception or Throwable (JLS 18.4): a caller that catches the
checked exception its supplier makes no longer compiles (`exception
IOException is never thrown`), nor does a call in the body that throws the
bound (a raw `ThrowingConsumer.accept`, or a generic method with a narrower
bound). A head generic in its parameters too is needed for javac to infer X
as the source did, and is not enough: the arguments and supertypes would
have to be written with their type arguments as well, which the decompiler
does not do.
