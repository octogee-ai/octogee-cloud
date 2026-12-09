import { type KeyObject } from "node:crypto";
export declare const OPERATOR_KEY_ISSUER = "octogee-operator-key";
export interface VerifyOperatorTokenOptions {
    readonly audience?: string;
    readonly env?: Readonly<Record<string, string | undefined>>;
    readonly allowUnboundAudience?: boolean;
}
export declare function operatorTokenAudienceFromEnvironment(env?: Readonly<Record<string, string | undefined>>): string | undefined;
export declare function signOperatorToken(options: {
    readonly privateKey: string;
    readonly subject: string;
    readonly audience?: string;
    readonly now?: () => number;
    readonly lifetimeSeconds?: number;
}): string;
export declare function operatorPublicKey(pem: string): KeyObject;
export declare function verifyOperatorToken(token: string, key: KeyObject, now: number, options?: VerifyOperatorTokenOptions): string;
