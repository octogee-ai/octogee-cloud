import type { Request, Response, Router } from "express";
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

function parseAccountUpsertBody(body: unknown): { ok: true; value: ParsedAccountUpsert } | { ok: false; message: string } {
  if (!isPlainObject(body)) {
    return { ok: false, message: "request body must be a JSON object" };
  }

  let slug: string | undefined;
  if (body.slug !== undefined) {
    const slugError = usernameValidationError(body.slug);
    if (slugError !== null) return { ok: false, message: `invalid slug: ${slugError}` };
    slug = body.slug as string;
  }

  let email: string | undefined;
  if (body.email !== undefined) {
    if (typeof body.email !== "string" || !isEmailAddress(body.email.trim())) {
      return { ok: false, message: "invalid email address" };
    }
    email = body.email.trim().toLowerCase();
  }

  let displayName: string | null | undefined;
  if (body.displayName !== undefined) {
    if (body.displayName !== null && typeof body.displayName !== "string") {
      return { ok: false, message: "displayName must be a string or null" };
    }
    displayName = body.displayName === null ? null : body.displayName.trim();
  }

  let agentName: string | null | undefined;
  if (body.agentName !== undefined) {
    if (body.agentName !== null && typeof body.agentName !== "string") {
      return { ok: false, message: "agentName must be a string or null" };
    }
    agentName = body.agentName === null ? null : body.agentName.trim();
  }

  let sizingKey: string | null | undefined;
  if (body.sizingKey !== undefined) {
    if (body.sizingKey !== null && (typeof body.sizingKey !== "string" || body.sizingKey.trim() === "")) {
      return { ok: false, message: "sizingKey must be a non-empty string or null" };
    }
    sizingKey = body.sizingKey === null ? null : body.sizingKey.trim();
  }

  let entitlements: Readonly<Record<string, unknown>> | null | undefined;
  if (body.entitlements !== undefined) {
    if (body.entitlements !== null && !isPlainObject(body.entitlements)) {
      return { ok: false, message: "entitlements must be a JSON object or null" };
    }
    entitlements = body.entitlements === null ? null : { ...body.entitlements };
  }

  let planInputs: Readonly<Record<string, unknown>> | null | undefined;
  if (body.planInputs !== undefined) {
    if (body.planInputs !== null && !isPlainObject(body.planInputs)) {
      return { ok: false, message: "planInputs must be a JSON object or null" };
    }
    planInputs = body.planInputs === null ? null : { ...body.planInputs };
  }

  let role: UserRole | undefined;
  if (body.role !== undefined) {
    if (body.role !== "user" && body.role !== "admin") {
      return { ok: false, message: 'role must be "user" or "admin"' };
    }
    role = body.role;
  }

  if (
    slug === undefined &&
    email === undefined &&
    displayName === undefined &&
    agentName === undefined &&
    sizingKey === undefined &&
    entitlements === undefined &&
    planInputs === undefined &&
    role === undefined
  ) {
    return { ok: false, message: "at least one account field must be provided" };
  }

  return {
    ok: true,
    value: {
      ...(slug !== undefined ? { slug } : {}),
      ...(email !== undefined ? { email } : {}),
      ...(displayName !== undefined ? { displayName } : {}),
      ...(agentName !== undefined ? { agentName } : {}),
      ...(sizingKey !== undefined ? { sizingKey } : {}),
      ...(entitlements !== undefined ? { entitlements } : {}),
      ...(planInputs !== undefined ? { planInputs } : {}),
      ...(role !== undefined ? { role } : {}),
    },
  };
}

export interface AdminAccountRouterDeps {
  readonly store: Pick<PlatformStateStore, "transaction" | "users">;
  readonly metadata?: ResolvedUserAccountStore;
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
      const uid = String(req.params.uid ?? "").trim();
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

