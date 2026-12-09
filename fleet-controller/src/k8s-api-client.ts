import { existsSync, readFileSync } from "node:fs";
import http from "node:http";
import https from "node:https";
import { createInterface } from "node:readline";
import { gunzipSync } from "node:zlib";

export const DEFAULT_SA_TOKEN_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/token";
export const DEFAULT_SA_CA_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt";
export const DEFAULT_SSA_FIELD_MANAGER = "octogee-fleet-controller";
export const APPLY_PATCH_JSON = "application/apply-patch+json";

export interface K8sInClusterConfig {
  readonly baseUrl: string;
  readonly readToken: () => string;
  readonly caCert?: string;
}

export interface K8sHttpRequest {
  readonly method: "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
  readonly path: string;
  readonly query?: Readonly<Record<string, string>>;
  readonly headers?: Readonly<Record<string, string>>;
  readonly body?: string;
  readonly signal?: AbortSignal;
  readonly timeoutMs?: number;
}

export interface K8sHttpResponse {
  readonly status: number;
  readonly headers: Readonly<Record<string, string | string[] | undefined>>;
  readonly body: string;
}

export interface K8sWatchStream {
  readonly lines: AsyncIterable<string>;
  readonly close: () => void;
}

export interface K8sTransport {
  request(req: K8sHttpRequest): Promise<K8sHttpResponse>;
  watch(req: Omit<K8sHttpRequest, "method" | "body">): Promise<K8sWatchStream>;
}

export interface K8sObjectMeta {
  name: string;
  namespace?: string;
  resourceVersion?: string;
  uid?: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  deletionTimestamp?: string;
  managedFields?: Array<{ manager?: string; operation?: string; fieldsV1?: unknown }>;
}

export interface K8sObject {
  apiVersion?: string;
  kind?: string;
  metadata: K8sObjectMeta;
  [key: string]: unknown;
}

export interface K8sList<T> {
  metadata?: { resourceVersion?: string };
  items: T[];
}

export interface K8sWatchEvent<T> {
  readonly type: "ADDED" | "MODIFIED" | "DELETED" | "BOOKMARK" | "ERROR";
  readonly object: T;
}

export class K8sApiError extends Error {
  constructor(
    readonly statusCode: number,
    readonly path: string,
    readonly body: string,
    readonly reason?: string,
  ) {
    const reasonSuffix = reason ? ` ${reason}` : "";
    super(`Kubernetes API ${path} failed (HTTP ${statusCode}${reasonSuffix}): ${body.slice(0, 300)}`);
    this.name = "K8sApiError";
  }
}

function createCachedTokenReader(tokenPath: string, refreshMs: number): () => string {
  let cachedToken = readFileSync(tokenPath, "utf8").trim();
  let cachedAt = Date.now();
  return () => {
    const now = Date.now();
    if (now - cachedAt >= refreshMs) {
      cachedToken = readFileSync(tokenPath, "utf8").trim();
      cachedAt = now;
    }
    return cachedToken;
  };
}

function formatK8sHost(host: string): string {
  return host.includes(":") && !host.startsWith("[") ? `[${host}]` : host;
}

export function loadInClusterK8sConfig(opts: {
  env?: NodeJS.ProcessEnv;
  tokenPath?: string;
  caPath?: string;
  tokenRefreshMs?: number;
} = {}): K8sInClusterConfig | null {
  const env = opts.env ?? process.env;
  const host = (env.KUBERNETES_SERVICE_HOST ?? "").trim();
  const tokenPath = opts.tokenPath ?? DEFAULT_SA_TOKEN_PATH;
  if (!host || !existsSync(tokenPath)) return null;
  const port = (env.KUBERNETES_SERVICE_PORT ?? "").trim() || "443";
  const caPath = opts.caPath ?? DEFAULT_SA_CA_PATH;
  const caCert = existsSync(caPath) ? readFileSync(caPath, "utf8") : undefined;
  return {
    baseUrl: `https://${formatK8sHost(host)}:${port}`,
    readToken: createCachedTokenReader(tokenPath, opts.tokenRefreshMs ?? 60_000),
    ...(caCert ? { caCert } : {}),
  };
}

function buildUrl(baseUrl: string, path: string, query?: Readonly<Record<string, string>>): URL {
  const url = new URL(path, baseUrl);
  if (query) {
    for (const [key, value] of Object.entries(query)) {
      url.searchParams.set(key, value);
    }
  }
  return url;
}

