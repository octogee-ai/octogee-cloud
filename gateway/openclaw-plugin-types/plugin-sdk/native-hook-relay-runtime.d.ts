export interface NativeHookRelayCommandPlan {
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
