import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ChatOutputs, UserProvisioning } from "@octogee/shared/types/provisioning-service";
import { createRootKeyEncryptor, secretEncryptionContext } from "../../../encryptor.js";
import { _setKmsClientForTesting } from "../../../connectors/kms.js";
import { ensureChatSecrets, ProvisioningChatSecretError } from "../../../provisioning-chat-secrets.js";
import type { PlatformStateStore, PlatformStateTransaction } from "../../store.js";
import { PLATFORM_STATE_MIGRATIONS } from "../migrations.js";
import { createPostgresSecretsRepository } from "../secrets.js";
import { TransactionPostgresSession, type PostgresSession } from "../session.js";
import type { Row } from "../sql.js";

const CURRENT_KEY = Buffer.alloc(32, 11).toString("base64");
const PREVIOUS_KEY = Buffer.alloc(32, 22).toString("base64");
const NOW = 1_762_500_000_000;

interface RecordedQuery {
  readonly kind: "read" | "write" | "execute";
  readonly text: string;
  readonly values: readonly unknown[];
}

interface FakeSecretsDb {
  readonly rows: Map<string, Row>;
  readonly queries: RecordedQuery[];
  readonly session: PostgresSession;
}

function keyOf(uid: string, secretId: string): string {
  return `${uid}\0${secretId}`;
}

function kindOf(secretId: string): string {
  if (secretId === "mattermost") return "builder-mattermost";
  if (secretId === "coachMattermost") return "coach-mattermost";
  if (secretId.startsWith("projectAgentMattermost-")) return "project-agent-mattermost";
  return "connector";
}

function createFakeSecretsDb(): FakeSecretsDb {
  const rows = new Map<string, Row>();
  const queries: RecordedQuery[] = [];
  let revision = 1;

  const session: PostgresSession = {
    context: {
      pool: {} as never,
      schema: '"platform"',
      retry: { baseDelayMs: 1, maxDelayMs: 1, budgetMs: 1 },
      logger: { warn: vi.fn(), error: vi.fn() },
    },
    transactional: false,

    async read(_operation, text, values = []) {
      queries.push({ kind: "read", text, values });
      if (text.includes("WHERE uid = $1::text AND secret_id = $2::text")) {
        const row = rows.get(keyOf(String(values[0]), String(values[1])));
        return row ? [{ ...row }] : [];
      }
      if (text.includes("WHERE uid = $1::text AND secret_kind = $2::text")) {
        return [...rows.values()]
          .filter((row) => row.uid === values[0] && row.secret_kind === values[1])
          .sort((a, b) => String(a.secret_id).localeCompare(String(b.secret_id)))
          .map((row) => ({ ...row }));
      }
      if (text.includes("WHERE uid = $1::text")) {
        return [...rows.values()]
          .filter((row) => row.uid === values[0])
          .sort((a, b) => String(a.secret_id).localeCompare(String(b.secret_id)))
          .map((row) => ({ ...row }));
      }
      throw new Error(`unexpected read query: ${text}`);
    },

    async write(_operation, _record, text, values = []) {
      queries.push({ kind: "write", text, values });
      const insertMatch = text.match(/^INSERT INTO \$schema\.user_secrets \(([^)]+)\) VALUES \((.*?)\)(?: ON CONFLICT|$)/s);
      if (insertMatch) {
        const columns = insertMatch[1].split(",").map((column) => column.trim());
        const expressions = insertMatch[2].split(",").map((expression) => expression.trim());
        const record: Record<string, unknown> = {
          personal_token: null,
          encrypted_personal_token: null,
          channel_host_user_id: null,
          encrypted_access_token: null,
          encrypted_refresh_token: null,
          detail: null,
          created_at: null,
          rotated_at: null,
        };
        columns.forEach((column, index) => {
          const expression = expressions[index];
          if (expression === "DEFAULT" || expression === "NULL") {
            record[column] = null;
          } else if (expression === "$schema.now_ms()") {
            record[column] = NOW;
          } else {
            const paramMatch = expression.match(/^\$(\d+)/);
            if (!paramMatch) throw new Error(`unexpected SQL value expression: ${expression}`);
            record[column] = values[Number(paramMatch[1]) - 1];
          }
        });
        const uid = String(record.uid);
        const secretId = String(record.secret_id);
        record.secret_kind = kindOf(secretId);
        record.project_id = secretId.startsWith("projectAgentMattermost-")
          ? secretId.slice("projectAgentMattermost-".length)
          : null;
        record.revision = String(++revision);
        rows.set(keyOf(uid, secretId), record);
        return [];
      }
      throw new Error(`unexpected write query: ${text}`);
    },

    async execute(text, values = []) {
      queries.push({ kind: "execute", text, values });
      if (text.startsWith("UPDATE $schema.user_secrets")) {
        const encrypted = String(values[0]);
        const uid = String(values[1]);
        const secretId = String(values[2]);
        const expected = String(values[3]);
        const row = rows.get(keyOf(uid, secretId));
        if (!row) return [];
        const matchesLegacy = text.includes("encrypted_personal_token IS NULL")
          ? row.encrypted_personal_token === null && row.personal_token === expected
          : row.encrypted_personal_token === expected;
        if (!matchesLegacy) return [];
        const nextRevision = String(++revision);
        rows.set(keyOf(uid, secretId), {
          ...row,
          personal_token: null,
          encrypted_personal_token: encrypted,
          revision: nextRevision,
        });
        return [{ revision: nextRevision }];
      }
      throw new Error(`unexpected execute query: ${text}`);
    },

    async atomically(_operation, body) {
      return body(session);
    },
  };

  return { rows, queries, session };
}