export function createNodeK8sTransport(config: K8sInClusterConfig): K8sTransport {
  const send = (
    method: K8sHttpRequest["method"],
    req: Omit<K8sHttpRequest, "method">,
    streaming: boolean,
  ): Promise<http.IncomingMessage> => {
    const url = buildUrl(config.baseUrl, req.path, req.query);
    const isHttps = url.protocol === "https:";
    const headers: Record<string, string> = {
      accept: "application/json",
      authorization: `Bearer ${config.readToken()}`,
      ...req.headers,
    };
    if (req.body !== undefined) {
      headers["content-length"] = String(Buffer.byteLength(req.body, "utf8"));
    }

    return new Promise<http.IncomingMessage>((resolve, reject) => {
      const options: https.RequestOptions = {
        protocol: url.protocol,
        hostname: url.hostname,
        port: url.port || (isHttps ? 443 : 80),
        path: `${url.pathname}${url.search}`,
        method,
        headers,
        signal: req.signal,
        ...(isHttps && config.caCert ? { ca: config.caCert } : {}),
      };
      const clientReq = (isHttps ? https : http).request(options, (res) => {
        resolve(res);
      });
      if (!streaming && req.timeoutMs && req.timeoutMs > 0) {
        clientReq.setTimeout(req.timeoutMs, () => {
          clientReq.destroy(new Error(`Kubernetes API request timed out after ${req.timeoutMs}ms`));
        });
      }
      clientReq.on("error", reject);
      if (req.body !== undefined) clientReq.write(req.body);
      clientReq.end();
    });
  };

  return {
    async request(req) {
      const res = await send(req.method, req, false);
      const chunks: Buffer[] = [];
      for await (const chunk of res) {
        chunks.push(typeof chunk === "string" ? Buffer.from(chunk) : (chunk as Buffer));
      }
      return {
        status: res.statusCode ?? 0,
        headers: res.headers,
        body: Buffer.concat(chunks).toString("utf8"),
      };
    },

    async watch(req) {
      const res = await send("GET", req, true);
      const status = res.statusCode ?? 0;
      if (status < 200 || status >= 300) {
        const chunks: Buffer[] = [];
        for await (const chunk of res) {
          chunks.push(typeof chunk === "string" ? Buffer.from(chunk) : (chunk as Buffer));
        }
        const body = Buffer.concat(chunks).toString("utf8");
        throw parseApiError(status, req.path, body);
      }
      const rl = createInterface({ input: res, crlfDelay: Infinity });
      const close = () => {
        rl.close();
        res.destroy();
      };
      req.signal?.addEventListener("abort", close, { once: true });
      return {
        lines: rl,
        close,
      };
    },
  };
}

function parseApiError(status: number, path: string, body: string): K8sApiError {
  let reason: string | undefined;
  try {
    const parsed = JSON.parse(body) as { reason?: unknown };
    if (typeof parsed.reason === "string") reason = parsed.reason;
  } catch {
    reason = undefined;
  }
  return new K8sApiError(status, path, body, reason);
}

export interface K8sApiClient {
  get<T>(path: string, signal?: AbortSignal): Promise<T | null>;
  list<T>(path: string, query?: Readonly<Record<string, string>>, signal?: AbortSignal): Promise<K8sList<T>>;
  create<T>(path: string, body: unknown, signal?: AbortSignal): Promise<T>;
  replace<T>(path: string, body: unknown, signal?: AbortSignal): Promise<T>;
  serverSideApply<T>(
    path: string,
    body: unknown,
    opts?: { fieldManager?: string; force?: boolean; signal?: AbortSignal },
  ): Promise<T>;
  delete(path: string, signal?: AbortSignal): Promise<boolean>;
  watch<T>(
    path: string,
    query: Readonly<Record<string, string>>,
    onEvent: (event: K8sWatchEvent<T>) => void,
    signal?: AbortSignal,
  ): Promise<void>;
}

export function createK8sApiClient(
  transport: K8sTransport,
  opts?: { requestTimeoutMs?: number },
): K8sApiClient {
  const timeoutMs = opts?.requestTimeoutMs ?? 30_000;

  const jsonRequest = async <T>(req: K8sHttpRequest): Promise<T> => {
    const res = await transport.request({ timeoutMs, ...req });
    if (res.status < 200 || res.status >= 300) {
      throw parseApiError(res.status, req.path, res.body);
    }
    return (res.body ? JSON.parse(res.body) : {}) as T;
  };

  return {
    async get<T>(path: string, signal?: AbortSignal): Promise<T | null> {
      const res = await transport.request({ method: "GET", path, timeoutMs, signal });
      if (res.status === 404) return null;
      if (res.status < 200 || res.status >= 300) throw parseApiError(res.status, path, res.body);
      return JSON.parse(res.body) as T;
    },

    list<T>(path: string, query?: Readonly<Record<string, string>>, signal?: AbortSignal): Promise<K8sList<T>> {
      return jsonRequest<K8sList<T>>({ method: "GET", path, query, signal });
    },

    create<T>(path: string, body: unknown, signal?: AbortSignal): Promise<T> {
      return jsonRequest<T>({
        method: "POST",
        path,
        headers: { "content-type": "application/json" },
        body: JSON.stringify(body),
        signal,
      });
    },

    replace<T>(path: string, body: unknown, signal?: AbortSignal): Promise<T> {
      return jsonRequest<T>({
        method: "PUT",
        path,
        headers: { "content-type": "application/json" },
        body: JSON.stringify(body),
        signal,
      });
    },

    serverSideApply<T>(
      path: string,
      body: unknown,
      applyOpts?: { fieldManager?: string; force?: boolean; signal?: AbortSignal },
    ): Promise<T> {
      const fieldManager = applyOpts?.fieldManager ?? DEFAULT_SSA_FIELD_MANAGER;
      const force = applyOpts?.force ?? true;
      return jsonRequest<T>({
        method: "PATCH",
        path,
        query: { fieldManager, force: force ? "true" : "false" },
        headers: { "content-type": APPLY_PATCH_JSON },
        body: JSON.stringify(body),
        signal: applyOpts?.signal,
      });
    },

    async delete(path: string, signal?: AbortSignal): Promise<boolean> {
      const res = await transport.request({ method: "DELETE", path, timeoutMs, signal });
      if (res.status === 404) return false;
      if (res.status < 200 || res.status >= 300) throw parseApiError(res.status, path, res.body);
      return true;
    },

    async watch<T>(
      path: string,
      query: Readonly<Record<string, string>>,
      onEvent: (event: K8sWatchEvent<T>) => void,
      signal?: AbortSignal,
    ): Promise<void> {
      const stream = await transport.watch({
        path,
        query: { ...query, watch: "true" },
        signal,
      });
      try {
        for await (const rawLine of stream.lines) {
          if (signal?.aborted) break;
          const line = rawLine.trim();
          if (line.length === 0) continue;
          const event = JSON.parse(line) as K8sWatchEvent<T>;
          onEvent(event);
        }
      } finally {
        stream.close();
      }
    },
  };
}

