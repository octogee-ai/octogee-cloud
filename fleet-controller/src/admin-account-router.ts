import type { Request, Response, Router } from "express";
import {
  AgentStoreCellCapacityError,
  selectAgentStoreShardForAdmission,
  type AgentStoreCellAllocationConfig,
} from "@octogee/core/agent-store-cells";
import {
  AlreadyExistsError,
  DuplicateRecordError,
  type PlatformStateStore,
  type ServerNow,
  type UserPatch,
  type UserRole,
} from "@octogee/core/platform-state";
import { usernameValidationError } from "@octogee/shared/types/identity";
import type { UserPolicyInputs, UserPolicyInputsSource } from "./user-placement-document.js";

const SERVER_NOW: ServerNow = { serverNow: true };
const MAX_EMAIL_LENGTH = 254;

export interface ResolvedAccountMetadata {
  readonly displayName: string | null;
  readonly agentName: string | null;
  readonly sizingKey: string | null;
  readonly entitlements: Readonly<Record<string, unknown>> | null;
  readonly planInputs: Readonly<Record<string, unknown>> | null;
  readonly email: string | null;
  readonly updatedAt: number;
  readonly updatedBy: string;
}

export interface UpsertedUserAccount {
  readonly admitted?: true;
  readonly uid: string;
  readonly slug: string | null;
  readonly email: string | null;
  readonly displayName: string | null;
  readonly agentName: string | null;
  readonly role: UserRole | null;
  readonly sizingKey: string | null;
  readonly entitlements: Readonly<Record<string, unknown>> | null;
  readonly planInputs: Readonly<Record<string, unknown>> | null;
  readonly created: boolean;
  readonly updatedAt: number;
}

export interface ResolvedUserAccountStore {
  get(uid: string): ResolvedAccountMetadata | null;
  set(uid: string, metadata: ResolvedAccountMetadata): void;
  asPolicyInputsSource(): UserPolicyInputsSource;
}

export function createResolvedUserAccountStore(): ResolvedUserAccountStore {
  const entries = new Map<string, ResolvedAccountMetadata>();

  const toPolicyInputs = (metadata: ResolvedAccountMetadata): UserPolicyInputs => ({
    ...(metadata.planInputs ?? {}),
    ...(metadata.entitlements ? { entitlements: metadata.entitlements } : {}),
    ...(metadata.sizingKey !== null ? { sizingKey: metadata.sizingKey } : {}),
    ...(metadata.displayName !== null ? { displayName: metadata.displayName } : {}),
    ...(metadata.agentName !== null ? { agentName: metadata.agentName } : {}),
    ...(metadata.email !== null ? { email: metadata.email } : {}),
  });

  const snapshotMap = (): ReadonlyMap<string, UserPolicyInputs> =>
    new Map([...entries.entries()].map(([uid, metadata]) => [uid, toPolicyInputs(metadata)]));

  return {
    get: (uid) => entries.get(uid) ?? null,
    set: (uid, metadata) => {
      entries.set(uid, metadata);
    },
    asPolicyInputsSource: () => ({
      current: () => snapshotMap(),
      list: async () => snapshotMap(),
      stop: () => {},
    }),
  };
}

interface ParsedAccountUpsert {
  readonly admit?: true;
  readonly persona?: Readonly<Record<string, unknown>> | null;
  readonly slug?: string;
  readonly email?: string;
  readonly displayName?: string | null;
  readonly agentName?: string | null;
  readonly sizingKey?: string | null;
  readonly entitlements?: Readonly<Record<string, unknown>> | null;
  readonly planInputs?: Readonly<Record<string, unknown>> | null;
  readonly role?: UserRole;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return false;
  const proto = Object.getPrototypeOf(value);
  return proto === Object.prototype || proto === null;
}

