---
name: debug
description: "Use when you need to debug a running Java program in a cappu project with breakpoints (conditional, hit count, logpoints, exceptions), stepping, variable inspection and expression evaluation by driving cappu dap over the Debug Adapter Protocol, or when configuring debug launches (mainClass, args, vmArgs, env, cwd, stopOnEntry, noDebug, console, test, testClass, testMethod, assertions, step filters) or attaching to a running JVM (hostName, port, terminateDebuggee). Not for compile errors or failing tests without a debugger - see build-test."
---

# Debug a cappu project over DAP

`cappu dap` is a Debug Adapter Protocol server: it compiles the project with
debug info (the same javac run as `cappu compile`, annotation processors
included; a `-g:none` in `javacOptions` does not apply to it), launches the main class under JDWP itself, and bridges breakpoints,
stepping, stack frames and variables. A launch can also run the JUnit tests
under the debugger (see "Debugging tests"), and `attach` connects to a JVM
that is already running (see "Attach request fields"). Advertised
capabilities are `configurationDone`, `terminate`, `terminateDebuggee`, `setVariable`,
`evaluateForHovers`, `conditionalBreakpoints`, `hitConditionalBreakpoints`,
`logPoints`, `exceptionInfoRequest` and the `exceptionBreakpointFilters`
`caught` and `uncaught`.
You read state through `variables` and `evaluate` and change it with
`setVariable`. VS Code
gets a `cappu` debugger type from cappu's `vscode-extension/`; from an agent
you drive the protocol yourself, and a runnable Node client is in
`references/dap-client.md`. A build server client that sends
`debugSession/start` to `cappu bsp` gets the same adapter, and the request
chooses what the launch runs (see the setup skill); Metals does not send it
for Java and runs its own adapter.

