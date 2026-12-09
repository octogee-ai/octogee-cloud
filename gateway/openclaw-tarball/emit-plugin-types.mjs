#!/usr/bin/env node
import { execFileSync, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  realpathSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const PLUGIN_SDK_SUBPATHS = Object.freeze([
  "agent-runtime",
  "core",
  "health",
  "native-hook-relay-runtime",
  "provider-auth",
  "provider-auth-runtime",
  "provider-catalog-runtime",
  "realtime-voice",
  "realtime-voice-provider",
  "security-runtime",
  "tool-results",
]);

const SHARED_CORE_DTS = `export type OpenClawConfig = Record<string, unknown>;

export interface PluginLogger {
  debug?(message: string, ...args: unknown[]): void;
  info(message: string, ...args: unknown[]): void;
  warn(message: string, ...args: unknown[]): void;
  error(message: string, ...args: unknown[]): void;
}

export interface AgentToolContentBlock {
  type: string;
  text?: string;
  data?: string;
  mimeType?: string;
  [key: string]: unknown;
}

export interface AgentToolResult<TDetails = unknown> {
  content: AgentToolContentBlock[];
  details: TDetails;
}

export interface OpenClawPluginToolDeliveryContext {
  channel?: string;
  to?: string;
  accountId?: string;
  threadId?: string | number;
}

export interface OpenClawPluginToolContext {
  config?: OpenClawConfig;
  workspaceDir?: string;
  agentDir?: string;
  agentId?: string;
  sessionKey?: string;
  sessionId?: string;
  messageChannel?: string;
  agentAccountId?: string;
  requesterSenderId?: string;
  requesterProfile?: Readonly<{ id: string }>;
  senderIsOwner?: boolean;
  sandboxed?: boolean;
  deliveryContext?: OpenClawPluginToolDeliveryContext;
  [key: string]: unknown;
}

export interface AnyAgentTool {
  name: string;
  label?: string;
  description: string;
  parameters: unknown;
  execute(
    toolCallId: string,
    params: Record<string, unknown>,
    signal?: AbortSignal,
    onUpdate?: (partialResult: AgentToolResult<unknown>) => void,
  ): Promise<AgentToolResult<unknown>> | AgentToolResult<unknown>;
  [key: string]: unknown;
}

export type OpenClawPluginToolFactory = (
  ctx: OpenClawPluginToolContext,
) => AnyAgentTool | AnyAgentTool[] | null | undefined;

export interface OpenClawPluginToolOptions {
  name?: string;
  names?: string[];
  optional?: boolean;
}

export interface GatewayRequestHandlerOptions {
  req: { id?: string; method: string; params?: Record<string, unknown> };
  params: Record<string, unknown>;
  client: unknown;
  isWebchatConnect: (params: unknown) => boolean;
  respond: (ok: boolean, payload?: unknown, error?: unknown, meta?: Record<string, unknown>) => void;
  context: Record<string, unknown>;
  [key: string]: unknown;
}

export type GatewayRequestHandler = (opts: GatewayRequestHandlerOptions) => Promise<void> | void;

export interface ProviderCatalogContext {
  config: OpenClawConfig;
  agentDir?: string;
  workspaceDir?: string;
  env: NodeJS.ProcessEnv;
  resolveProviderApiKey(providerId?: string): { apiKey?: string; discoveryApiKey?: string };
  resolveProviderAuth(
    providerId?: string,
    options?: { oauthMarker?: string },
  ): {
    apiKey?: string;
    discoveryApiKey?: string;
    mode: "api_key" | "oauth" | "token" | "none";
    source: "env" | "profile" | "none";
    profileId?: string;
  };
  [key: string]: unknown;
}

export interface ModelProviderConfig {
  baseUrl?: string;
  apiKey?: unknown;
  auth?: string;
  api?: string;
  headers?: Record<string, string>;
  authHeader?: boolean;
  models?: Array<Record<string, unknown>>;
  [key: string]: unknown;
}

export type ProviderCatalogResult =
  | { provider: ModelProviderConfig }
  | { providers: Record<string, ModelProviderConfig> }
  | null;

export interface UnifiedModelCatalogEntry {
  provider: string;
  id: string;
  name?: string;
  api?: string;
  baseUrl?: string;
  reasoning?: boolean;
  input?: Array<"text" | "image" | "document">;
  contextWindow?: number;
  maxTokens?: number;
  cost?: { input: number; output: number; cacheRead: number; cacheWrite: number };
  [key: string]: unknown;
}

export interface PluginHookMessageSentEvent {
  to: string;
  content: string;
  success: boolean;
  messageId?: string;
  sessionKey?: string;
  runId?: string;
  error?: string;
  [key: string]: unknown;
}

export interface PluginHookMessageContext {
  channelId: string;
  accountId?: string;
  conversationId?: string;
  [key: string]: unknown;
}

export interface PluginHookBeforeToolCallEvent {
  toolName: string;
  params: Record<string, unknown>;
  runId?: string;
  toolCallId?: string;
  [key: string]: unknown;
}

export interface PluginHookBeforeToolCallResult {
  params?: Record<string, unknown>;
  block?: boolean;
  blockReason?: string;
  requireApproval?: {
    title: string;
    description: string;
    severity?: "info" | "warning" | "critical";
    timeoutMs?: number;
    timeoutBehavior?: "allow" | "deny";
    timeoutReason?: string;
    allowedDecisions?: Array<"allow-once" | "allow-always" | "deny">;
    pluginId?: string;
    onResolution?: (decision: string) => Promise<void> | void;
    [key: string]: unknown;
  };
  [key: string]: unknown;
}

export interface PluginHookToolContext {
  agentId?: string;
  sessionKey?: string;
  sessionId?: string;
  runId?: string;
  toolName: string;
  toolCallId?: string;
  requester?: {
    readonly channel?: string;
    readonly accountId?: string;
    readonly senderId?: string;
    readonly senderName?: string;
    readonly senderUsername?: string;
    readonly senderE164?: string;
    readonly senderIsOwner?: boolean;
    readonly senderProfileId?: string;
    readonly conversationId?: string;
    readonly threadId?: string | number;
    [key: string]: unknown;
  };
  [key: string]: unknown;
}

export interface OpenClawPluginServiceContext {
  config: OpenClawConfig;
  workspaceDir?: string;
  stateDir: string;
  logger: PluginLogger;
  [key: string]: unknown;
}

export interface OpenClawPluginService {
  id: string;
  start(ctx: OpenClawPluginServiceContext): void | Promise<void>;
  stop?(ctx: OpenClawPluginServiceContext): void | Promise<void>;
}

export interface OpenClawPluginApi {
  id: string;
  name: string;
  version?: string;
  description?: string;
  source: string;
  registrationMode?: "full" | "setup-only" | "setup-runtime";
  config: OpenClawConfig;
  pluginConfig?: Record<string, unknown>;
  runtime: Record<string, unknown>;
  logger: PluginLogger;
  registerTool(
    tool: AnyAgentTool | OpenClawPluginToolFactory,
    opts?: OpenClawPluginToolOptions,
  ): void;
  registerProvider(provider: Record<string, unknown>): void;
  registerModelCatalogProvider?(provider: Record<string, unknown>): void;
  registerRealtimeVoiceProvider?(provider: Record<string, unknown>): void;
  registerGatewayMethod(method: string, handler: GatewayRequestHandler): void;
  registerService(service: OpenClawPluginService): void;
  on(
    hookName: "message_sent",
    handler: (
      event: PluginHookMessageSentEvent,
      ctx: PluginHookMessageContext,
    ) => Promise<void> | void,
    opts?: { priority?: number },
  ): void;
  on(
    hookName: "before_tool_call",
    handler: (
      event: PluginHookBeforeToolCallEvent,
      ctx: PluginHookToolContext,
    ) => Promise<PluginHookBeforeToolCallResult | void> | PluginHookBeforeToolCallResult | void,
    opts?: { priority?: number },
  ): void;
  on(
    hookName: string,
    handler: (...args: unknown[]) => unknown,
    opts?: { priority?: number },
  ): void;
  [key: string]: unknown;
}

export interface OpenClawPluginDefinition {
  id?: string;
  name?: string;
  description?: string;
  version?: string;
  kind?: string | string[];
  configSchema?: unknown;
  register?: (api: OpenClawPluginApi) => void | Promise<void>;
  activate?: (api: OpenClawPluginApi) => void | Promise<void>;
  [key: string]: unknown;
}

export declare function definePluginEntry(
  definition: OpenClawPluginDefinition & { id: string; name: string; description: string },
): OpenClawPluginDefinition;

export declare function jsonResult<TDetails>(payload: TDetails): AgentToolResult<TDetails>;
`;

const DECLARATION_FILES = Object.freeze({
  "index.d.ts": `export * from "./core.js";
export { textResult } from "./tool-results.js";
`,
  "core.d.ts": SHARED_CORE_DTS,
  "agent-runtime.d.ts": `import type { OpenClawConfig } from "./core.js";

export declare function listAgentIds(cfg: OpenClawConfig): string[];
export declare function resolveAgentDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentDir(cfg?: OpenClawConfig): string;
export declare function resolveAgentWorkspaceDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveApiKeyForProvider(params: {
  provider: string;
  cfg?: OpenClawConfig;
  profileId?: string;
  preferredProfile?: string;
  store?: Record<string, unknown>;
  agentDir?: string;
  signal?: AbortSignal;
}): Promise<{
  apiKey?: string;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk";
}>;
`,
  "health.d.ts": `import type { OpenClawConfig } from "./core.js";

export interface ConfigFileSnapshot {
  path: string;
  exists: boolean;
  raw: string | null;
  parsed: unknown;
  resolved: OpenClawConfig;
  valid: boolean;
  config: OpenClawConfig;
  hash?: string;
  issues: Array<{ path: string; message: string }>;
  warnings: Array<{ path: string; message: string }>;
  legacyIssues: Array<{ path: string; message: string }>;
}

export declare function readConfigFileSnapshot(): Promise<ConfigFileSnapshot>;
export declare function resolveAgentWorkspaceDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentId(cfg: OpenClawConfig): string;
export type { OpenClawConfig };
`,
  "native-hook-relay-runtime.d.ts": `export interface NativeHookRelayCommandPlan {
  command: string;
  args: string[];
  env?: Record<string, string>;
}

export declare function buildNativeHookRelayCommandPlan(
  params: Record<string, unknown>,
): NativeHookRelayCommandPlan;

export declare function registerNativeHookRelayForBundledRuntime(
  params: Record<string, unknown>,
): Promise<unknown>;
`,
  "provider-auth.d.ts": `import type { OpenClawConfig } from "./core.js";

export interface AuthProfileCredential {
  type: "api_key" | "oauth" | "token";
  provider: string;
  key?: string;
  keyRef?: unknown;
  token?: string;
  tokenRef?: unknown;
  access?: string;
  refresh?: string;
  expires?: number;
  email?: string;
  accountId?: string;
  metadata?: Record<string, string>;
  [key: string]: unknown;
}

export interface AuthProfileStore {
  version: number;
  profiles: Record<string, AuthProfileCredential>;
  order?: Record<string, string[]>;
  lastGood?: Record<string, string>;
  usageStats?: Record<string, unknown>;
}

export declare function updateAuthProfileStoreWithLock(params: {
  agentDir?: string;
  profileId?: string;
  sharedStoreWrite?: boolean;
  stateDir?: string;
  saveOptions?: Record<string, unknown>;
  updater: (store: AuthProfileStore) => boolean;
}): Promise<AuthProfileStore | null>;

export declare function upsertAuthProfileWithLock(params: {
  profileId: string;
  credential: AuthProfileCredential;
  agentDir?: string;
  stateDir?: string;
}): Promise<AuthProfileStore | null>;

export declare function removeProviderAuthProfilesWithLock(params: {
  provider: string;
  agentDir?: string;
  stateDir?: string;
}): Promise<AuthProfileStore | null>;

export type { OpenClawConfig };
`,
  "provider-auth-runtime.d.ts": `import type { OpenClawConfig } from "./core.js";

export interface ResolvedProviderAuth {
  apiKey?: string;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk";
}

export declare function resolveApiKeyForProvider(params: {
  provider: string;
  cfg?: OpenClawConfig;
  profileId?: string;
  preferredProfile?: string;
  store?: Record<string, unknown>;
  agentDir?: string;
  signal?: AbortSignal;
}): Promise<ResolvedProviderAuth>;
`,
  "provider-catalog-runtime.d.ts": `import type { OpenClawConfig } from "./core.js";

export interface ResolvedPluginProvider {
  id: string;
  label?: string;
  aliases?: string[];
  [key: string]: unknown;
}

export declare function resolvePluginProviders(params: {
  config?: OpenClawConfig;
  workspaceDir?: string;
  env?: NodeJS.ProcessEnv;
  bundledProviderAllowlistCompat?: boolean;
  bundledProviderVitestCompat?: boolean;
  onlyPluginIds?: string[];
  activate?: boolean;
  cache?: boolean;
  mode?: "runtime" | "setup";
}): ResolvedPluginProvider[];

export declare function isPluginProvidersLoadInFlight(): boolean;
`,
  "realtime-voice.d.ts": `import type { MessagePort } from "node:worker_threads";
import type { OpenClawConfig } from "./core.js";

export type RealtimeVoiceAudioFormat =
  | { encoding: "pcm16"; sampleRateHz: number; channels: 1 }
  | { encoding: "g711_ulaw"; sampleRateHz: 8000; channels: 1 };

export declare const REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ: Readonly<{
  encoding: "pcm16";
  sampleRateHz: 24000;
  channels: 1;
}>;

export interface RealtimeVoiceAudioOutputPort {
  port: MessagePort;
  state: SharedArrayBuffer;
}

export interface RealtimeVoiceTool {
  name: string;
  description: string;
  parameters: unknown;
}

export interface RealtimeVoiceGatewayRelayConnection {
  url: string;
  headers?: Record<string, string>;
  maxPayloadBytes?: number;
}

export type RealtimeVoiceGatewayRelayTransport = (params: {
  providerId: string;
  agentId?: string;
  model: string;
  url: string;
  signal: AbortSignal;
}) => RealtimeVoiceGatewayRelayConnection | Promise<RealtimeVoiceGatewayRelayConnection>;

export interface RealtimeVoiceBridgeEvent {
  direction: "client" | "server" | "error";
  type: string;
  detail?: string;
  [key: string]: unknown;
}

export interface RealtimeVoiceBridgeCallbacks {
  onAudio?(audio: Buffer, metadata?: Record<string, unknown>): void;
  onTranscript?(role: "user" | "assistant", text: string, isFinal: boolean): void;
  onToolCall?(callId: string, name: string, args: unknown): void;
  onMark?(name: string): void;
  onClose?(reason?: string): void;
  onError?(error: Error): void;
  onEvent?(event: RealtimeVoiceBridgeEvent): void;
  [key: string]: unknown;
}

export interface RealtimeVoiceCloseOptions {
  reason?: string;
}

export interface RealtimeVoiceBridgeCreateRequest {
  cfg?: OpenClawConfig;
  agentId?: string;
  sessionKey?: string;
  providerConfig: Record<string, unknown>;
  instructions?: string;
  tools?: RealtimeVoiceTool[];
  callbacks: RealtimeVoiceBridgeCallbacks;
  getPlaybackState?: () => { playing: boolean; playedMs?: number; itemId?: string };
  handleDelegationInput?: (input: Record<string, unknown>) => Promise<unknown>;
  runAgentConsult?: (input: Record<string, unknown>) => Promise<unknown>;
  gatewayRelayTransport?: RealtimeVoiceGatewayRelayTransport;
  onTranscript?: (...args: unknown[]) => void;
  [key: string]: unknown;
}

export interface RealtimeVoiceBridge {
  outputAudioMode?: "continuous" | "chunked";
  pacesInputAudio?: boolean;
  handlesInputAudioBargeIn?: boolean;
  setAudioOutputPort?(sink: RealtimeVoiceAudioOutputPort): void;
  connect(): Promise<void>;
  sendAudio(audio: Buffer): void;
  setMediaTimestamp?(timestamp: number): void;
  sendUserMessage?(text: string, settings?: Record<string, unknown>): void;
  triggerGreeting?(instructions?: string): void;
  handleBargeIn?(settings?: Record<string, unknown>): void;
  submitToolResult(id: string, result: string, settings?: Record<string, unknown>): void;
  acknowledgeMark?(name: string): void;
  close(settings?: RealtimeVoiceCloseOptions): Promise<void> | void;
  isConnected(): boolean;
}

export interface RealtimeVoiceProviderPlugin {
  id: string;
  label?: string;
  createBridge(request: RealtimeVoiceBridgeCreateRequest): RealtimeVoiceBridge;
  [key: string]: unknown;
}

export declare function getRealtimeVoiceProvider(
  providerId: string,
  cfg?: OpenClawConfig,
): RealtimeVoiceProviderPlugin | undefined;

export declare function readPcm16AudioStats(audio: Buffer): {
  samples: number;
  rms: number;
  peak: number;
  dbfs: number;
};

export declare function createSpeechThresholdGate(options?: {
  thresholdRms?: number;
  minSpeechMs?: number;
  silenceMs?: number;
  sampleRateHz?: number;
}): {
  push(audio: Buffer): { speaking: boolean; started: boolean; ended: boolean };
  reset(): void;
};

export declare function createRealtimeVoiceAgentTalkbackQueue(options: {
  deliver(text: string): Promise<void> | void;
  onError?(error: unknown): void;
}): {
  enqueue(text: string): void;
  clear(): void;
  close(): void;
};
`,
  "realtime-voice-provider.d.ts": `import type {
  RealtimeVoiceBridge,
  RealtimeVoiceBridgeCreateRequest,
  RealtimeVoiceCloseOptions,
} from "./realtime-voice.js";

export interface LazyRealtimeVoiceBridgeLifecycle {
  readonly bridge: RealtimeVoiceBridge | undefined;
  isActive(): boolean;
  connect(): Promise<void>;
  close(options?: RealtimeVoiceCloseOptions): Promise<void>;
}

export declare function createLazyRealtimeVoiceBridgeLifecycle(params: {
  label: string;
  request: RealtimeVoiceBridgeCreateRequest;
  load(request: RealtimeVoiceBridgeCreateRequest): Promise<RealtimeVoiceBridge>;
  clearPending?: () => void;
  onConnected?: (
    bridge: RealtimeVoiceBridge,
    isCurrent: () => boolean,
  ) => void | Promise<void>;
}): LazyRealtimeVoiceBridgeLifecycle;

export declare function createStreamingPcmResampler(
  inputSampleRateHz: number,
  outputSampleRateHz: number,
): {
  process(input: Buffer): Buffer;
  flush(): Buffer;
  reset(): void;
};
`,
  "security-runtime.d.ts": `export type ExternalContentSource =
  | "email"
  | "webhook"
  | "api"
  | "browser"
  | "channel_metadata"
  | "web_search"
  | "web_fetch"
  | "unknown";

export interface WrapExternalContentOptions {
  source: ExternalContentSource;
  sender?: string;
  subject?: string;
  taskName?: string;
  includeWarning?: boolean;
}

export declare function wrapExternalContent(
  content: string,
  options: WrapExternalContentOptions,
): string;

export declare function wrapWebContent(
  content: string,
  source?: "web_search" | "web_fetch",
): string;
`,
  "tool-results.d.ts": `import type { AgentToolResult } from "./core.js";

export type { AgentToolResult };
export declare function textResult<TDetails>(text: string, details: TDetails): AgentToolResult<TDetails>;
export declare function jsonResult<TDetails>(payload: TDetails): AgentToolResult<TDetails>;
`,
});

const CONTRACT_CHECK_TS = `import type * as SrcAgentRuntime from "openclaw/plugin-sdk/agent-runtime";
import type * as SrcCore from "openclaw/plugin-sdk/core";
import type * as SrcHealth from "openclaw/plugin-sdk/health";
import type * as SrcNativeHookRelay from "openclaw/plugin-sdk/native-hook-relay-runtime";
import type * as SrcProviderAuth from "openclaw/plugin-sdk/provider-auth";
import type * as SrcProviderAuthRuntime from "openclaw/plugin-sdk/provider-auth-runtime";
import type * as SrcProviderCatalogRuntime from "openclaw/plugin-sdk/provider-catalog-runtime";
import type * as SrcRealtimeVoice from "openclaw/plugin-sdk/realtime-voice";
import type * as SrcRealtimeVoiceProvider from "openclaw/plugin-sdk/realtime-voice-provider";
import type * as SrcSecurityRuntime from "openclaw/plugin-sdk/security-runtime";
import type * as SrcToolResults from "openclaw/plugin-sdk/tool-results";

import type * as EmitAgentRuntime from "__EMIT__/plugin-sdk/agent-runtime.js";
import type * as EmitCore from "__EMIT__/plugin-sdk/core.js";
import type * as EmitHealth from "__EMIT__/plugin-sdk/health.js";
import type * as EmitNativeHookRelay from "__EMIT__/plugin-sdk/native-hook-relay-runtime.js";
import type * as EmitProviderAuth from "__EMIT__/plugin-sdk/provider-auth.js";
import type * as EmitProviderAuthRuntime from "__EMIT__/plugin-sdk/provider-auth-runtime.js";
import type * as EmitProviderCatalogRuntime from "__EMIT__/plugin-sdk/provider-catalog-runtime.js";
import type * as EmitRealtimeVoice from "__EMIT__/plugin-sdk/realtime-voice.js";
import type * as EmitRealtimeVoiceProvider from "__EMIT__/plugin-sdk/realtime-voice-provider.js";
import type * as EmitSecurityRuntime from "__EMIT__/plugin-sdk/security-runtime.js";
import type * as EmitToolResults from "__EMIT__/plugin-sdk/tool-results.js";

type AssertHasKeys<T, K extends keyof T> = K;

type _CoreKeys = AssertHasKeys<typeof SrcCore, "definePluginEntry" | "jsonResult">;
type _AgentRuntimeKeys = AssertHasKeys<typeof SrcAgentRuntime, "listAgentIds" | "resolveAgentDir" | "resolveApiKeyForProvider">;
type _HealthKeys = AssertHasKeys<typeof SrcHealth, "readConfigFileSnapshot" | "resolveAgentWorkspaceDir" | "resolveDefaultAgentId">;
type _NativeHookKeys = AssertHasKeys<typeof SrcNativeHookRelay, "buildNativeHookRelayCommandPlan" | "registerNativeHookRelayForBundledRuntime">;
type _ProviderAuthKeys = AssertHasKeys<typeof SrcProviderAuth, "updateAuthProfileStoreWithLock" | "upsertAuthProfileWithLock" | "removeProviderAuthProfilesWithLock">;
type _ProviderAuthRuntimeKeys = AssertHasKeys<typeof SrcProviderAuthRuntime, "resolveApiKeyForProvider">;
type _ProviderCatalogKeys = AssertHasKeys<typeof SrcProviderCatalogRuntime, "resolvePluginProviders" | "isPluginProvidersLoadInFlight">;
type _RealtimeVoiceKeys = AssertHasKeys<typeof SrcRealtimeVoice, "getRealtimeVoiceProvider" | "REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ" | "readPcm16AudioStats" | "createSpeechThresholdGate" | "createRealtimeVoiceAgentTalkbackQueue">;
type _RealtimeVoiceProviderKeys = AssertHasKeys<typeof SrcRealtimeVoiceProvider, "createLazyRealtimeVoiceBridgeLifecycle" | "createStreamingPcmResampler">;
type _SecurityKeys = AssertHasKeys<typeof SrcSecurityRuntime, "wrapExternalContent" | "wrapWebContent">;
type _ToolResultKeys = AssertHasKeys<typeof SrcToolResults, "textResult" | "jsonResult">;

type _VoiceRelayType = SrcRealtimeVoice.RealtimeVoiceGatewayRelayTransport;
type _EmitVoiceRelayType = EmitRealtimeVoice.RealtimeVoiceGatewayRelayTransport;
declare const checkRelay: (fn: _EmitVoiceRelayType) => _VoiceRelayType;
declare const checkSecurityWrap: (fn: typeof SrcSecurityRuntime.wrapWebContent) => typeof EmitSecurityRuntime.wrapWebContent;
declare const checkTextResult: (fn: typeof SrcToolResults.textResult) => typeof EmitToolResults.textResult;
declare const checkJsonResult: (fn: typeof SrcToolResults.jsonResult) => typeof EmitToolResults.jsonResult;
declare const checkListAgents: (fn: typeof SrcAgentRuntime.listAgentIds) => typeof EmitAgentRuntime.listAgentIds;
declare const checkResolveAgentDir: (fn: typeof SrcAgentRuntime.resolveAgentDir) => typeof EmitAgentRuntime.resolveAgentDir;

export type VerificationTokens = [
  _CoreKeys,
  _AgentRuntimeKeys,
  _HealthKeys,
  _NativeHookKeys,
  _ProviderAuthKeys,
  _ProviderAuthRuntimeKeys,
  _ProviderCatalogKeys,
  _RealtimeVoiceKeys,
  _RealtimeVoiceProviderKeys,
  _SecurityKeys,
  _ToolResultKeys,
  typeof checkRelay,
  typeof checkSecurityWrap,
  typeof checkTextResult,
  typeof checkJsonResult,
  typeof checkListAgents,
  typeof checkResolveAgentDir,
  EmitCore.OpenClawPluginApi,
  EmitHealth.ConfigFileSnapshot,
  EmitNativeHookRelay.NativeHookRelayCommandPlan,
  EmitProviderAuth.AuthProfileStore,
  EmitProviderAuthRuntime.ResolvedProviderAuth,
  EmitProviderCatalogRuntime.ResolvedPluginProvider,
  EmitRealtimeVoiceProvider.LazyRealtimeVoiceBridgeLifecycle,
];
`;

function sha256Hex(content) {
  return createHash("sha256").update(content).digest("hex");
}

function readGitHead(openclawDir) {
  try {
    const sha = execFileSync("/usr/bin/git", ["-C", openclawDir, "rev-parse", "HEAD"], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
    return /^[a-f0-9]{40}$/u.test(sha) ? sha : "";
  } catch {
    return "";
  }
}

export function buildPluginTypesManifest({ openclawVersion, sourceSha, subpaths = PLUGIN_SDK_SUBPATHS }) {
  const exportsMap = {
    ".": { types: "./plugin-sdk/index.d.ts" },
    "./plugin-sdk": { types: "./plugin-sdk/index.d.ts" },
  };
  for (const subpath of subpaths) {
    exportsMap[`./plugin-sdk/${subpath}`] = { types: `./plugin-sdk/${subpath}.d.ts` };
  }
  return {
    name: "@octogee/openclaw-plugin-types",
    version: openclawVersion,
    private: true,
    type: "module",
    types: "./plugin-sdk/index.d.ts",
    exports: exportsMap,
    typesVersions: {
      "*": {
        "plugin-sdk": ["plugin-sdk/index.d.ts"],
        "plugin-sdk/*": ["plugin-sdk/*.d.ts"],
      },
    },
    files: ["plugin-sdk/", "provenance.json"],
    openclaw: {
      version: openclawVersion,
      sourceSha,
    },
  };
}

function assertCheckoutSupportsSubpaths(openclawDir, manifest, subpaths) {
  if (manifest.name !== "openclaw") {
    throw new Error(`Expected package.json name "openclaw", got ${JSON.stringify(manifest.name)}`);
  }
  const exportsField = manifest.exports ?? {};
  const missingExports = [];
  const missingSources = [];
  for (const subpath of subpaths) {
    const exportKey = `./plugin-sdk/${subpath}`;
    if (!(exportKey in exportsField)) {
      missingExports.push(exportKey);
    }
    const sourceFile = path.join(openclawDir, "src", "plugin-sdk", `${subpath}.ts`);
    if (!existsSync(sourceFile)) {
      missingSources.push(`src/plugin-sdk/${subpath}.ts`);
    }
  }
  if (missingExports.length > 0) {
    throw new Error(`OpenClaw package.json is missing required exports: ${missingExports.join(", ")}`);
  }
  if (missingSources.length > 0) {
    throw new Error(`OpenClaw checkout is missing plugin-sdk sources: ${missingSources.join(", ")}`);
  }
}

function resolveTypeScriptCompiler(openclawDir) {
  const nativeBin = path.join(openclawDir, "node_modules", ".bin", "tsc");
  if (existsSync(nativeBin)) {
    return { command: nativeBin, prefixArgs: [] };
  }
  const jsCompiler = path.join(openclawDir, "node_modules", "typescript", "lib", "tsc.js");
  if (existsSync(jsCompiler)) {
    return { command: process.execPath, prefixArgs: [realpathSync(jsCompiler)] };
  }
  return null;
}

export function verifyPluginTypesAgainstCheckout(openclawDir, outDir) {
  const compiler = resolveTypeScriptCompiler(openclawDir);
  if (!compiler) {
    throw new Error(`OpenClaw checkout at ${openclawDir} has no installed TypeScript compiler`);
  }
  const nativeConfigPath = path.join(openclawDir, "tsconfig.json");
  if (!existsSync(nativeConfigPath)) {
    throw new Error(`OpenClaw checkout at ${openclawDir} is missing tsconfig.json`);
  }
  const nativeConfig = JSON.parse(readFileSync(nativeConfigPath, "utf8"));
  const rawPaths = nativeConfig.compilerOptions?.paths ?? {};
  const paths = Object.fromEntries(
    Object.entries(rawPaths).map(([key, values]) => [
      key,
      values.map((value) => path.resolve(openclawDir, value)),
    ]),
  );
  const temp = mkdtempSync(path.join(os.tmpdir(), "octogee-plugin-types-check-"));
  try {
    const checkFile = path.join(temp, "contract-check.ts");
    const checkSource = CONTRACT_CHECK_TS.replaceAll("__EMIT__", outDir.replaceAll("\\", "/"));
    writeFileSync(checkFile, checkSource);
    const configPath = path.join(temp, "tsconfig.json");
    writeFileSync(
      configPath,
      JSON.stringify({
        extends: nativeConfigPath,
        compilerOptions: {
          paths,
          types: ["node"],
          typeRoots: [path.join(openclawDir, "node_modules", "@types")],
          rootDir: path.parse(openclawDir).root,
          noEmit: true,
          declaration: false,
          incremental: false,
        },
        files: [checkFile],
        include: [path.join(openclawDir, "src", "types", "*.d.ts")],
        exclude: [],
      }),
    );
    const result = spawnSync(
      compiler.command,
      [...compiler.prefixArgs, "--noEmit", "--pretty", "false", "-p", configPath],
      { cwd: openclawDir, encoding: "utf8", maxBuffer: 8 * 1024 * 1024 },
    );
    if (result.error) {
      throw result.error;
    }
    if (result.status !== 0) {
      throw new Error(
        `Plugin SDK type contract check failed against ${openclawDir}:\n${result.stdout}\n${result.stderr}`,
      );
    }
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
}

export function emitPluginTypes({
  openclawDir,
  outDir,
  sourceSha,
  verifySource = true,
  subpaths = PLUGIN_SDK_SUBPATHS,
}) {
  const resolvedCheckout = realpathSync(openclawDir);
  const manifestPath = path.join(resolvedCheckout, "package.json");
  if (!existsSync(manifestPath)) {
    throw new Error(`Missing package.json in OpenClaw checkout: ${resolvedCheckout}`);
  }
  const openclawManifest = JSON.parse(readFileSync(manifestPath, "utf8"));
  assertCheckoutSupportsSubpaths(resolvedCheckout, openclawManifest, subpaths);

  const resolvedSha = sourceSha || readGitHead(resolvedCheckout);
  if (!/^[a-f0-9]{40}$/u.test(resolvedSha)) {
    throw new Error(`Unable to determine 40-character OpenClaw source SHA for ${resolvedCheckout}`);
  }
  const openclawVersion = String(openclawManifest.version ?? "0.0.0");
  const resolvedOutDir = path.resolve(outDir);
  const sdkOutDir = path.join(resolvedOutDir, "plugin-sdk");
  rmSync(resolvedOutDir, { recursive: true, force: true });
  mkdirSync(sdkOutDir, { recursive: true });

  const fileDigests = {};
  const writtenFiles = ["index.d.ts", ...subpaths.map((subpath) => `${subpath}.d.ts`)];
  for (const filename of writtenFiles) {
    const content = DECLARATION_FILES[filename];
    if (!content) {
      throw new Error(`Missing declaration template for plugin-sdk/${filename}`);
    }
    const target = path.join(sdkOutDir, filename);
    writeFileSync(target, content);
    fileDigests[`plugin-sdk/${filename}`] = sha256Hex(content);
  }

  const pkgManifest = buildPluginTypesManifest({
    openclawVersion,
    sourceSha: resolvedSha,
    subpaths,
  });
  const pkgJson = `${JSON.stringify(pkgManifest, null, 2)}\n`;
  writeFileSync(path.join(resolvedOutDir, "package.json"), pkgJson);
  fileDigests["package.json"] = sha256Hex(pkgJson);

  const provenance = {
    schemaVersion: 1,
    packageName: pkgManifest.name,
    openclawVersion,
    sourceSha: resolvedSha,
    subpaths: [...subpaths],
    files: Object.fromEntries(Object.entries(fileDigests).sort(([a], [b]) => a.localeCompare(b))),
  };
  writeFileSync(
    path.join(resolvedOutDir, "provenance.json"),
    `${JSON.stringify(provenance, null, 2)}\n`,
  );

  if (verifySource) {
    verifyPluginTypesAgainstCheckout(resolvedCheckout, resolvedOutDir);
  }

  return {
    outDir: resolvedOutDir,
    openclawVersion,
    sourceSha: resolvedSha,
    subpaths: [...subpaths],
    fileCount: writtenFiles.length + 2,
  };
}

function parseCliArgs(argv) {
  let verifySource = true;
  let sourceSha = "";
  const positional = [];
  for (const arg of argv) {
    if (arg === "--skip-verify") {
      verifySource = false;
    } else if (arg.startsWith("--source-sha=")) {
      sourceSha = arg.slice("--source-sha=".length);
    } else if (arg.startsWith("-")) {
      throw new Error(`Unknown option: ${arg}`);
    } else {
      positional.push(arg);
    }
  }
  const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
  const openclawDir = positional[0] || process.env.OPENCLAW_SOURCE_DIR || "";
  const outDir = positional[1] || path.join(repoRoot, "gateway", "openclaw-plugin-types");
  if (!openclawDir) {
    throw new Error(
      "Usage: emit-plugin-types.mjs <openclaw-checkout> [out-dir] [--source-sha=<sha>] [--skip-verify]",
    );
  }
  return { openclawDir, outDir, sourceSha, verifySource };
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  const args = parseCliArgs(process.argv.slice(2));
  const summary = emitPluginTypes(args);
  console.error(
    `[openclaw-plugin-types] emitted ${summary.fileCount} files for openclaw@${summary.openclawVersion} (${summary.sourceSha.slice(0, 12)}) -> ${summary.outDir}`,
  );
}
