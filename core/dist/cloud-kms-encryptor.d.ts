import type { Encryptor } from "./encryptor.js";
type KmsBytes = Buffer | string | Uint8Array;
export interface KmsClient {
    encrypt(req: {
        name: string;
        plaintext: Buffer;
        additionalAuthenticatedData?: Buffer;
    }): Promise<[{
        ciphertext?: KmsBytes | null;
    }, ...unknown[]]>;
    decrypt(req: {
        name: string;
        ciphertext: Buffer;
        additionalAuthenticatedData?: Buffer;
    }): Promise<[{
        plaintext?: KmsBytes | null;
    }, ...unknown[]]>;
}
type KmsClientSource<T> = T | Promise<T>;
export declare function createCloudKmsDecryptor(name: string, getClient: () => KmsClientSource<Pick<KmsClient, "decrypt">>): Encryptor["decrypt"];
export declare function createCloudKmsEncryptor(name: string, getClient: () => KmsClientSource<KmsClient>): Encryptor;
export {};
