import { vi } from "vitest";
import {
  createDefaultBootPaths,
  type BackgroundChildHandle,
  type BootDeps,
  type BootFs,
  type BootSignals,
  type BootSpawn,
  type SpawnRunOptions,
  type SpawnRunResult,
} from "../../lib/boot-phases/index.js";

export interface FakeChildControl {
  handle: BackgroundChildHandle;
  killedSignals: NodeJS.Signals[];
  exit: (code: number) => void;
}

export function createFakeChild(pid = 4242): FakeChildControl {
  let exited = false;
  let recordedCode: number | null = null;
  let resolveExit!: (code: number) => void;
  const exitPromise = new Promise<number>((resolve) => {
    resolveExit = resolve;
  });
  const killedSignals: NodeJS.Signals[] = [];

  const exit = (code: number): void => {
    if (exited) return;
    exited = true;
    recordedCode = code;
    resolveExit(code);
  };

  const handle: BackgroundChildHandle = {
    pid,
    kill: (signal: NodeJS.Signals = "SIGTERM") => {
      if (exited) return false;
      killedSignals.push(signal);
      return true;
    },
    waitForExit: () => exitPromise,
    hasExited: () => exited,
    exitCode: () => recordedCode,
  };

  return { handle, killedSignals, exit };
}

export interface FakeSignalsControl {
  signals: BootSignals;
  emit: (signal: "SIGTERM" | "SIGINT") => void;
  listenerCount: (signal: "SIGTERM" | "SIGINT") => number;
}

export function createFakeSignals(): FakeSignalsControl {
  const listeners: Record<"SIGTERM" | "SIGINT", Set<() => void>> = {
    SIGTERM: new Set(),
    SIGINT: new Set(),
  };
  return {
    signals: {
      on: (signal, listener) => {
        listeners[signal].add(listener);
        return () => {
          listeners[signal].delete(listener);
        };
      },
    },
    emit: (signal) => {
      for (const listener of [...listeners[signal]]) listener();
    },
    listenerCount: (signal) => listeners[signal].size,
  };
}

export interface MockBootHarness {
  deps: BootDeps;
  logs: string[];
  stderrLines: string[];
  signalsControl: FakeSignalsControl;
  runMock: ReturnType<typeof vi.fn<(cmd: string, args: string[], opts?: SpawnRunOptions) => Promise<SpawnRunResult>>>;
  spawnBgMock: ReturnType<typeof vi.fn<(cmd: string, args: string[], opts?: { env?: NodeJS.ProcessEnv }) => BackgroundChildHandle>>;
  execveMock: ReturnType<typeof vi.fn<(file: string, args: string[], env: NodeJS.ProcessEnv) => never>>;
  fetchMock: ReturnType<typeof vi.fn<(url: string, init?: { signal?: AbortSignal }) => Promise<{ ok: boolean }>>>;
  sleepMock: ReturnType<typeof vi.fn<(ms: number, signal?: AbortSignal) => Promise<void>>>;
  beginWorkspaceIdentityBootMock: ReturnType<typeof vi.fn<(env: NodeJS.ProcessEnv) => void>>;
}

export function createMockBootDeps(overrides: {
  env?: NodeJS.ProcessEnv;
  fs?: Partial<BootFs>;
  paths?: Partial<BootDeps["paths"]>;
} = {}): MockBootHarness {
  const env: NodeJS.ProcessEnv = { ...(overrides.env ?? {}) };
  const logs: string[] = [];
  const stderrLines: string[] = [];
  const signalsControl = createFakeSignals();

  const runMock = vi.fn(
    async (_cmd: string, _args: string[], _opts?: SpawnRunOptions): Promise<SpawnRunResult> => ({
      status: 0,
      stdout: "",
    }),
  );
  const spawnBgMock = vi.fn(
    (_cmd: string, _args: string[], _opts?: { env?: NodeJS.ProcessEnv }): BackgroundChildHandle =>
      createFakeChild().handle,
  );
  const execveMock = vi.fn(
    (_file: string, _args: string[], _env: NodeJS.ProcessEnv): never => {
      throw new Error("execve-called");
    },
  );
  const fetchMock = vi.fn(async () => ({ ok: true }));
  const sleepMock = vi.fn(async () => {});
  const beginWorkspaceIdentityBootMock = vi.fn();

  const fsStub: BootFs = {
    existsSync: vi.fn(() => false),
    isFile: vi.fn(() => false),
    isDirectory: vi.fn(() => false),
    lstat: vi.fn(() => undefined),
    readlink: vi.fn(() => ""),
    mkdir: vi.fn(),
    chmod: vi.fn(),
    readFile: vi.fn(() => ""),
    writeFile: vi.fn(),
    appendFile: vi.fn(),
    copyFile: vi.fn(),
    unlink: vi.fn(),
    rm: vi.fn(),
    symlink: vi.fn(),
    rename: vi.fn(),
    mkdtemp: vi.fn((prefix) => `${prefix}abcdef`),
    ...overrides.fs,
  };

  const spawn: BootSpawn = {
    run: runMock,
    spawnBackground: spawnBgMock,
  };

  const deps: BootDeps = {
    env,
    paths: { ...createDefaultBootPaths(env), ...overrides.paths },
    fs: fsStub,
    spawn,
    execve: execveMock,
    fetch: fetchMock,
    sleep: sleepMock,
    log: (message) => logs.push(message),
    stderr: (message) => stderrLines.push(message),
    signals: signalsControl.signals,
    beginWorkspaceIdentityBoot: beginWorkspaceIdentityBootMock,
    healthPollIntervalMs: 1,
    healthFetchTimeoutMs: 50,
    retryDelayMs: 1,
    supervisorRestartDelayMs: 1,
    prestopFlushTimeoutMs: 100,
  };

  return {
    deps,
    logs,
    stderrLines,
    signalsControl,
    runMock,
    spawnBgMock,
    execveMock,
    fetchMock,
    sleepMock,
    beginWorkspaceIdentityBootMock,
  };
}