function isEmailAddress(value: string): boolean {
  const at = value.indexOf("@");
  return (
    at > 0 &&
    at === value.lastIndexOf("@") &&
    value.length <= MAX_EMAIL_LENGTH &&
    !/\s/.test(value) &&
    value.indexOf(".", at + 2) > at + 1 &&
    !value.endsWith(".")
  );
}

type FieldParseResult<T> = { readonly ok: true; readonly value: T } | { readonly ok: false; readonly message: string };
type AccountFieldKey = keyof ParsedAccountUpsert;
type PlatformUserRecord = NonNullable<Awaited<ReturnType<PlatformStateStore["users"]["records"]["get"]>>>;
type PlatformUserAccount = NonNullable<Awaited<ReturnType<PlatformStateStore["users"]["accounts"]["get"]>>>;
type PlatformStateTx = Parameters<Parameters<PlatformStateStore["transaction"]>[1]>[0];

function firstDefined<T>(values: ReadonlyArray<T | null | undefined>): T | null {
  for (const value of values) {
    if (value !== undefined && value !== null) return value;
  }
  return null;
}

function parseOptionalSlug(raw: unknown): FieldParseResult<string | undefined> {
  if (raw === undefined) return { ok: true, value: undefined };
  const slugError = usernameValidationError(raw);
  if (slugError !== null) return { ok: false, message: `invalid slug: ${slugError}` };
  return { ok: true, value: raw as string };
}

function parseOptionalEmail(raw: unknown): FieldParseResult<string | undefined> {
  if (raw === undefined) return { ok: true, value: undefined };
  if (typeof raw !== "string" || !isEmailAddress(raw.trim())) {
    return { ok: false, message: "invalid email address" };
  }
  return { ok: true, value: raw.trim().toLowerCase() };
}

function parseOptionalNullableString(
  raw: unknown,
  field: string,
  requireNonEmpty: boolean,
): FieldParseResult<string | null | undefined> {
  if (raw === undefined) return { ok: true, value: undefined };
  if (raw === null) return { ok: true, value: null };
  if (typeof raw !== "string") {
    const expected = requireNonEmpty ? "a non-empty string or null" : "a string or null";
    return { ok: false, message: `${field} must be ${expected}` };
  }
  const trimmed = raw.trim();
  if (requireNonEmpty && trimmed === "") {
    return { ok: false, message: `${field} must be a non-empty string or null` };
  }
  return { ok: true, value: trimmed };
}

function parseOptionalNullableRecord(
  raw: unknown,
  field: string,
): FieldParseResult<Readonly<Record<string, unknown>> | null | undefined> {
  if (raw === undefined) return { ok: true, value: undefined };
  if (raw === null) return { ok: true, value: null };
  if (!isPlainObject(raw)) {
    return { ok: false, message: `${field} must be a JSON object or null` };
  }
  return { ok: true, value: { ...raw } };
}

function parseOptionalRole(raw: unknown): FieldParseResult<UserRole | undefined> {
  if (raw === undefined) return { ok: true, value: undefined };
  if (raw !== "user" && raw !== "admin") {
    return { ok: false, message: 'role must be "user" or "admin"' };
  }
  return { ok: true, value: raw };
}

const ACCOUNT_FIELD_PARSERS: ReadonlyArray<
  readonly [AccountFieldKey, (raw: unknown) => FieldParseResult<unknown>]
> = [
  ["slug", parseOptionalSlug],
  ["email", parseOptionalEmail],
  ["displayName", (raw) => parseOptionalNullableString(raw, "displayName", false)],
  ["agentName", (raw) => parseOptionalNullableString(raw, "agentName", false)],
  ["sizingKey", (raw) => parseOptionalNullableString(raw, "sizingKey", true)],
  ["entitlements", (raw) => parseOptionalNullableRecord(raw, "entitlements")],
  ["planInputs", (raw) => parseOptionalNullableRecord(raw, "planInputs")],
  ["role", parseOptionalRole],
];

