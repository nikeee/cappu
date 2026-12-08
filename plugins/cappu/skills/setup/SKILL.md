---
name: setup
description: "Use when creating a new Java project with cappu, reading or editing cappu.json (any field: JDK pinning, source and resource paths, output kind, main class, javac flags, annotation processors, nullness), installing or upgrading the cappu binary, or when you land in a repo that has a cappu.json and need to know its layout. Not for migrating from Maven or Gradle - see the migrate skill."
---

# Set up and configure a cappu project

cappu is a single-module Java toolchain driven by one JSONC file, `cappu.json`,
found by walking up from the current directory (`-c <file>` points elsewhere).
Dependency versions are pinned literally or managed by a BOM listed under
`dependencies.platform`. There is no parent POM, `${property}` resolution,
multi-module reactor, Kotlin or WAR support. `cappu config-schema` prints the schema;
`references/cappu-json-fields.md` lists every field with defaults and gotchas.

## Procedure

1. **Have the binary.** `cappu --version`. If missing, download the release
   asset for the platform from https://github.com/nikeee/cappu/releases/latest
   (`cappu-linux-x64`, `cappu-linux-arm64`, `cappu-darwin-arm64`,
   `cappu-darwin-x64`, `cappu-win-x64.exe`, `cappu-win-arm64.exe`), `chmod +x`,
   put it on PATH. Later `cappu self-upgrade` pulls the newest release. There is
   no npm package. `cappu rage` prints version and environment for bug reports.
   `cappu completion bash|zsh` prints a shell completion script (exit 2 on a
   missing or unknown shell); `source <(cappu completion zsh)` in the rc file.
2. **Scaffold.** `cappu init -y` writes `cappu.json` (groupId `com.example`,
   artifactId = directory name, version `1.0.0`, `output: "fat-jar"`, four empty
   dependency maps), a `.gitignore` for `/.cappu/` and `/dist/`, and `src/`.
   `--with-schema` also writes `cappu.schema.json` plus a `$schema` pointer for
   editor completion. Without `-y` it prompts interactively.
3. **Keep the config minimal.** The standard layout (`src/main/java`,
   `src/main/resources`, `src/test/java`) needs no path settings.
   ```jsonc
   {
     "groupId": "com.example",
     "artifactId": "shop",
     "version": "1.0.0",               // strict semver; "1.0" is rejected, "1.0.0-SNAPSHOT" is fine
     "compilerOptions": {
       "release": 21,                  // integer, passed as javac --release
       "output": "fat-jar",            // "classes" (default) | "jar" | "fat-jar"
       "mainClass": "com.example.Main" // only needed when more than one main() exists
     },
     "dependencies": {
       "platform": { "org.junit:junit-bom": "6.1.1" },            // BOMs: manage versions of "" entries
       "implementation": { "com.google.code.gson:gson": "2.14.0" },
       "testImplementation": { "org.junit.jupiter:junit-jupiter": "" } // version from the platform
     }
   }
   ```
4. **Pin the JDK (optional).** `"jdk": "temurin-21"` or `"corretto-21"`.
   `cappu install` downloads it into the global cache (`~/.cache/cappu`, override
   with `CAPPU_JDK_STORE`) and compiles with it. It beats `compilerOptions.javac`.
   Without it cappu uses whatever `javac` is on PATH.
5. **Install, build, test.** `cappu install`, `cappu compile`, `cappu test`. The
   `dependencies` and `build-test` skills cover those commands in depth.
6. **Wire the agent tooling (optional).** This plugin's `.mcp.json` already
   starts `cappu mcp`; without the plugin run `claude mcp add cappu -- cappu mcp`.
   The `code-intel` skill explains the tools.

## Layout

| Path | What | Commit? |
|------|------|---------|
| `cappu.json` | project config, JSONC (comments and trailing commas allowed) | yes |
| `cappu-lock.json` | resolved dependency set with a SHA-256 per jar | yes |
| `.cappu/` | installed jars (`lib/classes`, `lib/compile-only`, `lib/runtime-only`, `lib/test-classes`, `lib/test-runtime-only`, `lib/processors`, `lib/test-processors`), provisioned JDK, local state | no, gitignore and dockerignore it |
| `dist/` | every build output: classes, jars, POM, test reports, coverage | no |
| `src/main/java`, `src/generated/java` | sources (`compilerOptions.sourcePaths`) | yes |
| `src/main/resources` | copied verbatim into the classes tree or jar | yes |
| `src/test/java`, `src/test/resources` | tests; fixed location, not configurable | yes |

## Frequent config tasks

