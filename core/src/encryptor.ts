import { createCipheriv, createDecipheriv, randomBytes } from "node:crypto";

export interface DecryptedSecret {
  readonly plaintext: string;
  readonly stale: boolean;
}

export interface Encryptor {
  encrypt(plaintext: string, context?: string): Promise<string>;
  decrypt(ciphertext: string, context?: string): Promise<string>;
  open(ciphertext: string, context?: string): Promise<DecryptedSecret>;
}

const ALGORITHM = "aes-256-gcm";
const LEGACY_ENVELOPE = "aes256gcm:v1:";
const CONTEXTUAL_ENVELOPE = "aes256gcm:v2:";
const IV_BYTES = 12;
const TAG_BYTES = 16;

export function secretEncryptionContext(table: string, uid: string, secretId: string): string {
  if (!table || !uid || !secretId) {
    throw new Error("secretEncryptionContext requires non-empty table, uid, and secretId");
  }
  return `${table}:${uid}:${secretId}`;
}

function parseRootKey(encodedKey: string | undefined, envName: string): Buffer {
  const key = Buffer.from(encodedKey ?? "", "base64");
  if (key.length !== 32 || key.toString("base64") !== encodedKey) {
    throw new Error(`${envName} must be a base64-encoded 32-byte key`);
  }
  return key;
}

function parsePayload(ciphertext: string, envelope: string): Buffer {
  const encoded = ciphertext.slice(envelope.length);
  const payload = Buffer.from(encoded, "base64");
  const dataOffset = IV_BYTES + TAG_BYTES;
  if (payload.length <= dataOffset || payload.toString("base64") !== encoded) {
    throw new Error("invalid encrypted credential");
  }
  return payload;
}

function decryptWithKey(key: Buffer, payload: Buffer, aad: Buffer): string {
  const dataOffset = IV_BYTES + TAG_BYTES;
  const decipher = createDecipheriv(ALGORITHM, key, payload.subarray(0, IV_BYTES), {
    authTagLength: TAG_BYTES,
  });
  decipher.setAAD(aad);
  decipher.setAuthTag(payload.subarray(IV_BYTES, dataOffset));
  return Buffer.concat([decipher.update(payload.subarray(dataOffset)), decipher.final()]).toString("utf8");
}

function assertValidContext(context: string | undefined, operation: string): void {
  if (context !== undefined && (typeof context !== "string" || context.length === 0)) {
    throw new Error(`${operation} requires non-empty context string`);
  }
}

export function createRootKeyEncryptor(
  encodedKey: string | undefined,
  previousEncodedKey?: string,
): Encryptor {
  const key = parseRootKey(encodedKey, "ENCRYPTION_ROOT_KEY");
  const parsedPrevious =
    previousEncodedKey !== undefined && previousEncodedKey !== ""
      ? parseRootKey(previousEncodedKey, "ENCRYPTION_ROOT_KEY_PREVIOUS")
      : null;
  const previousKey = parsedPrevious !== null && Buffer.compare(parsedPrevious, key) !== 0 ? parsedPrevious : null;

  async function open(ciphertext: string, context?: string): Promise<DecryptedSecret> {
    assertValidContext(context, "decryptSecret");
    if (typeof ciphertext !== "string") {
      throw new Error("unsupported encrypted credential format");
    }

    let payload: Buffer;
    let aad: Buffer;
    let staleOnCurrentKey: boolean;

    if (ciphertext.startsWith(CONTEXTUAL_ENVELOPE)) {
      if (context === undefined) {
        throw new Error("decryptSecret requires non-empty context string");
      }
      payload = parsePayload(ciphertext, CONTEXTUAL_ENVELOPE);
      aad = Buffer.from(CONTEXTUAL_ENVELOPE + context, "utf8");
      staleOnCurrentKey = false;
    } else if (ciphertext.startsWith(LEGACY_ENVELOPE)) {
      payload = parsePayload(ciphertext, LEGACY_ENVELOPE);
      aad = Buffer.from(LEGACY_ENVELOPE, "utf8");
      staleOnCurrentKey = context !== undefined;
    } else {
      throw new Error("unsupported encrypted credential format");
    }

    try {
      return { plaintext: decryptWithKey(key, payload, aad), stale: staleOnCurrentKey };
    } catch (error) {
      if (previousKey === null) throw error;
      try {
        return { plaintext: decryptWithKey(previousKey, payload, aad), stale: true };
      } catch {
        throw error;
      }
    }
  }

  return {
    async encrypt(plaintext, context) {
      if (typeof plaintext !== "string" || plaintext.length === 0) {
        throw new Error("encryptSecret requires non-empty plaintext string");
      }
      assertValidContext(context, "encryptSecret");
      const envelope = context === undefined ? LEGACY_ENVELOPE : CONTEXTUAL_ENVELOPE;
      const aad = Buffer.from(context === undefined ? LEGACY_ENVELOPE : CONTEXTUAL_ENVELOPE + context, "utf8");
      const iv = randomBytes(IV_BYTES);
      const cipher = createCipheriv(ALGORITHM, key, iv, { authTagLength: TAG_BYTES });
      cipher.setAAD(aad);
      const ciphertext = Buffer.concat([cipher.update(plaintext, "utf8"), cipher.final()]);
      const payload = Buffer.concat([iv, cipher.getAuthTag(), ciphertext]).toString("base64");
      return envelope + payload;
    },
    open,
    async decrypt(ciphertext, context) {
      return (await open(ciphertext, context)).plaintext;
    },
  };
}