const KIND_PLURALS: Readonly<Record<string, string>> = {
  ConfigMap: "configmaps",
  Secret: "secrets",
  Service: "services",
  ServiceAccount: "serviceaccounts",
  Pod: "pods",
  PersistentVolumeClaim: "persistentvolumeclaims",
  Deployment: "deployments",
  StatefulSet: "statefulsets",
  ReplicaSet: "replicasets",
  Ingress: "ingresses",
  NetworkPolicy: "networkpolicies",
  PodDisruptionBudget: "poddisruptionbudgets",
  Job: "jobs",
  CronJob: "cronjobs",
  Role: "roles",
  RoleBinding: "rolebindings",
  HorizontalPodAutoscaler: "horizontalpodautoscalers",
  Lease: "leases",
  BackendConfig: "backendconfigs",
  ManagedCertificate: "managedcertificates",
};

export function k8sResourcePath(manifest: K8sObject, defaultNamespace: string): string {
  const apiVersion = manifest.apiVersion ?? "v1";
  const kind = manifest.kind ?? "";
  const plural = KIND_PLURALS[kind] ?? `${kind.toLowerCase()}s`;
  const namespace = manifest.metadata.namespace ?? defaultNamespace;
  const name = manifest.metadata.name;
  const prefix = apiVersion.includes("/") ? `/apis/${apiVersion}` : `/api/${apiVersion}`;
  return `${prefix}/namespaces/${encodeURIComponent(namespace)}/${plural}/${encodeURIComponent(name)}`;
}

function stripYamlComment(line: string): string {
  let inSingle = false;
  let inDouble = false;
  let escaped = false;
  for (let i = 0; i < line.length; i += 1) {
    const ch = line[i]!;
    if (escaped) {
      escaped = false;
      continue;
    }
    if (inDouble && ch === "\\") {
      escaped = true;
      continue;
    }
    if (!inDouble && ch === "'") {
      inSingle = !inSingle;
      continue;
    }
    if (!inSingle && ch === '"') {
      inDouble = !inDouble;
      continue;
    }
    if (!inSingle && !inDouble && ch === "#" && (i === 0 || /\s/.test(line[i - 1]!))) {
      return line.slice(0, i).trimEnd();
    }
  }
  return line.trimEnd();
}

const BLOCK_SCALAR_HEADER = /^([|>])(?:([+-])(\d+)?|(\d+)([+-])?)?$/;

function isBlockScalarHeader(value: string): boolean {
  return BLOCK_SCALAR_HEADER.test(value);
}

function isSequenceLine(text: string): boolean {
  return text === "-" || text.startsWith("- ");
}