beforeEach(() => {
  delete process.env.OCTOGEE_KMS_KEY_NAME;
  process.env.ENCRYPTION_ROOT_KEY = CURRENT_KEY;
  delete process.env.ENCRYPTION_ROOT_KEY_PREVIOUS;
  _setKmsClientForTesting(null);
});

afterEach(() => {
  delete process.env.OCTOGEE_KMS_KEY_NAME;
  delete process.env.ENCRYPTION_ROOT_KEY;
  delete process.env.ENCRYPTION_ROOT_KEY_PREVIOUS;
  _setKmsClientForTesting(null);
});

describe("postgres secrets personal_token encryption", () => {
  it("encrypts personal_token on put with contextual AAD and leaves personal_token column null", async () => {
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);

    await repo.put("u1", {
      kind: "builder-mattermost",
      secretId: "mattermost",
      projectId: null,
      personalToken: "mm-pat-plaintext-123",
      mattermostUserId: "mm-u1",
      createdAt: NOW,
      rotatedAt: null,
    });

    const stored = db.rows.get(keyOf("u1", "mattermost"));
    expect(stored).toBeDefined();
    expect(stored?.personal_token).toBeNull();
    expect(typeof stored?.encrypted_personal_token).toBe("string");
    expect(String(stored?.encrypted_personal_token)).not.toContain("mm-pat-plaintext-123");
    expect(String(stored?.encrypted_personal_token).startsWith("aes256gcm:v2:")).toBe(true);
    expect(db.queries.flatMap((q) => q.values)).not.toContain("mm-pat-plaintext-123");

    const readBack = await repo.get("u1", "mattermost");
    expect(readBack).toMatchObject({
      kind: "builder-mattermost",
      secretId: "mattermost",
      personalToken: "mm-pat-plaintext-123",
      mattermostUserId: "mm-u1",
    });
    expect(db.queries.filter((q) => q.kind === "execute")).toHaveLength(0);
  });

  it("rejects an encrypted personal_token transplanted from another user or secretId", async () => {
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);
    const otherContext = secretEncryptionContext("user_secrets", "u2", "mattermost");
    const foreignCiphertext = await createRootKeyEncryptor(CURRENT_KEY).encrypt("stolen-pat", otherContext);
    db.rows.set(keyOf("u1", "mattermost"), {
      uid: "u1",
      secret_id: "mattermost",
      secret_kind: "builder-mattermost",
      project_id: null,
      personal_token: null,
      encrypted_personal_token: foreignCiphertext,
      channel_host_user_id: "mm-u1",
      encrypted_access_token: null,
      encrypted_refresh_token: null,
      detail: null,
      created_at: NOW,
      rotated_at: null,
      revision: "1",
    });

    await expect(repo.get("u1", "mattermost")).rejects.toThrow();
  });

  it("transparently reads legacy plaintext rows and upgrades them in-place to contextual ciphertext", async () => {
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);
    db.rows.set(keyOf("u1", "coachMattermost"), {
      uid: "u1",
      secret_id: "coachMattermost",
      secret_kind: "coach-mattermost",
      project_id: null,
      personal_token: "legacy-plain-pat",
      encrypted_personal_token: null,
      channel_host_user_id: "mm-bot",
      encrypted_access_token: null,
      encrypted_refresh_token: null,
      detail: null,
      created_at: NOW,
      rotated_at: null,
      revision: "1",
    });

    const loaded = await repo.get("u1", "coachMattermost");
    expect(loaded).toMatchObject({
      kind: "coach-mattermost",
      secretId: "coachMattermost",
      personalToken: "legacy-plain-pat",
      mattermostUserId: "mm-bot",
    });
    expect(loaded?.revision).not.toBe("1");

    const upgraded = db.rows.get(keyOf("u1", "coachMattermost"));
    expect(upgraded?.personal_token).toBeNull();
    expect(String(upgraded?.encrypted_personal_token).startsWith("aes256gcm:v2:")).toBe(true);
    await expect(
      createRootKeyEncryptor(CURRENT_KEY).decrypt(
        String(upgraded?.encrypted_personal_token),
        "user_secrets:u1:coachMattermost",
      ),
    ).resolves.toBe("legacy-plain-pat");
  });

  it("upgrades legacy plaintext rows on list as well", async () => {
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);
    db.rows.set(keyOf("u1", "mattermost"), {
      uid: "u1",
      secret_id: "mattermost",
      secret_kind: "builder-mattermost",
      project_id: null,
      personal_token: "legacy-list-pat",
      encrypted_personal_token: null,
      channel_host_user_id: "mm-u1",
      encrypted_access_token: null,
      encrypted_refresh_token: null,
      detail: null,
      created_at: NOW,
      rotated_at: null,
      revision: "1",
    });

    const listed = await repo.list("u1");
    expect(listed).toHaveLength(1);
    expect(listed[0]).toMatchObject({ kind: "builder-mattermost", personalToken: "legacy-list-pat" });
    expect(db.rows.get(keyOf("u1", "mattermost"))?.personal_token).toBeNull();
    expect(String(db.rows.get(keyOf("u1", "mattermost"))?.encrypted_personal_token).startsWith("aes256gcm:v2:")).toBe(true);
  });

  it("reads legacy static-AAD ciphertext and re-encrypts with contextual AAD", async () => {
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);
    const staticAadCiphertext = await createRootKeyEncryptor(CURRENT_KEY).encrypt("legacy-aad-pat");
    db.rows.set(keyOf("u1", "mattermost"), {
      uid: "u1",
      secret_id: "mattermost",
      secret_kind: "builder-mattermost",
      project_id: null,
      personal_token: null,
      encrypted_personal_token: staticAadCiphertext,
      channel_host_user_id: "mm-u1",
      encrypted_access_token: null,
      encrypted_refresh_token: null,
      detail: null,
      created_at: NOW,
      rotated_at: null,
      revision: "1",
    });

    const loaded = await repo.get("u1", "mattermost");
    expect(loaded).toMatchObject({ personalToken: "legacy-aad-pat" });

    const upgraded = String(db.rows.get(keyOf("u1", "mattermost"))?.encrypted_personal_token);
    expect(upgraded.startsWith("aes256gcm:v2:")).toBe(true);
    await expect(createRootKeyEncryptor(CURRENT_KEY).decrypt(upgraded, "user_secrets:u1:mattermost")).resolves.toBe("legacy-aad-pat");
  });

  it("reads ciphertext from ENCRYPTION_ROOT_KEY_PREVIOUS and re-encrypts with the current key", async () => {
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);
    const oldCiphertext = await createRootKeyEncryptor(PREVIOUS_KEY).encrypt("rotated-pat", "user_secrets:u1:mattermost");
    process.env.ENCRYPTION_ROOT_KEY = CURRENT_KEY;
    process.env.ENCRYPTION_ROOT_KEY_PREVIOUS = PREVIOUS_KEY;
    db.rows.set(keyOf("u1", "mattermost"), {
      uid: "u1",
      secret_id: "mattermost",
      secret_kind: "builder-mattermost",
      project_id: null,
      personal_token: null,
      encrypted_personal_token: oldCiphertext,
      channel_host_user_id: "mm-u1",
      encrypted_access_token: null,
      encrypted_refresh_token: null,
      detail: null,
      created_at: NOW,
      rotated_at: null,
      revision: "1",
    });

    const loaded = await repo.get("u1", "mattermost");
    expect(loaded).toMatchObject({ personalToken: "rotated-pat" });

    const upgraded = String(db.rows.get(keyOf("u1", "mattermost"))?.encrypted_personal_token);
    expect(upgraded).not.toBe(oldCiphertext);
    await expect(createRootKeyEncryptor(CURRENT_KEY).decrypt(upgraded, "user_secrets:u1:mattermost")).resolves.toBe("rotated-pat");
  });

  it("skips write-back upgrade inside a read-only transaction", async () => {
    const query = vi.fn(async () => ({
      rows: [
        {
          uid: "u1",
          secret_id: "mattermost",
          secret_kind: "builder-mattermost",
          project_id: null,
          personal_token: "readonly-legacy-pat",
          encrypted_personal_token: null,
          channel_host_user_id: "mm-u1",
          encrypted_access_token: null,
          encrypted_refresh_token: null,
          detail: null,
          created_at: NOW,
          rotated_at: null,
          revision: "5",
        },
      ],
    }));
    const readOnlySession = new TransactionPostgresSession(
      {
        pool: {} as never,
        schema: '"platform"',
        retry: { baseDelayMs: 1, maxDelayMs: 1, budgetMs: 1 },
        logger: { warn: vi.fn(), error: vi.fn() },
      },
      { query } as never,
      { label: "readonly-check", readOnly: true, attempt: 1 },
    );
    const repo = createPostgresSecretsRepository(readOnlySession);

    const loaded = await repo.get("u1", "mattermost");
    expect(loaded).toMatchObject({ personalToken: "readonly-legacy-pat", revision: "5" });
    expect(query).toHaveBeenCalledTimes(1);
  });

  it("fails closed on put when encryption is not configured and writes nothing", async () => {
    delete process.env.ENCRYPTION_ROOT_KEY;
    const db = createFakeSecretsDb();
    const repo = createPostgresSecretsRepository(db.session);

    await expect(
      repo.put("u1", {
        kind: "builder-mattermost",
        secretId: "mattermost",
        projectId: null,
        personalToken: "secret-pat",
        mattermostUserId: "mm-u1",
        createdAt: NOW,
        rotatedAt: null,
      }),
    ).rejects.toThrow("ENCRYPTION_ROOT_KEY");
    expect(db.rows.size).toBe(0);
  });

  it("keeps ensureChatSecrets consistent with encrypted secrets storage and error redaction", async () => {
    const db = createFakeSecretsDb();
    const secrets = createPostgresSecretsRepository(db.session);
    const store: Pick<PlatformStateStore, "secrets" | "transaction"> = {
      secrets,
      async transaction(_options, body) {
        const tx = {
          secrets,
          users: { records: { get: async () => ({ uid: "u1" }) } },
        } as unknown as PlatformStateTransaction;
        return body(tx);
      },
    };
    const resource = {
      uid: "u1",
      spec: { chat: { defaultAgent: { enabled: false } } },
      status: { conditions: [{ type: "CredentialsIssued", status: "True" }] },
    } as unknown as UserProvisioning;
    const chat = { userId: "mm-u1" } as unknown as ChatOutputs;

    const outcome = await ensureChatSecrets(
      { store, client: { getCredential: async () => ({ name: "user-chat-token", value: "chat-secret-value", version: 1 }) } },
      resource,
      chat,
    );

    expect(outcome).toBe("present");
    expect(db.rows.get(keyOf("u1", "mattermost"))?.personal_token).toBeNull();
    expect(String(db.rows.get(keyOf("u1", "mattermost"))?.encrypted_personal_token).startsWith("aes256gcm:v2:")).toBe(true);
    expect(await secrets.get("u1", "mattermost")).toMatchObject({ personalToken: "chat-secret-value" });

    delete process.env.ENCRYPTION_ROOT_KEY;
    db.rows.clear();
    await expect(
      ensureChatSecrets(
        { store, client: { getCredential: async () => ({ name: "user-chat-token", value: "never-leak-token", version: 1 }) } },
        resource,
        chat,
      ),
    ).rejects.toSatisfy((error: unknown) =>
      error instanceof ProvisioningChatSecretError && !error.message.includes("never-leak-token"),
    );
  });

  it("registers a backward-compatible migration for user_secrets.encrypted_personal_token", () => {
    const migration = PLATFORM_STATE_MIGRATIONS.find((entry) => entry.name === "encrypted-personal-token");
    expect(migration).toBeDefined();
    expect(migration?.version).toBe(PLATFORM_STATE_MIGRATIONS.length);
    expect(migration?.sql).toContain("ADD COLUMN encrypted_personal_token text");
    expect(migration?.sql).toContain("user_secrets_personal_token_check");
  });
});
