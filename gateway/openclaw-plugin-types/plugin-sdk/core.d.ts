export type OpenClawConfig = Record<string, unknown>;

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