- **BOMs / platforms**: `dependencies.platform` lists BOMs
  (`"org.springframework.boot:spring-boot-dependencies": "4.1.0"`); a
  dependency declared with version `""` takes the platform's version, and the
  platform overrides transitive versions. Exclusions and classifiers use the
  object form (`{ "version": "1.0", "exclude": ["g:a"], "classifier": "x" }`).
  See the `dependencies` skill.
- **Annotation processors** go under `dependencies.annotationProcessor`
  (installed to `.cappu/lib/processors`, never on the compile classpath) and
  their API library under `implementation`. MapStruct: `org.mapstruct:mapstruct`
  in `implementation`, `org.mapstruct:mapstruct-processor` in
  `annotationProcessor`. Immutables: `org.immutables:value` in both. A
  processor only the tests need goes under `testAnnotationProcessor`
  (`.cappu/lib/test-processors`, the test compile's processor path only).
  `annotationProcessor` never runs on the test compile, so a processor both
  compiles need (Lombok used in tests too) goes under both. Once any
  `testAnnotationProcessor` is installed, the test compile passes
  `-processorpath`, and javac no longer finds processors on the test
  classpath (Lombok under `compileOnly`, on JDK 22 and older), like Gradle.
- **JUnit engines** and other jars only the test run needs (never referenced
  by test code) go under `dependencies.testRuntimeOnly`
  (`.cappu/lib/test-runtime-only`): on the launcher's classpath, off the test
  compile's.
- **Extra javac flags** (`-parameters` for Spring and Jackson, `-Xlint:all`,
  `-Werror`, `-A<key>=<value>` processor options): `compilerOptions.javacOptions`,
  a string array every javac run gets. It never reaches `java`, so
  `--enable-preview` (which also needs `release`) also goes into
  `runOptions.jvmArgs` (for `run`, `dap` and BSP run) and `testOptions.jvmArgs`
  (for `test`).
- **JVM arguments and environment variables** (`-Xmx`, `-D...`, `--add-opens`,
  `-javaagent:`): `runOptions.jvmArgs` / `runOptions.env` for the program,
  `testOptions.jvmArgs` / `testOptions.env` for the tests. One-off JVM
  arguments: `cappu run --jvm-arg=-Xmx2g`, `cappu test --jvm-arg=-Dk=v`.
- **Extra classpath entries** (a sibling module's jar, a vendored lib): set
  `compilerOptions.classPath`. It replaces the default list; `./.cappu/lib/classes`
  is re-added automatically but `./target/dependency`, `./build/libs`, `./lib`
  and `./libs` are not, so re-list what you still need.
- **Nullness (jspecify)**: `compilerOptions.nullness.enabled: true` plus the
  `org.jspecify:jspecify` dependency. Annotation lists match by simple name, so
  JSR-305 projects can repoint them. It is a `check`/LSP diagnostic, never a
  `compile` error.
- **Formatting and imports**: `formatterOptions.style` (`google` 2-space, `aosp`
  4-space), `ignore` globs, `importOrder`. See `build-test`.
- **Tests**: `testOptions.outputFormat: "junit"`, `coverage: true`. See `build-test`.
- **Package sources**: `packageSources` lists maven2 repositories in lookup
  order (Google's Maven Central mirror, Maven Central, maven.google.com and the
  Gradle plugin portal by default; the mirror comes first because Central
  rate-limits). An entry is a URL string, or `{ "url": "...", "auth": "NEXUS" }`
  for a repository that needs credentials: `auth` names the env vars
  `CAPPU_SOURCE_NEXUS_USERNAME` + `CAPPU_SOURCE_NEXUS_PASSWORD` (basic) or
  `CAPPU_SOURCE_NEXUS_TOKEN` (bearer); nothing secret goes into the file, and a
  missing credential fails the first fetch from that source naming the
  variables; rejected credentials (HTTP 401/403) are an error, not a miss. A
  `file://` URL or a path written as one (`/...`, `./...`, `../sibling/repo`,
  `~/.m2/repository`; relative to cappu.json) is a local repository, read live
  (no metadata cache). A bare host name without a scheme is a config error.
  `-SNAPSHOT` jars never come from the global store and are re-downloaded on
  every install.

**Gotcha - `quiet` is not a config key.** The cappu repo's own `examples/*/cappu.json`
set `compilerOptions.quiet`; the loader tolerates unknown keys, so it does nothing.
Use `cappu compile -q`.

**Gotcha - strict values.** `license` must be a valid SPDX expression (`MIT`,
`(MIT OR Apache-2.0)`); a free-text name fails config loading. `groupId` and
`artifactId` match `[A-Za-z0-9_.-]+`. `release` is an integer, not `"21"`.

## Using cappu next to Maven or Gradle without telling anyone

Keep `cappu.json` out of the repo with `echo cappu.json >> .git/info/exclude`,
then use `cappu lsp`, `cappu mcp`, `cappu format` and `cappu audit` on the side.
The LSP works without any `cappu.json` when the layout is conventional, but
dependency resolution needs one. The default `classPath` already includes
`./target/dependency` and `./build/libs`, so jars that Maven or Gradle copied
there are visible to the language server.

For an IDE that speaks the Build Server Protocol, `cappu bsp --install` writes
`.bsp/cappu.json`; the IDE then runs `cappu bsp` (stdio) to compile the `main`
and `test` targets, run the JUnit tests (all, or the classes and methods the
IDE selects) and run the main class. The targets carry the JDK the build uses
(`dataKind: "jvm"`), and `buildTarget/jvmRunEnvironment` /
`buildTarget/jvmTestEnvironment` give an IDE that runs code itself the
classpath, `runOptions` / `testOptions` `jvmArgs` and `env`, and the project
directory as working directory. The server does not watch files: after
editing `cappu.json`, `cappu install` or creating `src/test/java`, reload the
project in the IDE (`workspace/reload`); the server answers with
`buildTarget/didChange` for the targets that changed. A reload during a
build waits for it, and a `cappu.json` that does not parse fails the reload
and keeps the previous config. The server also reports generated sources
(`.cappu/generated-sources/sources`), `resourcePaths`, the locked
dependencies as Maven modules, `.cappu/` and `dist/` as output paths, and on
`buildTarget/dependencySources` downloads each dependency's `-sources.jar`
into the package store (`CAPPU_PACKAGE_STORE`), skipping those without one
(asked once per session, again after a reload).
`buildTarget/cleanCache` runs `cappu clean` for the whole project, whichever
target it names.

The server debugs too (`debugProvider` `languageIds: ["java"]`, `canDebug`
on both targets), for a client that sends `debugSession/start`. Metals does
not: it sends it only to a server whose `debugProvider` names `scala` (or to
sbt), and otherwise debugs with its own adapter from
`buildTarget/jvmRunEnvironment` / `jvmTestEnvironment`.
`debugSession/start { targets: [one target], dataKind?,
data? }` answers `{ uri: "tcp://127.0.0.1:<port>" }`, where cappu's debug
adapter (the one `cappu dap` runs, see the debug skill) takes one connection
within 60 seconds and serves one DAP session. The port has no
authentication: the first local connection gets the session, as with a JDWP
port or Bloop's adapter. What its `launch` runs comes
from the request, the client's launch arguments are not read except
`noDebug`; it runs in the project directory, as `buildTarget/run` does:

- `main` without data: the main class `buildTarget/run` picks (when no
  class or several declare `main` and `compilerOptions.mainClass` is unset,
  the launch fails and says to name it in `scala-main-class` data);
  `scala-main-class` data `{ class, arguments, jvmOptions,
  environmentVariables: ["NAME=value"] }` names it.
- `test` without data: every JUnit test; `scala-test-suites` data
  `["pkg.FooTest"]` one class; `scala-test-suites-selection` data
  `{ suites: [{ className, tests: [] or [method] }], jvmOptions,
  environmentVariables }` one class or one method.
- `scala-attach-remote` on either target: no launch, the client's `attach`
  request (`hostName`, `port`) says where the JVM runs.

More than one target, test class or method, `scala-main-class` on `test`,
test suites on `main` and any other `dataKind` fail with invalid params
(-32602). Ending the server (or the client closing the connection without a
`disconnect`) ends the session as a `disconnect` would: a launched program
ends, an attached one is detached from and goes on running.

## Agent mode

When any of `CLAUDECODE`, `AGENT`, `CURSOR_AGENT`, `GEMINI_CLI` (and similar
agent variables) is set, cappu detects an agent: `licenses`, `tree`, `search`
and `show` print JSON without a flag, `audit` prints SARIF, colour and progress
animation are off. There is no opt-out. `cappu audit --format text` gives the
human report; `cappu audit --json` is a usage error (exit 2). CI does not set
these variables, so pass `--json` or `--format sarif` explicitly there.

## Gotchas checklist

- [ ] `cappu.json` is JSONC at the module root; one module = one project.
- [ ] Every version literal; strict semver for `version`, SPDX for `license`.
- [ ] `.cappu/` and `dist/` ignored by git and Docker.
- [ ] Custom `classPath`? Re-list the conventional dirs you rely on.
- [ ] Processors: processor under `annotationProcessor`, its API under `implementation`.
- [ ] `jdk` set? Expect a JDK download on the first `cappu install`.
- [ ] Help is `cappu --help` and `cappu <command> --help`; `cappu help` is not a command.
