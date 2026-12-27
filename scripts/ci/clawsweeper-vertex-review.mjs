import { readFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const SCRIPT_DIR = dirname(fileURLToPath(import.meta.url));
const DEFAULT_ROOT = resolve(SCRIPT_DIR, "../..");
const DEFAULT_RUBRIC_PATH = join(DEFAULT_ROOT, ".github/clawsweeper-rubric.md");

export const STICKY_MARKER = "<!-- clawsweeper-vertex-review -->";
export const DEFAULT_MODEL = "gemini-2.5-pro";
export const DEFAULT_LOCATION = "us-central1";
export const DEFAULT_MAX_DIFF_CHARS = 120_000;

const GITHUB_API_BASE = "https://api.github.com";
const GITHUB_API_VERSION = "2022-11-28";

function readEnv(env, key) {
  return (env[key] ?? "").trim();
}

function parseMaxDiffChars(raw) {
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : DEFAULT_MAX_DIFF_CHARS;
}

export function resolveConfig(env = process.env) {
  const required = [
    ["GCP_ACCESS_TOKEN", readEnv(env, "GCP_ACCESS_TOKEN")],
    ["CLAWSWEEPER_VERTEX_PROJECT", readEnv(env, "CLAWSWEEPER_VERTEX_PROJECT")],
    ["GITHUB_TOKEN", readEnv(env, "GITHUB_TOKEN")],
  ];
  for (const [key, value] of required) {
    if (!value) return { skipReason: `missing ${key}` };
  }

  const repository = readEnv(env, "GITHUB_REPOSITORY");
  if (!/^[^/]+\/[^/]+$/.test(repository)) {
    return { skipReason: "invalid or missing GITHUB_REPOSITORY" };
  }

  const prRaw = readEnv(env, "PR_NUMBER");
  const prNumber = Number.parseInt(prRaw, 10);
  if (!/^\d+$/.test(prRaw) || prNumber <= 0) {
    return { skipReason: "invalid or missing PR_NUMBER" };
  }

  return {
    accessToken: required[0][1],
    project: required[1][1],
    location: readEnv(env, "CLAWSWEEPER_VERTEX_LOCATION") || DEFAULT_LOCATION,
    model: readEnv(env, "CLAWSWEEPER_VERTEX_MODEL") || DEFAULT_MODEL,
    githubToken: required[2][1],
    repository,
    prNumber,
    headSha: readEnv(env, "PR_HEAD_SHA"),
    maxDiffChars: parseMaxDiffChars(readEnv(env, "CLAWSWEEPER_MAX_DIFF_CHARS")),
  };
}

export function buildVertexEndpoint({ project, location, model }) {
  const host =
    location === "global"
      ? "aiplatform.googleapis.com"
      : `${location}-aiplatform.googleapis.com`;
  return (
    `https://${host}/v1/projects/${encodeURIComponent(project)}` +
    `/locations/${encodeURIComponent(location)}` +
    `/publishers/google/models/${encodeURIComponent(model)}:generateContent`
  );
}

export function truncateDiff(diff, maxChars = DEFAULT_MAX_DIFF_CHARS) {
  if (diff.length <= maxChars) {
    return { text: diff, truncated: false };
  }
  const notice = `\n\n[... diff truncated: showed ${maxChars} of ${diff.length} characters ...]\n`;
  return {
    text: `${diff.slice(0, maxChars)}${notice}`,
    truncated: true,
  };
}

export function buildVertexRequestBody(options) {
  const { rubric, repository, prNumber, headSha, diff, maxDiffChars } = options;
  const { text: boundedDiff } = truncateDiff(diff, maxDiffChars);
  const shaLabel = headSha ? headSha.slice(0, 12) : "unknown";
  const userPrompt = [
    `Review pull request ${repository}#${prNumber} (head ${shaLabel}) as an advisory reviewer.`,
    "Focus only on substantiated defects matching the rubric: correctness bugs, security and",
    "trust-boundary issues, error handling, test quality / test-only seams / source-scraping,",
    "missing behavioral tests, and performance / production-scale cardinality regressions.",
    "Skip style, naming, and speculative refactors. Cite file paths and lines from the diff.",
    "If there are no actionable findings, state that clearly.",
    "",
    "```diff",
    boundedDiff,
    "```",
  ].join("\n");

  return {
    systemInstruction: { parts: [{ text: rubric }] },
    contents: [{ role: "user", parts: [{ text: userPrompt }] }],
    generationConfig: { temperature: 0.1, maxOutputTokens: 2048 },
  };
}

export function findStickyCommentId(comments) {
  if (!Array.isArray(comments)) return null;
  for (const comment of comments) {
    if (typeof comment?.body === "string" && comment.body.includes(STICKY_MARKER)) {
      return comment.id ?? null;
    }
  }
  return null;
}

export function formatAdvisoryComment({ model, reviewText, truncated, headSha }) {
  const shaLabel = headSha ? headSha.slice(0, 12) : "unknown";
  const truncationNote = truncated
    ? "\n> Note: The PR diff was truncated to stay within the model review limit.\n"
    : "";
  return [
    STICKY_MARKER,
    `### Advisory Review (Vertex AI \`${model}\` · \`${shaLabel}\`)`,
    "",
    "_Advisory only — never blocks merges. Deterministic hygiene checks own the hard ratchet._",
    truncationNote,
    reviewText.trim(),
    "",
  ].join("\n");
}

function githubHeaders(token, accept = "application/vnd.github+json") {
  return {
    authorization: `Bearer ${token}`,
    accept,
    "x-github-api-version": GITHUB_API_VERSION,
    "user-agent": "octogee-clawsweeper-vertex-review",
  };
}

async function fetchPrDiff(config, fetchImpl) {
  const url = `${GITHUB_API_BASE}/repos/${config.repository}/pulls/${config.prNumber}`;
  const res = await fetchImpl(url, {
    method: "GET",
    headers: githubHeaders(config.githubToken, "application/vnd.github.v3.diff"),
  });
  if (!res.ok) {
    throw new Error(`Failed to fetch PR diff: HTTP ${res.status}`);
  }
  return res.text();
}

async function callVertexReview(config, rubric, diff, fetchImpl) {
  const { truncated } = truncateDiff(diff, config.maxDiffChars);
  const requestBody = buildVertexRequestBody({
    rubric,
    repository: config.repository,
    prNumber: config.prNumber,
    headSha: config.headSha,
    diff,
    maxDiffChars: config.maxDiffChars,
  });
  const endpoint = buildVertexEndpoint(config);
  const res = await fetchImpl(endpoint, {
    method: "POST",
    headers: {
      authorization: `Bearer ${config.accessToken}`,
      "content-type": "application/json",
    },
    body: JSON.stringify(requestBody),
  });
  if (!res.ok) {
    throw new Error(`Vertex AI generateContent failed: HTTP ${res.status}`);
  }
  const payload = await res.json();
  const parts = payload?.candidates?.[0]?.content?.parts ?? [];
  const text = parts.map((p) => p?.text ?? "").join("").trim();
  return {
    reviewText: text || "No actionable findings returned by model.",
    truncated,
  };
}

async function upsertStickyComment(config, body, fetchImpl) {
  const listUrl = `${GITHUB_API_BASE}/repos/${config.repository}/issues/${config.prNumber}/comments?per_page=100`;
  const listRes = await fetchImpl(listUrl, {
    method: "GET",
    headers: githubHeaders(config.githubToken),
  });
  if (!listRes.ok) {
    throw new Error(`Failed to list PR comments: HTTP ${listRes.status}`);
  }
  const existingId = findStickyCommentId(await listRes.json());
  const targetUrl = existingId
    ? `${GITHUB_API_BASE}/repos/${config.repository}/issues/comments/${existingId}`
    : `${GITHUB_API_BASE}/repos/${config.repository}/issues/${config.prNumber}/comments`;
  const method = existingId ? "PATCH" : "POST";

  const writeRes = await fetchImpl(targetUrl, {
    method,
    headers: {
      ...githubHeaders(config.githubToken),
      "content-type": "application/json",
    },
    body: JSON.stringify({ body }),
  });
  if (!writeRes.ok) {
    throw new Error(`Failed to ${method} PR comment: HTTP ${writeRes.status}`);
  }
  return existingId ? "updated" : "created";
}

export async function runReview({
  env = process.env,
  rubricPath = DEFAULT_RUBRIC_PATH,
  fetchImpl = globalThis.fetch,
} = {}) {
  const config = resolveConfig(env);
  if (config.skipReason) {
    console.log(`clawsweeper-vertex-review skipped: ${config.skipReason}`);
    return { skipped: true, reason: config.skipReason };
  }

  const diff = await fetchPrDiff(config, fetchImpl);
  if (!diff.trim()) {
    console.log("clawsweeper-vertex-review skipped: empty PR diff");
    return { skipped: true, reason: "empty PR diff" };
  }

  const rubric = readFileSync(rubricPath, "utf8");
  const { reviewText, truncated } = await callVertexReview(config, rubric, diff, fetchImpl);
  const commentBody = formatAdvisoryComment({
    model: config.model,
    reviewText,
    truncated,
    headSha: config.headSha,
  });
  const action = await upsertStickyComment(config, commentBody, fetchImpl);
  console.log(`clawsweeper-vertex-review ${action} advisory comment on ${config.repository}#${config.prNumber}`);
  return { skipped: false, action };
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  runReview().catch((err) => {
    console.error(`clawsweeper-vertex-review failed: ${err?.message ?? err}`);
    process.exitCode = 1;
  });
}
