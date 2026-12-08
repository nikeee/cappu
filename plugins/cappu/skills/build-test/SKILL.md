---
name: build-test
description: "Use when compiling, type-checking, running, testing or formatting Java in a cappu project: choosing between cappu compile and cappu check, reading their diagnostics and exit codes, producing a jar or fat jar, running the main class, configuring JUnit XML reports or JaCoCo coverage, or fixing formatting and import order, or deleting the build output. Covers compile, check, run, test, format, clean."
---

# Build, check, run, test and format with cappu

`cappu compile` builds with javac and writes to `./dist`. `cappu check` runs
cappu's own type checker (the same engine behind the LSP and the MCP
`diagnostics` tool), writes nothing, and reports more than javac does, so the
two can disagree in both directions. `cappu test` runs the whole suite unless
`--class`, `--method` or a tag flag narrows it; coverage is config-only.

## Commands

| Command | Does | Exit |
|---|---|---|
| `cappu compile [files] [-o classes\|jar\|fat-jar] [--artifact <name>] [-q]` | javac over `sourcePaths` (or the given files), resources copied in, output in `./dist` | 0 ok, 1 compile error, 2 bad flag |
| `cappu check [files]` | cappu's checker over `sourcePaths` (or the files); includes jspecify nullness when enabled | 0 no errors, 1 error diagnostics, 2 no files |
| `cappu run [--jvm-arg=<arg>] [-- args...]` | `compile`, then `java` with the main class; arguments after `--` reach the program verbatim, `--jvm-arg` values reach the JVM | the program's exit code; 1 compile error; 2 no or ambiguous main class, or a bad flag |
| `cappu test [--class <name>] [--method <class>#<method>] [--include-tag <tag>] [--exclude-tag <tag>] [--fail-fast] [--jvm-arg=<arg>]` | compile main, compile `src/test/java`, run the JUnit Platform launcher (JUnit 5 and Vintage) over everything or the selection | the launcher's exit code, 0 = all green; 1 no tests under `./src/test/java` or compile error; 2 a `--class` / `--method` that matches no test class or method |
| `cappu format [files]` | check mode: prints each unformatted file on stdout | 1 if any file is unformatted, 0 if clean, 2 read error |
| `cappu format -w [files]` | rewrites in place, prints the rewritten files | always 0 |
| `cappu clean` | deletes the build output: `./dist` and the build trees under `.cappu/` (`test-build`, `run-build`, `debug-build`, `generated-sources` and its leftover `generated-sources.next-*` staging dirs); keeps `.cappu/lib`, `.cappu/jdks`, the lockfile and everything else; prints each removed path | 0 ok (also when nothing to clean), 1 refused, failed or no `cappu.json` found (nothing deleted on a refusal), 2 unreadable or invalid config |

`-q` hides the per-class listing of `compile`. A `done in ...` timing line goes
to stderr on every command, so piping stdout is safe. Compile errors go to
stderr as `file:line:col: error: message`; the column is 1-based, counted in
UTF-16 units like javac counts, and left out (`file:line: ...`) when javac
prints no caret for the diagnostic. javac's warnings (`-Xlint` ones and those
javac shows by default) come out the same way as `file:line:col: warning:
message` when the build passes too (exit 0), from `compile`, `run`, `test` and
`publish`; one without a source position (`[options]`, `[path]`) as `warning:
message`. javac prints only the first 100 warnings (`-Xmaxwarns` raises
that), and its `only showing the first 100 warnings, of N total` line comes
out as a warning too. javac's `Note:` lines are not shown. When javac fails
over warnings (`-Werror`), the build fails with `error: warnings found and
-Werror specified`.

`cappu clean` checks every target before deleting any: an existing one that is
or is reached through a symlink or junction (a `dist` on a ramdisk, a linked
`.cappu`) or that would take an input with it (main and test sources and
resources, `cappu.json`, the lockfile, classPath entries, the `.cappu/lib`
dependency dirs, a local package source, JDKs) refuses the whole clean. A
`testOptions.reportsDir` outside `./dist` is left alone.

## Procedure: the edit loop

1. **Inner loop with `check`.** After editing, `cappu check` (or the MCP
   `diagnostics` tool with the changed files) gives fast diagnostics without
   producing artifacts. Fix what it reports.
2. **Truth with `compile`.** `cappu compile -q` is what CI and the jar use. A
   clean `check` does not guarantee a clean javac and vice versa; when they
   disagree, javac decides whether the build is green.
3. **Run.** `cappu run -- --port 8080`. The main class comes from
   `compilerOptions.mainClass`, otherwise the single class declaring
   `public static void main(String[])`; with none or several, exit 2 names the
   candidates. There is no `--no-compile`; `run` always compiles first.
   JVM arguments (`-Xmx`, `-D...`, `--add-opens`, `-javaagent:`) and environment
   variables for every run are configured; `--jvm-arg` adds JVM arguments for
   one run, after the configured ones (a later `-D` wins). Its value starts
   with a minus, so write the `=` form, once per argument:
   `cappu run --jvm-arg=-Xmx2g --jvm-arg=-Dapp.mode=dev -- --port 8080`.
   ```jsonc
   "runOptions": {
     "jvmArgs": ["-Xmx1g", "--enable-preview"], // run, dap launches, BSP run
     "env": { "PORT": "8080" }                  // over the inherited environment
   }
   ```
   For one run, an environment variable is set in the shell (`PORT=9090 cappu
   run`); a name that `env` also sets keeps the configured value.
