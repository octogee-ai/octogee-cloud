import type { DecryptedSecret, Encryptor } from "./encryptor.js";

type KmsBytes = Buffer | string | Uint8Array;

const KMS_AAD_ENVELOPE = "kmsaad:v1:";

export interface KmsClient {
  encrypt(req: {
    name: string;
    plaintext: Buffer;
    additionalAuthenticatedData?: Buffer;
  }): Promise<[{ ciphertext?: KmsBytes | null }, ...unknown[]]>;
  decrypt(req: {
    name: string;
    ciphertext: Buffer;
    additionalAuthenticatedData?: Buffer;
  }): Promise<[{ plaintext?: KmsBytes | null }, ...unknown[]]>;
}

type KmsClientSource<T> = T | Promise<T>;

function decodeKmsBytes(value: KmsBytes): Buffer {
  return typeof value === "string" ? Buffer.from(value, "base64") : Buffer.from(value);
}

function assertValidContext(context: string | undefined, operation: string): void {
  if (context !== undefined && (typeof context !== "string" || context.length === 0)) {
    throw new Error(`${operation} requires non-empty context string`);
  }
}

function createCloudKmsOpener(
  name: string,
  getClient: () => KmsClientSource<Pick<KmsClient, "decrypt">>,
): Encryptor["open"] {
  return async (ciphertext, context): Promise<DecryptedSecret> => {
    if (typeof ciphertext !== "string" || ciphertext.length === 0) {
      throw new Error("decryptSecret requires non-empty ciphertext string");
    }
    assertValidContext(context, "decryptSecret");

    if (ciphertext.startsWith(KMS_AAD_ENVELOPE)) {
      if (context === undefined) {
        throw new Error("decryptSecret requires non-empty context string");
      }
      const encoded = ciphertext.slice(KMS_AAD_ENVELOPE.length);
      if (encoded.length === 0) {
        throw new Error("decryptSecret requires non-empty ciphertext string");
      }
      const [response] = await (await getClient()).decrypt({
        name,
        ciphertext: Buffer.from(encoded, "base64"),
        additionalAuthenticatedData: Buffer.from(context, "utf8"),
      });
      if (response.plaintext == null) throw new Error("KMS decrypt returned no plaintext");
      return { plaintext: decodeKmsBytes(response.plaintext).toString("utf8"), stale: false };
    }

    const [response] = await (await getClient()).decrypt({
      name,
      ciphertext: Buffer.from(ciphertext, "base64"),
    });
    if (response.plaintext == null) throw new Error("KMS decrypt returned no plaintext");
    return { plaintext: decodeKmsBytes(response.plaintext).toString("utf8"), stale: context !== undefined };
  };
}

export function createCloudKmsDecryptor(
  name: string,
  getClient: () => KmsClientSource<Pick<KmsClient, "decrypt">>,
): Encryptor["decrypt"] {
  const open = createCloudKmsOpener(name, getClient);
  return async (ciphertext, context) => (await open(ciphertext, context)).plaintext;
}

export function createCloudKmsEncryptor(name: string, getClient: () => KmsClientSource<KmsClient>): Encryptor {
  const open = createCloudKmsOpener(name, getClient);
  return {
    async encrypt(plaintext, context) {
      if (typeof plaintext !== "string" || plaintext.length === 0) {
        throw new Error("encryptSecret requires non-empty plaintext string");
      }
      assertValidContext(context, "encryptSecret");
      const request =
        context === undefined
          ? { name, plaintext: Buffer.from(plaintext, "utf8") }
          : {
              name,
              plaintext: Buffer.from(plaintext, "utf8"),
              additionalAuthenticatedData: Buffer.from(context, "utf8"),
            };
      const [response] = await (await getClient()).encrypt(request);
      if (response.ciphertext == null) throw new Error("KMS encrypt returned no ciphertext");
      const encoded = decodeKmsBytes(response.ciphertext).toString("base64");
      return context === undefined ? encoded : KMS_AAD_ENVELOPE + encoded;
    },
    open,
    async decrypt(ciphertext, context) {
      return (await open(ciphertext, context)).plaintext;
    },
  };
}
