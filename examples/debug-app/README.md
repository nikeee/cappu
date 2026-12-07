# debug-app

A one-file program (a loop with a couple of locals) debugged over the Debug
Adapter Protocol. `cappu dap` compiles the project with debug info, launches its
`mainClass` under JDWP, and bridges breakpoints, stepping, stack frames and
local variables to any DAP client:

```sh
cappu dap                     # speaks DAP over stdio (or --port <n> for TCP)
```

Point an editor at it with a launch config like the one below (in VS Code the
extension in `vscode-extension/` contributes the `cappu` type, F5 on
`App.java` needs no launch config at all, and `cwd` also picks the project:
`cappu dap` starts in the nearest directory at or above it with a `cappu.json`):

```json
{
  "type": "cappu",
  "request": "launch",
  "name": "Debug debug-app",
  "mainClass": "example.App",
  "vmArgs": ["-Xmx256m", "-Dkey=value"],
  "args": ["program", "arguments"],
  "env": { "FOO": "bar" },
  "cwd": "/path/to/run/in",
  "stopOnEntry": false
}
```

Supported `launch` request fields: `mainClass` (defaults to
`compilerOptions.mainClass`), `args` (program arguments), `vmArgs` (JVM flags),
`classPath` (extra entries), `env`, `cwd`, and `stopOnEntry` (stop on the first
line of `main` before any user code).

To enable assertions for every debug run project-wide, set it in `cappu.json`
(a launch request's `vmArgs` still apply, so a `-da` there overrides it):

```jsonc
{ "dapOptions": { "enableAssertions": true } }
```

A client then drives the session: `initialize` -> `launch` -> `setBreakpoints`
(e.g. line 8 of `App.java`) -> `configurationDone`; execution stops on the
breakpoint, where the stack, the locals (`i`, `squared`, `sum`) and stepping are
all available.