function parseAccountUpsertBody(body: unknown): FieldParseResult<ParsedAccountUpsert> {
  if (!isPlainObject(body)) {
    return { ok: false, message: "request body must be a JSON object" };
  }

  const parsed: Record<string, unknown> = {};
  for (const [key, parse] of ACCOUNT_FIELD_PARSERS) {
    const result = parse(body[key]);
    if (!result.ok) return result;
    if (result.value !== undefined) {
      parsed[key] = result.value;
    }
  }

  if (body.admit !== undefined) {
    if (body.admit !== true || parsed.slug === undefined) {
      return { ok: false, message: "explicit admission requires admit=true and a slug" };
    }
    const persona = parseOptionalNullableRecord(body.persona, "persona");
    if (!persona.ok) return persona;
    parsed.admit = true;
    parsed.persona = persona.value ?? null;
  }

  if (Object.keys(parsed).length === 0) {
    return { ok: false, message: "at least one account field must be provided" };
  }

  return { ok: true, value: parsed as ParsedAccountUpsert };
}

function extractUidParam(req: Request): string {
  return String(req.params.uid ?? "").trim();
}

function pickMetadataFields(meta: ResolvedAccountMetadata | null) {
  if (meta === null) {
    return {
      displayName: null,
      agentName: null,
      sizingKey: null,
      entitlements: null,
      planInputs: null,
    };
  }
  return {
    displayName: meta.displayName,
    agentName: meta.agentName,
    sizingKey: meta.sizingKey,
    entitlements: meta.entitlements,
    planInputs: meta.planInputs,
  };
}

function buildGetAccountResponse(
  uid: string,
  record: PlatformUserRecord | null,
  account: PlatformUserAccount | null,
  meta: ResolvedAccountMetadata | null,
) {
  return {
    uid,
    slug: firstDefined([record?.slug, account?.name]),
    email: firstDefined([meta?.email, account?.email]),
    ...pickMetadataFields(meta),
    role: record === null ? null : record.role,
    updatedAt: firstDefined([meta?.updatedAt, record?.updatedAt, account?.createdAt]),
  };
}

function buildUserPatch(existingRecord: PlatformUserRecord, input: ParsedAccountUpsert): UserPatch | null {
  const hasSlug = input.slug !== undefined && input.slug !== existingRecord.slug;
  const hasRole = input.role !== undefined && input.role !== existingRecord.role;
  if (!hasSlug && !hasRole) return null;
  return {
    ...(hasSlug ? { slug: input.slug } : {}),
    ...(hasRole ? { role: input.role } : {}),
  };
}

class AdmissionConflict extends Error {}

async function assertReservedAdmission(
  tx: PlatformStateTx,
  uid: string,
  slug: string,
  record: PlatformUserRecord | null,
): Promise<void> {
  const workspace = await tx.workspaces.records.get(slug);
  if (workspace?.ownerUid !== uid || (record?.slug != null && record.slug !== slug)) {
    throw new AdmissionConflict("workspace reservation does not match this user and slug");
  }
  if (record && !record.admitted && record.provisioning.status !== undefined) {
    throw new AdmissionConflict("existing user provisioning state conflicts with admission");
  }
}

async function upsertUserRecordInTx(
  tx: PlatformStateTx,
  params: {
    readonly uid: string;
    readonly existingRecord: PlatformUserRecord | null;
    readonly effectiveSlug: string | null;
    readonly input: ParsedAccountUpsert;
    readonly agentStoreCells?: AgentStoreCellAllocationConfig | null;
  },
): Promise<UserRole | undefined> {
  const { uid, existingRecord, effectiveSlug, input, agentStoreCells } = params;
  if (input.admit && input.slug !== undefined) {
    await assertReservedAdmission(tx, uid, input.slug, existingRecord);
  }

  if (effectiveSlug !== null && (!existingRecord || (input.admit && !existingRecord.admitted))) {
    const agentStoreShardId = agentStoreCells
      ? await selectAgentStoreShardForAdmission(tx, {
          existingShardId: existingRecord?.agentStoreShardId,
          activeCellIds: agentStoreCells.activeCellIds,
          maxUsersPerCell: agentStoreCells.maxUsersPerCell,
        })
      : undefined;
    await tx.users.records.admit(uid, {
      slug: effectiveSlug,
      persona: input.persona ?? null,
      createdAt: SERVER_NOW,
      provisioningStartedAt: SERVER_NOW,
      ...(agentStoreShardId ? { agentStoreShardId } : {}),
    });
    return input.role;
  }
  if (!existingRecord) {
    await tx.users.records.create({ uid, createdAt: SERVER_NOW });
    return input.role;
  }

  const patch = buildUserPatch(existingRecord, input);
  if (patch !== null) {
    await tx.users.records.patch(uid, patch);
  }
  return undefined;
}

