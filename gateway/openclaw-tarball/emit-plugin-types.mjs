#!/usr/bin/env node
import { execFileSync, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  cpSync,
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
  "agent-scope-runtime",
  "core",
  "health",
  "native-hook-relay-runtime",
  "plugin-entry",
  "provider-auth",
  "provider-auth-runtime",
  "provider-catalog-runtime",
  "realtime-voice",
  "realtime-voice-provider",
  "security-runtime",
  "tool-results",
]);

const SHARED_CORE_DTS = `import type { RealtimeVoiceProviderPlugin } from "./realtime-voice.js";

export type PluginRegistrationMode =
  | "full"
  | "discovery"
  | "tool-discovery"
  | "setup-only"
  | "setup-runtime"
  | "cli-metadata";

export type SecretRefSource = "env" | "file" | "exec" | "store";

export type SecretInput = string | { source: SecretRefSource; provider: string; id: string };

export type OpenClawConfig = {
  agents?: {
    list?: Array<{ id: string; [key: string]: unknown }>;
    entries?: Record<string, Record<string, unknown>>;
    [key: string]: unknown;
  };
  models?: {
    providers?: Record<string, ModelProviderConfig>;
    [key: string]: unknown;
  };
  [key: string]: unknown;
};

export type PluginLogger = {
  debug?: (message: string) => void;
  info: (message: string) => void;
  warn: (message: string) => void;
  error: (message: string) => void;
};

export type AgentToolTextBlock = {
  type: "text";
  text: string;
};

export type AgentToolImageBlock = {
  type: "image";
  data: string;
  mimeType: string;
};

export type AgentToolContentBlock = AgentToolTextBlock | AgentToolImageBlock;

export type AgentToolResult<TDetails = unknown> = {
  content: AgentToolContentBlock[];
  details?: TDetails;
};

export type PluginHookToolRequesterContext = {
  readonly channel?: string;
  readonly accountId?: string;
  readonly senderId?: string;
  readonly senderName?: string;
  readonly senderUsername?: string;
  readonly senderE164?: string;
  readonly senderIsOwner?: boolean;
  readonly senderProfileId?: string;
  readonly roleIds?: readonly string[];
  readonly deviceId?: string;
  readonly conversationId?: string;
  readonly threadId?: string | number;
};

export type PluginHookToolContext = {
  agentId?: string;
  sessionKey?: string;
  sessionId?: string;
  runId?: string;
  abortSignal?: AbortSignal;
  toolName: string;
  toolKind?: "code_mode_exec";
  toolInputKind?: "javascript" | "typescript";
  toolCallId?: string;
  channelId?: string;
  requester?: PluginHookToolRequesterContext;
  trigger?: string;
};

export type PluginHookBeforeToolCallEvent = {
  toolName: string;
  params: Record<string, unknown>;
  toolKind?: "code_mode_exec";
  toolInputKind?: "javascript" | "typescript";
  runId?: string;
  toolCallId?: string;
  attemptId?: string;
  derivedPaths?: readonly string[];
};

export type PluginApprovalResolution =
  | "allow-once"
  | "allow-always"
  | "deny"
  | "timeout"
  | "cancelled";

export type PluginHookBeforeToolCallResult = {
  params?: Record<string, unknown>;
  block?: boolean;
  blockReason?: string;
  requireApproval?: {
    title: string;
    description: string;
    scope?: unknown;
    severity?: "info" | "warning" | "critical";
    timeoutMs?: number;
    timeoutBehavior?: "allow" | "deny";
    timeoutReason?: string;
    allowedDecisions?: Array<"allow-once" | "allow-always" | "deny">;
    pluginId?: string;
    onResolution?: (decision: PluginApprovalResolution) => Promise<void> | void;
  };
};

export type PluginHookMessageReceivedEvent = {
  from?: string;
  content?: string;
  timestamp?: number;
  messageId?: string;
  sessionKey?: string;
  metadata?: Record<string, unknown>;
};

export type PluginHookMessageSentEvent = {
  to: string;
  content: string;
  success: boolean;
  isFinalReply?: boolean;
  messageId?: string;
  sessionKey?: string;
  runId?: string;
  traceId?: string;
  spanId?: string;
  parentSpanId?: string;
  error?: string;
};

export type PluginHookMessageContext = {
  channelId: string;
  accountId?: string;
  conversationId?: string;
  sessionKey?: string;
  messageId?: string;
};

export type PluginHookAgentEndEvent = {
  messages: unknown[];
  success: boolean;
  error?: string;
  durationMs?: number;
};

export type PluginHookAgentContext = {
  agentId?: string;
  sessionKey?: string;
  sessionId?: string;
  runId?: string;
  workspaceDir?: string;
  messageProvider?: string;
  trigger?: string;
  channelId?: string;
  accountId?: string;
  conversationId?: string;
  senderId?: string;
};

export type PluginHookBeforeDispatchEvent = {
  content?: string;
  channel?: string;
  [key: string]: unknown;
};

export type PluginHookBeforeDispatchResult =
  | { handled: true; text?: string }
  | { outcome: "block"; reason: string; message: string }
  | undefined;

export type PluginHookBeforePromptBuildResult =
  | {
      systemPrompt?: string;
      prependContext?: string;
      prependSystemContext?: string;
      appendSystemContext?: string;
    }
  | undefined;

export type PluginHookHandlerMap = {
  before_tool_call: (
    event: PluginHookBeforeToolCallEvent,
    ctx: PluginHookToolContext,
  ) => Promise<PluginHookBeforeToolCallResult | void> | PluginHookBeforeToolCallResult | void;
  message_received: (
    event: PluginHookMessageReceivedEvent,
    ctx: PluginHookMessageContext,
  ) => Promise<void> | void;
  message_sent: (
    event: PluginHookMessageSentEvent,
    ctx: PluginHookMessageContext,
  ) => Promise<void> | void;
  agent_end: (
    event: PluginHookAgentEndEvent,
    ctx: PluginHookAgentContext,
  ) => Promise<void> | void;
  before_dispatch: (
    event: PluginHookBeforeDispatchEvent,
    ctx: PluginHookAgentContext & Record<string, unknown>,
  ) => Promise<PluginHookBeforeDispatchResult | void> | PluginHookBeforeDispatchResult | void;
  before_prompt_build: (
    event: Record<string, unknown>,
    ctx: PluginHookAgentContext & Record<string, unknown>,
  ) => Promise<PluginHookBeforePromptBuildResult | void> | PluginHookBeforePromptBuildResult | void;
  before_agent_run: (
    event: Record<string, unknown>,
    ctx: PluginHookAgentContext & Record<string, unknown>,
  ) => Promise<Record<string, unknown> | void> | Record<string, unknown> | void;
};

export type OpenClawPluginToolContext = {
  config?: OpenClawConfig;
  runtimeConfig?: OpenClawConfig;
  getRuntimeConfig?: () => OpenClawConfig | undefined;
  workspaceDir?: string;
  agentDir?: string;
  agentId?: string;
  sessionKey?: string;
  sessionId?: string;
  runId?: string;
  messageChannel?: string;
  agentAccountId?: string;
  deliveryContext?: {
    channel?: string;
    accountId?: string;
    to?: string;
    threadId?: string | number;
  };
  nativeChannelId?: string;
  requesterSenderId?: string;
  requesterProfile?: Readonly<{ id: string }>;
  senderIsOwner?: boolean;
  sandboxed?: boolean;
};

export type GatewayRequestErrorShape = {
  code: string;
  message: string;
  details?: unknown;
  retryable?: boolean;
};

export type GatewayRequestHandlerOptions = {
  params: Record<string, unknown>;
  respond: (
    ok: boolean,
    payload?: unknown,
    error?: GatewayRequestErrorShape,
    meta?: Record<string, unknown>,
  ) => void;
  client?: {
    authenticatedUserId?: string;
    authenticatedUserProfile?: { profileId?: string };
    connectionSignal?: AbortSignal;
    internal?: { pluginRuntimeOwnerId?: string };
    [key: string]: unknown;
  } | null;
  context: {
    getRuntimeConfig: () => OpenClawConfig;
    [key: string]: unknown;
  };
  signal?: AbortSignal;
  hasCurrentClientAuthority?: () => boolean;
};

export type GatewayRequestHandler = (
  opts: GatewayRequestHandlerOptions,
) => Promise<void> | void;

export type OpenClawPluginService = {
  id: string;
  start: (ctx?: unknown) => void | Promise<void>;
  stop?: (ctx?: unknown) => void | Promise<void>;
};

export type ModelApi =
  | "openai-completions"
  | "openai-responses"
  | "openai-chatgpt-responses"
  | "anthropic-messages"
  | "google-generative-ai"
  | "google-interactions"
  | "google-vertex"
  | "github-copilot"
  | "bedrock-converse-stream"
  | "ollama"
  | "pi-messages"
  | "azure-openai-responses";

export type ModelDefinitionConfig = {
  id: string;
  name: string;
  api?: ModelApi;
  reasoning: boolean;
  input: Array<"text" | "image" | "audio" | "video">;
  cost: {
    input: number;
    output: number;
    cacheRead: number;
    cacheWrite: number;
  };
  contextWindow?: number;
  maxTokens: number;
  [key: string]: unknown;
};

export type ModelProviderConfig = {
  baseUrl: string;
  api?: ModelApi;
  apiKey?: SecretInput;
  models: ModelDefinitionConfig[];
  [key: string]: unknown;
};

export type ProviderCatalogContext = {
  config: OpenClawConfig;
  agentDir?: string;
  workspaceDir?: string;
  env: NodeJS.ProcessEnv;
  providerIds?: readonly string[];
  signal?: AbortSignal;
};

export type ProviderCatalogResult =
  | { provider: ModelProviderConfig }
  | { providers: Record<string, ModelProviderConfig> }
  | null;

export type UnifiedModelCatalogKind =
  | "text"
  | "voice"
  | "image_generation"
  | "video_generation"
  | "music_generation";

export type UnifiedModelCatalogSource =
  | "manifest"
  | "provider-index"
  | "static"
  | "live"
  | "cache"
  | "configured"
  | "runtime-refresh";

export type UnifiedModelCatalogEntry<TCapabilities = unknown> = {
  kind: UnifiedModelCatalogKind;
  provider: string;
  model: string;
  label?: string;
  source: UnifiedModelCatalogSource;
  default?: boolean;
  configured?: boolean;
  capabilities?: TCapabilities;
  modes?: readonly string[];
  authEnvVars?: readonly string[];
  docsPath?: string;
  fetchedAt?: number;
  expiresAt?: number;
  warnings?: readonly string[];
};

export type ProviderPlugin = {
  id: string;
  label: string;
  auth: unknown[];
  catalog?: {
    order?: "simple" | "profile" | "paired" | "late";
    run: (ctx: ProviderCatalogContext) => Promise<ProviderCatalogResult> | ProviderCatalogResult;
  };
  resolveUsageAuth?: (ctx: unknown) => Promise<unknown> | unknown;
  fetchUsageSnapshot?: (ctx: unknown) => Promise<unknown> | unknown;
  [key: string]: unknown;
};

export type ModelCatalogProviderPlugin = {
  provider: string;
  kinds: readonly string[];
  liveCatalog: (
    ctx: ProviderCatalogContext,
  ) => Promise<UnifiedModelCatalogEntry[]> | UnifiedModelCatalogEntry[];
};

export type AgentEventPayload = {
  runId: string;
  seq: number;
  stream: string;
  ts: number;
  data: Record<string, unknown>;
  sessionKey?: string;
  agentId?: string;
};

export type OpenClawPluginApi = {
  id: string;
  name: string;
  version?: string;
  description?: string;
  source: string;
  registrationMode?: PluginRegistrationMode;
  config: OpenClawConfig;
  pluginConfig?: Record<string, unknown>;
  runtime: {
    config: {
      current?: () => OpenClawConfig;
      loadConfig?: () => OpenClawConfig;
      [key: string]: unknown;
    };
    events: {
      onAgentEvent: (listener: (event: AgentEventPayload) => void) => () => void;
    };
    gateway: {
      request: <T = unknown>(method: string, params?: Record<string, unknown>) => Promise<T>;
    };
    [key: string]: unknown;
  };
  logger: PluginLogger;
  registerTool: (
    tool: ((ctx: OpenClawPluginToolContext) => unknown) | Record<string, unknown>,
    opts?: { name?: string; names?: string[]; optional?: boolean },
  ) => void;
  registerService: (service: OpenClawPluginService) => void;
  registerGatewayMethod: (
    method: string,
    handler: GatewayRequestHandler,
    opts?: { scope?: string },
  ) => void;
  registerProvider: (provider: ProviderPlugin) => void;
  registerModelCatalogProvider: (provider: ModelCatalogProviderPlugin) => void;
  registerRealtimeVoiceProvider: (provider: RealtimeVoiceProviderPlugin) => void;
  on: <K extends keyof PluginHookHandlerMap>(
    hookName: K,
    handler: PluginHookHandlerMap[K],
    opts?: { priority?: number },
  ) => void;
};

export type DefinePluginEntryOptions<TApi = OpenClawPluginApi> = {
  id: string;
  name: string;
  description: string;
  kind?: string;
  configSchema?: unknown;
  register: (api: TApi) => void | Promise<void>;
};

export declare function definePluginEntry<TApi = OpenClawPluginApi>(
  entry: DefinePluginEntryOptions<TApi>,
): DefinePluginEntryOptions<TApi>;

export declare function jsonResult(payload: unknown): AgentToolResult;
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
  apiKey: string | undefined;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk" | "none";
}>;
`,
  "agent-scope-runtime.d.ts": `import type { OpenClawConfig } from "./core.js";

export declare function listAgentIds(cfg: OpenClawConfig): string[];
export declare function resolveAgentDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentId(cfg: OpenClawConfig): string;
`,
  "health.d.ts": `import type { OpenClawConfig } from "./core.js";

export type ConfigFileSnapshot = {
  path?: string;
  exists?: boolean;
  raw?: string | null;
  parsed?: unknown;
  resolved?: OpenClawConfig;
  valid?: boolean;
  config?: OpenClawConfig;
  sourceConfig?: OpenClawConfig;
  hash?: string;
  issues?: Array<{ path: string; message: string }>;
  warnings?: Array<{ path: string; message: string }>;
  legacyIssues?: Array<{ path: string; message: string }>;
  [key: string]: unknown;
};

export declare function readConfigFileSnapshot(opts?: {
  observe?: boolean;
}): Promise<ConfigFileSnapshot>;
export declare function resolveAgentWorkspaceDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentId(cfg: OpenClawConfig): string;
export type { OpenClawConfig };
`,
  "native-hook-relay-runtime.d.ts": `export type NativeHookRelayCommandPlan = {
  command: string;
  args: string[];
  env?: Record<string, string>;
};

export declare function buildNativeHookRelayCommandPlan(
  params: Record<string, unknown>,
): NativeHookRelayCommandPlan;

export declare function registerNativeHookRelayForBundledRuntime(
  params: Record<string, unknown>,
): Promise<unknown>;
`,
  "plugin-entry.d.ts": `export type {
  DefinePluginEntryOptions,
  OpenClawConfig,
  OpenClawPluginApi,
  OpenClawPluginService,
  OpenClawPluginToolContext,
  PluginLogger,
  ProviderCatalogContext,
  ProviderCatalogResult,
  ProviderPlugin,
} from "./core.js";
export { definePluginEntry } from "./core.js";
`,
  "provider-auth.d.ts": `import type { OpenClawConfig } from "./core.js";

export type SecretInputRef = {
  source: "env" | "file" | "exec" | "store";
  provider: string;
  id: string;
};

export type ApiKeyCredential = {
  type: "api_key";
  provider: string;
  key?: string;
  keyRef?: SecretInputRef;
  email?: string;
  metadata?: Record<string, string>;
};

export type TokenCredential = {
  type: "token";
  provider: string;
  token?: string;
  tokenRef?: SecretInputRef;
  expires?: number;
  email?: string;
};

export type OAuthCredential = {
  type: "oauth";
  provider: string;
  access: string;
  refresh: string;
  expires: number;
  email?: string;
  [key: string]: unknown;
};

export type AuthProfileCredential = ApiKeyCredential | TokenCredential | OAuthCredential;

export type AuthProfileStore = {
  version: number;
  profiles: Record<string, AuthProfileCredential>;
  order?: Record<string, string[]>;
  lastGood?: Record<string, string>;
  usageStats?: Record<string, Record<string, unknown>>;
};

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
import type { AuthProfileStore } from "./provider-auth.js";

export type ResolvedProviderAuth = {
  apiKey: string | undefined;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk" | "none";
};

export declare function resolveApiKeyForProvider(params: {
  provider: string;
  cfg?: OpenClawConfig;
  profileId?: string;
  preferredProfile?: string;
  store?: AuthProfileStore;
  agentDir?: string;
  workspaceDir?: string;
  signal?: AbortSignal;
}): Promise<ResolvedProviderAuth>;
`,
  "provider-catalog-runtime.d.ts": `import type { OpenClawConfig } from "./core.js";

export type ResolvedPluginProvider = {
  id: string;
  label?: string;
  aliases?: string[];
  [key: string]: unknown;
};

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
import type { OpenClawConfig, PluginLogger } from "./core.js";

export type RealtimeVoiceRole = "user" | "assistant";
export type RealtimeVoiceCloseReason = "completed" | "error";
export type RealtimeVoiceCloseDisposition = "abort" | "detach";
export type RealtimeVoiceAudioClearReason = "barge-in";
export type RealtimeVoiceProviderConfig = Record<string, unknown>;

export type RealtimeVoiceAudioFormat =
  | { encoding: "g711_ulaw"; sampleRateHz: 8000; channels: 1 }
  | { encoding: "pcm16"; sampleRateHz: 24000; channels: 1 };

export declare const REALTIME_VOICE_AUDIO_FORMAT_G711_ULAW_8KHZ: RealtimeVoiceAudioFormat;
export declare const REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ: RealtimeVoiceAudioFormat;

export type RealtimeVoiceAudioOutputPort = {
  port: MessagePort;
  state: SharedArrayBuffer;
};

export type RealtimeVoiceTool = {
  type: "function";
  name: string;
  description: string;
  parameters: {
    type: "object";
    properties: Record<string, unknown>;
    required?: string[];
  };
};

export type RealtimeVoiceToolCallEvent = {
  itemId: string;
  callId: string;
  name: string;
  args: unknown;
};

export type RealtimeVoiceToolResultOptions = {
  suppressResponse?: boolean;
  willContinue?: boolean;
};

export type RealtimeVoiceCloseOptions = {
  disposition?: RealtimeVoiceCloseDisposition;
};

export type RealtimeVoiceBargeInOptions = {
  audioPlaybackActive?: boolean;
  force?: boolean;
};

export type RealtimeVoiceBridgeEvent = {
  direction: "client" | "server";
  type: string;
  detail?: string;
  itemId?: string;
  responseId?: string;
};

export type RealtimeVoiceResponseError = {
  code?: string;
  message?: string;
  type?: string;
};

export type RealtimeVoiceResponseOutcome =
  | { responseId?: string; status: "completed" }
  | { responseId?: string; status: "cancelled"; reason?: string }
  | {
      responseId?: string;
      status: "failed" | "incomplete";
      reason?: string;
      error?: RealtimeVoiceResponseError;
      message: string;
    };

export type RealtimeVoiceAudioChunkMetadata = {
  itemId: string;
};

export type RealtimeVoicePlaybackItem = {
  itemId: string;
  audioEndMs: number;
};

export type RealtimeVoiceAgentConsultRunner = (params: {
  prompt: string;
  signal?: AbortSignal;
}) => Promise<{ text: string }>;

export type RealtimeVoiceGatewayRelayConnection = {
  url: string;
  headers: Record<string, string>;
  maxPayloadBytes?: number;
};

export type RealtimeVoiceGatewayRelayTransport = (request: {
  providerId: string;
  agentId: string;
  model: string;
  url: string;
  signal: AbortSignal;
}) => RealtimeVoiceGatewayRelayConnection | Promise<RealtimeVoiceGatewayRelayConnection>;

export type RealtimeVoiceBridgeCallbacks = {
  onAudio: (audio: Buffer, metadata?: RealtimeVoiceAudioChunkMetadata) => void;
  getPlaybackState?: () => readonly RealtimeVoicePlaybackItem[];
  onClearAudio: (reason?: RealtimeVoiceAudioClearReason) => void;
  onMark?: (markName: string, acknowledge?: () => void) => void;
  onTranscript?: (
    role: RealtimeVoiceRole,
    text: string,
    isFinal: boolean,
    metadata?: { textMode: "snapshot" },
  ) => void;
  handleDelegationInput?: (
    text: string,
    respond: (message: string) => void,
  ) => "control" | "consult";
  onEvent?: (event: RealtimeVoiceBridgeEvent) => void;
  onResponseDone?: (outcome: RealtimeVoiceResponseOutcome) => void;
  onToolCall?: (event: RealtimeVoiceToolCallEvent) => void;
  onReady?: () => void;
  onError?: (error: Error) => void;
  onClose?: (reason: RealtimeVoiceCloseReason) => void;
};

export type RealtimeVoiceBridgeCreateRequest = RealtimeVoiceBridgeCallbacks & {
  cfg?: OpenClawConfig;
  agentId?: string;
  providerConfig: RealtimeVoiceProviderConfig;
  audioFormat?: RealtimeVoiceAudioFormat;
  instructions?: string;
  language?: string;
  autoRespondToAudio?: boolean;
  interruptResponseOnInputAudio?: boolean;
  tools?: RealtimeVoiceTool[];
  runAgentConsult?: RealtimeVoiceAgentConsultRunner;
  gatewayRelayTransport?: RealtimeVoiceGatewayRelayTransport;
};

export type RealtimeVoiceBridge = {
  setAudioOutputPort?(output: RealtimeVoiceAudioOutputPort): void;
  outputAudioMode?: "response" | "continuous";
  announcesResponseStart?: boolean;
  pacesInputAudio?: boolean;
  supportsToolResultContinuation?: boolean;
  supportsToolResultSuppression?: boolean;
  handlesInputAudioBargeIn?: boolean;
  connect(): Promise<void>;
  sendAudio(audio: Buffer): void;
  setMediaTimestamp(ts: number): void;
  sendUserMessage?(
    text: string,
    options?: { toolChoice?: { type: "function"; name: string } },
  ): void;
  triggerGreeting?(instructions?: string): void;
  handleBargeIn?(options?: RealtimeVoiceBargeInOptions): void;
  submitToolResult(
    callId: string,
    result: unknown,
    options?: RealtimeVoiceToolResultOptions,
  ): void | Promise<void>;
  acknowledgeMark(markName?: string): void;
  close(options?: RealtimeVoiceCloseOptions): void | Promise<void>;
  isConnected(): boolean;
};

export type RealtimeVoiceProviderCapabilities = {
  transports: string[];
  inputAudioFormats: RealtimeVoiceAudioFormat[];
  outputAudioFormats: RealtimeVoiceAudioFormat[];
  supportsBrowserSession?: boolean;
  supportsBargeIn?: boolean;
  handlesInputAudioBargeIn?: boolean;
  handlesAgentConsult?: boolean;
  supportsToolCalls?: boolean;
  supportsActivationNameGating?: boolean;
  supportsVideoFrames?: boolean;
  supportsSessionResumption?: boolean;
};

export type RealtimeVoiceProviderPlugin = {
  id: string;
  label: string;
  defaultModel?: string;
  models?: string[];
  voices?: string[];
  capabilities: RealtimeVoiceProviderCapabilities;
  resolveConfig: (ctx: {
    cfg: OpenClawConfig;
    rawConfig: RealtimeVoiceProviderConfig;
    agentId?: string;
  }) => RealtimeVoiceProviderConfig;
  isConfigured: (ctx: {
    cfg?: OpenClawConfig;
    agentId?: string;
    providerConfig: RealtimeVoiceProviderConfig;
  }) => boolean;
  createBridge: (request: RealtimeVoiceBridgeCreateRequest) => RealtimeVoiceBridge;
};

export type AudioEnergyStats = {
  peak: number;
  rms: number;
};

export type RealtimeVoiceAgentTalkbackResult = {
  text: string;
};

export type RealtimeVoiceAgentTalkbackQueue = {
  close(): void;
  enqueue(question: string, metadata?: unknown): void;
  isIdle(): boolean;
};

export type RealtimeVoiceAgentTalkbackQueueParams = {
  debounceMs: number;
  isStopped: () => boolean;
  logger: Pick<PluginLogger, "info" | "warn">;
  logPrefix: string;
  responseStyle: string;
  fallbackText: string;
  consult: (args: {
    question: string;
    metadata?: unknown;
    responseStyle: string;
    signal: AbortSignal;
  }) => Promise<RealtimeVoiceAgentTalkbackResult>;
  deliver: (text: string) => void;
};

export declare function getRealtimeVoiceProvider(
  providerId: string,
  cfg?: OpenClawConfig,
): RealtimeVoiceProviderPlugin | undefined;

export declare function readPcm16AudioStats(audio: Buffer): AudioEnergyStats;

export declare function createSpeechThresholdGate(options: {
  cooldownMs?: number;
  peakThreshold?: number;
  rmsThreshold?: number;
  silenceFrames?: number;
  speechFrames?: number;
}): {
  accept(
    stats: AudioEnergyStats,
    acceptOptions?: { nowMs?: number; onTrigger?: () => boolean },
  ): boolean;
};

export declare function createRealtimeVoiceAgentTalkbackQueue(
  params: RealtimeVoiceAgentTalkbackQueueParams,
): RealtimeVoiceAgentTalkbackQueue;
`,
  "realtime-voice-provider.d.ts": `import type {
  RealtimeVoiceBridge,
  RealtimeVoiceBridgeCreateRequest,
  RealtimeVoiceCloseOptions,
} from "./realtime-voice.js";

export type LazyRealtimeVoiceBridgeLifecycle = {
  readonly bridge: RealtimeVoiceBridge | undefined;
  isActive(): boolean;
  connect(): Promise<void>;
  close(options?: RealtimeVoiceCloseOptions): void | Promise<void>;
};

export declare function createLazyRealtimeVoiceBridgeLifecycle(params: {
  label: string;
  request: RealtimeVoiceBridgeCreateRequest;
  load: (request: RealtimeVoiceBridgeCreateRequest) => Promise<RealtimeVoiceBridge>;
  clearPending: () => void;
  onProviderReady?: (bridge: RealtimeVoiceBridge | undefined) => void;
  onConnected?: (bridge: RealtimeVoiceBridge, isCurrent: () => boolean) => void | Promise<void>;
}): LazyRealtimeVoiceBridgeLifecycle;

export declare function createStreamingPcmResampler(
  inputSampleRate: number,
  outputSampleRate: number,
): {
  process(chunk: Buffer): Buffer;
  flush(): Buffer;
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
  | "unknown"
  | (string & {});

export type WrapExternalContentOptions = {
  source: ExternalContentSource;
  sender?: string;
  subject?: string;
  taskName?: string;
  includeWarning?: boolean;
};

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
export declare function textResult(text: string, details?: unknown): AgentToolResult;
export declare function jsonResult(payload: unknown): AgentToolResult;
`,
});