function parseYamlFlow(text: string): unknown {
  let pos = 0;
  const skipWs = () => {
    while (pos < text.length && /\s/.test(text[pos]!)) pos += 1;
  };
  const parseString = (quote: '"' | "'"): string => {
    const start = pos;
    pos += 1;
    let escaped = false;
    while (pos < text.length) {
      const ch = text[pos]!;
      if (quote === '"') {
        if (escaped) {
          escaped = false;
          pos += 1;
          continue;
        }
        if (ch === "\\") {
          escaped = true;
          pos += 1;
          continue;
        }
        if (ch === '"') {
          pos += 1;
          return JSON.parse(text.slice(start, pos)) as string;
        }
      } else if (ch === "'") {
        if (text[pos + 1] === "'") {
          pos += 2;
          continue;
        }
        pos += 1;
        return text.slice(start + 1, pos - 1).replace(/''/g, "'");
      }
      pos += 1;
    }
    return text.slice(start);
  };
  const parsePlain = (stopChars: string): unknown => {
    const start = pos;
    while (pos < text.length && !stopChars.includes(text[pos]!)) {
      if (text[pos] === ":" && stopChars.includes(":") && (pos + 1 === text.length || /[\s,}\]]/.test(text[pos + 1]!))) {
        break;
      }
      pos += 1;
    }
    return parseYamlScalarPrimitive(text.slice(start, pos).trim());
  };
  const parseValue = (stopChars: string): unknown => {
    skipWs();
    if (pos >= text.length) return null;
    const ch = text[pos]!;
    if (ch === "[") return parseSeq();
    if (ch === "{") return parseMap();
    if (ch === '"' || ch === "'") return parseString(ch);
    return parsePlain(stopChars);
  };
  const parseSeq = (): unknown[] => {
    pos += 1;
    const result: unknown[] = [];
    for (;;) {
      skipWs();
      if (pos >= text.length) break;
      if (text[pos] === "]") {
        pos += 1;
        break;
      }
      result.push(parseValue(",]"));
      skipWs();
      if (text[pos] === ",") pos += 1;
      else if (text[pos] === "]") {
        pos += 1;
        break;
      } else {
        break;
      }
    }
    return result;
  };
  const parseMap = (): Record<string, unknown> => {
    pos += 1;
    const result: Record<string, unknown> = {};
    for (;;) {
      skipWs();
      if (pos >= text.length) break;
      if (text[pos] === "}") {
        pos += 1;
        break;
      }
      const rawKey = text[pos] === '"' || text[pos] === "'"
        ? parseString(text[pos] as '"' | "'")
        : String(parsePlain(":,}"));
      skipWs();
      if (text[pos] === ":") {
        pos += 1;
        result[rawKey] = parseValue(",}");
      } else {
        result[rawKey] = null;
      }
      skipWs();
      if (text[pos] === ",") pos += 1;
      else if (text[pos] === "}") {
        pos += 1;
        break;
      } else {
        break;
      }
    }
    return result;
  };
  return parseValue("");
}

function parseYamlScalarPrimitive(trimmed: string): unknown {
  if (trimmed === "" || trimmed === "null" || trimmed === "~") return null;
  if (trimmed === "true") return true;
  if (trimmed === "false") return false;
  if (trimmed.startsWith('"') && trimmed.endsWith('"')) {
    return JSON.parse(trimmed);
  }
  if (trimmed.startsWith("'") && trimmed.endsWith("'")) {
    return trimmed.slice(1, -1).replace(/''/g, "'");
  }
  if (/^-?(?:0|[1-9]\d*)(?:\.\d+)?$/.test(trimmed)) {
    return Number(trimmed);
  }
  return trimmed;
}

function parseYamlScalar(raw: string): unknown {
  const trimmed = raw.trim();
  if (trimmed === "{}") return {};
  if (trimmed === "[]") return [];
  if ((trimmed.startsWith("{") && trimmed.endsWith("}")) || (trimmed.startsWith("[") && trimmed.endsWith("]"))) {
    try {
      return JSON.parse(trimmed);
    } catch {
      return parseYamlFlow(trimmed);
    }
  }
  return parseYamlScalarPrimitive(trimmed);
}

function unquoteYamlKey(key: string): string {
  if (key.startsWith('"') && key.endsWith('"')) return JSON.parse(key) as string;
  if (key.startsWith("'") && key.endsWith("'")) return key.slice(1, -1).replace(/''/g, "'");
  return key;
}

function splitKeyValue(content: string): [string, string] | null {
  let inSingle = false;
  let inDouble = false;
  for (let i = 0; i < content.length; i += 1) {
    const ch = content[i]!;
    if (ch === "'" && !inDouble) inSingle = !inSingle;
    else if (ch === '"' && !inSingle) inDouble = !inDouble;
    else if (!inSingle && !inDouble && ch === ":" && (i + 1 === content.length || content[i + 1] === " ")) {
      const key = content.slice(0, i).trim();
      return [unquoteYamlKey(key), content.slice(i + 1).trim()];
    }
  }
  return null;
}

interface YamlLine {
  readonly indent: number;
  readonly text: string;
  readonly raw: string;
  readonly isBlank: boolean;
}

function nextContentIndex(lines: readonly YamlLine[], start: number): number {
  let index = start;
  while (index < lines.length && lines[index]!.isBlank) index += 1;
  return index;
}

function joinFoldedScalarLines(collected: ReadonlyArray<string | null>): string {
  const parts: string[] = [];
  for (const entry of collected) {
    if (entry === null) {
      parts.push("\n");
      continue;
    }
    if (parts.length > 0 && parts[parts.length - 1] !== "\n") parts.push(" ");
    parts.push(entry);
  }
  return parts.join("");
}

function collectBlockScalarLines(
  lines: readonly YamlLine[],
  start: number,
  parentIndent: number,
  explicitIndent: string | undefined,
): { collected: Array<string | null>; nextIndex: number; trailingBlankCount: number } {
  const collected: Array<string | null> = [];
  let index = start;
  let blockIndent: number | null = explicitIndent ? parentIndent + Number.parseInt(explicitIndent, 10) : null;
  while (index < lines.length) {
    const line = lines[index]!;
    if (line.raw.trim().length === 0) {
      collected.push(null);
      index += 1;
      continue;
    }
    const rawIndent = line.raw.length - line.raw.trimStart().length;
    if (rawIndent <= parentIndent) break;
    blockIndent ??= rawIndent;
    collected.push(line.raw.slice(Math.min(blockIndent, line.raw.length)));
    index += 1;
  }
  let trailingBlankCount = 0;
  while (collected.length > 0 && collected[collected.length - 1] === null) {
    collected.pop();
    trailingBlankCount += 1;
  }
  return { collected, nextIndex: index, trailingBlankCount };
}

