---
name: code-intel
description: "Use when you need to understand or navigate Java code in a cappu project (find definitions, references, callers, implementations, type hierarchies, members, Javadoc, diagnostics, deprecated uses), refactor through the cappu MCP tools (rename_symbol, organize_imports, code_actions, resolve_import), format a file (format), or read compiled .class files and dependency classes (decompile). Not for building or testing - see build-test."
---

# Navigate and refactor Java with the cappu MCP server

`cappu mcp` exposes cappu's language server as MCP tools (`mcp__cappu__*`). It
is strictly read-only: it never writes files, compiles or runs code. Tools that
"refactor" (`rename_symbol`, `organize_imports`, `code_actions`) return edits
and `format` returns the formatted text; you apply them with your editing tool
and verify with `cappu check`. Prefer
these tools over grep for anything symbol-shaped; grep is for strings, config
and comments.

## Setup

- Tools present? Look for `mcp__cappu__diagnostics` in your tool list. If not:
  `claude mcp add cappu -- cappu mcp` (this plugin's `.mcp.json` does that for
  you). The server must start in the project directory.
- The 6 project tools (`audit`, `licenses`, `search_packages`, `outdated`,
  `latest_version`, `dependency_tree`) exist only with a `cappu.json`. Created
  after the server started (`cappu init`), it is picked up on the next call
  and the tools appear (`notifications/tools/list_changed`); no restart. The
  17 language and file tools always exist.
- Calls run concurrently: a slow `audit` does not hold up `find_references`.
  A cancelled call is not answered, and a cancelled project tool lets go at
  once. A client that sends a `progressToken` hears when the call starts, every
  second while it runs, and when it finishes.
  All tools are annotated read-only, and a client on protocol 2025-06-18 or
  later also gets each result as `structuredContent` with a declared
  `outputSchema` (asked for a revision it does not speak, older or newer, the
  server answers with its newest).
- The server re-reads changed `.java` files (and drops deleted ones) and
  `cappu.json` on every call; no restart after editing or after `cappu install`.
- `src/test/java` is indexed too (against the test dependencies), so
  references, callers, rename edits and code actions include the tests.
  `diagnostics` and `deprecated_uses` still check a main source without the
  test-only types.
- The server banner mentions `cappu help`; the real command is `cappu --help`.

## `ref` grammar

Most tools take `ref`: a type FQN (`com.acme.OrderService`), a simple name
(`OrderService`, resolved when unambiguous), or `Type#member`
(`OrderService#place`, `java.util.List#add`). `file` arguments must be
absolute paths; a relative path returns an empty result instead of an error.

## Tools

| Need | Tool | Notes |
|---|---|---|
| where is a type | `search_symbols(query)` | substring match on indexed fully-qualified names, JDK and dependency types included |
| what is this symbol | `describe_symbol(ref)` | kind, signature, Javadoc, definition location |
| jump to declaration | `find_definition(ref)` | |
| file overview | `outline(file)` | top-level types and members |
| members incl. inherited | `list_members(ref)` | each flagged declared or inherited |
| supertypes and subtypes | `type_hierarchy(ref)` | |
| every use | `find_references(ref)` | workspace-wide |
| who calls this method | `find_callers(ref)` | call hierarchy, one level |
| who implements or overrides | `find_implementations(ref)` | subtypes for a type, overrides for a method |
| compile-like errors | `diagnostics(files?)` | same engine as `cappu check`; omit `files` for the whole workspace |
| deprecated API uses | `deprecated_uses(files?)` | with `since` and `forRemoval` of each declaration |
| which import for `List` | `resolve_import(name)` | FQN candidates |
| rename | `rename_symbol(ref, newName)` | returns the full workspace edit set |
| tidy imports | `organize_imports(file)` | sorts, groups, drops unused; matches `formatterOptions.importOrder` and `cappu format` |
| quick fixes, refactorings | `code_actions(file, startLine, startColumn, endLine?, endColumn?)` | positions are 1-based; end defaults to start |
| format one file | `format(file)` | `{formatted, changed}` as `cappu format --write` would leave it; nothing written |
| source of a dependency class | `decompile(className)` or `decompile(file)` | binary name on the project classPath (`com.acme.Foo$Bar`) or a `.class` path; `jar` reads the class from any jar file instead; `disasm: true` for `javap -c -p` layout |
| what a jar holds | `decompile(jar)` | `classes: [{name, kind, access}]`; `className: "com.acme.*"` (`**` with the packages below) narrows it |
| shape of a compiled class | `decompile(className, outline: true)` | declaration, fields and signatures, bodies are `/* left out */`; far fewer tokens |
| one compiled method | `decompile(className: "com.acme.Foo#bar")` | or `member: "bar"`; `bar(int, String)` or a descriptor `bar(ILjava/lang/String;)V` picks an overload |

The dependency-facing tools (`dependency_tree`, `audit`, `licenses`,
`search_packages`, `outdated`, `latest_version`) are covered in the
`dependencies` skill.

## Procedure: change a method safely

1. **Scope the impact.** `find_callers(Type#method)` and
   `find_references(Type#method)`; for an interface method also
   `find_implementations`.
2. **Read before editing.** `describe_symbol` for signature and Javadoc,
   `list_members` for what the type already offers.
