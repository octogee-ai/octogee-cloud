import { createCloudKmsEncryptor } from "../cloud-kms-encryptor.js";
import { createRootKeyEncryptor } from "../encryptor.js";
let _kmsClient = null;
export function _setKmsClientForTesting(client) {
    _kmsClient = client;
}
async function getKmsClient() {
    if (_kmsClient === null) {
        const { KeyManagementServiceClient } = await import("@google-cloud/kms");
        _kmsClient ??= new KeyManagementServiceClient();
    }
    return _kmsClient;
}
function credentialEncryptor() {
    const name = process.env.OCTOGEE_KMS_KEY_NAME;
    return name
        ? createCloudKmsEncryptor(name, getKmsClient)
        : createRootKeyEncryptor(process.env.ENCRYPTION_ROOT_KEY, process.env.ENCRYPTION_ROOT_KEY_PREVIOUS);
}
export async function encryptSecret(plaintext, context) {
    return credentialEncryptor().encrypt(plaintext, context);
}
export async function decryptSecret(ciphertext, context) {
    return credentialEncryptor().decrypt(ciphertext, context);
}
export async function openSecret(ciphertext, context) {
    return credentialEncryptor().open(ciphertext, context);
}