      res.status(200).json({
        uid,
        slug: record?.slug ?? account?.name ?? null,
        email: meta?.email ?? account?.email ?? null,
        displayName: meta?.displayName ?? null,
        agentName: meta?.agentName ?? null,
        role: record?.role ?? null,
        sizingKey: meta?.sizingKey ?? null,
        entitlements: meta?.entitlements ?? null,
        planInputs: meta?.planInputs ?? null,
        updatedAt: meta?.updatedAt ?? record?.updatedAt ?? account?.createdAt ?? null,
      });
    } catch (error) {
      next(error);
    }
  });

  router.put("/users/:uid/account", async (req: Request, res: Response, next) => {
    try {
      const uid = String(req.params.uid ?? "").trim();
      if (uid === "") {
        res.status(400).json({ error: "invalid_request", message: "uid is required" });
        return;
      }

      const parsed = parseAccountUpsertBody(req.body);
      if (!parsed.ok) {
        res.status(400).json({ error: "invalid_request", message: parsed.message });
        return;
      }

      const input = parsed.value;
      const actor = req.uid ?? "admin";
      const at = now();

      let result: UpsertedUserAccount;
      let deferredRole: UserRole | undefined;
      try {
        result = await deps.store.transaction({ label: "admin.users.account.upsert" }, async (tx) => {
          const [existingRecord, existingAccount] = await Promise.all([
            tx.users.records.get(uid),
            tx.users.accounts.get(uid),
          ]);
          const created = existingRecord === null && existingAccount === null;
          const effectiveSlug = input.slug ?? existingRecord?.slug ?? existingAccount?.name ?? null;
          const effectiveEmail = input.email ?? existingAccount?.email ?? metadataStore.get(uid)?.email ?? null;

          if (existingRecord === null) {
            if (effectiveSlug !== null) {
              await tx.users.records.admit(uid, {
                slug: effectiveSlug,
                persona: null,
                createdAt: SERVER_NOW,
                provisioningStartedAt: SERVER_NOW,
              });
            } else {
              await tx.users.records.create({ uid, createdAt: SERVER_NOW });
            }
            if (input.role !== undefined) {
              deferredRole = input.role;
            }
          } else {
            const patch: UserPatch = {
              ...(input.slug !== undefined && input.slug !== existingRecord.slug ? { slug: input.slug } : {}),
              ...(input.role !== undefined && input.role !== existingRecord.role ? { role: input.role } : {}),
            };
            if (Object.keys(patch).length > 0) {
              await tx.users.records.patch(uid, patch);
            }
          }

          if (existingAccount === null && effectiveSlug !== null) {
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

          const priorMeta = metadataStore.get(uid);
          const nextMeta: ResolvedAccountMetadata = {
            displayName: input.displayName !== undefined ? input.displayName : (priorMeta?.displayName ?? null),
            agentName: input.agentName !== undefined ? input.agentName : (priorMeta?.agentName ?? null),
            sizingKey: input.sizingKey !== undefined ? input.sizingKey : (priorMeta?.sizingKey ?? null),
            entitlements: input.entitlements !== undefined ? input.entitlements : (priorMeta?.entitlements ?? null),
            planInputs: input.planInputs !== undefined ? input.planInputs : (priorMeta?.planInputs ?? null),
            email: effectiveEmail,
            updatedAt: at,
            updatedBy: actor,
          };
          metadataStore.set(uid, nextMeta);

          return {
            uid,
            slug: effectiveSlug,
            email: nextMeta.email,
            displayName: nextMeta.displayName,
            agentName: nextMeta.agentName,
            role: input.role ?? existingRecord?.role ?? null,
            sizingKey: nextMeta.sizingKey,
            entitlements: nextMeta.entitlements,
            planInputs: nextMeta.planInputs,
            created,
            updatedAt: at,
          };
        });
        if (deferredRole !== undefined) {
          await deps.store.users.records.patch(uid, { role: deferredRole });
        }
      } catch (error) {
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
    } catch (error) {
      next(error);
    }
  });

  return metadataStore;
}