async function ensureUserAccountInTx(
  tx: PlatformStateTx,
  uid: string,
  existingAccount: PlatformUserAccount | null,
  effectiveSlug: string | null,
  effectiveEmail: string | null,
): Promise<void> {
  if (existingAccount !== null || effectiveSlug === null) return;
  try {
    await tx.users.accounts.create({
      uid,
      name: effectiveSlug,
      email: effectiveEmail ?? "",
      createdAt: SERVER_NOW,
    });
  } catch (error) {
    if (!(error instanceof AlreadyExistsError)) throw error;
  }
}

function mergeMetadataField<T>(incoming: T | undefined, prior: T | null | undefined): T | null {
  if (incoming !== undefined) return incoming;
  return prior ?? null;
}

function mergeAccountMetadata(
  input: ParsedAccountUpsert,
  priorMeta: ResolvedAccountMetadata | null,
  effectiveEmail: string | null,
  at: number,
  actor: string,
): ResolvedAccountMetadata {
  return {
    displayName: mergeMetadataField(input.displayName, priorMeta?.displayName),
    agentName: mergeMetadataField(input.agentName, priorMeta?.agentName),
    sizingKey: mergeMetadataField(input.sizingKey, priorMeta?.sizingKey),
    entitlements: mergeMetadataField(input.entitlements, priorMeta?.entitlements),
    planInputs: mergeMetadataField(input.planInputs, priorMeta?.planInputs),
    email: effectiveEmail,
    updatedAt: at,
    updatedBy: actor,
  };
}

async function upsertAccountInTransaction(
  tx: PlatformStateTx,
  params: {
    readonly uid: string;
    readonly input: ParsedAccountUpsert;
    readonly actor: string;
    readonly at: number;
    readonly metadataStore: ResolvedUserAccountStore;
    readonly agentStoreCells?: AgentStoreCellAllocationConfig | null;
  },
): Promise<{ readonly account: UpsertedUserAccount; readonly deferredRole: UserRole | undefined }> {
  const { uid, input, actor, at, metadataStore, agentStoreCells } = params;
  const [existingRecord, existingAccount] = await Promise.all([
    tx.users.records.get(uid),
    tx.users.accounts.get(uid),
  ]);
  const created = existingRecord === null && existingAccount === null;
  const priorMeta = metadataStore.get(uid);
  const effectiveSlug = firstDefined([input.slug, existingRecord?.slug, existingAccount?.name]);
  const effectiveEmail = firstDefined([input.email, existingAccount?.email, priorMeta?.email]);

  const deferredRole = await upsertUserRecordInTx(tx, {
    uid,
    existingRecord,
    effectiveSlug,
    input,
    agentStoreCells,
  });
  await ensureUserAccountInTx(tx, uid, existingAccount, effectiveSlug, effectiveEmail);

  const nextMeta = mergeAccountMetadata(input, priorMeta, effectiveEmail, at, actor);
  metadataStore.set(uid, nextMeta);

  return {
    deferredRole,
    account: {
      uid,
      slug: effectiveSlug,
      ...(input.admit ? { admitted: true as const } : {}),
      email: nextMeta.email,
      displayName: nextMeta.displayName,
      agentName: nextMeta.agentName,
      role: firstDefined([input.role, existingRecord?.role]),
      sizingKey: nextMeta.sizingKey,
      entitlements: nextMeta.entitlements,
      planInputs: nextMeta.planInputs,
      created,
      updatedAt: at,
    },
  };
}

