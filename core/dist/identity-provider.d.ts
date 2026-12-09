export interface VerifiedIdentity {
    readonly ownerId: string;
    readonly email: string | null;
    readonly operator: boolean;
    readonly operatorOnly?: boolean;
}
export interface IdentityProvider {
    readonly issuers: readonly string[];
    verifyBearer(token: string): Promise<VerifiedIdentity>;
}
export declare function combineIdentityProviders(providers: readonly IdentityProvider[]): IdentityProvider;
export type VerifyGoogleIdToken = (idToken: string, audience: string) => Promise<Record<string, unknown> | undefined>;
export declare function createGoogleIdentityProvider(options: {
    readonly audience: string;
    readonly operatorEmails: readonly string[];
    readonly verify?: VerifyGoogleIdToken;
}): IdentityProvider;
export declare function createOperatorKeyIdentityProvider(options: {
    readonly publicKey: string;
    readonly audience?: string;
    readonly env?: Readonly<Record<string, string | undefined>>;
    readonly allowUnboundAudience?: boolean;
    readonly now?: () => number;
}): IdentityProvider;
export declare function operatorKeyIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null;
export declare function googleIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null;
export interface JwksOidcIdentityProviderOptions {
    readonly issuer: string;
    readonly audience: string;
    readonly jwksUri: string;
    readonly fetchImpl?: typeof fetch;
    readonly now?: () => number;
    readonly clockSkewSeconds?: number;
    readonly defaultCacheTtlSeconds?: number;
    readonly forcedRefreshCooldownMs?: number;
}
export declare class JwksUnavailableError extends Error {
    constructor(message: string, options?: ErrorOptions);
}
export declare function createJwksOidcIdentityProvider(options: JwksOidcIdentityProviderOptions): IdentityProvider;
export declare function oidcIdentityFromEnvironment(env: Record<string, string | undefined>): IdentityProvider | null;