function readBlockScalar(
  lines: readonly YamlLine[],
  start: number,
  parentIndent: number,
  indicator: string,
): [string, number] {
  const match = BLOCK_SCALAR_HEADER.exec(indicator);
  const folded = match?.[1] === ">";
  const chomp = match?.[2] ?? match?.[5] ?? "";
  const { collected, nextIndex, trailingBlankCount } = collectBlockScalarLines(
    lines,
    start,
    parentIndent,
    match?.[3] ?? match?.[4],
  );
  const body = folded ? joinFoldedScalarLines(collected) : collected.map((entry) => entry ?? "").join("\n");
  if (chomp === "-") return [body, nextIndex];
  if (chomp === "+") return [`${body}\n${"\n".repeat(trailingBlankCount)}`, nextIndex];
  return [collected.length > 0 ? `${body}\n` : "", nextIndex];
}

function parseSequenceMappingValue(
  lines: readonly YamlLine[],
  start: number,
  itemIndent: number,
  val: string,
): [unknown, number] {
  if (isBlockScalarHeader(val)) return readBlockScalar(lines, start, itemIndent, val);
  if (val !== "") return [parseYamlScalar(val), start];
  const lookahead = nextContentIndex(lines, start);
  const nextLine = lookahead < lines.length ? lines[lookahead]! : null;
  const hasNested = nextLine !== null && (
    nextLine.indent > itemIndent || (nextLine.indent === itemIndent && isSequenceLine(nextLine.text))
  );
  return hasNested ? parseYamlBlock(lines, lookahead, nextLine.indent) : [null, start];
}

function parseSequenceItem(
  lines: readonly YamlLine[],
  index: number,
  seqIndent: number,
  remainder: string,
): [unknown, number] {
  if (remainder === "") return parseYamlBlock(lines, index + 1, seqIndent + 1);
  if (isBlockScalarHeader(remainder)) return readBlockScalar(lines, index + 1, seqIndent, remainder);
  const kv = splitKeyValue(remainder);
  if (!kv) return [parseYamlScalar(remainder), index + 1];
  const [key, val] = kv;
  const itemIndent = seqIndent + 2;
  const [parsedVal, afterVal] = parseSequenceMappingValue(lines, index + 1, itemIndent, val);
  const obj: Record<string, unknown> = { [key]: parsedVal };
  const restIndex = nextContentIndex(lines, afterVal);
  if (restIndex < lines.length && lines[restIndex]!.indent >= itemIndent) {
    const [rest, nextIdx] = parseYamlMapping(lines, restIndex, itemIndent);
    Object.assign(obj, rest);
    return [obj, nextIdx];
  }
  return [obj, afterVal];
}

function parseYamlSequence(lines: readonly YamlLine[], firstIndex: number, seqIndent: number): [unknown[], number] {
  const arr: unknown[] = [];
  let index = firstIndex;
  while (index < lines.length) {
    index = nextContentIndex(lines, index);
    if (index >= lines.length) break;
    const line = lines[index]!;
    if (line.indent !== seqIndent || !isSequenceLine(line.text)) break;
    const remainder = line.text === "-" ? "" : line.text.slice(2).trim();
    const [item, nextIndex] = parseSequenceItem(lines, index, seqIndent, remainder);
    arr.push(item);
    index = nextIndex;
  }
  return [arr, index];
}

function parseYamlBlock(lines: readonly YamlLine[], start: number, minIndent: number): [unknown, number] {
  const firstIndex = nextContentIndex(lines, start);
  if (firstIndex >= lines.length) return [null, firstIndex];
  const first = lines[firstIndex]!;
  if (first.indent < minIndent) return [null, firstIndex];
  return isSequenceLine(first.text)
    ? parseYamlSequence(lines, firstIndex, first.indent)
    : parseYamlMapping(lines, firstIndex, first.indent);
}

function parseYamlMapping(
  lines: readonly YamlLine[],
  start: number,
  mapIndent: number,
): [Record<string, unknown>, number] {
  const obj: Record<string, unknown> = {};
  let index = start;
  while (index < lines.length) {
    index = nextContentIndex(lines, index);
    if (index >= lines.length) break;
    const line = lines[index]!;
    if (line.indent !== mapIndent) break;
    if (isSequenceLine(line.text)) break;
    const kv = splitKeyValue(line.text);
    if (!kv) {
      index += 1;
      continue;
    }
    const [key, val] = kv;
    index += 1;
    if (isBlockScalarHeader(val)) {
      const [scalar, nextIdx] = readBlockScalar(lines, index, mapIndent, val);
      obj[key] = scalar;
      index = nextIdx;
    } else if (val === "") {
      const lookahead = nextContentIndex(lines, index);
      if (
        lookahead < lines.length &&
        (lines[lookahead]!.indent > mapIndent ||
          (lines[lookahead]!.indent === mapIndent && isSequenceLine(lines[lookahead]!.text)))
      ) {
        const [nested, nextIdx] = parseYamlBlock(lines, lookahead, lines[lookahead]!.indent);
        obj[key] = nested;
        index = nextIdx;
      } else {
        obj[key] = null;
      }
    } else {
      obj[key] = parseYamlScalar(val);
    }
  }
  return [obj, index];
}

