import { describe, expect, it } from "vitest";
import { createRootKeyEncryptor, secretEncryptionContext } from "./encryptor.js";

const key = Buffer.alloc(32, 1).toString("base64");
const otherKey = Buffer.alloc(32, 2).toString("base64");

describe("root key encryption", () => {
  it("round trips UTF-8 data and generates independent ciphertexts", async () => {
    const encryptor = createRootKeyEncryptor(key);
    const plaintext = "long-lived credential 🔑";
    const first = await encryptor.encrypt(plaintext);
    const second = await encryptor.encrypt(plaintext);

    expect(first).not.toBe(second);
    expect(first).not.toContain(plaintext);
    await expect(createRootKeyEncryptor(key).decrypt(first)).resolves.toBe(plaintext);
    await expect(encryptor.decrypt(second)).resolves.toBe(plaintext);
  });

  it("rejects ciphertext modified after encryption and ciphertext from another key", async () => {
    const encryptor = createRootKeyEncryptor(key);
    const original = await encryptor.encrypt("secret");
    const separator = original.lastIndexOf(":");
    const payload = Buffer.from(original.slice(separator + 1), "base64");
    payload[payload.length - 1] ^= 1;
    const tampered = original.slice(0, separator + 1) + payload.toString("base64");

    await expect(encryptor.decrypt(tampered)).rejects.toThrow();
    await expect(createRootKeyEncryptor(otherKey).decrypt(original)).rejects.toThrow();
  });

  it.each([undefined, "", "invalid", Buffer.alloc(31).toString("base64")])(
    "requires a base64-encoded 32-byte root key",
    (input) => expect(() => createRootKeyEncryptor(input)).toThrow("ENCRYPTION_ROOT_KEY"),
  );

  it("rejects malformed or unsupported ciphertext", async () => {
    const encryptor = createRootKeyEncryptor(key);
    await expect(encryptor.encrypt("")).rejects.toThrow(/non-empty/);
    await expect(encryptor.decrypt("aes256gcm:v1:AA==")).rejects.toThrow(/invalid/);
    await expect(encryptor.decrypt("aes256gcm:v9:AA==")).rejects.toThrow(/unsupported/);
  });

  it("binds contextual ciphertext to its context", async () => {
    const encryptor = createRootKeyEncryptor(key);
    const context = secretEncryptionContext("user_secrets", "u1", "mattermost");
    const ciphertext = await encryptor.encrypt("pat", context);

    expect(context).toBe("user_secrets:u1:mattermost");
    expect(ciphertext.startsWith("aes256gcm:v2:")).toBe(true);
    await expect(encryptor.decrypt(ciphertext, context)).resolves.toBe("pat");
    await expect(encryptor.open(ciphertext, context)).resolves.toEqual({ plaintext: "pat", stale: false });
    await expect(encryptor.decrypt(ciphertext, "user_secrets:u2:mattermost")).rejects.toThrow();
    await expect(encryptor.decrypt(ciphertext)).rejects.toThrow(/context/);
  });

  it("reads static-AAD ciphertext under a context and reports it stale", async () => {
    const encryptor = createRootKeyEncryptor(key);
    const legacy = await encryptor.encrypt("pat");

    expect(legacy.startsWith("aes256gcm:v1:")).toBe(true);
    await expect(encryptor.decrypt(legacy, "user_secrets:u1:mattermost")).resolves.toBe("pat");
    await expect(encryptor.open(legacy, "user_secrets:u1:mattermost")).resolves.toEqual({ plaintext: "pat", stale: true });
    await expect(encryptor.open(legacy)).resolves.toEqual({ plaintext: "pat", stale: false });
  });

  it("decrypts with the previous root key, reports it stale, and encrypts with the current key", async () => {
    const context = "user_secrets:u1:mattermost";
    const old = createRootKeyEncryptor(otherKey);
    const rotated = createRootKeyEncryptor(key, otherKey);
    const oldContextual = await old.encrypt("pat", context);
    const oldLegacy = await old.encrypt("pat");

    await expect(rotated.open(oldContextual, context)).resolves.toEqual({ plaintext: "pat", stale: true });
    await expect(rotated.open(oldLegacy)).resolves.toEqual({ plaintext: "pat", stale: true });
    const fresh = await rotated.encrypt("pat", context);
    await expect(createRootKeyEncryptor(key).decrypt(fresh, context)).resolves.toBe("pat");
    await expect(old.decrypt(fresh, context)).rejects.toThrow();
    await expect(createRootKeyEncryptor(key).decrypt(oldContextual, context)).rejects.toThrow();
  });

  it("requires a valid previous root key when one is given", () => {
    expect(() => createRootKeyEncryptor(key, "invalid")).toThrow("ENCRYPTION_ROOT_KEY_PREVIOUS");
    expect(() => createRootKeyEncryptor(key, "")).not.toThrow();
  });

  it("rejects an empty context", async () => {
    const encryptor = createRootKeyEncryptor(key);
    await expect(encryptor.encrypt("pat", "")).rejects.toThrow(/context/);
  });
});