const CONTRACT_CHECK_TS = `import type * as SrcAgentRuntime from "openclaw/plugin-sdk/agent-runtime";
import type * as SrcAgentScopeRuntime from "openclaw/plugin-sdk/agent-scope-runtime";
import type * as SrcCore from "openclaw/plugin-sdk/core";
import type * as SrcHealth from "openclaw/plugin-sdk/health";
import type * as SrcNativeHookRelay from "openclaw/plugin-sdk/native-hook-relay-runtime";
import type * as SrcPluginEntry from "openclaw/plugin-sdk/plugin-entry";
import type * as SrcProviderAuth from "openclaw/plugin-sdk/provider-auth";
import type * as SrcProviderAuthRuntime from "openclaw/plugin-sdk/provider-auth-runtime";
import type * as SrcProviderCatalogRuntime from "openclaw/plugin-sdk/provider-catalog-runtime";
import type * as SrcRealtimeVoice from "openclaw/plugin-sdk/realtime-voice";
import type * as SrcRealtimeVoiceProvider from "openclaw/plugin-sdk/realtime-voice-provider";
import type * as SrcSecurityRuntime from "openclaw/plugin-sdk/security-runtime";
import type * as SrcToolResults from "openclaw/plugin-sdk/tool-results";

import type * as EmitAgentRuntime from "__EMIT__/plugin-sdk/agent-runtime.js";
import type * as EmitAgentScopeRuntime from "__EMIT__/plugin-sdk/agent-scope-runtime.js";
import type * as EmitCore from "__EMIT__/plugin-sdk/core.js";
import type * as EmitHealth from "__EMIT__/plugin-sdk/health.js";
import type * as EmitNativeHookRelay from "__EMIT__/plugin-sdk/native-hook-relay-runtime.js";
import type * as EmitPluginEntry from "__EMIT__/plugin-sdk/plugin-entry.js";
import type * as EmitProviderAuth from "__EMIT__/plugin-sdk/provider-auth.js";
import type * as EmitProviderAuthRuntime from "__EMIT__/plugin-sdk/provider-auth-runtime.js";
import type * as EmitProviderCatalogRuntime from "__EMIT__/plugin-sdk/provider-catalog-runtime.js";
import type * as EmitRealtimeVoice from "__EMIT__/plugin-sdk/realtime-voice.js";
import type * as EmitRealtimeVoiceProvider from "__EMIT__/plugin-sdk/realtime-voice-provider.js";
import type * as EmitSecurityRuntime from "__EMIT__/plugin-sdk/security-runtime.js";
import type * as EmitToolResults from "__EMIT__/plugin-sdk/tool-results.js";

type AssertAssignable<From, To> = [From] extends [To] ? true : false;
type AssertTrue<T extends true> = T;

type _ListAgentIds = AssertTrue<AssertAssignable<typeof SrcAgentRuntime.listAgentIds, typeof EmitAgentRuntime.listAgentIds>>;
type _ResolveAgentDir = AssertTrue<AssertAssignable<typeof SrcAgentRuntime.resolveAgentDir, typeof EmitAgentRuntime.resolveAgentDir>>;
type _ScopeListAgentIds = AssertTrue<AssertAssignable<typeof SrcAgentScopeRuntime.listAgentIds, typeof EmitAgentScopeRuntime.listAgentIds>>;
type _ScopeResolveAgentDir = AssertTrue<AssertAssignable<typeof SrcAgentScopeRuntime.resolveAgentDir, typeof EmitAgentScopeRuntime.resolveAgentDir>>;
type _ScopeResolveDefaultAgentId = AssertTrue<AssertAssignable<typeof SrcAgentScopeRuntime.resolveDefaultAgentId, typeof EmitAgentScopeRuntime.resolveDefaultAgentId>>;
type _PluginEntryCatalogCtx = AssertTrue<AssertAssignable<SrcPluginEntry.ProviderCatalogContext, EmitPluginEntry.ProviderCatalogContext>>;
declare const srcEntryPluginApi: SrcPluginEntry.OpenClawPluginApi;
srcEntryPluginApi.on("message_sent", (event) => {
  const flag: EmitCore.PluginHookMessageSentEvent["isFinalReply"] = event.isFinalReply;
  void flag;
});
type _PluginEntryDefine = AssertTrue<AssertAssignable<typeof SrcPluginEntry.definePluginEntry, (...args: never[]) => unknown>>;
type _WrapWeb = AssertTrue<AssertAssignable<typeof SrcSecurityRuntime.wrapWebContent, typeof EmitSecurityRuntime.wrapWebContent>>;
type _TextResult = AssertTrue<AssertAssignable<ReturnType<typeof SrcToolResults.textResult>, ReturnType<typeof EmitToolResults.textResult>>>;
type _JsonResult = AssertTrue<AssertAssignable<ReturnType<typeof SrcToolResults.jsonResult>, ReturnType<typeof EmitToolResults.jsonResult>>>;
type _RelayTransport = AssertTrue<AssertAssignable<EmitRealtimeVoice.RealtimeVoiceGatewayRelayTransport, SrcRealtimeVoice.RealtimeVoiceGatewayRelayTransport>>;
type _AudioFormat = AssertTrue<AssertAssignable<typeof SrcRealtimeVoice.REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ, typeof EmitRealtimeVoice.REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ>>;
type _AudioStats = AssertTrue<AssertAssignable<ReturnType<typeof SrcRealtimeVoice.readPcm16AudioStats>, ReturnType<typeof EmitRealtimeVoice.readPcm16AudioStats>>>;
type _SpeechGate = AssertTrue<AssertAssignable<typeof SrcRealtimeVoice.createSpeechThresholdGate, typeof EmitRealtimeVoice.createSpeechThresholdGate>>;
type _TalkbackQueue = AssertTrue<AssertAssignable<Parameters<typeof EmitRealtimeVoice.createRealtimeVoiceAgentTalkbackQueue>[0], Parameters<typeof SrcRealtimeVoice.createRealtimeVoiceAgentTalkbackQueue>[0]>>;
type _TalkbackReturn = AssertTrue<AssertAssignable<ReturnType<typeof SrcRealtimeVoice.createRealtimeVoiceAgentTalkbackQueue>, ReturnType<typeof EmitRealtimeVoice.createRealtimeVoiceAgentTalkbackQueue>>>;
type _Resampler = AssertTrue<AssertAssignable<typeof SrcRealtimeVoiceProvider.createStreamingPcmResampler, typeof EmitRealtimeVoiceProvider.createStreamingPcmResampler>>;
type _VoiceClose = AssertTrue<AssertAssignable<EmitRealtimeVoice.RealtimeVoiceCloseOptions, SrcRealtimeVoice.RealtimeVoiceCloseOptions>>;
type _VoiceBridgeReq = AssertTrue<AssertAssignable<SrcRealtimeVoice.RealtimeVoiceBridgeCreateRequest, EmitRealtimeVoice.RealtimeVoiceBridgeCreateRequest>>;
type _HealthSnapshot = AssertTrue<AssertAssignable<Awaited<ReturnType<typeof SrcHealth.readConfigFileSnapshot>>, EmitHealth.ConfigFileSnapshot>>;
type _HealthCall = AssertTrue<AssertAssignable<Parameters<typeof EmitHealth.readConfigFileSnapshot>, Parameters<typeof SrcHealth.readConfigFileSnapshot>>>;
declare const srcPluginApi: SrcCore.OpenClawPluginApi;
srcPluginApi.on("message_sent", (event) => {
  const flag: EmitCore.PluginHookMessageSentEvent["isFinalReply"] = event.isFinalReply;
  void flag;
});
type _UnifiedCatalog = AssertTrue<AssertAssignable<EmitCore.UnifiedModelCatalogEntry, SrcCore.UnifiedModelCatalogEntry>>;
type _CatalogCtx = AssertTrue<AssertAssignable<SrcCore.ProviderCatalogContext, EmitCore.ProviderCatalogContext>>;
type _ProviderAuthLock = AssertTrue<AssertAssignable<Parameters<typeof EmitProviderAuth.updateAuthProfileStoreWithLock>[0]["agentDir"], Parameters<typeof SrcProviderAuth.updateAuthProfileStoreWithLock>[0]["agentDir"]>>;
type _ProviderAuthRuntime = AssertTrue<AssertAssignable<Parameters<typeof EmitProviderAuthRuntime.resolveApiKeyForProvider>[0]["provider"], Parameters<typeof SrcProviderAuthRuntime.resolveApiKeyForProvider>[0]["provider"]>>;
type _ProviderCatalog = AssertTrue<AssertAssignable<ReturnType<typeof SrcProviderCatalogRuntime.resolvePluginProviders>, ReturnType<typeof EmitProviderCatalogRuntime.resolvePluginProviders>>>;
type _NativeHookRelay = AssertTrue<AssertAssignable<keyof typeof SrcNativeHookRelay, string>>;

export type VerificationTokens = [
  _ListAgentIds,
  _ResolveAgentDir,
  _ScopeListAgentIds,
  _ScopeResolveAgentDir,
  _ScopeResolveDefaultAgentId,
  _PluginEntryCatalogCtx,
  _PluginEntryDefine,
  _WrapWeb,
  _TextResult,
  _JsonResult,
  _RelayTransport,
  _AudioFormat,
  _AudioStats,
  _SpeechGate,
  _TalkbackQueue,
  _TalkbackReturn,
  _Resampler,
  _VoiceClose,
  _VoiceBridgeReq,
  _HealthSnapshot,
  _HealthCall,
  _UnifiedCatalog,
  _CatalogCtx,
  _ProviderAuthLock,
  _ProviderAuthRuntime,
  _ProviderCatalog,
  _NativeHookRelay,
  EmitCore.OpenClawPluginApi,
  EmitNativeHookRelay.NativeHookRelayCommandPlan,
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
  const stageDir = mkdtempSync(path.join(os.tmpdir(), "octogee-plugin-types-stage-"));
  const writtenFiles = ["index.d.ts", ...subpaths.map((subpath) => `${subpath}.d.ts`)];
  try {
    const sdkStageDir = path.join(stageDir, "plugin-sdk");
    mkdirSync(sdkStageDir, { recursive: true });

    const fileDigests = {};
    for (const filename of writtenFiles) {
      const content = DECLARATION_FILES[filename];
      if (!content) {
        throw new Error(`Missing declaration template for plugin-sdk/${filename}`);
      }
      writeFileSync(path.join(sdkStageDir, filename), content);
      fileDigests[`plugin-sdk/${filename}`] = sha256Hex(content);
    }

    const pkgManifest = buildPluginTypesManifest({
      openclawVersion,
      sourceSha: resolvedSha,
      subpaths,
    });
    const pkgJson = `${JSON.stringify(pkgManifest, null, 2)}\n`;
    writeFileSync(path.join(stageDir, "package.json"), pkgJson);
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
      path.join(stageDir, "provenance.json"),
      `${JSON.stringify(provenance, null, 2)}\n`,
    );

    if (verifySource) {
      verifyPluginTypesAgainstCheckout(resolvedCheckout, stageDir);
    }

    rmSync(resolvedOutDir, { recursive: true, force: true });
    mkdirSync(path.dirname(resolvedOutDir), { recursive: true });
    cpSync(stageDir, resolvedOutDir, { recursive: true });
  } finally {
    rmSync(stageDir, { recursive: true, force: true });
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
