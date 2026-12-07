import fs from "node:fs";
import path from "node:path";

// The provider's resolveDebugConfiguration. F5 without a launch.json hands
// over an empty config (noDebug at most); java is the active Java file
// ({ path, text }), if any, and folder the workspace folder's path.
export function resolveConfiguration(config, folder, java) {
  if (!config.type && !config.request && !config.name) {
    Object.assign(config, defaultConfiguration(java?.path, java?.text, folder));
  }
  // cappu dap does not read noDebug, so Run Without Debugging would still stop
  // on entry (VS Code itself only holds back the breakpoints).
  if (config.noDebug) delete config.stopOnEntry;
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
// path. Otherwise cappu dap falls back to compilerOptions.mainClass.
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
