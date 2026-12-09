import type { MessagePort } from "node:worker_threads";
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
  headers?: Record<string, string>;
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

export declare function createSpeechThresholdGate(options?: {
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
