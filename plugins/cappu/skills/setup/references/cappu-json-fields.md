# cappu.json field reference

Taken from `cappu config-schema` (cappu 0.1.23) and the defaults in the cappu
sources. Everything is optional; an unset section takes the defaults below.
Unknown keys are ignored silently, so a typo does nothing rather than fail.

## Top level

| Field | Type | Default | Notes |
|---|---|---|---|
| `groupId` | string | unset | `[A-Za-z0-9_.-]+`. Needed for `publish`; together with `artifactId` and `version` it names the jar `<artifactId>-<version>.jar` |
| `artifactId` | string | unset | same pattern |
| `version` | string | unset | strict semver `MAJOR.MINOR.PATCH[-prerelease]`. `cappu version major|minor|patch` bumps it |
| `license` | string | unset | valid SPDX expression, otherwise config loading fails |
| `jdk` | string | unset | `temurin-<n>` or `corretto-<n>`; provisioned by `cappu install`, used for compile, run and test; beats `compilerOptions.javac` |
| `packageSources` | (string \| `{ "url": string, "auth"?: string }`)[] | `https://maven-central-eu.storage-download.googleapis.com/maven2` (Central mirror), Maven Central, `https://maven.google.com`, `https://plugins.gradle.org/m2` | lookup order; `auth` is the NAME in `CAPPU_SOURCE_NAME_USERNAME`/`_PASSWORD` or `CAPPU_SOURCE_NAME_TOKEN` (upper case, digits, `_`); a `file://` URL or a path (`~/.m2/repository`, relative to cappu.json) is a local repository; the mirror is first because Central rate-limits |
| `publishRepository` | URL | unset | falls back to Maven Central; `--repo` and `CAPPU_PUBLISH_REGISTRY` override it |
| `dependencies` | object | `{}` | six configuration maps plus `platform`, see below |
| `compilerOptions` | object | `{}` | |
| `testOptions` | object | `{}` | |
| `runOptions` | object | `{}` | |
| `formatterOptions` | object | `{}` | |
| `lspOptions` | object | `{}` | |
| `dapOptions` | object | `{}` | |
| `auditOptions` | object | `{}` | Go build only |

## dependencies

Each configuration is a map `"group:artifact": entry`, where entry is the
version string, `""` for a version a platform manages, or an object
`{ "version"?: string, "classifier"?: string, "exclude"?: string[] }` (omit
`version` for a managed entry; `exclude` patterns are `group:artifact`, either
side may be `*`). `dependencies.platform` is a map `"group:artifact": "version"`
of BOMs: their `dependencyManagement` supplies the managed versions and
overrides transitive versions; when two platforms manage the same artifact the
first declared wins (file order; reordering re-resolves). A `""` entry with no platform at all is a config
error; one no platform manages fails at resolve time.

| Configuration | Installed to | Compile classpath | Meaning |
|---|---|---|---|
| `api` | `.cappu/lib/classes` | yes | like `implementation`, but the type is part of your public API; published with Maven `compile` scope |
| `implementation` | `.cappu/lib/classes` | yes | normal compile and runtime dependency; Maven `compile` and `optional` map here; published with Maven `runtime` scope |
| `compileOnly` | `.cappu/lib/compile-only` | yes, compile only | Maven `provided`: on javac's classpath, never in a fat jar, `run` or a debuggee; published with Maven `provided` scope |
| `runtimeOnly` | `.cappu/lib/runtime-only` | no, runtime (fat jar, `run`, tests, debuggee) only | Maven `runtime`: drivers, logging backends; published with Maven `runtime` scope |
| `annotationProcessor` | `.cappu/lib/processors` | no, processor path only | the processor artifact itself; runs on the main compile only, never on the test compile (a processor the tests need too goes under `testAnnotationProcessor` as well); not published in the POM |
| `testImplementation` | `.cappu/lib/test-classes` | tests only | JUnit, Mockito, ...; published with Maven `test` scope |
| `testRuntimeOnly` | `.cappu/lib/test-runtime-only` | no, test run only | JUnit engines, `junit-platform-launcher`: on the launcher's classpath, never on the test compile's; resolved as one graph with `testImplementation`; published with Maven `test` scope |
| `testAnnotationProcessor` | `.cappu/lib/test-processors` | no, test processor path only | processors for the test compile; generated sources go to `.cappu/test-build/generated-sources`; once one is installed the test compile passes `-processorpath`, so javac no longer finds processors on the test classpath (Lombok under `compileOnly`, JDK 22 and older), like Gradle; not published in the POM |
| `platform` | nothing (metadata only) | no | BOMs; published as `<type>pom</type><scope>import</scope>` entries of `<dependencyManagement>` |

