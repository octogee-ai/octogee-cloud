export interface DecryptedSecret {
    readonly plaintext: string;
    readonly stale: boolean;
}
export interface Encryptor {
    encrypt(plaintext: string, context?: string): Promise<string>;
    decrypt(ciphertext: string, context?: string): Promise<string>;
    open(ciphertext: string, context?: string): Promise<DecryptedSecret>;
}
export declare function secretEncryptionContext(table: string, uid: string, secretId: string): string;
export declare function createRootKeyEncryptor(encodedKey: string | undefined, previousEncodedKey?: string): Encryptor;