4. **Test.** `cappu test`. Success shows `N tests successful` and `0 tests failed`
   in the text summary. Narrow the run while iterating (every flag repeats):
   - `--class <name>`: a fully qualified name (`com.example.FooTest`), a simple
     name (`FooTest`) or a `*` pattern (`'*IT'`, `'com.example.*'`), matched
     against the compiled classes of `src/test/java`. Nested classes run with
     their outer class; to name one alone, write its `$` name (`'FooTest$Inner'`).
   - `--method <class>#<method>`: the class as for `--class`, the method by
     name (every overload, parameterized and inherited tests included), or
     with parameter types for one overload (`'FooTest#bar(int,java.lang.String)'`).
     With a class pattern, the classes that have the method.
   - `--include-tag <tag>` / `--exclude-tag <tag>`: JUnit 5 tags or tag
     expressions (`'fast & !db'`), alone or on top of a class selection.
   - `--fail-fast`: end the run at the first failing test, exit 1. The JVM
     stops right there: no summary tree, and with `outputFormat: "junit"` the
     earlier XML in `reportsDir` is removed and this run's is incomplete, so
     do not publish reports from a `--fail-fast` run.

   Reports and coverage are configured, not flagged:
   ```jsonc
   "testOptions": {
     "outputFormat": "junit",             // also write JUnit XML (the text summary still streams)
     "reportsDir": "./dist/test-results", // default
     "coverage": true,                    // JaCoCo agent, writes jacoco.exec into reportsDir
     "jvmArgs": ["-Dspring.profiles.active=test"], // JVM arguments of the test JVM
     "env": { "DB_URL": "jdbc:h2:mem:test" }       // its environment, over the inherited one
   }
   ```
   `testOptions.jvmArgs` / `env` are separate from `runOptions`: the tests get
   none of the program's settings. `cappu test --jvm-arg=-Dkey=value` adds JVM
   arguments for one run.
5. **Format.** `cappu format` lists offenders (exit 1); `cappu format -w` fixes
   them. Output is google-java-format compatible. Configure via:
   ```jsonc
   "formatterOptions": {
     "style": "google",                     // or "aosp" (4-space)
     "ignore": ["src/generated/**"],        // globs relative to cappu.json
     "importOrder": ["com.*", "", "java.*", "javax.*", "", "*"]
   }
   ```
   `importOrder` entries are package prefixes ending in `*`, or `""` for a blank
   line; the longest prefix wins, static imports always come first, unmatched
   imports form a trailing group. The MCP tool `organize_imports` follows the
   same settings.

## Outputs in `./dist`

| `output` / `-o` | Result |
|---|---|
| `classes` (default) | package tree, runnable with `java -cp ./dist com.example.Main` |
| `jar` | `<artifactId>-<version>.jar` when both are set, else `<directory name>.jar`; with full coordinates also the generated POM |
| `fat-jar` | the jar plus every dependency jar's contents; same-path `META-INF/services/*` and `spring.factories` are merged, so Spring Boot runs from one jar |

`--artifact app` forces `dist/app.jar`, handy for Dockerfiles. WAR is not
supported. Test results and `jacoco.exec` land in `testOptions.reportsDir`.

## CI annotations

With `GITHUB_ACTIONS=true`, `FORGEJO_ACTIONS=true` or `GITEA_ACTIONS=true`,
diagnostics and unformatted files are additionally printed as
`::error file=...,line=...,col=...::message` (`col` only when the column is
known) so the platform annotates the diff. GitHub shows only 10 warning and
10 error annotations per step, so a command emits at most 10 of each; the
rest are still in the log. A bare
`CI=true` does not trigger this. The `ci-release` skill has the full pipeline.

## Gotchas checklist

- [ ] `check` passing is not `compile` passing; run `compile` before declaring done.
- [ ] Nullness diagnostics come only from `check` and the LSP; `compile` ignores them.
- [ ] `format -w` always exits 0; the gate is flagless `format`.
- [ ] One class or method: `cappu test --class FooTest`, `cappu test --method FooTest#bar`; exit 2 means the name matched no test class or method.
- [ ] No `--coverage` flag; use `testOptions`.
- [ ] Tests must live under `./src/test/java`; other locations are not found.
- [ ] Program arguments go after `--`: `cappu run -- arg1 arg2`.
- [ ] Ambiguous main class? Set `compilerOptions.mainClass`.
- [ ] Extra javac flags go in `compilerOptions.javacOptions`; they never reach `java`, so `--enable-preview` also goes into `runOptions.jvmArgs` and `testOptions.jvmArgs`.
- [ ] JVM arguments for one run: `--jvm-arg=<arg>` (with `=`, once per argument), on `run` before the `--`.
- [ ] Jar name depends on `artifactId` and `version`; use `--artifact` for a fixed name.
