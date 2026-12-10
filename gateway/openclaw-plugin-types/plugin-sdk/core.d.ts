import type { RealtimeVoiceProviderPlugin } from "./realtime-voice.js";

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
