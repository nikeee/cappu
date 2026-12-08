import path from "node:path";

import * as vscode from "vscode";
import { LanguageClient, TransportKind } from "vscode-languageclient/node";

import {
  adapterCwd,
  mainConfiguration,
  resolveConfiguration,
  resolveCwd,
  testConfiguration,
  testTask,
} from "./debugConfiguration.js";

let client;

export function activate(context) {
  const repoRoot = path.join(import.meta.dirname, "..");
  // The language server is `cappu lsp` out of the Go binary that `cd togo &&
  // make build` writes. It is a build artifact, so it goes stale the moment you
  // change the server and do not rebuild - rebuild before reloading the window.
  const cappu = path.join(repoRoot, "togo", "dist", "cappu");

  const run = {
    command: cappu,
    args: ["lsp"],
    options: { cwd: repoRoot },
    transport: TransportKind.stdio,
  };
  const serverOptions = { run, debug: run };

  const clientOptions = {
    documentSelector: [
      { scheme: "file", language: "java" },
      // cappu.json is synced for the dependency code lenses (VS Code may
      // classify it as json or jsonc depending on settings).
      { scheme: "file", language: "json", pattern: "**/cappu.json" },
      { scheme: "file", language: "jsonc", pattern: "**/cappu.json" },
    ],
    // The run lenses' commands (cappu.run, cappu.debug, cappu.runTest,
    // cappu.debugTest) are registered below; the server sends those lenses
    // only on request.
    initializationOptions: { runLenses: true },
  };

  client = new LanguageClient("javalsp", "javalsp", serverOptions, clientOptions);
  client.start();
  context.subscriptions.push(client);

  // The server's code lenses carry LSP-shaped arguments (string uri,
  // {line, character} positions). editor.action.showReferences silently does
  // nothing with those - it wants vscode.Uri/Position/Location - so the lens
  // command converts here, on the client.
  context.subscriptions.push(
    vscode.commands.registerCommand("cappu.showReferences", (uri, position, locations) => {
      const toRange = r =>
        new vscode.Range(r.start.line, r.start.character, r.end.line, r.end.character);
      return vscode.commands.executeCommand(
        "editor.action.showReferences",
        vscode.Uri.parse(uri),
        new vscode.Position(position.line, position.character),
        locations.map(l => new vscode.Location(vscode.Uri.parse(l.uri), toRange(l.range))),
      );
    }),
  );

  // The run lenses: Run and Debug launch the main class through the cappu
  // debugger (Run without debugging), Run test runs `cappu test` for the class
  // or method as a task, Debug test launches those tests under the debugger.
  const startMain = (uri, mainClass, noDebug) => {
    const file = vscode.Uri.parse(uri);
    return vscode.debug.startDebugging(
      vscode.workspace.getWorkspaceFolder(file),
      mainConfiguration(file.fsPath, mainClass, noDebug),
      { noDebug },
    );
  };
  context.subscriptions.push(
    vscode.commands.registerCommand("cappu.run", (uri, mainClass) =>
      startMain(uri, mainClass, true),
    ),
    vscode.commands.registerCommand("cappu.debug", (uri, mainClass) =>
      startMain(uri, mainClass, false),
    ),
    vscode.commands.registerCommand("cappu.runTest", (uri, testClass, method) => {
      const file = vscode.Uri.parse(uri);
      const folder = vscode.workspace.getWorkspaceFolder(file);
      return vscode.tasks.executeTask(
        testTask(vscode, cappu, file.fsPath, folder, testClass, method),
      );
    }),
    vscode.commands.registerCommand("cappu.debugTest", (uri, testClass, method) => {
      const file = vscode.Uri.parse(uri);
      return vscode.debug.startDebugging(
        vscode.workspace.getWorkspaceFolder(file),
        testConfiguration(file.fsPath, testClass, method),
      );
    }),
  );

  // The debugger is `cappu dap` out of the same binary, speaking DAP over stdio.
  context.subscriptions.push(
    vscode.debug.registerDebugAdapterDescriptorFactory("cappu", {
      createDebugAdapterDescriptor: session =>
        new vscode.DebugAdapterExecutable(cappu, ["dap"], {
          cwd: adapterCwd(session.configuration.cwd, session.workspaceFolder?.uri.fsPath),
        }),
    }),
    vscode.debug.registerDebugConfigurationProvider("cappu", {
      resolveDebugConfiguration(folder, config) {
        const doc = vscode.window.activeTextEditor?.document;
        const java =
          doc?.languageId === "java" && doc.uri.scheme === "file"
            ? { path: doc.uri.fsPath, text: doc.getText() }
            : undefined;
        return resolveConfiguration(config, folder?.uri.fsPath, java);
      },
      resolveDebugConfigurationWithSubstitutedVariables: (folder, config) =>
        resolveCwd(config, folder?.uri.fsPath),
    }),
  );
}

export function deactivate() {
  return client?.stop();
}
