import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";

import {
  adapterCwd,
  defaultConfiguration,
  resolveConfiguration,
  resolveCwd,
} from "./debugConfiguration.js";

const manifest = JSON.parse(
  fs.readFileSync(path.join(import.meta.dirname, "package.json"), "utf8"),
);
const [debuggerContribution] = manifest.contributes.debuggers;
const launchProperties = debuggerContribution.configurationAttributes.launch.properties;

const appText =
  "package example;\n\npublic class App {\n  public static void main(String[] args) {}\n}\n";

// Tests that need a temp dir outside every project skip on a stray cappu.json
// at or above the system temp dir.
let strayProject = false;
for (let d = os.tmpdir(); ; d = path.dirname(d)) {
  if (fs.existsSync(path.join(d, "cappu.json"))) strayProject = true;
  if (path.dirname(d) === d) break;
}
const outsideProjects = { skip: strayProject && "cappu.json at or above tmpdir" };

// A temp dir, removed after the test.
function tempDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "cappu-vscode-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

// A project dir with cappu.json and src/main/java/example.
function tempProject(t) {
  const root = tempDir(t);
  fs.writeFileSync(path.join(root, "cappu.json"), "{}");
  const pkgDir = path.join(root, "src", "main", "java", "example");
  fs.mkdirSync(pkgDir, { recursive: true });
  return { root, pkgDir };
}

