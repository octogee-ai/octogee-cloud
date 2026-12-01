import type { SizingKeyReader } from "./sizing-key.js";
export declare function productPolicyCallbackFromEnvironment(env: NodeJS.ProcessEnv, options: {
    urlVariable: string;
    description: string;
    timeoutMs: number;
}): ((body: object) => Promise<unknown>) | undefined;
export declare function productSizingKeysFromEnvironment(env: NodeJS.ProcessEnv): SizingKeyReader | undefined;