function parseSingleYamlDocument(docText: string): unknown {
  const trimmed = docText.trim();
  if (trimmed.length === 0 || trimmed === "...") return null;
  if (trimmed.startsWith("{") || trimmed.startsWith("[")) {
    return parseYamlScalar(trimmed);
  }
  const lines: YamlLine[] = [];
  for (const rawLine of docText.split(/\r?\n/)) {
    if (rawLine.trim() === "...") break;
    const stripped = stripYamlComment(rawLine);
    const trimmedLine = stripped.trim();
    const isBlank = trimmedLine.length === 0;
    const indent = isBlank ? -1 : stripped.length - stripped.trimStart().length;
    lines.push({ indent, text: trimmedLine, raw: rawLine, isBlank });
  }
  const firstIndex = nextContentIndex(lines, 0);
  if (firstIndex >= lines.length) return null;
  const [value] = parseYamlBlock(lines, firstIndex, lines[firstIndex]!.indent);
  return value;
}

export function parseRenderedManifests(text: string): K8sObject[] {
  const docs = text.split(/^---\s*$/m);
  const manifests: K8sObject[] = [];
  for (const doc of docs) {
    const parsed = parseSingleYamlDocument(doc);
    if (parsed !== null && typeof parsed === "object" && !Array.isArray(parsed)) {
      const candidate = parsed as Partial<K8sObject>;
      if (typeof candidate.kind === "string" && candidate.metadata && typeof candidate.metadata.name === "string") {
        manifests.push(candidate as K8sObject);
      }
    }
  }
  return manifests;
}

export async function applyManifestsServerSide(
  client: K8sApiClient,
  manifests: readonly K8sObject[],
  opts: {
    defaultNamespace: string;
    fieldManager?: string;
    force?: boolean;
    concurrency?: number;
    signal?: AbortSignal;
  },
): Promise<number> {
  if (manifests.length === 0) return 0;
  const concurrency = Math.max(1, Math.min(opts.concurrency ?? 8, manifests.length));
  let nextIndex = 0;
  let applied = 0;
  const workers = Array.from({ length: concurrency }, async () => {
    while (!opts.signal?.aborted) {
      const index = nextIndex;
      if (index >= manifests.length) return;
      nextIndex = index + 1;
      const manifest = manifests[index]!;
      const path = k8sResourcePath(manifest, opts.defaultNamespace);
      await client.serverSideApply(path, manifest, {
        fieldManager: opts.fieldManager ?? DEFAULT_SSA_FIELD_MANAGER,
        force: opts.force ?? true,
        signal: opts.signal,
      });
      applied += 1;
    }
  });
  await Promise.all(workers);
  return applied;
}

export interface K8sResourceInformer<T extends K8sObject> {
  get(name: string): T | undefined;
  list(): T[];
  hasSynced(): boolean;
  waitForSync(signal?: AbortSignal): Promise<void>;
  upsertLocal(item: T): void;
  subscribe(listener: (event: K8sWatchEvent<T>) => void): () => void;
  stop(): void;
}

export interface K8sResourceInformerOpts {
  readonly client: K8sApiClient;
  readonly path: string;
  readonly query?: Readonly<Record<string, string>>;
  readonly initialRetryMs?: number;
  readonly maxRetryMs?: number;
  readonly log: (message: string) => void;
}