test("the launch attributes mirror dap.LaunchArguments", () => {
  const protocol = fs.readFileSync(
    path.join(import.meta.dirname, "..", "togo", "internal", "dap", "protocol.go"),
    "utf8",
  );
  const struct = /type LaunchArguments struct \{([^}]*)\}/.exec(protocol)[1];
  const jsonTypes = {
    string: { type: "string" },
    bool: { type: "boolean" },
    "[]string": { type: "array", items: { type: "string" } },
    "map[string]string": { type: "object", additionalProperties: { type: "string" } },
  };
  const fields = Object.fromEntries(
    [...struct.matchAll(/^\s*\w+\s+(\S+)\s+`json:"(\w+)[,"]/gm)].map(([, goType, name]) => [
      name,
      jsonTypes[goType],
    ]),
  );
  assert.deepEqual(Object.keys(launchProperties).sort(), Object.keys(fields).sort());
  for (const [name, schema] of Object.entries(fields)) {
    const { type, items, additionalProperties } = launchProperties[name];
    assert.deepEqual(
      JSON.parse(JSON.stringify({ type, items, additionalProperties })),
      schema,
      name,
    );
  }
});

test("initial configurations and snippets use only launch attributes", () => {
  const known = new Set(["type", "request", "name", ...Object.keys(launchProperties)]);
  const configs = [
    ...debuggerContribution.initialConfigurations,
    ...debuggerContribution.configurationSnippets.map(s => s.body),
  ];
  for (const config of configs) {
    assert.equal(config.type, debuggerContribution.type);
    assert.equal(config.request, "launch");
    for (const key of Object.keys(config)) assert.ok(known.has(key), key);
  }
});

test("a Java file with a main method is the main class, run in its project", t => {
  const { root, pkgDir } = tempProject(t);
  assert.deepEqual(defaultConfiguration(path.join(pkgDir, "App.java"), appText, "/workspace"), {
    type: "cappu",
    request: "launch",
    name: "Debug App",
    mainClass: "example.App",
    cwd: root,
  });
});

test("an instance main in the default package is found too", t => {
  const { root } = tempProject(t);
  const file = path.join(root, "src", "main", "java", "Hello.java");
  assert.equal(defaultConfiguration(file, "void main() {}\n").mainClass, "Hello");
});

test("a main in a comment or string, or an overload, is no main", t => {
  const { pkgDir } = tempProject(t);
  const file = path.join(pkgDir, "Outer.java");
  for (const body of [
    "// public static void main(String[] args) {}",
    "/* static void main(String[] args) {} */",
    'String s = "void main(";',
    "void main(int times) {}",
  ]) {
    const text = `package example;\nclass Outer {\n  ${body}\n}\n`;
    assert.equal(defaultConfiguration(file, text).mainClass, undefined, body);
  }
});

test("comment markers inside strings do not hide main", t => {
  const { pkgDir } = tempProject(t);
  const file = path.join(pkgDir, "App.java");
  for (const text of [
    'package example;\nclass App {\n  static final String P = "src/*.java";\n  public static void main(final String... args) {}\n  /** doc */\n}\n',
    'package example;\nclass App {\n  String u = "http://x"; static void main(String[] a) {}\n  char c = \'"\';\n}\n',
  ]) {
    assert.equal(defaultConfiguration(file, text).mainClass, "example.App", text);
  }
});

test("a main outside the source paths is not launched (cappu dap does not compile it)", t => {
  const { root } = tempProject(t);
  const file = path.join(root, "src", "test", "java", "example", "Tool.java");
  assert.deepEqual(defaultConfiguration(file, appText.replace("App", "Tool")), {
    type: "cappu",
    request: "launch",
    name: "Debug (cappu)",
    cwd: root,
  });
});

test("a Java file without main falls back to compilerOptions.mainClass", t => {
  const { root, pkgDir } = tempProject(t);
  const file = path.join(pkgDir, "Util.java");
  assert.deepEqual(defaultConfiguration(file, "package example;\nclass Util {}\n"), {
    type: "cappu",
    request: "launch",
    name: "Debug (cappu)",
    cwd: root,
  });
});

test("without a cappu.json the source paths are the workspace folder's", outsideProjects, t => {
  const folder = tempDir(t);
  const file = path.join(folder, "src", "main", "java", "example", "App.java");
  assert.deepEqual(defaultConfiguration(file, appText, folder), {
    type: "cappu",
    request: "launch",
    name: "Debug App",
    mainClass: "example.App",
  });
  assert.equal(defaultConfiguration(file, appText, undefined).mainClass, undefined);
});

test("without a file only the project's mainClass is launched", () => {
  assert.deepEqual(defaultConfiguration(undefined, undefined, "/workspace"), {
    type: "cappu",
    request: "launch",
    name: "Debug (cappu)",
  });
});

test("F5 without a launch.json fills the empty config from the active Java file", t => {
  const { root, pkgDir } = tempProject(t);
  const java = { path: path.join(pkgDir, "App.java"), text: appText };
  assert.deepEqual(resolveConfiguration({ noDebug: true }, root, java), {
    noDebug: true,
    type: "cappu",
    request: "launch",
    name: "Debug App",
    mainClass: "example.App",
    cwd: root,
  });
  assert.deepEqual(resolveConfiguration({}, root, undefined), defaultConfiguration());
});

test("a launch.json config is kept, also when run without debugging", t => {
  const { root, pkgDir } = tempProject(t);
  const java = { path: path.join(pkgDir, "App.java"), text: appText };
  const config = { type: "cappu", request: "launch", name: "x", stopOnEntry: true };
  assert.deepEqual(resolveConfiguration({ ...config }, root, java), config);
  // cappu dap ignores stopOnEntry in a run without debugging itself.
  assert.deepEqual(resolveConfiguration({ ...config, noDebug: true }, root, java), {
    ...config,
    noDebug: true,
  });
});

test("cwd defaults to the workspace folder and resolves against it", () => {
  const folder = path.resolve("/workspace");
  assert.equal(resolveCwd({}, folder).cwd, folder);
  assert.equal(resolveCwd({ cwd: "sub" }, folder).cwd, path.join(folder, "sub"));
  assert.equal(resolveCwd({ cwd: path.resolve("/abs") }, folder).cwd, path.resolve("/abs"));
  assert.deepEqual(resolveCwd({ cwd: "sub" }, undefined), { cwd: "sub" });
});

test("cappu dap starts in the project of the debuggee's cwd", t => {
  const { root, pkgDir } = tempProject(t);
  assert.equal(adapterCwd(pkgDir, "/workspace"), root);
  assert.equal(adapterCwd(root, "/workspace"), root);
});

test("cappu dap starts in the workspace folder when cwd is in no project", outsideProjects, t => {
  const outside = tempDir(t);
  assert.equal(adapterCwd(outside, "/workspace"), "/workspace");
  assert.equal(adapterCwd(outside, undefined), outside);
  assert.equal(adapterCwd(undefined, "/workspace"), "/workspace");
  assert.equal(adapterCwd(undefined, undefined), undefined);
});
