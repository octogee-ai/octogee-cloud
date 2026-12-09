import { type KmsClient } from "../cloud-kms-encryptor.js";
import { type DecryptedSecret } from "../encryptor.js";
export type { KmsClient } from "../cloud-kms-encryptor.js";
export type { DecryptedSecret } from "../encryptor.js";
export declare function _setKmsClientForTesting(client: KmsClient | null): void;
export declare function encryptSecret(plaintext: string, context?: string): Promise<string>;
export declare function decryptSecret(ciphertext: string, context?: string): Promise<string>;
export declare function openSecret(ciphertext: string, context?: string): Promise<DecryptedSecret>;
