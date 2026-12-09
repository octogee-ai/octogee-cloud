import type { MessagePort } from "node:worker_threads";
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