function sleepWithAbort(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

export function createK8sResourceInformer<T extends K8sObject>(
  opts: K8sResourceInformerOpts,
): K8sResourceInformer<T> {
  const items = new Map<string, T>();
  const listeners = new Set<(event: K8sWatchEvent<T>) => void>();
  const abortController = new AbortController();
  const initialRetryMs = opts.initialRetryMs ?? 250;
  const maxRetryMs = opts.maxRetryMs ?? 10_000;
  let synced = false;
  let resourceVersion = "";
  let resolveSync!: () => void;
  const syncedPromise = new Promise<void>((resolve) => {
    resolveSync = resolve;
  });

  const emit = (event: K8sWatchEvent<T>) => {
    for (const listener of listeners) {
      try {
        listener(event);
      } catch (error) {
        opts.log(`[k8s-informer] listener error on ${opts.path}: ${error instanceof Error ? error.message : String(error)}`);
      }
    }
  };

  const applyWatchEvent = (event: K8sWatchEvent<T>, markRelist: () => void) => {
    if (event.type === "ERROR") {
      const statusObj = event.object as unknown as { code?: number };
      if (statusObj?.code === 410) markRelist();
      return;
    }
    const obj = event.object;
    if (obj?.metadata?.resourceVersion) resourceVersion = obj.metadata.resourceVersion;
    if (event.type === "BOOKMARK") return;
    const name = obj?.metadata?.name;
    if (!name) return;
    if (event.type === "DELETED") items.delete(name);
    else items.set(name, obj);
    emit(event);
  };

  const syncFromList = async (): Promise<boolean> => {
    const listed = await opts.client.list<T>(opts.path, opts.query, abortController.signal);
    if (abortController.signal.aborted) return false;
    items.clear();
    for (const item of listed.items) {
      if (item?.metadata?.name) items.set(item.metadata.name, item);
    }
    resourceVersion = listed.metadata?.resourceVersion ?? "";
    if (!synced) {
      synced = true;
      resolveSync();
    }
    return true;
  };

  const watchUntilRelist = async (): Promise<void> => {
    while (!abortController.signal.aborted) {
      let needsRelist = false;
      await opts.client.watch<T>(
        opts.path,
        { ...(opts.query ?? {}), ...(resourceVersion ? { resourceVersion } : {}), allowWatchBookmarks: "true" },
        (event) => applyWatchEvent(event, () => { needsRelist = true; }),
        abortController.signal,
      );
      if (needsRelist) return;
    }
  };

  const run = async () => {
    let retryMs = initialRetryMs;
    while (!abortController.signal.aborted) {
      try {
        if (!await syncFromList()) return;
        retryMs = initialRetryMs;
        await watchUntilRelist();
      } catch (error) {
        if (abortController.signal.aborted) return;
        if (error instanceof K8sApiError && error.statusCode === 410) {
          resourceVersion = "";
          continue;
        }
        opts.log(`[k8s-informer] watch ${opts.path} error: ${error instanceof Error ? error.message : String(error)}`);
        await sleepWithAbort(retryMs, abortController.signal);
        retryMs = Math.min(retryMs * 2, maxRetryMs);
      }
    }
  };

  void run();

  return {
    get: (name) => items.get(name),
    list: () => [...items.values()],
    hasSynced: () => synced,
    waitForSync: async (signal) => {
      if (synced) return;
      if (!signal) {
        await syncedPromise;
        return;
      }
      if (signal.aborted) throw signal.reason ?? new Error("aborted");
      await new Promise<void>((resolve, reject) => {
        const onAbort = () => reject(signal.reason ?? new Error("aborted"));
        signal.addEventListener("abort", onAbort, { once: true });
        void syncedPromise.then(() => {
          signal.removeEventListener("abort", onAbort);
          resolve();
        });
      });
    },
    upsertLocal: (item) => {
      if (item?.metadata?.name) items.set(item.metadata.name, item);
    },
    subscribe: (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    stop: () => {
      abortController.abort();
      listeners.clear();
    },
  };
}

export interface DecodedHelmRelease {
  readonly name: string;
  readonly version: number;
  readonly status: string;
  readonly config: Record<string, unknown>;
  readonly manifest: string;
}

function isGzipBuffer(buf: Buffer): boolean {
  return buf.length >= 2 && buf[0] === 0x1f && buf[1] === 0x8b;
}

function asPlainObject(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}

export function decodeHelmReleaseSecret(secret: K8sObject): DecodedHelmRelease | null {
  const data = secret.data as Record<string, unknown> | undefined;
  const raw = data?.release;
  if (typeof raw !== "string" || raw.length === 0) return null;
  try {
    const outer = Buffer.from(raw, "base64");
    const gzipped = isGzipBuffer(outer) ? outer : Buffer.from(outer.toString("utf8"), "base64");
    const jsonBuffer = isGzipBuffer(gzipped) ? gunzipSync(gzipped) : gzipped;
    const parsed = JSON.parse(jsonBuffer.toString("utf8")) as {
      name?: unknown;
      version?: unknown;
      info?: { status?: unknown };
      config?: unknown;
      manifest?: unknown;
    };
    if (typeof parsed.name !== "string" || typeof parsed.version !== "number") return null;
    const status = typeof parsed.info?.status === "string"
      ? parsed.info.status
      : (secret.metadata.labels?.status ?? "unknown");
    return {
      name: parsed.name,
      version: parsed.version,
      status,
      config: asPlainObject(parsed.config),
      manifest: typeof parsed.manifest === "string" ? parsed.manifest : "",
    };
  } catch {
    return null;
  }
}

export interface FleetK8sInformerCache {
  readonly client: K8sApiClient;
  readonly namespace: string;
  hasSynced(): boolean;
  waitForSync(signal?: AbortSignal): Promise<void>;
  getConfigMap(name: string): K8sObject | undefined;
  getIngress(name: string): K8sObject | undefined;
  upsertCachedIngress(ingress: K8sObject): void;
  listHelmReleases(prefix?: string): DecodedHelmRelease[];
  getHelmRelease(releaseName: string): DecodedHelmRelease | null;
  listGatewayPods(gatewayId?: string): K8sObject[];
  listGatewayDeployments(releaseName?: string): K8sObject[];
  stop(): void;
}

export function createFleetK8sInformerCache(opts: {
  client: K8sApiClient;
  namespace: string;
  log: (message: string) => void;
}): FleetK8sInformerCache {
  const ns = encodeURIComponent(opts.namespace);
  const secrets = createK8sResourceInformer<K8sObject>({
    client: opts.client,
    path: `/api/v1/namespaces/${ns}/secrets`,
    query: { labelSelector: "owner=helm" },
    log: opts.log,
  });
  const configMaps = createK8sResourceInformer<K8sObject>({
    client: opts.client,
    path: `/api/v1/namespaces/${ns}/configmaps`,
    log: opts.log,
  });
  const ingresses = createK8sResourceInformer<K8sObject>({
    client: opts.client,
    path: `/apis/networking.k8s.io/v1/namespaces/${ns}/ingresses`,
    log: opts.log,
  });
  const pods = createK8sResourceInformer<K8sObject>({
    client: opts.client,
    path: `/api/v1/namespaces/${ns}/pods`,
    query: { labelSelector: "app=octogee-gateway" },
    log: opts.log,
  });
  const deployments = createK8sResourceInformer<K8sObject>({
    client: opts.client,
    path: `/apis/apps/v1/namespaces/${ns}/deployments`,
    query: { labelSelector: "app=octogee-gateway" },
    log: opts.log,
  });

  const decodedCache = new Map<string, { rv: string; release: DecodedHelmRelease }>();
  const unsubscribeSecrets = secrets.subscribe((event) => {
    if (event.type === "DELETED" && event.object?.metadata?.name) {
      decodedCache.delete(event.object.metadata.name);
    }
  });

  const decodeSecretCached = (secret: K8sObject): DecodedHelmRelease | null => {
    const key = secret.metadata.name;
    const rv = secret.metadata.resourceVersion ?? "";
    if (rv !== "") {
      const cached = decodedCache.get(key);
      if (cached && cached.rv === rv) return cached.release;
    }
    const decoded = decodeHelmReleaseSecret(secret);
    if (decoded && rv !== "") decodedCache.set(key, { rv, release: decoded });
    else if (!decoded) decodedCache.delete(key);
    return decoded;
  };

  const pruneDecodedCache = (liveSecrets: readonly K8sObject[]) => {
    if (decodedCache.size <= liveSecrets.length) return;
    const liveNames = new Set(liveSecrets.map((secret) => secret.metadata.name));
    for (const key of decodedCache.keys()) {
      if (!liveNames.has(key)) decodedCache.delete(key);
    }
  };

  const latestReleasesByName = (prefix?: string): Map<string, DecodedHelmRelease> => {
    const liveSecrets = secrets.list();
    pruneDecodedCache(liveSecrets);
    const latest = new Map<string, DecodedHelmRelease>();
    for (const secret of liveSecrets) {
      const labelName = secret.metadata.labels?.name;
      if (prefix && labelName && !labelName.startsWith(prefix)) continue;
      const decoded = decodeSecretCached(secret);
      if (!decoded) continue;
      if (prefix && !decoded.name.startsWith(prefix)) continue;
      const prev = latest.get(decoded.name);
      if (!prev || decoded.version > prev.version) {
        latest.set(decoded.name, decoded);
      }
    }
    return latest;
  };

  return {
    client: opts.client,
    namespace: opts.namespace,
    hasSynced: () =>
      secrets.hasSynced() &&
      configMaps.hasSynced() &&
      ingresses.hasSynced() &&
      pods.hasSynced() &&
      deployments.hasSynced(),
    waitForSync: async (signal) => {
      await Promise.all([
        secrets.waitForSync(signal),
        configMaps.waitForSync(signal),
        ingresses.waitForSync(signal),
        pods.waitForSync(signal),
        deployments.waitForSync(signal),
      ]);
    },
    getConfigMap: (name) => configMaps.get(name),
    getIngress: (name) => ingresses.get(name),
    upsertCachedIngress: (ingress) => ingresses.upsertLocal(ingress),
    listHelmReleases: (prefix) => [...latestReleasesByName(prefix).values()],
    getHelmRelease: (releaseName) => {
      let best: DecodedHelmRelease | null = null;
      for (const secret of secrets.list()) {
        const labelName = secret.metadata.labels?.name;
        if (labelName && labelName !== releaseName) continue;
        const decoded = decodeSecretCached(secret);
        if (!decoded || decoded.name !== releaseName) continue;
        if (!best || decoded.version > best.version) best = decoded;
      }
      return best;
    },
    listGatewayPods: (gatewayId) => {
      const all = pods.list();
      if (!gatewayId) return all;
      return all.filter((pod) => pod.metadata.labels?.["gateway-id"] === gatewayId);
    },
    listGatewayDeployments: (releaseName) => {
      const all = deployments.list();
      if (!releaseName) return all;
      return all.filter((dep) => dep.metadata.labels?.["app.kubernetes.io/instance"] === releaseName);
    },
    stop: () => {
      unsubscribeSecrets();
      secrets.stop();
      configMaps.stop();
      ingresses.stop();
      pods.stop();
      deployments.stop();
      decodedCache.clear();
    },
  };
}