Each session builds in a tree of its own, a new `.cappu/debug-build/session-*`
directory (its classes, what the annotation processors generate for it, a
test launch's `test-build`), so that another session or build does not
rebuild under its program, and removes it when the session ends, before it
answers the `disconnect`. The tree of an adapter that was killed stays
until `cappu clean`.

## When to use it

Reach for DAP when the question is "what are the values at line N" and a
`System.out.println` round-trip through `cappu run` would be slower or would
touch code you must not edit. For a crash with a stack trace, `cappu run` and
the trace are usually enough.

## Procedure

1. **Know the main class.** `compilerOptions.mainClass`, or exactly one `main`
   in the sources; otherwise pass `mainClass` in the launch request.
2. **Start the adapter** from the project root: `cappu dap` (stdio,
   `Content-Length`-framed JSON) or `cappu dap -p 4711` (TCP on 127.0.0.1
   only; one connection, the first, without authentication).
3. **Drive the session** in this order (the order cappu's own tests use):

   | # | Request | Notes |
   |---|---|---|
   | 1 | `initialize` `{ adapterID: "cappu" }` | then wait for the `initialized` event |
   | 2 | `launch` `{ mainClass?, args?, vmArgs?, classPath?, env?, cwd?, stopOnEntry?, noDebug?, console?, test?, testClass?, testMethod? }` | compiles and starts the JVM suspended. Or `attach` `{ hostName?, port }` to a running JVM, see "Attach request fields" |
   | 3 | `setBreakpoints` `{ source: { path: "/abs/App.java" }, breakpoints: [{ line: 8 }] }` | absolute path; one request per file, it replaces that file's breakpoints. Each answer has `verified` and the `line` it bound to; lines in nested, anonymous and local classes and lambdas work, and one whose class is not loaded yet is `verified: false` with a `message` saying why, until a `breakpoint` event (`reason: "changed"`) reports it. A breakpoint also takes `condition`, `hitCondition` and `logMessage`, see "Conditions, hit counts and logpoints"; `setExceptionBreakpoints { filters }` goes here too, see "Exception breakpoints" |
   | 4 | `configurationDone` | the program runs |
   | 5 | wait for `stopped` | `body.reason` is `breakpoint`, `entry`, `step` or `exception`; `body.threadId` |
   | 6 | `threads`, `stackTrace { threadId, startFrame?, levels? }`, `scopes { frameId }`, `variables { variablesReference }` | frame `name` is `pkg.Class.method`, `line` is 1-based (0-based after `initialize { linesStartAt1: false }`, as are breakpoint lines both ways), `column` is the first column (1, or 0 after `initialize { columnsStartAt1: false }`); `levels` frames from `startFrame` are returned (all without `levels`), `totalFrames` is the depth of the whole stack; a frame outside the project's sources has a `source` with `name` and `sourceReference` but no `path`, see "Library sources"; variables are `name`/`value`/`type` strings, see "Inspecting values" |
   | 7 | `next { threadId }`, `stepIn`, `stepOut` or `continue { threadId }` | a step yields another `stopped` with reason `step`, see "Stepping". Either resumes every thread, from a `pause` too. A breakpoint that another thread hit while you looked at a stop waits for it to end and then is a `stopped` of its own, right after the response |
   | 8 | wait for `terminated`, then `disconnect`, then close stdin | program stdout arrives as `output` events during the run, and `exited { exitCode }` before `terminated`. `disconnect` ends a launched program; an attached one goes on running unless `terminateDebuggee: true`. Closing stdin (or the TCP connection) without `disconnect` does the same as a `disconnect`, and so does ending `cappu dap` with SIGTERM, SIGINT or SIGHUP, after which it exits with 128 plus the signal's number (143, 130, 129) |

4. **Stop cleanly.** The JVM exits when the program ends; after `disconnect`
   close the adapter's stdin so the `cappu dap` process exits.

## Inspecting values

- **Scopes**: `Locals` (first; `this` leads it in an instance method) and, when
  the frame's class declares static fields, `Statics`.
- **Expanding**: a variable with `variablesReference > 0` has children; ask for
  them with `variables { variablesReference }`. An object lists its instance
  fields, its own first, then the inherited ones; an inherited field hidden by
  one of the same name is named with its class, `x (pkg.Base)`. An array lists
  its elements, named `0`, `1`, ...; its `indexedVariables` is the length, and
  `variables { variablesReference, start, count }` reads one page of a large
  array (`count: 0` or absent reads everything from `start`). A string is shown
  whole and is not expandable. References and frame ids die at the next
  `continue` or step and are not handed out again.
- **Values**: `"strings"` and chars as Java literals (`'c'`, `'\n'`,
  `'\u0000'`), floats and doubles as Java prints them (`1.0`, `1.0E7`,
  `Infinity`), `null`, arrays as `int[3]`, boxed primitives as their value
  (`42`), enum constants by name (`GREEN`), common `java.util` collections and
  maps with their size, `java.util.ArrayList (size=3)`, anything else as
  `pkg.Type@<id>`. The size is read from fields where the class keeps it in
  one. For a fixed list of JDK classes that do not (`ArrayDeque`,
  `ConcurrentHashMap`, `CopyOnWriteArrayList`, `List.of`/`Set.of`/`Map.of`,
  `Collections.emptyList()` and `singleton...`, `Arrays.asList`, the key, value
  and entry views of a `HashMap`) the adapter calls `size()` in the program,
  on a thread that stopped at a breakpoint, step or exception. No other code
  runs for a summary: a collection class of the project, a
  `Collections.unmodifiable...`/`synchronized...` wrapper and a blocking queue
  stay `pkg.Type@<id>` (expand them, or `evaluate` their `size()`), and so
  does everything in the frames of a thread that did not stop at an event
  (after `pause`, or another thread than the one that hit the breakpoint) and
  in a `hover` evaluation.
- **`setVariable { variablesReference, name, value }`** on the `Locals` or
  `Statics` scope or on an expanded object changes a local or a field. `value`
  is a Java literal for a primitive (`5`, `true`, `'c'`, `1.5`, `7L`); for an
  object it is `null`, or a `"string literal"` when the declared type is
  `String`, `Object`, `CharSequence`, `Comparable` or `Serializable`. `this`,
  `final` fields and array elements cannot be set, and nothing is evaluated: no
  `new`, no calls, no other variable's name.

## Conditions, hit counts and logpoints

Fields of a breakpoint in `setBreakpoints`, next to `line`:

- **`condition`**: a boolean Java expression, evaluated in the frame each time
  the line is reached (see "Evaluating expressions"; method calls are allowed
  and run in the program). The program only stops when it is `true`. A
  condition that fails to evaluate (an unknown name, a thrown exception, a
  non-boolean) stops, and an `output` event (`category: "console"`) says why.
- **`hitCondition`**: `"5"` or `"== 5"` stops at the fifth hit only, `"> 5"`,
  `">= 5"`, `"< 5"`, `"<= 5"` compare the hit number, `"% 5"` stops at every
  fifth hit. With a `condition`, only the hits where it holds are counted.
  The counters start again with every `setBreakpoints` for the file. A count
  is at most 2147483647. A plain
  count without a condition is counted by the JVM per code location: on a line
  with code in several methods (a lambda and the method around it) each
  counts on its own.
- **`logMessage`**: makes it a logpoint. It never stops; when `condition` and
  `hitCondition` let it through, the message arrives as an `output` event
  (`category: "console"`) with every `{expression}` replaced by its value:
  strings without quotes, objects by their `toString()`, arrays as `int[3]`.
  An expression that fails stays as `{expr: reason}`; `{}` is text. A brace
  in a string or char literal of an expression does not end it
  (`{s.equals("}")}`); `\{` and `\}` are literal braces, `\\` is a
  backslash (`\\{i}` is a backslash and the value of `i`).
- A `condition` that is no Java expression or a `hitCondition` of another form
  is not set: the breakpoint is answered `verified: false` with the reason in
  `message`.

`message` of an unverified breakpoint is one of: the program is not running
under the debugger (before `launch`, or `noDebug`), the class of the line is
not loaded yet (a `breakpoint` event follows when it loads), or no executable
code on this line in the classes loaded so far.

## Exception breakpoints

`setExceptionBreakpoints { filters: [...] }` with `"uncaught"` (an exception
nothing catches; the client's default according to `initialize`), `"caught"`
(one the program catches) or both; `[]` switches them off. It can be sent
before `launch` and at any stop. Without it an uncaught exception just ends
the program with its stack trace on stderr.

- The program stops where the exception is thrown: `stopped` with `reason:
  "exception"`, `description: "Paused on <class>"`, `text: <message>`. The top
  frame is the throwing one, which is JDK code for an exception the JDK throws
  (`Integer.parseInt`); its locals and `evaluate` work as at a breakpoint.
- `exceptionInfo { threadId }` answers `exceptionId` (the class name),
  `description` (the message), `breakMode` (`"unhandled"` for an uncaught one,
  `"always"` for a caught one) and `details { typeName, fullTypeName, message,
  stackTrace }`. It fails for a thread that is not stopped at an exception.
- With `"caught"`, exceptions that classes of `dapOptions.stepFilters` (the
  JDK by default) both throw and catch are passed over: the JDK throws and
  catches its own all the time. One the program throws stops even when the
  JDK catches it (a task's exception, kept by an executor for `Future.get`).
  With `stepFilters: []` every one of them stops.
- "Uncaught" is the JVM's judgement at the throw: an exception that passes
  through native frames on its way to a handler (a method called by
  reflection) is reported as uncaught.

## Evaluating expressions

`evaluate { expression, frameId, context }` evaluates a Java expression in a
stack frame of a stopped thread (`frameId` from `stackTrace`; without one the
request fails). The answer is `result`, `type` and, for an object or array, a
`variablesReference` (and `indexedVariables`) to expand like a variable.

- **Names**: the frame's locals, `this`, fields of `this` and of enclosing
  instances, locals captured by a lambda or an anonymous class, static fields,
  and classes by simple name (nested, same package, imported by the frame's
  source file, `java.lang`) or qualified name: `x`, `this.items`,
  `order.customer.name`, `arr[3]`, `arr.length`, `Config.DEFAULT`,
  `java.lang.Integer.MAX_VALUE`. Private fields are readable. A class the
  program has not loaded yet cannot be named.
- **Operators**: arithmetic, shifts, bitwise, comparisons, `==`/`!=`, `&&`,
  `||`, `!`, `?:`, string `+`, `instanceof`, casts, with Java's promotion,
  wrapping and unboxing.
- **Method calls** run in the program, on the frame's thread, with every other
  thread suspended: `list.size()`, `order.total()`, `name.equals("x")`,
  `Math.max(a, b)`, `helper(x)`. Their side effects are real. An unqualified
  call goes to the innermost class around the frame that has a method of that
  name (an inner class calls its enclosing instance's methods; a private
  method of a superclass is not one the class has). Overloads are
  chosen like javac does, but by the runtime types of the arguments: first
  without boxing, then with it; of the ones that fit, the one whose parameters
  are exactly those types, else the most specific; when several remain, the
  call fails as ambiguous. A field that the declared type lacks is looked up
  in the runtime type, so `list.get(0).name` reads the element's field
  although `get` is erased to return `Object`; when a class there hides a
  field of that name of its superclass, javac's choice depends on the erased
  type argument, and the evaluation fails: cast the value (`((Base)
  box.value).x`). A thrown exception is the request's error (`java.lang.IllegalStateException: boom`).
  A call that does not return within 5 seconds fails (it may need a lock a
  suspended thread holds); the thread keeps running it, so until it returns
  its frames cannot be read, and further calls and steps on it are refused
  (`an earlier call on this thread has not returned yet`).
  While a call runs, every other request waits for it, up to those 5 seconds.
  Calls need a thread that stopped at a breakpoint, step or exception, not one
  stopped by `pause`. A breakpoint inside a called method does not stop.
- **`context: "hover"`** never calls a method (no side effects): a call, and a
  string `+` that would need `toString()`, fail. Every other context (`watch`,
  `repl`, ...) evaluates fully.
- **Not evaluated**: assignments, `++`/`--`, `new`, lambdas, method references,
  switch expressions, class literals, text blocks, varargs calls, array types
  in casts and `instanceof`, `Outer.this`.

## Stepping

`next`, `stepIn` and `stepOut` move by source line and stop only where there
is source to show:

- Not in the JDK: `stepIn` on `list.add(x)` goes to the next line instead of
  into `java.util.ArrayList`. The classes are `dapOptions.stepFilters` in
  `cappu.json`, default `["java.*", "javax.*", "jdk.*", "sun.*"]`; each entry
  is a class name or one with a leading or trailing `*` (anything else, a bare
  `*` included, is a config error). A list replaces the default: keep the JDK
  entries when adding your own, `[]` steps into everything. The filter is per
  class, not per call: project code that a filtered class calls (a lambda
  passed to `forEach`) is still stopped in. Only steps are filtered: a
  breakpoint in a filtered class stops.
- Not in synthetic methods (the bridge method of a generic override): the
  step runs on through them. A lambda's own body is stopped in.
- Not in code without line numbers (a dependency compiled with `-g:none`, the
  class the JVM generates for a lambda). A step that returns into such a frame,
  from a callback it called, leaves it in one go and stops in its caller: the
  callback's further calls from that frame are not stepped into, set a
  breakpoint for those.

One step is under way at a time. A stop of the stepping thread before its
step has ended (a breakpoint in the method it steps over, an exception) ends
the step, and so does a `pause`: `continue` then runs freely. When another
thread stops before a step has ended (a breakpoint), the step stays under way
until the next step, which drops it.

## Library sources

A frame of the project's own code has `source { name, path }`: the file in
the `sourcePaths`, `src/test/java` or what the annotation processors generated
(`generated-sources/sources` in the session's tree or in `.cappu`, for the
tests `generated-sources` in the session's `test-build` or in
`.cappu/test-build`), also a file outside
its package's directory; a project class whose file is gone has no `source`.
A frame whose class is not the project's (a dependency, the JDK) has
`source { name, sourceReference, presentationHint: "deemphasize" }` and no
`path`; a decompiled one also has `origin: "decompiled"`.
`source { sourceReference }` answers `content` (and
`mimeType: "text/x-java"`):

- a dependency's `-sources.jar` when the package store already holds it (the
  debugger does not download it);
- for a JDK class, the JDK's `lib/src.zip` (the JDK cappu starts `java` from);
- otherwise the top-level class it is written in, decompiled by cappu (the
  same text as `cappu decompile`), for a jar of the class path or, for the
  JDK, its `jmods/`.

A class found in none of them has no `source`. In a decompiled text the lines
are the text's:

- A frame's `line` is the line of the text its statement is on, else the one
  of the closest code before it in its method that the text shows, else 0
  when the text shows nothing of the method, as for an implicit constructor,
  `values()` or a record accessor.
- `setBreakpoints` with `source { sourceReference }` (as the frame gave it)
  sets breakpoints in the text. One binds to the code its line shows in each
  method (a lambda's body, an anonymous class's constructor and the method
  creating it); a line without code moves to the next line of its method that
  has some (`line` in the answer), else stays `verified: false`. One in a class
  of the text that is not loaded yet binds when it loads (a `breakpoint`
  event with reason `changed`).
- A step (`next`, `stepIn`) in a decompiled frame goes on until the text's
  line changes or it leaves the frame: a statement the text writes on one line
  is one step.
- A class of the text's name that another class loader loads is the text's
  only when its methods have the lines of the class file the text was
  decompiled from, in the same order (a java agent such as JaCoCo moves the
  code, not the lines): otherwise its frames have no `source` and the text's
  breakpoints do not bind in it.

Breakpoints cannot be set in a `-sources.jar` or `src.zip` text: each one asked
for comes back `verified: false` with a `message`, as do those for a
`sourceReference` whose text is not `source.name`'s. After an `attach` two
things stand in for what the adapter cannot know for sure:

- The class path: the entries of the attached VM's own
  (`VirtualMachine.ClassPaths`) that exist here when `hostName` is this
  machine (`localhost`, a loopback address), then the project's `cappu test`
  class path, which stands in for the rest (a VM in a container behind a
  forwarded port, or behind an ssh tunnel, has paths that are not ours). Of
  the jars holding the same class as the first (which it loads from; a fat
  jar copies it unchanged), the first whose package has a `-sources.jar`
  gives the text, so a fat jar the VM runs does not hide the project's own;
  another version of the dependency than the project's is decompiled.
- The JDK: the one cappu would start `java` from, and only when its `release`
  file's `JAVA_VERSION` is the VM's `java.version`; otherwise JDK frames have
  no source, since another JDK's lines differ. A JDK 8 VM has none either way:
  JDK 8 has neither `lib/src.zip` nor `jmods/`.

## Launch request fields

| Field | Default | Meaning |
|---|---|---|
| `mainClass` | `compilerOptions.mainClass`, else the one class that declares `main` (like `cappu run`; the launch fails when there is none or several, and names them) | class to launch |
| `args` | `[]` | program arguments |
| `vmArgs` | `[]` | JVM flags, e.g. `["-Xmx256m", "-Dkey=value"]`, placed after `runOptions.jvmArgs` from `cappu.json`; a `-da` here overrides `enableAssertions` |
| `classPath` | none | extra classpath entries on top of the project's |
| `env` | inherited | extra environment for the debuggee, over `runOptions.env` from `cappu.json` |
| `cwd` | project root | working directory of the debuggee |
| `stopOnEntry` | `false` | stop on the first line of `main` before any user code |
| `noDebug` | `false` | run without debugging: a plain `java`, no JDWP agent, compiled without `-g`. `stopOnEntry` is ignored, `setBreakpoints` answers `verified: false` and binds nothing, `threads` is empty; `output`, `exited`, `terminated`, `disconnect` and `terminate` work as usual |
| `console` | `"internalConsole"` | `"integratedTerminal"` or `"externalTerminal"` run the program in a terminal of the client, see "Program input" |
| `test` | `false` | run the JUnit tests instead of a main class, see "Debugging tests" |
| `testClass` | every test | with `test`: the test class to run, fully qualified, simple or a `*` pattern (like `cappu test --class`) |
| `testMethod` | every method of `testClass` | with `test`: the one method of `testClass` to run (needs `testClass`) |

## Debugging tests

`launch { test: true, testClass?, testMethod? }` builds like `cappu test`
does (the main classes, then `src/test/java`, both with their local
variables; without `noDebug`), in the session's `test-build` so that a
`cappu test` meanwhile does not rebuild under it, and runs the JUnit console launcher under the
debugger, over every test, the tests of `testClass` or its method
`testMethod`. Breakpoints in test code and in the main code it calls stop as
usual, and the frames of test classes show their `src/test/java` source.

- `exited { exitCode }` is the launcher's: `0` when every test passed, `1`
  when one failed. Its report arrives as `output` events; it writes no JUnit
  XML, whatever `testOptions.outputFormat` says (`reportsDir` belongs to
  `cappu test` and the build server's test runs).
- `vmArgs` come after `testOptions.jvmArgs` (not `runOptions.jvmArgs`), `env`
  over `testOptions.env`; `cwd`, `noDebug` and `console` work as for a main
  class. `mainClass`, `args`, `classPath` and `stopOnEntry` do not apply.
- The launch fails with `no tests found under ./src/test/java`, `testMethod
  needs testClass`, `testClass <name> matches no test class under
  ./src/test/java` or `testMethod <name>: <classes> has no such method`.

## Attach request fields

`attach` connects to the JDWP agent of a JVM that was started outside the
adapter with `-agentlib:jdwp=transport=dt_socket,server=y,suspend=n,address=5005`
(or `suspend=y`, then it waits for the debugger before `main`). Nothing is
compiled; the adapter must run in the project whose sources the frames map
to.

| Field | Default | Meaning |
|---|---|---|
| `hostName` | `"localhost"` | host of the JDWP agent |
| `port` | required | port of the JDWP agent |

- Breakpoints, exception breakpoints, steps, `evaluate` and the rest work as
  after a launch. A `suspend=y` JVM runs at `configurationDone`; a running
  one keeps running throughout.
- `disconnect` detaches: the breakpoints are cleared, stopped threads resume
  and the program goes on. `disconnect { terminateDebuggee: true }` and
  `terminate` end it.
- No `exited` event (the exit code is unknown); `terminated` follows the end
  of the program or of the connection.
- `attach` fails without `port`, and with `could not attach to <host>:<port>`
  when nothing listens there or what listens does not answer the JDWP
  handshake within 10 seconds. A `disconnect` during that wait ends it: the
  `attach` then fails with `disconnected while the program was starting`. A
  VM whose connection lands anyway is detached from, or ended when the
  disconnect said `terminateDebuggee: true` (or was a `terminate`); one whose
  handshake was cut off was never attached and goes on running.

## Program input (stdin)

DAP has no stdin channel. With the default console the program's stdout and
stderr arrive as `output` events and its stdin is empty: a read gets end of
input.

A program that reads input needs `console: "integratedTerminal"` (or
`"externalTerminal"`) and a client that sent `supportsRunInTerminalRequest:
true` in `initialize`; without that capability the launch silently uses the
default console. The adapter then sends the client a `runInTerminal` request
`{ kind: "integrated" | "external", title, cwd, args, env }` before it answers
`launch`: the client starts `args` (the `java` command line) in `cwd` with
`env` added to its environment and answers the request. Differences to the
default console:

- The program's output and input stay in the terminal: no `output` events.
- No `exited` event: the program is not the adapter's child, so its exit code
  is unknown. `terminated` still follows its end.
- The JVM connects to the adapter (`-agentlib:jdwp=...,server=n`), also with
  `noDebug` (unsuspended then): that connection is how the adapter sees the
  program end and how `disconnect` and `terminate` end it.
- `launch` fails when the client refuses the request, or when the program has
  not connected within 60 seconds.

Project-wide assertions: `{ "dapOptions": { "enableAssertions": true } }` in
`cappu.json`. `dapOptions.stepFilters` is described under "Stepping".

## Troubleshooting

- **No `stopped` event**: the breakpoint path was relative, or the line has no
  executable code (the breakpoint's `message` says which). A line without code inside a method (its header, a blank or
  comment line) moves to the next line with code of that same method, and the
  answer's `line` says where. It then stops in that method only. A line outside
  any method (between members, a field without initializer) is never moved into
  another method or class: it stays `verified: false` and never stops.
- **Two stops on one line**: a line that has code itself, in several methods,
  stops once in each: a lambda and the method around it, a `new T() {` line (the method, then
  the anonymous class's constructor `Outer$1.<init>`), a class header (its
  implicit constructor), a one-line class.
- **`launch` fails**: compile error (fix with `cappu check` or `cappu compile`)
  or no unambiguous main class; for a test launch see "Debugging tests".
- **The program waits forever or reads nothing**: it reads stdin, which the
  default console does not have. See "Program input".
- **Values look wrong**: a breakpoint stops before the line executes; `sum` at a
  `sum += x` line is the value before the add.

## Gotchas checklist

- [ ] Breakpoints after `launch`, before `configurationDone`.
- [ ] Absolute `source.path`, executable line.
- [ ] `evaluate` needs a `frameId`; it reads and calls, it does not assign: change state via `setVariable`.
- [ ] `attach` needs the JVM started with `-agentlib:jdwp=transport=dt_socket,server=y,...`; `disconnect` leaves it running.
- [ ] One `launch` or `attach` per adapter process; a second one is refused unless the first one failed: start another `cappu dap` for another program.
- [ ] `disconnect`, then close stdin, so the adapter process exits.
