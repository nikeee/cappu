import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";

import {
  adapterCwd,
  defaultConfiguration,
  mainConfiguration,
  resolveConfiguration,
  resolveCwd,
  testConfiguration,
  testTask,
} from "./debugConfiguration.js";

const manifest = JSON.parse(
  fs.readFileSync(path.join(import.meta.dirname, "package.json"), "utf8"),
);
const [debuggerContribution] = manifest.contributes.debuggers;
const launchProperties = debuggerContribution.configurationAttributes.launch.properties;
const attachProperties = debuggerContribution.configurationAttributes.attach.properties;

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

// Asserts that the attributes are the fields of the Go struct in dap's
// protocol.go, with the JSON schema of each field's Go type.
function assertMirrors(properties, structName) {
  const protocol = fs.readFileSync(
    path.join(import.meta.dirname, "..", "togo", "internal", "dap", "protocol.go"),
    "utf8",
  );
  const struct = new RegExp(`type ${structName} struct \\{([^}]*)\\}`).exec(protocol)[1];
  const jsonTypes = {
    string: { type: "string" },
    bool: { type: "boolean" },
    int: { type: "number" },
    "[]string": { type: "array", items: { type: "string" } },
    "map[string]string": { type: "object", additionalProperties: { type: "string" } },
  };
  const fields = Object.fromEntries(
    [...struct.matchAll(/^\s*\w+\s+(\S+)\s+`json:"(\w+)[,"]/gm)].map(([, goType, name]) => [
      name,
      jsonTypes[goType],
    ]),
  );
  assert.deepEqual(Object.keys(properties).sort(), Object.keys(fields).sort());
  for (const [name, schema] of Object.entries(fields)) {
    const { type, items, additionalProperties } = properties[name];
    assert.deepEqual(
      JSON.parse(JSON.stringify({ type, items, additionalProperties })),
      schema,
      name,
    );
  }
}

test("the launch attributes mirror dap.LaunchArguments", () => {
  assertMirrors(launchProperties, "LaunchArguments");
});

test("the attach attributes mirror dap.AttachArguments, and cwd picks the project", () => {
  const { cwd, ...properties } = attachProperties;
  assertMirrors(properties, "AttachArguments");
  // the extension's own: adapterCwd starts cappu dap in the project around it
  assert.equal(cwd.type, "string");
  assert.deepEqual(debuggerContribution.configurationAttributes.attach.required, ["port"]);
});

test("initial configurations and snippets use only the attributes of their request", () => {
  const configs = [
    ...debuggerContribution.initialConfigurations,
    ...debuggerContribution.configurationSnippets.map(s => s.body),
  ];
  for (const config of configs) {
    assert.equal(config.type, debuggerContribution.type);
    const attributes = debuggerContribution.configurationAttributes[config.request];
    assert.ok(attributes, config.request);
    const known = new Set(["type", "request", "name", ...Object.keys(attributes.properties)]);
    for (const key of Object.keys(config)) assert.ok(known.has(key), key);
  }
  assert.deepEqual(
    [...new Set(configs.map(c => c.request))].sort(),
    Object.keys(debuggerContribution.configurationAttributes).sort(),
  );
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

test("every command of the language server's code lenses is contributed and registered", () => {
  const dir = path.join(import.meta.dirname, "..", "togo", "internal", "lspserver");
  const sent = new Set();
  let server = "";
  for (const name of fs.readdirSync(dir)) {
    if (!name.endsWith(".go") || name.endsWith("_test.go")) continue;
    const source = fs.readFileSync(path.join(dir, name), "utf8");
    server += source;
    for (const [, command] of source.matchAll(/"(cappu\.\w+)"/g)) sent.add(command);
  }
  const extension = fs.readFileSync(path.join(import.meta.dirname, "extension.js"), "utf8");
  const contributed = new Set(manifest.contributes.commands.map(c => c.command));
  assert.ok(sent.has("cappu.runTest") && sent.has("cappu.debugTest"), [...sent].join(", "));
  // the server sends the run lenses only to a client that asks for them
  assert.ok(server.includes('json:"runLenses"'));
  assert.ok(extension.includes("initializationOptions: { runLenses: true }"));
  for (const command of sent) {
    assert.ok(contributed.has(command), `${command} is not contributed`);
    assert.ok(extension.includes(`registerCommand("${command}"`), `${command} is not registered`);
  }
});

test("the Run and Debug lenses launch their main class in the file's project", t => {
  const { root, pkgDir } = tempProject(t);
  const file = path.join(pkgDir, "App.java");
  assert.deepEqual(mainConfiguration(file, "example.App", true), {
    type: "cappu",
    request: "launch",
    name: "Run App",
    mainClass: "example.App",
    cwd: root,
    noDebug: true,
  });
  assert.deepEqual(mainConfiguration(file, "example.Outer$Inner", false), {
    type: "cappu",
    request: "launch",
    name: "Debug Outer$Inner",
    mainClass: "example.Outer$Inner",
    cwd: root,
  });
});

test("outside a project the Run lens leaves cwd to the workspace folder", outsideProjects, t => {
  const file = path.join(tempDir(t), "App.java");
  assert.equal(mainConfiguration(file, "App", true).cwd, undefined);
});

test("the Debug test lens debugs its class or method in the file's project", t => {
  const { root } = tempProject(t);
  const file = path.join(root, "src", "test", "java", "example", "AppTest.java");
  assert.deepEqual(testConfiguration(file, "example.AppTest"), {
    type: "cappu",
    request: "launch",
    name: "Debug AppTest",
    test: true,
    testClass: "example.AppTest",
    cwd: root,
  });
  assert.deepEqual(testConfiguration(file, "example.A$B", "adds"), {
    type: "cappu",
    request: "launch",
    name: "Debug A$B.adds",
    test: true,
    testClass: "example.A$B",
    testMethod: "adds",
    cwd: root,
  });
  // only launch attributes
  for (const key of Object.keys(testConfiguration(file, "example.AppTest", "adds"))) {
    assert.ok(["type", "request", "name"].includes(key) || key in launchProperties, key);
  }
});

test("outside a project the Debug test lens leaves cwd to VS Code", outsideProjects, t => {
  const file = path.join(tempDir(t), "AppTest.java");
  assert.equal(testConfiguration(file, "AppTest").cwd, undefined);
});

// The parts of the vscode module testTask uses.
const vscodeStub = {
  TaskScope: { Workspace: 2 },
  Task: class {
    constructor(definition, scope, name, source, execution, problemMatchers) {
      Object.assign(this, { definition, scope, name, source, execution, problemMatchers });
    }
  },
  ProcessExecution: class {
    constructor(process, args, options) {
      Object.assign(this, { process, args, options });
    }
  },
};

test("the Run test lens runs cappu test for its class or method as a task", t => {
  const { root, pkgDir } = tempProject(t);
  const folder = { uri: { fsPath: "/workspace" } };
  const file = path.join(root, "src", "test", "java", "example", "AppTest.java");
  const task = testTask(vscodeStub, "/bin/cappu", file, folder, "example.AppTest");
  assert.ok(task instanceof vscodeStub.Task);
  assert.equal(task.scope, folder);
  assert.deepEqual(task.definition, {
    type: "cappu",
    args: ["test", "--class", "example.AppTest"],
  });
  // the task is only ever executed, never provided or configured: its type
  // needs no taskDefinitions entry (VS Code takes such a definition as is)
  assert.equal(manifest.contributes.taskDefinitions, undefined);
  assert.deepEqual(task.problemMatchers, []);
  // a process, no shell: a class or method name reaches cappu as one argument
  assert.ok(task.execution instanceof vscodeStub.ProcessExecution);
  assert.deepEqual(
    { ...task.execution },
    { process: "/bin/cappu", args: ["test", "--class", "example.AppTest"], options: { cwd: root } },
  );
  const method = testTask(
    vscodeStub,
    "/bin/cappu",
    path.join(pkgDir, "X.java"),
    folder,
    "example.A$B",
    "adds",
  );
  assert.deepEqual(method.execution.args, ["test", "--method", "example.A$B#adds"]);
  assert.equal(method.execution.options.cwd, root);
  assert.notEqual(method.name, task.name);
});

test("outside a project cappu test runs in the workspace folder", outsideProjects, t => {
  const file = path.join(tempDir(t), "AppTest.java");
  const folder = { uri: { fsPath: "/workspace" } };
  assert.equal(
    testTask(vscodeStub, "cappu", file, folder, "AppTest").execution.options.cwd,
    "/workspace",
  );
  // outside every workspace folder too, in the file's directory then
  const loose = testTask(vscodeStub, "cappu", file, undefined, "AppTest");
  assert.equal(loose.scope, vscodeStub.TaskScope.Workspace);
  assert.equal(loose.execution.options.cwd, path.dirname(file));
});

test("outside every workspace folder cappu test runs in the file's project", t => {
  const { root } = tempProject(t);
  const file = path.join(root, "src", "test", "java", "example", "AppTest.java");
  const task = testTask(vscodeStub, "cappu", file, undefined, "example.AppTest");
  assert.equal(task.scope, vscodeStub.TaskScope.Workspace);
  assert.equal(task.execution.options.cwd, root);
});
