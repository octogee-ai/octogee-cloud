import { existsSync } from "node:fs";
import * as path from "node:path";
import { pathToFileURL } from "node:url";
import { installDeploymentTargets } from "@octogee/core/deployment-environment";
import {
  installDefaultUserEntitlements,
  installUserEntitlements,
  type UserEntitlementResolver,
} from "@octogee/shared/types/user-entitlements";

export const SCRIPTS_EXTENSION_MODULE_ENV = "OCTOGEE_SCRIPTS_EXTENSION_MODULE";

export type ScriptsCommandHandler = (
  argv: readonly string[],
) => void | number | Promise<void | number>;

export interface ScriptsCompositionConfig {
  deploymentTargets?: unknown;
  userEntitlements?: UserEntitlementResolver;
  commands?: Readonly<Record<string, ScriptsCommandHandler>>;
}

export interface ScriptsExtensionContext {
  registerComposition: (config: ScriptsCompositionConfig) => void;
  registerCommand: (name: string, handler: ScriptsCommandHandler) => void;
}

export type ScriptsExtensionRegister = (
  context: ScriptsExtensionContext,
) => void | Promise<void>;

export interface ScriptsExtensionModule {
  registerScriptsExtension?: ScriptsExtensionRegister;
  configureScripts?: () => ScriptsCompositionConfig | Promise<ScriptsCompositionConfig>;
  default?: ScriptsExtensionRegister | ScriptsCompositionConfig;
}

export interface ScriptsCli {
  registerComposition: (config: ScriptsCompositionConfig) => void;
  registerCommand: (name: string, handler: ScriptsCommandHandler) => void;
  listCommands: () => string[];
  run: (argv: readonly string[]) => Promise<number>;
}

export interface RunMainOptions {
  config?: ScriptsCompositionConfig;
  extensionModule?: string;
  env?: NodeJS.ProcessEnv;
  argv?: readonly string[];
}

export function registerScriptsComposition(config: ScriptsCompositionConfig = {}): void {
  if (config.deploymentTargets !== undefined) {
    installDeploymentTargets(config.deploymentTargets);
  }
  if (config.userEntitlements !== undefined) {
    installUserEntitlements(config.userEntitlements);
  } else {
    installDefaultUserEntitlements();
  }
}

function resolveExtensionSpecifier(specifier: string, baseDir: string): string {
  const trimmed = specifier.trim();
  if (!trimmed) {
    throw new Error(`${SCRIPTS_EXTENSION_MODULE_ENV} must not be empty`);
  }
  if (trimmed.startsWith("file://")) return trimmed;
  if (trimmed.startsWith(".") || path.isAbsolute(trimmed)) {
    return pathToFileURL(path.resolve(baseDir, trimmed)).href;
  }
  const candidate = path.resolve(baseDir, trimmed);
  if (existsSync(candidate)) {
    return pathToFileURL(candidate).href;
  }
  return trimmed;
}

function applyComposition(cli: ScriptsCli, config: ScriptsCompositionConfig): void {
  cli.registerComposition(config);
  for (const [name, handler] of Object.entries(config.commands ?? {})) {
    cli.registerCommand(name, handler);
  }
}

export function createScriptsCli(options: {
  config?: ScriptsCompositionConfig;
  commands?: Readonly<Record<string, ScriptsCommandHandler>>;
} = {}): ScriptsCli {
  const commands = new Map<string, ScriptsCommandHandler>();
  const cli: ScriptsCli = {
    registerComposition(config) {
      registerScriptsComposition(config);
    },
    registerCommand(name, handler) {
      if (!name.trim()) throw new Error("Script command name must not be empty");
      commands.set(name, handler);
    },
    listCommands() {
      return [...commands.keys()].sort();
    },
    async run(argv) {
      const [commandName, ...rest] = argv;
      if (!commandName) {
        const available = cli.listCommands().join(", ") || "(none)";
        throw new Error(`No script command specified. Registered commands: ${available}`);
      }
      const handler = commands.get(commandName);
      if (!handler) {
        throw new Error(`Unknown script command: ${commandName}`);
      }
      const exitCode = await handler(rest);
      return typeof exitCode === "number" ? exitCode : 0;
    },
  };
  if (options.config) applyComposition(cli, options.config);
  for (const [name, handler] of Object.entries(options.commands ?? {})) {
    cli.registerCommand(name, handler);
  }
  return cli;
}

export async function loadScriptsExtension(
  specifier: string,
  cli: ScriptsCli = createScriptsCli(),
  baseDir: string = process.cwd(),
): Promise<ScriptsCli> {
  const target = resolveExtensionSpecifier(specifier, baseDir);
  const loaded = (await import(target)) as ScriptsExtensionModule;
  const context: ScriptsExtensionContext = {
    registerComposition: (config) => applyComposition(cli, config),
    registerCommand: (name, handler) => cli.registerCommand(name, handler),
  };
  if (typeof loaded.registerScriptsExtension === "function") {
    await loaded.registerScriptsExtension(context);
    return cli;
  }
  if (typeof loaded.configureScripts === "function") {
    applyComposition(cli, await loaded.configureScripts());
    return cli;
  }
  if (typeof loaded.default === "function") {
    await loaded.default(context);
    return cli;
  }
  if (loaded.default && typeof loaded.default === "object") {
    applyComposition(cli, loaded.default);
    return cli;
  }
  return cli;
}

const defaultScriptsCli = createScriptsCli();
let autoLoadedExtensionTarget: string | null = null;

export async function runMain(
  options: RunMainOptions = {},
): Promise<{ cli: ScriptsCli; exitCode?: number }> {
  const env = options.env ?? process.env;
  const extension = options.extensionModule ?? env[SCRIPTS_EXTENSION_MODULE_ENV]?.trim();
  const resolvedExtension = extension ? resolveExtensionSpecifier(extension, process.cwd()) : null;
  const reuseAutoLoaded =
    !options.config
    && !options.extensionModule
    && resolvedExtension !== null
    && resolvedExtension === autoLoadedExtensionTarget;
  const cli = reuseAutoLoaded
    ? defaultScriptsCli
    : createScriptsCli({ config: options.config });
  if (!options.config && !reuseAutoLoaded) {
    registerScriptsComposition();
  }
  if (extension && !reuseAutoLoaded) {
    await loadScriptsExtension(extension, cli);
  }
  if (options.argv !== undefined) {
    return { cli, exitCode: await cli.run(options.argv) };
  }
  return { cli };
}

installDefaultUserEntitlements();
if (process.env[SCRIPTS_EXTENSION_MODULE_ENV]?.trim()) {
  const specifier = process.env[SCRIPTS_EXTENSION_MODULE_ENV].trim();
  autoLoadedExtensionTarget = resolveExtensionSpecifier(specifier, process.cwd());
  await loadScriptsExtension(specifier, defaultScriptsCli);
}
