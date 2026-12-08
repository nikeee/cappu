# cappu
A Java lsp server and toolchain. Favors convention over configuration.

```diff
- warning -
This is an entirely vibe-coded project that acts as an experiment.
I wanted to know how far I can get by steering an LLM under certain conditions.

Plus I was annoyed by the Java LSP plugin for VSC. :(
```
You can see all prompts [here](https://github.com/nikeee/cappu/blob/main/PROMPTS.md). You probably shouldn't use this project.

## Why?
I was annoyed by the Java extension for VSC that everyone uses. So I vibed my own LSP server. And then added a compiler[^1] and package manager because why not? Now I've got an LSP server, a package management solution and build system.

[^1]: Entirely opt-in, disabled by default. We're using standard `javac`.

I loathe ./gradlew and ./mvnw with random wrapper scripts checked into the repository. Why can't we just use a tool that everyone just runs the latest version of?

Also, gradle uses a turing-complete language for its configuration. This leads to large config drift across different projects. Eventually everything becomes customized and cannot be updated programmatically. Every project eventually becomes different. Using a single declarative JSON and "convention over configuration" file solves that. JSON can be changed programmatically by tools like Renovate/Dependabot or even the CLI tool itself without any LLM use. Not possible with Gradle.

It's 2026 and I still have to do weird things to
- get a list of dependencies with known CVEs / other vulnerabilities
- have a machine-readable list of dependencies + licenses needed for some random enterprise auditing person

These things aren't that hard and can be solved by the package manager. npm, cargo and uv show how it can be done.

The entire Java tooling seems to be centered around the experience in an IDE that is built by a single vendor. It's good, but I get annoyed pretty fast when I try to do something in some other editor. It also prevents LLMs to use the language capabilities when they are not built into the IDE itself.

Tried to run spotless as a pre-commit hook via CLI? Gradle needs to spawn 8 threads to figure out its configuration and needs at least 10 seconds before it even knows how to run the formatter. Even if it didn't change any formatting at all. This is simply not acceptable as as CLI tool.

Using maven or gradle is somehow extremely cumbersome to use in multi-stage Docker builds. Cappu aims to improve that by offering a global cache directory as well as a lockfile. Everything should be as easy as shown below.

Consider this project as an exploration or proof-of-concept that Java can have better tooling than it has now.

## Usage
```sh
# create a new project with cappu.json in $PWD (similar to npm init)
cappu init

# install some dependency and add it to cappu.json
# cappu add <configuration> <group:artifact[:version]>
cappu add implementation com.google.code.gson:gson:2.14.0

# use a BOM: add it as a platform, then add managed dependencies without a version
cappu add platform org.springframework.boot:spring-boot-dependencies:4.1.0
cappu add implementation org.springframework.boot:spring-boot-starter-web

# test-only scopes: testImplementation for what tests compile against,
# testRuntimeOnly for what only the test run needs (a JUnit engine),
# testAnnotationProcessor for processors of the test compile
cappu add testImplementation org.junit.jupiter:junit-jupiter-api:5.12.2
cappu add testRuntimeOnly org.junit.jupiter:junit-jupiter-engine:5.12.2

# install dependencies from the lockfile (similar to npm ci)
cappu install

# build project
cappu compile

# run tests, see examples/junit-app
cappu test

# run one test class (fully qualified, simple name or * pattern), one method, or JUnit tags
cappu test --class FooTest
cappu test --method FooTest#bar
cappu test --include-tag fast --exclude-tag db
cappu test --fail-fast # stop at the first failing test (prints no summary)

# run the application; program arguments go after --, JVM arguments for one run in --jvm-arg
cappu run -- --port 8080
cappu run --jvm-arg=-Xmx2g -- --port 8080
cappu test --jvm-arg=-Dspring.profiles.active=ci

# format all files in the project's sources without waiting 20 seconds for gradle's startup
cappu format
```

JVM arguments and environment variables that should always apply go into `cappu.json`, separately for the application (`cappu run`, `cappu dap`, BSP run) and for the tests (`cappu test`, BSP test):
```jsonc
{
  "runOptions": { "jvmArgs": ["-Xmx2g", "-Dapp.mode=dev"], "env": { "PORT": "8080" } },
  "testOptions": { "jvmArgs": ["--add-opens=java.base/java.lang=ALL-UNNAMED"], "env": { "DB_URL": "jdbc:h2:mem:test" } }
}
```

### Other Stuff
```sh
# check dependencies for known CVEs. Exits with != 0 if there are some. You can use that in CI
cappu audit

# reconstruct Java source from a compiled class (no JDK needed)
cappu decompile build/classes/App.class

# print its bytecode instead, in javap -c -p layout
cappu decompile --disasm build/classes/App.class

# a whole jar: every top-level class with its nested classes, or only the named ones
cappu decompile lib.jar
cappu decompile lib.jar com.acme.Foo 'com.acme.util.*' # '**' also takes the packages below
cappu decompile lib.jar 'com.acme.Foo$Bar' # a nested class on its own, by its binary name

# ...as a source tree (sources/com/acme/Foo.java, module-info.java)
cappu decompile --out sources lib.jar

# --disasm works on jars too (one listing per class file). A multi-release jar is read as
# compilerOptions.release (else as the newest version it holds), or as --release says
cappu decompile --disasm --release 17 lib.jar com.acme.Foo

cappu search commons-lang3 # look up a maven package

cappu tree # cargo tree, npm ls, but for java

cappu verify # check installed dependencies against their checksum, reinstall if mismatch

cappu clean # delete the build output: dist/ and the build trees under .cappu/ (installed dependencies and JDKs stay)

cappu self-upgrade # upgrade cappu binary to latest version

# shell completion: put one of these in your ~/.bashrc or ~/.zshrc
source <(cappu completion bash)
source <(cappu completion zsh)

# get something you can forward to that one compliance person that desperately needs a list of all project dependencies + licenses
cappu licenses # optional --json
```

### LSP Server
Run this in the root of your project (so that it sees `src/main/java` under exactly that path).
```sh
cappu lsp
# optional --port: TCP on 127.0.0.1 instead of stdio (no authentication, the first connection gets the session)
```
You don't have to have a `cappu.json` config as long as your project uses the common paths. However, if you want the LSP server to be able to resolve your dependencies, you should probably add a config file. You can also configure the LSP server in that config file.

### MCP Server
I know you are using AI. AIs should be fairly good at writing Java due to the amount of code in the training set. However, interacting with Java-Code is not ideal for an AI, as most (and the best) Java tooling resides in the most popular IDE. We're here to offer an alternative. Some people like to wire up an LSP server, which you can also do. LSP is not ideal, as it it offset-based. AIs would like to work with names, so cappu also offers this:
```sh
cappu mcp
```
This starts an MCP server that exposes all **read-only-LSP capabilities** as well as all **read-only package management features** like license information, auditing/CVEs and package search. It also serves `decompile` (the source of a `.class` file, of a class on the project's classPath or of a class in any jar - so an agent can read a dependency's code; it also lists the classes of a jar, gives an outline with the bodies left out, or only one method by `Type#method`) and `format` (a file as `cappu format --write` would leave it, returned rather than written). The package management tools need a `cappu.json`; one created while the server runs (`cappu init`) is picked up without a restart.

### Usage without your Colleagues noticing
Your colleagues use an IDE and you obviously don't want to migrate your project to a vibe-coded Java toolchain? Understandable.
You can still use cappu as LSP/MCP server, configure it using `cappu.json` and exclude the config from the repository without touching any checked-in `.gitignore`:
```sh
echo "cappu.json" >> .git/info/exclude
```

### DAP Server
[DAP](https://microsoft.github.io/debug-adapter-protocol//) is like LSP, but for debuggers. Cappu comes with DAP support, so you (or your LLM) has a standardized Interface for debugging your application.
```sh
cappu dap
# optional --port: TCP on 127.0.0.1 instead of stdio (no authentication, the first connection gets the session)
```
In VS Code, the development extension in `vscode-extension/` (open that folder in VS Code and start "Run javalsp extension on examples/debug-app") contributes the `cappu` debugger type and runs `cappu dap` out of `togo/dist/cappu` (`cd togo && make build`). F5 on a Java file under `src/main/java` debugs its `main` (any other file: `compilerOptions.mainClass`); a launch configuration takes the launch request's fields:
```jsonc
{
  "type": "cappu",
  "request": "launch",
  "name": "Debug (cappu)",
  "mainClass": "example.App", // default: compilerOptions.mainClass, else the one class with a main
  "args": [], "vmArgs": [], "classPath": [], "env": {},
  "cwd": "${workspaceFolder}", // cappu dap runs in the project containing it
  "stopOnEntry": false,
  "console": "internalConsole" // "integratedTerminal" or "externalTerminal" for a program that reads stdin
}
```
A launch builds the program like `cappu compile` does (annotation processors included) and starts it like `cappu run`. "Run Without Debugging" (`noDebug`) starts a plain `java` without the debugger. In a terminal the program's exit code is not reported.

With `"test": true` a launch debugs the JUnit tests instead: it builds them like `cappu test` does (in a tree of its own, so a `cappu test` meanwhile does not rebuild under it) and runs them under the debugger, all of them, those of `"testClass"` (a name or `*` pattern, like `--class`) or its one method `"testMethod"`. The exit code is the test run's (1 when a test fails); `vmArgs` and `env` come after `testOptions.jvmArgs` and `testOptions.env`, and `mainClass`, `args`, `classPath` and `stopOnEntry` do not apply.

An attach configuration debugs a JVM that is already running with the JDWP agent listening (`java -agentlib:jdwp=transport=dt_socket,server=y,suspend=n,address=5005 ...`, or `suspend=y` to have it wait for the debugger). Nothing is built; disconnecting leaves the program running, unless the client asks to end it (`terminateDebuggee`):
```jsonc
{
  "type": "cappu",
  "request": "attach",
  "name": "Attach (cappu)",
  "hostName": "localhost", // the default
  "port": 5005,
  "cwd": "${workspaceFolder}" // cappu dap runs in the project containing it: the sources the frames show
}
```
For the sources of library and JDK frames an attach looks in the VM's own class path as far as it exists on this machine, then in the project's test class path (for a VM in a container or behind a tunnel), and in the JDK cappu would start `java` from only when that is the VM's Java version; otherwise JDK frames have no source.

The language server puts code lenses above a `main` method ("Run", "Debug": the extension launches that class this way, "Run" without debugging) and above a test class and a test method ("Run test": `cappu test --class` / `--method` for it, run as a task; "Debug test": a test launch of the same tests). The `main` lenses appear in the `sourcePaths` (what a launch compiles), the test lenses in `src/test/java`. The client has to run their commands (`cappu.run` and `cappu.debug` with the document URI and the main class, `cappu.runTest` and `cappu.debugTest` with the document URI, the class and, for one method, its name), so the server sends these lenses only to a client that asks for them with `"runLenses": true` in its `initializationOptions`; the extension does.

Breakpoints take a condition (a Java expression), a hit count (`5`, `> 5`, `% 5`) and a log message (`i={i}`: a logpoint, it prints and goes on; `\{` is a literal brace, `\\` a backslash). The "Uncaught Exceptions" and "Caught Exceptions" breakpoints stop where an exception is thrown; an unverified breakpoint says why on hover.

Watch expressions, hovers and the debug console evaluate Java expressions in the selected stack frame: names and field paths (`order.customer.name`, `arr[3]`, `arr.length`, `Config.DEFAULT`), operators, and method calls (`list.size()`, `order.total()`), which run in the program with the other threads suspended and are given up on after 5 seconds. A hover never calls a method. Assignments, `new` and lambdas are not evaluated.

Steps do not stop in the JDK's classes. `dapOptions.stepFilters` in `cappu.json` replaces that list (default `["java.*", "javax.*", "jdk.*", "sun.*"]`, `[]` to step into everything); a breakpoint in such a class still stops. A breakpoint or exception that stops the stepping thread, or a pause, ends the step.

Frames of the project's classes show their files, those the annotation processors generated too. A frame in a dependency or in the JDK shows the class's source as well, greyed out in VS Code: the dependency's `-sources.jar` when the package store holds it (cappu does not download it for the debugger; the build server's dependency sources do), the JDK's `lib/src.zip` for a JDK class, else the top-level class it is written in as cappu's decompiler writes it. A frame in such a text shows the text's line, breakpoints can be set in it (on a line of a lambda or of an anonymous class too; one in a class that is not loaded yet binds when it loads), and a step goes on until the text's line changes, so a statement the text writes on one line is one step. A class of the same name that another class loader loads with other lines is not the text's (one a java agent such as JaCoCo instruments still is): its frames have no source, and the text's breakpoints do not bind in it.

### BSP Server
[BSP](https://build-server-protocol.github.io) lets an IDE (IntelliJ, Metals, ...) import the project and drive its builds through cappu. The project shows up as two build targets, `main` and `test`; the server compiles them (diagnostics go to the IDE; cancelling a build stops javac), runs the JUnit tests (all of them, or the class or method you run from the gutter) and runs the application. Each compile and each test run shows up in the IDE as a task with its report: errors and warnings per target, and for a test run every test class and test with its result, failure message and source line, read from the JUnit launcher's XML reports when the run ends (so they arrive together, not one by one). With `testOptions.outputFormat` `"junit"` those reports stay in `reportsDir`, whose `TEST-*.xml` from an earlier run are removed first; a cancelled run reports no results. The IDE gets the javac options of each target as the build passes them, the JDK the build uses (for the project SDK), and for running a main class or a test itself the classpath, `jvmArgs` and `env` that `buildTarget/run` and `buildTarget/test` would use, in the project directory. cappu does not watch the files: after you edit `cappu.json`, install dependencies or create `src/test/java`, reload the project in the IDE (`workspace/reload`), and cappu tells it which targets changed. A reload sent while a build runs waits for that build to finish. The IDE also sees the annotation processors' output as generated sources, the resource directories, the installed dependencies (Maven coordinates from `cappu-lock.json`) and `.cappu/` and `dist/` as build output to leave unindexed. When the IDE asks for dependency sources, cappu downloads each dependency's `-sources.jar` into the package store (a dependency without one is skipped). Cleaning a target in the IDE runs `cappu clean`, for the whole project: main and test share the build output. cappu also debugs through the build server, for Java (`debugProvider` `languageIds: ["java"]`): a client that sends `debugSession/start` gets the address of cappu's debug adapter. On the `main` target it runs the main class `buildTarget/run` would, or the one the IDE names with its arguments, JVM options and environment; on the `test` target it runs the JUnit tests, all of them or one class or method, under the debugger (a request for several classes, methods or targets fails with invalid params). Either runs in the project directory, and with no main class named a launch that finds none or several says to name one in the request's `scala-main-class` data. The IDE's own launch request only starts that program (and says whether to debug it); an attach goes where the IDE's attach request says. The address is a port on 127.0.0.1 that takes one connection within a minute, without authentication: whoever connects first gets the session, as with a JDWP port or Bloop's debug adapter. Ending the server ends the programs its debug sessions launched and detaches from those they attached to. Metals does not debug this way: it sends `debugSession/start` only to a server whose `debugProvider` names `scala` (or to sbt), and otherwise runs its own debug adapter with the classpath, `jvmArgs` and `env` of the run and test environments above.
```sh
cappu bsp --install # writes .bsp/cappu.json, which the IDE discovers
```
The IDE then starts `cappu bsp` itself (BSP over stdio).

### Use in Docker
Having a deterministic build + docker-managed cache is as simple as:
```Dockerfile
FROM your:base AS build
    WORKDIR /code
    COPY --from=ghcr.io/nikeee/cappu:latest /cappu /cappu # get the binary
    RUN --mount=type=bind,source=cappu.json,target=cappu.json \
        --mount=type=bind,source=cappu-lock.json,target=cappu-lock.json \
        --mount=type=cache,target=/root/.cache/cappu \
        /cappu install
    COPY ./ ./
    RUN /cappu compile # jar written to dist/

FROM eclipse-temurin:25-alpine
    COPY --from=build /code/dist/myapp.jar /app.jar
    ENTRYPOINT ["java", "-jar", "/app.jar"]
```
Don't forget to `.dockerignore` the `.cappu` dir.

#### Configure JDK
Tired of clicking through an IDE to configure some JDKs? Configure your JDK of choice in `cappu.json`:
```jsonc
{
    "jdk": "temurin-21", // supports temurin-X and corretto-X
}
```
`cappu install` will download and store the JDK to a global cache dir and use it for compilation. If you don't do that, cappu will use whatever `javac` in your `PATH` points to.

#### GitHub Actions
TODO: setup-cappu

#### What about Kotlin?
We intentionally do not support Kotlin. Adding suport for it would increase this project's complexity by a huge amount. Using java is boring. And [boring technology](https://boringtechnology.club/) is [good](https://jry.io/writing/use-boring-languages-with-llms/). So I don't see any point in supporting Kotlin right now. Maybe some day.

#### The History behind this Project
I didn't want to just say "build a java compiler and LSP server, make no mistakes". You can see most of my prompts in PROMPTS.md.

The result is a Java LSP server. Also a compiler built on the same foundation, just like the TypeScript compiler. The compiler is entirely optional and an even crazier experiment than this toolchain itself.

You probably shouldn't use this. I haven't read most of the source, since this is an experiment. **This readme is the only file that wasn't edited by AI.**

### Contributing
I'm happy to accept contributions in the form of issues, ideas, bugs+reproductions. I won't take PRs, since they probably will be vibe-coded anyways (which is what I am going to do with your issue). **In this project** (not in my other projects), I don't really care if your issues are LLM-generated. Let's explore together how far we can get with 2026 LLM slop.

### Legal Notice
This project is not affiliated with Java, Oracle or similar entities.

cappu is MIT-licensed. Its source formatter contains code derived from [google-java-format](https://github.com/google/google-java-format) (Apache License 2.0); see [THIRD-PARTY-NOTICES.md](THIRD-PARTY-NOTICES.md) for attribution and the full license text.