## compilerOptions

| Field | Type | Default | Notes |
|---|---|---|---|
| `classPath` | string[] | `["./.cappu/lib/classes", "./target/dependency", "./build/libs", "./lib", "./libs"]` | directories of `.class` files or jars; a custom list replaces the defaults (only `./.cappu/lib/classes` is re-added). Missing dirs are ignored |
| `sourcePaths` | string[] | `["./src/main/java", "./src/generated/java"]` | |
| `resourcePaths` | string[] | `["./src/main/resources"]` | copied verbatim into the output |
| `output` | `"classes"` \| `"jar"` \| `"fat-jar"` | `"classes"` | what `compile` writes to `./dist`; `-o` overrides per call. `fat-jar` merges `META-INF/services/*` and `spring.factories` from all jars |
| `javac` | string | `"javac"` | binary to compile with; a provisioned `jdk` wins |
| `javacOptions` | string[] | `[]` | extra javac arguments (`-parameters`, `-Xlint:all`, `-Werror`, `-A<key>=<value>`), placed after cappu's own and before the sources in every javac run: `compile`, `run`, `test`, `publish`, `dap`, `bsp`. The experimental compiler ignores them (its annotation-processing pass still gets them). They never reach `java`: `--enable-preview` (which also needs `release`) needs `JDK_JAVA_OPTIONS=--enable-preview` for `run` and `test` |
| `release` | integer >= 8 | javac's own | `javac --release`: language level and class file version |
| `mainClass` | string | the single `main(String[])` found | required by `run`, `dap` and executable jars when there are 0 or more than 1 candidates |
| `experimentalCompiler.enabled` | boolean | `false` | cappu's own bytecode emitter instead of javac. Leave off unless testing it |
| `experimentalCompiler.failOnDegrade` | boolean | `true` | fail when a method body degrades to a placeholder |
| `experimentalCompiler.validate` | boolean | `false` | also run javac and require identical normalized bytecode; needs `output: "classes"` |
| `experimentalCompiler.debugInfo` | boolean | `false` | emit `LocalVariableTable` like `javac -g` |
| `nullness.enabled` | boolean | `false` | jspecify flow-aware nullness diagnostics in `check` and the LSP; never a javac error |
| `nullness.nullableAnnotations` | string[] | `["org.jspecify.annotations.Nullable"]` | matched by simple name |
| `nullness.nonNullAnnotations` | string[] | `["org.jspecify.annotations.NonNull"]` | |
| `nullness.nullMarkedAnnotations` | string[] | `["org.jspecify.annotations.NullMarked"]` | |
| `nullness.nullUnmarkedAnnotations` | string[] | `["org.jspecify.annotations.NullUnmarked"]` | |

Not a field: `quiet`. Use `cappu compile -q`.

## testOptions

| Field | Type | Default | Notes |
|---|---|---|---|
| `outputFormat` | `"text"` \| `"junit"` | `"text"` | `junit` additionally writes JUnit XML into `reportsDir` (not from a debug test launch); the text summary always streams to stdout |
| `reportsDir` | string | `"./dist/test-results"` | |
| `coverage` | boolean | `false` | attaches the JaCoCo agent and writes `jacoco.exec` into `reportsDir` |
| `jvmArgs` | string[] | `[]` | JVM arguments of the test JVM (`-Xmx1g`, `-Dkey=value`, `--add-opens=...`, `-javaagent:...`), one array entry per argument, for `cappu test` and BSP `buildTarget/test`; `cappu test --jvm-arg=<arg>` values and a BSP request's `jvmOptions` come after them. An entry must not be empty |
| `env` | object (name to string) | `{}` | environment variables of the test JVM, over the inherited environment; a BSP request's `environmentVariables` go over these. A name must be non-empty and without `=` |

Selecting tests is not configured here: use the `cappu test` flags `--class`,
`--method`, `--include-tag` and `--exclude-tag` (and `--fail-fast` to stop at
the first failure).

## runOptions

