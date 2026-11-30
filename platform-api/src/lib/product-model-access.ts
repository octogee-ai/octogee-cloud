import { readFile } from "node:fs/promises";
import type { ModelAccess } from "@octogee/shared/types/model-broker-usage";
import type { ContextFilePolicy, UserPolicy } from "@octogee/shared/types/user-entitlements";

export type ProductModelAccessReader = (uid: string) => Promise<ModelAccess>;

export interface RuntimeModelPolicy {
  resolvedPolicy: UserPolicy;
  contextTemplateKey: string;
  contextFilePolicy: ContextFilePolicy;
  inactive?: true;
}

export type RuntimeModelPoliciesReader = (uids: readonly string[]) => Promise<ReadonlyMap<string, RuntimeModelPolicy>>;

interface ProductModelAccess {
  readModelAccess: ProductModelAccessReader;
  readRuntimePolicies: RuntimeModelPoliciesReader;
}

const DEFAULT_TOKEN_PATH = "/var/run/secrets/product-model-access/token";
const POLICY_BATCH_SIZE = 100;
const TEMPLATE_KEY = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$/;
const CONTEXT_FILE = /^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$/;

function record(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? value as Record<string, unknown>
    : undefined;
}

function readModelAccess(value: unknown): ModelAccess {
  if (value !== "catalog" && value !== "house_only") {
    throw new Error("Invalid product model access response");
  }
  return value;
}

function spendLimit(value: unknown): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) {
    throw new Error("Invalid product model spend limit");
  }
  return value;
}

function templateKey(value: unknown): string {
  if (typeof value !== "string" || !TEMPLATE_KEY.test(value)) {
    throw new Error("Invalid product model context template");
  }
  return value;
}

function contextFiles(value: unknown): string[] {
  if (!Array.isArray(value) || !value.every((file: unknown) => typeof file === "string" && CONTEXT_FILE.test(file))) {
    throw new Error("Invalid product model context files");
  }
  return value;
}

function validateRuntimeLifecycle(inactive: unknown, policy: UserPolicy): true | undefined {
  if (inactive === undefined) return undefined;
  if (inactive !== true || policy.modelAccess !== "house_only" || policy.spendWeekUsd !== 0
      || policy.spendWindowUsd !== 0 || policy.toolAccess || policy.houseFallback) {
    throw new Error("Invalid inactive product runtime model policy");
  }
  return true;
}

function readRuntimePolicy(value: unknown): RuntimeModelPolicy {
  const policy = record(value);
  const resolved = record(policy?.resolvedPolicy);
  const context = record(policy?.contextFilePolicy);
  if (typeof resolved?.toolAccess !== "boolean" || typeof resolved.houseFallback !== "boolean") {
    throw new Error("Invalid product runtime model policy");
  }
  const resolvedPolicy: UserPolicy = {
    modelAccess: readModelAccess(resolved.modelAccess),
    spendWeekUsd: spendLimit(resolved.spendWeekUsd),
    spendWindowUsd: spendLimit(resolved.spendWindowUsd),
    toolAccess: resolved.toolAccess,
    houseFallback: resolved.houseFallback,
  };
  const inactive = validateRuntimeLifecycle(policy?.inactive, resolvedPolicy);
  return {
    resolvedPolicy,
    ...(inactive ? { inactive } : {}),
    contextTemplateKey: templateKey(policy?.contextTemplateKey),
    contextFilePolicy: { templateKey: templateKey(context?.templateKey), removedFiles: contextFiles(context?.removedFiles) },
  };
}

export function productModelAccessFromEnvironment(
  env: NodeJS.ProcessEnv = process.env,
): ProductModelAccess | undefined {
  const endpoint = env.PRODUCT_MODEL_ACCESS_URL?.trim();
  if (!endpoint) return undefined;
  const url = new URL(endpoint);
  if (!["https:", "http:"].includes(url.protocol) || url.username || url.password || url.search || url.hash) {
    throw new Error("Invalid PRODUCT_MODEL_ACCESS_URL");
  }
  const tokenPath = env.PRODUCT_MODEL_ACCESS_TOKEN_PATH ?? DEFAULT_TOKEN_PATH;

  async function lookup(body: { uid: string } | { uids: string[] }): Promise<Record<string, unknown> | undefined> {
    const token = (await readFile(tokenPath, "utf8")).trim();
    if (!token) throw new Error("Product model access token is unavailable");
    const response = await fetch(url, {
      method: "POST",
      headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
      body: JSON.stringify(body),
      redirect: "error",
      signal: AbortSignal.timeout(3000),
    });
    if (response.status !== 200) throw new Error(`Product model access returned HTTP ${response.status}`);
    return record(await response.json());
  }

  return {
    readModelAccess: async (uid) => readModelAccess((await lookup({ uid }))?.modelAccess),
    async readRuntimePolicies(uids) {
      const unique = [...new Set(uids)];
      const policies = new Map<string, RuntimeModelPolicy>();
      for (let start = 0; start < unique.length; start += POLICY_BATCH_SIZE) {
        const batch = unique.slice(start, start + POLICY_BATCH_SIZE);
        const response = record((await lookup({ uids: batch }))?.policies);
        if (!response || Object.keys(response).length !== batch.length || !batch.every((uid) => Object.hasOwn(response, uid))) {
          throw new Error("Product runtime model policy response does not match the requested users");
        }
        for (const uid of batch) policies.set(uid, readRuntimePolicy(response[uid]));
      }
      return policies;
    },
  };
}