async function handleGetUserAccount(
  deps: AdminAccountRouterDeps,
  metadataStore: ResolvedUserAccountStore,
  req: Request,
  res: Response,
): Promise<void> {
  const uid = extractUidParam(req);
  if (uid === "") {
    res.status(400).json({ error: "invalid_request", message: "uid is required" });
    return;
  }

  const [record, account] = await Promise.all([
    deps.store.users.records.get(uid),
    deps.store.users.accounts.get(uid),
  ]);
  const meta = metadataStore.get(uid);
  if (record === null && account === null && meta === null) {
    res.status(404).json({ error: "user_not_found", uid });
    return;
  }

  res.status(200).json(buildGetAccountResponse(uid, record, account, meta));
}

async function handlePutUserAccount(
  deps: AdminAccountRouterDeps,
  metadataStore: ResolvedUserAccountStore,
  now: () => number,
  req: Request,
  res: Response,
): Promise<void> {
  const uid = extractUidParam(req);
  if (uid === "") {
    res.status(400).json({ error: "invalid_request", message: "uid is required" });
    return;
  }

  const parsed = parseAccountUpsertBody(req.body);
  if (!parsed.ok) {
    res.status(400).json({ error: "invalid_request", message: parsed.message });
    return;
  }

  const actor = req.uid ?? "admin";
  const at = now();

  let result: UpsertedUserAccount;
  try {
    const txOut = await deps.store.transaction({ label: "admin.users.account.upsert" }, (tx) =>
      upsertAccountInTransaction(tx, {
        uid,
        input: parsed.value,
        actor,
        at,
        metadataStore,
        agentStoreCells: deps.agentStoreCells,
      }),
    );
    result = txOut.account;
    if (txOut.deferredRole !== undefined) {
      await deps.store.users.records.patch(uid, { role: txOut.deferredRole });
    }
  } catch (error) {
    if (error instanceof AgentStoreCellCapacityError) {
      res.status(503).json({ error: "agent_store_capacity_exhausted", message: error.message });
      return;
    }
    if (error instanceof AdmissionConflict) {
      res.status(409).json({ error: "conflict", field: "slug", message: error.message });
      return;
    }
    if (error instanceof DuplicateRecordError) {
      res.status(409).json({
        error: "conflict",
        field: error.lookup,
        message: `account ${error.lookup} is already taken`,
      });
      return;
    }
    throw error;
  }

  deps.log?.(`[glm-controller] admin account upsert uid=${uid} slug=${result.slug ?? "none"} created=${result.created}`);
  res.status(200).json(result);
}

export interface AdminAccountRouterDeps {
  readonly store: Pick<PlatformStateStore, "transaction" | "users">;
  readonly metadata?: ResolvedUserAccountStore;
  readonly agentStoreCells?: AgentStoreCellAllocationConfig | null;
  readonly now?: () => number;
  readonly log?: (msg: string) => void;
}

export function addAdminAccountRoutes(
  router: Router,
  deps: AdminAccountRouterDeps,
): ResolvedUserAccountStore {
  const metadataStore = deps.metadata ?? createResolvedUserAccountStore();
  const now = deps.now ?? Date.now;

  router.get("/users/:uid/account", async (req: Request, res: Response, next) => {
    try {
      await handleGetUserAccount(deps, metadataStore, req, res);
    } catch (error) {
      next(error);
    }
  });

  router.put("/users/:uid/account", async (req: Request, res: Response, next) => {
    try {
      await handlePutUserAccount(deps, metadataStore, now, req, res);
    } catch (error) {
      next(error);
    }
  });

  return metadataStore;
}