How the program's JVM starts: `cappu run`, a `cappu dap` launch and BSP
`buildTarget/run`. Tests do not get these; they have `testOptions.jvmArgs` and
`testOptions.env`.

| Field | Type | Default | Notes |
|---|---|---|---|
| `jvmArgs` | string[] | `[]` | JVM arguments (`-Xmx1g`, `-Dkey=value`, `--add-opens=...`, `-javaagent:...`), one array entry per argument, placed before the classpath and main class; `cappu run --jvm-arg=<arg>` values and a DAP launch's `vmArgs` come after them, so a `-D` or `-Xmx` repeated there wins. An entry must not be empty; cappu's own `-cp` follows all of them |
| `env` | object (name to string) | `{}` | environment variables of the program, over the inherited environment (a name set here beats the shell's); a DAP launch's `env` and a BSP request's `environmentVariables` go over these. A name must be non-empty and without `=` |

Program arguments are not configured: `cappu run -- arg1 arg2`.

## formatterOptions

| Field | Type | Default | Notes |
|---|---|---|---|
| `style` | `"google"` \| `"aosp"` | `"google"` | 2-space vs 4-space google-java-format styles |
| `ignore` | string[] | `[]` | globs relative to the config directory, skipped by `format` |
| `importOrder` | string[] | unset | each entry is a package prefix ending in `*` (`java.*`, `*`) or `""` for a blank line; longest prefix wins; static imports always form the first group; unmatched imports form a trailing group. Example: `["android.*", "com.*", "", "org.*", "*", "", "java.*", "javax.*"]` |

The MCP tool `organize_imports` follows the same settings, so it agrees with `cappu format`.

## lspOptions

| Field | Type | Default |
|---|---|---|
| `inlayHints.parameterNames` | boolean | `true` |
| `inlayHints.varTypes` | boolean | `true` |

## dapOptions

| Field | Type | Default | Notes |
|---|---|---|---|
| `enableAssertions` | boolean | `false` | passes `-ea` to every debug launch, before `runOptions.jvmArgs`; a launch request's `vmArgs` (`-da`) still override |
| `stepFilters` | string[] | `["java.*", "javax.*", "jdk.*", "sun.*"]` | classes a debugger step (`stepIn`, `next`, `stepOut`) does not stop in (a breakpoint in them does): a class name, or one with a leading or trailing `*`. A list replaces the default, `[]` filters nothing. An empty entry, a bare `*` and a `*` anywhere else (`a.*.b`, `java.**`, `*.x.*`) are config errors |

## auditOptions

Go build only; the Node build ignores this section.

| Field | Type | Default | Notes |
|---|---|---|---|
| `ignore` | `{ "id": string, "reason": string }[]` | `[]` | advisories `cappu audit` still prints but no longer fails on. `id` is an OSV id (`GHSA-...`) or `CVE-` alias, case-insensitive, no duplicates; `reason` is required. An entry matching no finding fails the audit unless `--allow-stale-ignores` is passed; see the `dependencies` skill |

## Environment variables

| Variable | Effect |
|---|---|
| `CAPPU_PACKAGE_STORE` | global jar cache directory (default under `~/.cache/cappu`) |
| `CAPPU_JDK_STORE` | global directory for provisioned JDKs |
| `CAPPU_PUBLISH_REGISTRY`, `CAPPU_PUBLISH_USERNAME`, `CAPPU_PUBLISH_PASSWORD`, `CAPPU_PUBLISH_TOKEN` | `publish` target and credentials; see the `ci-release` skill |
| `CAPPU_SOURCE_<NAME>_USERNAME` + `CAPPU_SOURCE_<NAME>_PASSWORD`, or `CAPPU_SOURCE_<NAME>_TOKEN` | credentials of the `packageSources` entry whose `auth` is `NAME` |
| `CLAUDECODE`, `AGENT`, `AI_AGENT`, `CURSOR_AGENT`, `GEMINI_CLI`, `AUGMENT_AGENT`, `CLINE_ACTIVE`, `OPENCODE_CLIENT`, `TRAE_AI_SHELL_ID`, `CODEX_SANDBOX` | any non-empty value switches on agent mode (JSON or SARIF output, no colour) |
| `GITHUB_ACTIONS`, `FORGEJO_ACTIONS`, `GITEA_ACTIONS` | `true` makes diagnostics also print `::error file=...,line=...::msg` annotations |
