import { createHash, randomUUID } from "node:crypto";
import { encryptSecret, openSecret } from "../../connectors/kms.js";
import { secretEncryptionContext } from "../../encryptor.js";
import { deleteRecord, equalsFence, insertRecord, mergeJsonColumn, revisionFence, selectByKey, selectRecords, updateRecord } from "./records.js";
import { column, columnFor, decodeStored, revisionOf } from "./values.js";
const USER_MATTERMOST_SECRET_ID = "mattermost";
const DEFAULT_AGENT_MATTERMOST_SECRET_ID = "coachMattermost";
const PROJECT_AGENT_SECRET_PREFIX = "projectAgentMattermost-";
const ACCESS_DENIAL_BUCKET_MS = 60_000;
const GATEWAY_TICKET_RESERVED = ["uid", "gatewayId", "expiresAt", "expireAt"];
const CONTROL_TICKET_RESERVED = ["uid", "gatewayId", "createdAt", "expiresAt", "expireAt", "redeemedAt"];
const CONTROL_SESSION_RESERVED = ["uid", "gatewayId", "createdAt", "expiresAt", "expireAt", "mobileEnrollmentId"];
const ENCRYPTED_TOKEN_FIELDS = ["encryptedAccessToken", "encryptedRefreshToken"];
const nullable = { nullAs: "null" };
const grantColumn = column("grant", "jsonb", { column: "access_grant" });
const SECRETS_TABLE = {
    table: "user_secrets",
    aggregate: "builder-secret",
    keyColumns: ["uid", "secret_id"],
    columns: [
        column("uid", "text"),
        column("secretId", "text"),
        column("personalToken", "text"),
        column("encryptedPersonalToken", "text"),
        column("mattermostUserId", "text", { ...nullable, column: "channel_host_user_id" }),
        column("encryptedAccessToken", "text", nullable),
        column("encryptedRefreshToken", "text", nullable),
        column("detail", "jsonb"),
        column("createdAt", "bigint", nullable),
        column("rotatedAt", "bigint", nullable),
    ],
};
const GATEWAY_TICKETS_TABLE = {
    table: "gateway_tickets",
    aggregate: "gateway-ticket",
    keyColumns: ["ticket_id"],
    columns: [column("ticketId", "text"), column("uid", "text"), column("gatewayId", "text"), column("expiresAt", "bigint"), grantColumn],
};
const CONTROL_TICKETS_TABLE = {
    table: "control_tickets",
    aggregate: "control-ticket",
    keyColumns: ["ticket_hash"],
    columns: [
        column("ticketHash", "text"),
        column("gatewayId", "text"),
        column("uid", "text"),
        column("createdAt", "bigint"),
        column("expiresAt", "bigint"),
        column("redeemedAt", "bigint", nullable),
        grantColumn,
    ],
};
const CONTROL_SESSIONS_TABLE = {
    table: "control_sessions",
    aggregate: "control-session",
    keyColumns: ["session_hash"],
    columns: [
        column("sessionHash", "text"),
        column("gatewayId", "text"),
        column("uid", "text"),
        column("createdAt", "bigint", nullable),
        column("expiresAt", "bigint"),
        column("attachmentId", "text", nullable),
        grantColumn,
    ],
};
const ACCESS_AUDIT_TABLE = {
    table: "gateway_access_audit",
    aggregate: "gateway-access-audit",
    keyColumns: ["id"],
    columns: [
        column("id", "text"),
        column("at", "bigint"),
        column("gatewayId", "text"),
        column("uid", "text", nullable),
        column("reason", "text"),
        column("detail", "jsonb"),
    ],
};
const MODEL_BROKER_TOKENS_TABLE = {
    table: "model_broker_tokens",
    aggregate: "model-broker-token",
    keyColumns: ["token_hash"],
    columns: [
        column("tokenHash", "text"),
        column("gatewayId", "text"),
        column("ownerUid", "text", nullable),
        column("provider", "text"),
        column("purpose", "text"),
        column("secretName", "text"),
        column("createdAt", "bigint"),
        column("expiresAt", "bigint", nullable),
        column("limitSpendWindowUsd", "double", nullable),
        column("limitSpendWeekUsd", "double", nullable),
        column("limitRequestsPerMinute", "double", nullable),
        column("railPolicy", "jsonb"),
        column("trace", "jsonb", nullable),
        column("revoked", "boolean"),
        column("revokedAt", "bigint", nullable),
    ],
};
const MODEL_BROKER_GATEWAY_TOKENS_TABLE = {
    table: "model_broker_gateway_tokens",
    aggregate: "model-broker-gateway-token",
    keyColumns: ["pointer_key"],
    columns: [
        column("pointerKey", "text"),
        column("gatewayId", "text"),
        column("ownerUid", "text", nullable),
        column("provider", "text"),
        column("secretName", "text"),
        column("tokenHash", "text"),
        column("updatedAt", "bigint"),
    ],
};
function isPlainObject(value) {
    return value !== null && typeof value === "object" && !Array.isArray(value);
}
function without(map, keys) {
    return Object.fromEntries(Object.entries(map).filter(([key]) => !keys.includes(key)));
}
function assertNoReservedKeys(operation, map, reserved) {
    const collisions = Object.keys(map).filter((key) => reserved.includes(key));
    if (collisions.length > 0) {
        throw new TypeError(`${operation}: ${collisions.join(", ")} are typed fields and cannot appear in the opaque map`);
    }
}
export function secretKindOf(secretId) {
    if (secretId === USER_MATTERMOST_SECRET_ID)
        return "builder-mattermost";
    if (secretId === DEFAULT_AGENT_MATTERMOST_SECRET_ID)
        return "coach-mattermost";
    if (secretId.startsWith(PROJECT_AGENT_SECRET_PREFIX))
        return "project-agent-mattermost";
    return "connector";
}
function projectIdOf(secretId) {
    return secretKindOf(secretId) === "project-agent-mattermost" ? secretId.slice(PROJECT_AGENT_SECRET_PREFIX.length) : null;
}
function encryptedToken(tokens, field) {
    const value = tokens[field];
    if (value === undefined || value === null)
        return null;
    if (typeof value !== "string")
        throw new TypeError(`secrets.put: detail.tokens.${field} must be a string, got ${JSON.stringify(value)}`);
    return value;
}
function connectorRow(uid, secret) {
    const detailTokens = isPlainObject(secret.detail.tokens) ? secret.detail.tokens : {};
    const tokens = { ...detailTokens };
    if (secret.encryptedAccessToken !== null)
        tokens.encryptedAccessToken = secret.encryptedAccessToken;
    if (secret.encryptedRefreshToken !== null)
        tokens.encryptedRefreshToken = secret.encryptedRefreshToken;
    const otherTokenFields = without(tokens, ENCRYPTED_TOKEN_FIELDS);
    const detail = without(secret.detail, ["tokens"]);
    return {
        uid,
        secretId: secret.secretId,
        encryptedAccessToken: encryptedToken(tokens, "encryptedAccessToken"),
        encryptedRefreshToken: encryptedToken(tokens, "encryptedRefreshToken"),
        detail: Object.keys(otherTokenFields).length === 0 ? detail : { ...detail, tokens: otherTokenFields },
    };
}
function personalTokenContext(uid, secretId) {
    return secretEncryptionContext(SECRETS_TABLE.table, uid, secretId);
}
async function secretRow(uid, secret) {
    const derivedKind = secretKindOf(secret.secretId);
    if (derivedKind !== secret.kind) {
        throw new TypeError(`secrets.put: secret id ${secret.secretId} holds a ${derivedKind} secret, not ${secret.kind}`);
    }
    if (secret.kind === "connector")
        return connectorRow(uid, secret);
    const projectId = projectIdOf(secret.secretId);
    if (secret.projectId !== projectId) {
        throw new TypeError(`secrets.put: secret id ${secret.secretId} belongs to project ${String(projectId)}, not ${String(secret.projectId)}`);
    }
    return {
        uid,
        secretId: secret.secretId,
        encryptedPersonalToken: await encryptSecret(secret.personalToken, personalTokenContext(uid, secret.secretId)),
        mattermostUserId: secret.mattermostUserId,
        createdAt: secret.createdAt,
        rotatedAt: secret.rotatedAt,
    };
}
async function upgradePersonalToken(session, uid, secretId, plaintext, stored) {
    try {
        const encrypted = await encryptSecret(plaintext, personalTokenContext(uid, secretId));
        const matchesStored = stored.column === "personal_token"
            ? "encrypted_personal_token IS NULL AND personal_token = $4::text"
            : "encrypted_personal_token = $4::text";
        const rows = await session.execute(`UPDATE $schema.user_secrets SET personal_token = NULL, encrypted_personal_token = $1::text
        WHERE uid = $2::text AND secret_id = $3::text AND ${matchesStored} RETURNING revision`, [encrypted, uid, secretId, stored.value]);
        return rows.length === 0 ? null : revisionOf(rows[0]);
    }
    catch (error) {
        session.context.logger.warn("secrets: personal token re-encryption failed", {
            uid,
            secretId,
            error: error instanceof Error ? error.message : String(error),
        });
        return null;
    }
}
async function decodeSecret(session, uid, row) {
    const stored = decodeStored(SECRETS_TABLE, row);
    const kind = row.secret_kind;
    if (kind === "connector") {
        return {
            kind,
            secretId: stored.secretId,
            encryptedAccessToken: stored.encryptedAccessToken,
            encryptedRefreshToken: stored.encryptedRefreshToken,
            detail: stored.detail,
            revision: stored.revision,
        };
    }
    let personalToken;
    let storedToken;
    let stale;
    if (stored.encryptedPersonalToken !== undefined) {
        const opened = await openSecret(stored.encryptedPersonalToken, personalTokenContext(uid, stored.secretId));
        personalToken = opened.plaintext;
        storedToken = { value: stored.encryptedPersonalToken, column: "encrypted_personal_token" };
        stale = opened.stale;
    }
    else if (stored.personalToken !== undefined) {
        personalToken = stored.personalToken;
        storedToken = { value: stored.personalToken, column: "personal_token" };
        stale = true;
    }
    else {
        throw new TypeError(`secrets.get: ${uid}/${stored.secretId} has no personal token`);
    }
    const upgradedRevision = stale && !session.transactional ? await upgradePersonalToken(session, uid, stored.secretId, personalToken, storedToken) : null;
    return {
        kind,
        secretId: stored.secretId,
        projectId: row.project_id ?? null,
        personalToken,
        mattermostUserId: stored.mattermostUserId,
        createdAt: stored.createdAt,
        rotatedAt: stored.rotatedAt,
        revision: upgradedRevision ?? stored.revision,
    };
}
export function createPostgresSecretsRepository(session) {
    return {
        async get(uid, secretId) {
            const row = await selectByKey(session, "secrets.get", { table: SECRETS_TABLE, key: [uid, secretId] });
            return row === null ? null : decodeSecret(session, uid, row);
        },
        async list(uid, kind) {
            const rows = kind === undefined
                ? await selectRecords(session, "secrets.list", "SELECT * FROM $schema.user_secrets WHERE uid = $1::text ORDER BY secret_id", [uid])
                : await selectRecords(session, "secrets.list", "SELECT * FROM $schema.user_secrets WHERE uid = $1::text AND secret_kind = $2::text ORDER BY secret_id", [uid, kind]);
            const secrets = [];
            for (const row of rows)
                secrets.push(await decodeSecret(session, uid, row));
            return secrets;
        },
        async put(uid, secret) {
            await insertRecord(session, "secrets.put", SECRETS_TABLE, await secretRow(uid, secret), "put");
        },
        async delete(uid, secretId) {
            await deleteRecord(session, "secrets.delete", { table: SECRETS_TABLE, key: [uid, secretId] });
        },
    };
}
export function gatewayAccessDenialAuditId(gatewayId, granteeUid, reason, at) {
    const bucket = Math.floor(at / ACCESS_DENIAL_BUCKET_MS);
    const digest = createHash("sha256")
        .update(gatewayId)
        .update("\0")
        .update(granteeUid)
        .update("\0")
        .update(reason)
        .update("\0")
        .update(String(bucket))
        .digest("hex");
    return `denied-${digest}`;
}
function createGatewayTicketsRepository(session) {
    return {
        async get(ticketId) {
            const row = await selectByKey(session, "access.gatewayTickets.get", { table: GATEWAY_TICKETS_TABLE, key: [ticketId] });
            return row === null ? null : decodeStored(GATEWAY_TICKETS_TABLE, row);
        },
        async create(ticket) {
            assertNoReservedKeys("access.gatewayTickets.create", ticket.grant, GATEWAY_TICKET_RESERVED);
            await insertRecord(session, "access.gatewayTickets.create", GATEWAY_TICKETS_TABLE, ticket, "create");
        },
        async countLive(uid, purpose, now) {
            const rows = await session.read("access.gatewayTickets.countLive", `SELECT count(*)::integer AS live FROM $schema.gateway_tickets
          WHERE uid = $1::text AND access_grant ->> 'purpose' = $2::text AND expires_at > $3::bigint`, [uid, purpose, now]);
            return rows[0].live;
        },
        async countMintsSince(uid, purpose, since) {
            const rows = await session.read("access.gatewayTickets.countMintsSince", `SELECT count(*)::integer AS mints FROM $schema.gateway_ticket_mint_log
          WHERE uid = $1::text AND purpose = $2::text AND minted_at > $3::bigint`, [uid, purpose, since]);
            return rows[0].mints;
        },
        async recordMint(mint) {
            const id = randomUUID();
            await session.write("access.gatewayTickets.recordMint", { aggregate: "gateway-ticket", key: id }, `INSERT INTO $schema.gateway_ticket_mint_log (id, uid, purpose, minted_at, expires_at)
         VALUES ($1::text, $2::text, $3::text, $4::bigint, $5::bigint)`, [id, mint.uid, mint.purpose, mint.mintedAt, mint.expiresAt]);
        },
        async patchGrant(ticketId, patch, fence) {
            const name = "access.gatewayTickets.patchGrant";
            assertNoReservedKeys(name, patch, GATEWAY_TICKET_RESERVED);
            await mergeJsonColumn(session, name, { table: GATEWAY_TICKETS_TABLE, key: [ticketId] }, grantColumn, patch, revisionFence(fence?.revision));
        },
        async delete(ticketId, fence) {
            await deleteRecord(session, "access.gatewayTickets.delete", { table: GATEWAY_TICKETS_TABLE, key: [ticketId] }, revisionFence(fence?.revision));
        },
    };
}
const controlTicketKey = (ticketHash) => ({ aggregate: "control-ticket", key: ticketHash });
const REDEEMED_AT = columnFor(CONTROL_TICKETS_TABLE, controlTicketKey(""), "redeemedAt");
function createControlTicketsRepository(session) {
    return {
        async get(ticketHash) {
            const row = await selectByKey(session, "access.controlTickets.get", { table: CONTROL_TICKETS_TABLE, key: [ticketHash] });
            return row === null ? null : decodeStored(CONTROL_TICKETS_TABLE, row);
        },
        async create(ticket) {
            assertNoReservedKeys("access.controlTickets.create", ticket.grant, CONTROL_TICKET_RESERVED);
            await insertRecord(session, "access.controlTickets.create", CONTROL_TICKETS_TABLE, ticket, "create");
        },
        async markRedeemed(ticketHash, redeemedAt, fence) {
            await updateRecord(session, "access.controlTickets.markRedeemed", { table: CONTROL_TICKETS_TABLE, key: [ticketHash] }, { redeemedAt }, equalsFence("absent", REDEEMED_AT, fence.redeemedAt));
        },
    };
}
function createControlSessionsRepository(session) {
    return {
        async get(sessionHash) {
            const row = await selectByKey(session, "access.controlSessions.get", { table: CONTROL_SESSIONS_TABLE, key: [sessionHash] });
            return row === null ? null : decodeStored(CONTROL_SESSIONS_TABLE, row);
        },
        async put(controlSession) {
            assertNoReservedKeys("access.controlSessions.put", controlSession.grant, CONTROL_SESSION_RESERVED);
            await insertRecord(session, "access.controlSessions.put", CONTROL_SESSIONS_TABLE, controlSession, "put");
        },
        async delete(sessionHash) {
            await deleteRecord(session, "access.controlSessions.delete", { table: CONTROL_SESSIONS_TABLE, key: [sessionHash] });
        },
        async deleteByAttachmentId(attachmentId) {
            await session.write("access.controlSessions.deleteByAttachmentId", { aggregate: "control-session", key: `attachment:${attachmentId}` }, "DELETE FROM $schema.control_sessions WHERE attachment_id = $1::text", [attachmentId]);
        },
    };
}
function createAccessAuditRepository(session) {
    return {
        async record(denial) {
            const id = gatewayAccessDenialAuditId(denial.gatewayId, denial.uid ?? "", denial.reason, denial.at);
            await insertRecord(session, "access.accessAudit.record", ACCESS_AUDIT_TABLE, { id, ...denial }, "put");
            return id;
        },
    };
}
function modelBrokerTokenRow(token) {
    const { limits, trace, ...fields } = token;
    return {
        ...fields,
        ...(trace === null ? {} : { trace }),
        limitSpendWindowUsd: limits.spendWindowUsd,
        limitSpendWeekUsd: limits.spendWeekUsd,
        limitRequestsPerMinute: limits.requestsPerMinute,
    };
}
function decodeModelBrokerToken(row) {
    const { limitSpendWindowUsd, limitSpendWeekUsd, limitRequestsPerMinute, ...fields } = decodeStored(MODEL_BROKER_TOKENS_TABLE, row);
    return {
        ...fields,
        limits: { spendWindowUsd: limitSpendWindowUsd, spendWeekUsd: limitSpendWeekUsd, requestsPerMinute: limitRequestsPerMinute },
    };
}
function createModelBrokerTokensRepository(session) {
    return {
        async get(tokenHash) {
            const row = await selectByKey(session, "access.modelBrokerTokens.get", { table: MODEL_BROKER_TOKENS_TABLE, key: [tokenHash] });
            return row === null ? null : decodeModelBrokerToken(row);
        },
        async listForOwner(ownerUid) {
            const rows = await selectRecords(session, "access.modelBrokerTokens.listForOwner", "SELECT * FROM $schema.model_broker_tokens WHERE owner_uid = $1::text ORDER BY token_hash", [ownerUid]);
            return rows.map(decodeModelBrokerToken);
        },
        async create(token) {
            await insertRecord(session, "access.modelBrokerTokens.create", MODEL_BROKER_TOKENS_TABLE, modelBrokerTokenRow(token), "create");
        },
        async revoke(tokenHash, revokedAt) {
            await updateRecord(session, "access.modelBrokerTokens.revoke", { table: MODEL_BROKER_TOKENS_TABLE, key: [tokenHash] }, { revoked: true, revokedAt }, []);
        },
        async delete(tokenHash) {
            await deleteRecord(session, "access.modelBrokerTokens.delete", { table: MODEL_BROKER_TOKENS_TABLE, key: [tokenHash] });
        },
    };
}
function createModelBrokerGatewayTokensRepository(session) {
    const decode = (row) => decodeStored(MODEL_BROKER_GATEWAY_TOKENS_TABLE, row);
    return {
        async get(pointerKey) {
            const row = await selectByKey(session, "access.modelBrokerGatewayTokens.get", {
                table: MODEL_BROKER_GATEWAY_TOKENS_TABLE,
                key: [pointerKey],
            });
            return row === null ? null : decode(row);
        },
        async listForOwner(ownerUid) {
            const rows = await selectRecords(session, "access.modelBrokerGatewayTokens.listForOwner", "SELECT * FROM $schema.model_broker_gateway_tokens WHERE owner_uid = $1::text ORDER BY pointer_key", [ownerUid]);
            return rows.map(decode);
        },
        async put(pointer) {
            await insertRecord(session, "access.modelBrokerGatewayTokens.put", MODEL_BROKER_GATEWAY_TOKENS_TABLE, pointer, "put");
        },
        async delete(pointerKey) {
            await deleteRecord(session, "access.modelBrokerGatewayTokens.delete", {
                table: MODEL_BROKER_GATEWAY_TOKENS_TABLE,
                key: [pointerKey],
            });
        },
    };
}
const UID_REFERENCING_TABLES = [
    { table: "gateway_tickets", path: "gatewayTickets", id: "ticket_id", where: "uid = $1::text" },
    { table: "gateway_ticket_mint_log", path: "gatewayTicketMintLog", id: "id", where: "uid = $1::text" },
    { table: "control_tickets", path: "openclawControlTickets", id: "ticket_hash", where: "uid = $1::text" },
    { table: "control_sessions", path: "openclawControlSessions", id: "session_hash", where: "uid = $1::text" },
    {
        table: "gateway_access_audit",
        path: "gatewayAccessAudit",
        id: "id",
        where: "(uid = $1::text OR detail ->> 'ownerUid' = $1::text OR detail ->> 'actorUid' = $1::text)",
    },
    {
        table: "model_broker_usage_events",
        path: "modelBrokerUsageEvents",
        id: "event_id",
        where: "(owner_key = $1::text OR event ->> 'ownerUid' = $1::text)",
    },
    { table: "model_broker_spend_periods", path: "modelBrokerSpendPeriods", id: "owner_key || '/' || period", where: "owner_key = $1::text" },
    {
        table: "model_broker_rate_windows",
        path: "modelBrokerRateWindows",
        id: "owner_key",
        where: "(owner_key = $1::text OR starts_with(owner_key, $1::text || ':'))",
    },
];
export function createPostgresAccessRepositories(session) {
    return {
        gatewayTickets: createGatewayTicketsRepository(session),
        controlTickets: createControlTicketsRepository(session),
        controlSessions: createControlSessionsRepository(session),
        accessAudit: createAccessAuditRepository(session),
        modelBrokerTokens: createModelBrokerTokensRepository(session),
        modelBrokerGatewayTokens: createModelBrokerGatewayTokensRepository(session),
        async listRecordsForUid(uid) {
            const selects = UID_REFERENCING_TABLES.map(({ table, path, id, where }) => `SELECT '${path}/' || ${id} AS record FROM $schema.${table} WHERE ${where}`);
            const rows = await session.execute(selects.join(" UNION ALL "), [uid]);
            return rows.map((row) => row.record);
        },
        async eraseForUid(uid) {
            for (const { table, where } of UID_REFERENCING_TABLES) {
                await session.execute(`DELETE FROM $schema.${table} WHERE ${where}`, [uid]);
            }
        },
    };
}
