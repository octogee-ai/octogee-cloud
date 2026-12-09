import type {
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
