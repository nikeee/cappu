import fs from "node:fs";
import path from "node:path";

// The provider's resolveDebugConfiguration. F5 without a launch.json hands
// over an empty config (noDebug at most); java is the active Java file
// ({ path, text }), if any, and folder the workspace folder's path.
export function resolveConfiguration(config, folder, java) {
  if (!config.type && !config.request && !config.name) {
    Object.assign(config, defaultConfiguration(java?.path, java?.text, folder));
  }
  return config;
}

// The provider's resolveDebugConfigurationWithSubstitutedVariables. cwd
// defaults to the workspace folder and a relative one resolves against it:
// cappu dap may start elsewhere (see adapterCwd), and the program must not
// inherit that directory.
export function resolveCwd(config, folder) {
  if (folder) config.cwd = path.resolve(folder, config.cwd ?? "");
  return config;
}

// The launch configuration for F5 without a launch.json. The program runs in
// the file's project. A file with a main method in the default sourcePaths of
// that project (or of the workspace folder, without a cappu.json) is the main
// class: package + file name, like cappu dap derives a class from a source
// path. Otherwise cappu dap falls back to compilerOptions.mainClass, then to
// the one class of the project that declares a main.
export function defaultConfiguration(file, text, folder) {
  const config = { type: "cappu", request: "launch", name: "Debug (cappu)" };
  if (!file) return config;
  const project = projectDir(path.dirname(file));
  if (project) config.cwd = project;
  const base = project ?? folder;
  const compiled = base && sourcePaths.some(sp => isInside(path.join(base, sp), file));
  // Neither a main in a comment or string nor an overload like main(int) counts.
  const code = text.replace(/"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|\/\*[\s\S]*?\*\/|\/\/.*/g, "");
  if (compiled && /\bvoid\s+main\s*\(\s*(?:(?:final\s+)?String\b[^)]*)?\)/.test(code)) {
    const pkg = /^\s*package\s+([\w.]+)\s*;/m.exec(code)?.[1];
    const name = path.basename(file, ".java");
    config.name = `Debug ${name}`;
    config.mainClass = pkg ? `${pkg}.${name}` : name;
  }
  return config;
}

// The launch configuration of the language server's Run and Debug code
// lenses above a main method: that class, run in the file's project; Run
// starts it without the debugger.
export function mainConfiguration(file, mainClass, noDebug) {
  const name = `${noDebug ? "Run" : "Debug"} ${mainClass.slice(mainClass.lastIndexOf(".") + 1)}`;
  const config = { type: "cappu", request: "launch", name, mainClass };
  const project = projectDir(path.dirname(file));
  if (project) config.cwd = project;
  if (noDebug) config.noDebug = true;
  return config;
}

// The launch configuration of the language server's Debug test code lens: a
// cappu dap test launch of the class, or of one method of it, in the file's
// project.
export function testConfiguration(file, testClass, method) {
  const simple = testClass.slice(testClass.lastIndexOf(".") + 1);
  const name = `Debug ${method ? `${simple}.${method}` : simple}`;
  const config = { type: "cappu", request: "launch", name, test: true, testClass };
  if (method) config.testMethod = method;
  const project = projectDir(path.dirname(file));
  if (project) config.cwd = project;
  return config;
}

// The task of the language server's Run test code lens: cappu test for the
// class, or for one method of it, in the file's project (else in the
// workspace folder, else in the file's directory). A task, not a terminal, so
// the output stays when cappu exits; a process, not a shell, so no name
// passes through a shell. vscode is the vscode module, folder the file's
// workspace folder (if any).
export function testTask(vscode, cappu, file, folder, testClass, method) {
  const selector = method ? `${testClass}#${method}` : testClass;
  const args = method ? ["test", "--method", selector] : ["test", "--class", selector];
  const cwd = projectDir(path.dirname(file)) ?? folder?.uri.fsPath ?? path.dirname(file);
  return new vscode.Task(
    { type: "cappu", args },
    folder ?? vscode.TaskScope.Workspace,
    `test ${selector}`,
    "cappu",
    new vscode.ProcessExecution(cappu, args, { cwd }),
    [],
  );
}

// The directory to start `cappu dap` in. It loads the cappu.json at or above
// its working directory, so it starts in the project the debuggee's cwd lies
// in, else in the workspace folder.
export function adapterCwd(cwd, workspaceFolder) {
  return (cwd && projectDir(cwd)) || workspaceFolder || cwd;
}

// config.DefaultSourcePaths: what cappu compiles unless cappu.json says otherwise.
const sourcePaths = [path.join("src", "main", "java"), path.join("src", "generated", "java")];

function isInside(dir, file) {
  const rel = path.relative(dir, file);
  return rel !== "" && !rel.startsWith("..") && !path.isAbsolute(rel);
}

// The nearest directory at or above dir that holds a cappu.json.
function projectDir(dir) {
  for (let d = path.resolve(dir); ; d = path.dirname(d)) {
    if (fs.existsSync(path.join(d, "cappu.json"))) return d;
    if (path.dirname(d) === d) return undefined;
  }
}
