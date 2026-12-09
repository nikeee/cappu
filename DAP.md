# DAP Server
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
