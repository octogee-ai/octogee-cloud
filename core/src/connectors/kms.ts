import { createCloudKmsEncryptor, type KmsClient } from "../cloud-kms-encryptor.js";
import { createRootKeyEncryptor, type DecryptedSecret, type Encryptor } from "../encryptor.js";

export type { KmsClient } from "../cloud-kms-encryptor.js";
export type { DecryptedSecret } from "../encryptor.js";

let _kmsClient: KmsClient | null = null;

export function _setKmsClientForTesting(client: KmsClient | null): void {
  _kmsClient = client;
}

async function getKmsClient(): Promise<KmsClient> {
  if (_kmsClient === null) {
    const { KeyManagementServiceClient } = await import("@google-cloud/kms");
    _kmsClient ??= new KeyManagementServiceClient() as unknown as KmsClient;
  }
  return _kmsClient;
}

function credentialEncryptor(): Encryptor {
  const name = process.env.OCTOGEE_KMS_KEY_NAME;
  return name
    ? createCloudKmsEncryptor(name, getKmsClient)
    : createRootKeyEncryptor(process.env.ENCRYPTION_ROOT_KEY, process.env.ENCRYPTION_ROOT_KEY_PREVIOUS);
}

export async function encryptSecret(plaintext: string, context?: string): Promise<string> {
  return credentialEncryptor().encrypt(plaintext, context);
}

export async function decryptSecret(ciphertext: string, context?: string): Promise<string> {
  return credentialEncryptor().decrypt(ciphertext, context);
}

export async function openSecret(ciphertext: string, context?: string): Promise<DecryptedSecret> {
  return credentialEncryptor().open(ciphertext, context);
}
