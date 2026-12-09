import type {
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