3. **Edit** with your editing tool.
4. **Verify.** `diagnostics([changed files])`, then `cappu check`, then
   `cappu compile -q` (javac has the final word; see `build-test`).

## Procedure: rename

1. `rename_symbol("OrderService#place", "placeOrder")`.
2. Apply **every** returned edit, file by file, bottom-up within a file so
   earlier edits do not shift later positions. Partial application leaves the
   workspace inconsistent.
3. `diagnostics()` over the touched files, then `cappu compile -q`.

## Procedure: fix imports

`organize_imports(file)` returns one edit replacing the import block; apply it
verbatim. For a missing import, `resolve_import("Duration")` lists candidates;
add the chosen line, then run `organize_imports` again.

## Reading compiled code

For a dependency class without sources, `decompile(className: "com.acme.Foo")`
finds the class on the project's classPath (jars and directories) and returns
reconstructed Java source; `disasm: true` returns bytecode in `javap -c -p`
layout instead. A method the decompiler cannot reconstruct is left as a
commented disassembly plus a `throw`. When only some statements of it (a loop,
a `switch`, a `try`, an `if`) cannot be reconstructed, only those are left that
way, each with `cappu: part not decompiled` in its `throw`, and the rest of the
method is written around them. The classes javac wrote beside the one
you ask for are read too, so keep them together: a `switch` over an enum comes
back as `case CONSTANT:` only when the synthetic `Foo$1` map class is there.

The tool's arguments, all read-only:

- `file` (a `.class` path) or `className`; exactly one of the two. `jar` (any
  jar path, absolute or relative to the server's working directory, on the
  classPath or not) goes with `className` and makes it the class of that jar.
- `jar` alone lists the jar: `{source: "", classes: [{name, kind, access}], problems?}`,
  `kind` being class, interface, enum, record, annotation, module or package,
  `access` public, protected, private or package. Anonymous and local classes
  are left out. A pattern as `className` narrows the list: `com.acme.*` is one
  package, `com.acme.**` takes the packages below too. Start here on an
  unknown jar, with a pattern on a large one: the list is never cut short, and
  thousands of classes are a lot of tokens. `problems` names the entries that
  could not be read (one inflating beyond 64 MiB is refused).
- `outline: true`: the declaration, the fields and every member signature,
  each body replaced by `/* left out */`, nested classes included. Use it
  before asking for whole classes; it is a fraction of the tokens.
- `member`: only the methods of that name, inside the class declaration.
  `"bar"` is every overload, `"bar(int, String)"` (simple or qualified
  parameter types) or the descriptor `"bar(ILjava/lang/String;)V"` is one;
  `<init>` or the class name is a constructor. `className: "com.acme.Foo#bar"`
  says the same in one argument. Parameter types are the erased ones the
  outline prints (`List`, not `List<T>`; `Object` or the bound for a type
  variable); a head copied from the outline works as it stands. A miss answers
  with the overloads there are. A name alone leaves javac's bridge methods out.
- `disasm: true`: bytecode instead of source, also together with `member`.
  `outline` goes with neither `disasm` nor `member`.

A multi-release jar is read as the project's `compilerOptions.release`, and as
the newest version it holds when there is no project or no release.
Without an MCP server: `cappu decompile some.jar com.acme.Foo` prints that
class with its nested classes (a `.class` file works too). No name prints every
top-level class; `'com.acme.*'` takes a package, `'com.acme.**'` the packages
below it as well, and `'com.acme.Foo$Bar'` (the binary name, not `Foo.Bar`) a
nested class on its own. `--out <dir>` writes a source tree (`<dir>/com/acme/Foo.java`)
instead of printing, `--disasm` gives bytecode (one listing per class file,
`.javap` under `--out`), and `--release <n>` picks the version of a
multi-release jar (default: `compilerOptions.release`, else the newest). A
`module-info.class` comes back as its `module` declaration. An entry that
cannot be read is reported on stderr, the rest is still written, and the exit
code is 1 then. No JDK needed. `describe_symbol` on a dependency type already shows signature and
Javadoc when the jar carries them, so decompile only when you need method
bodies. Annotations on declarations come back with their element values
(`@Deprecated`, `@Nullable`, framework annotations); one the decompiler cannot
write, such as a type annotation on a type argument, is left out with a
`/* cappu: ... not written back ... */` note where it stood. Type annotations
inside method bodies (casts, locals) are not written.

## Gotchas checklist

- [ ] MCP answers, you edit: nothing from `rename_symbol`, `organize_imports`, `code_actions` or `format` is written for you.
- [ ] A missing or mistyped argument comes back as a tool error (`isError`, `invalid arguments for <tool>: ...` naming the argument), not a protocol error: fix the call and retry.
- [ ] `code_actions` positions are 1-based lines and columns; `file` arguments are absolute paths (`format` and `decompile` also take one relative to the server's working directory).
- [ ] Project tools missing? There is no `cappu.json` at or above the directory the server started in; run `cappu init` there (no restart), or restart the server in the project root.
- [ ] `diagnostics` is cappu's checker, not javac; confirm with `cappu compile`.
- [ ] Prefer `Type#member` refs; simple names fail when ambiguous.
- [ ] Anything that writes or runs (compile, test, format -w, add, install) is CLI via Bash.
