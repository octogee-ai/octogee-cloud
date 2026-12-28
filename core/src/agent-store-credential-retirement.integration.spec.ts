/* eslint-disable sonarjs/sql-queries -- Disposable fixture identifiers are escaped; values use query parameters. */
import { createHash, randomUUID } from "node:crypto";
import pg from "pg";
import { describe, expect, it, vi } from "vitest";
import { createAgentStoreCredentialRetirementVerifier } from "./agent-store-credentials.js";

const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;
const roleFor = (kind: string, id: string) => `octogee_${kind}_${createHash("sha256").update(id).digest("hex").slice(0, 24)}`;

describe.skipIf(!dsn)("retired Gateway PostgreSQL login", () => {
  it("refuses boundedly under a held credential lock without issuing a proof or creating a role", async () => {
    const gatewayId = `retirement-lock-${randomUUID()}`;
    const scope = decodeURIComponent(new URL(dsn!).pathname.slice(1));
    const login = roleFor("gateway", `${scope}:${gatewayId}`);
    const blocker = new pg.Client({ connectionString: dsn });
    await blocker.connect();
    let pending: Promise<boolean> | undefined;
    try {
      await blocker.query("BEGIN");
      await blocker.query("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", [`octogee-agent-store-credentials:gateway:${gatewayId}`]);
      const assertCurrent = vi.fn(async () => {});
      pending = createAgentStoreCredentialRetirementVerifier(dsn!)(gatewayId, assertCurrent);
      const unavailable = new Promise<never>((_resolve, reject) => { const timer = setTimeout(() => reject(new Error("retirement proof waited on the held credential lock")), 1000); timer.unref(); });
      expect(await Promise.race([pending, unavailable])).toBe(false);
      expect(assertCurrent).not.toHaveBeenCalled();
      expect((await blocker.query("SELECT 1 FROM pg_roles WHERE rolname = $1", [login])).rows).toEqual([]);
    } finally {
      await blocker.query("ROLLBACK");
      await pending?.catch(() => {});
      await blocker.end();
    }
  }, 5000);

  it("requires a current retirement proof for an absent or disabled login", async () => {
    const gatewayId = `retirement-${randomUUID()}`;
    const scope = decodeURIComponent(new URL(dsn!).pathname.slice(1));
    const login = pg.escapeIdentifier(roleFor("gateway", `${scope}:${gatewayId}`));
    const admin = new pg.Client({ connectionString: dsn });
    const verify = createAgentStoreCredentialRetirementVerifier(dsn!);
    await admin.connect();
    try {
      await expect(verify(gatewayId, async () => { throw new Error("absent login proof changed"); })).rejects.toThrow("absent login proof changed");
      expect(await verify(gatewayId, async () => {})).toBe(true);
      await admin.query(`CREATE ROLE ${login} LOGIN`);
      expect(await verify(gatewayId, async () => {})).toBe(false);
      await admin.query(`ALTER ROLE ${login} NOLOGIN`);
      expect(await verify(gatewayId, async () => {})).toBe(true);
      await expect(verify(gatewayId, async () => { throw new Error("retirement proof changed"); })).rejects.toThrow("retirement proof changed");
    } finally {
      await admin.query(`DROP ROLE IF EXISTS ${login}`);
      await admin.end();
    }
  });
});
