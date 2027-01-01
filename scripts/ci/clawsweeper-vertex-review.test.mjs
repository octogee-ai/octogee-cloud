import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";

import {
  DEFAULT_LOCATION,
  DEFAULT_MODEL,
  STICKY_MARKER,
  buildVertexEndpoint,
  buildVertexRequestBody,
  findStickyCommentId,
  formatAdvisoryComment,
  resolveConfig,
  runReview,
  truncateDiff,
} from "./clawsweeper-vertex-review.mjs";

const COMMENTS_PATH = "/issues/42/comments";
const BASE_ENV = {
  GCP_ACCESS_TOKEN: "ya29.fake-access-token",
  CLAWSWEEPER_VERTEX_PROJECT: "octogee",
  GITHUB_TOKEN: "ghs_fake_token",
  GITHUB_REPOSITORY: "octogee-ai/octogee-cloud",
  PR_NUMBER: "42",
  PR_HEAD_SHA: "abc1234def5678",
};

function withRubric(content, fn) {
  const dir = mkdtempSync(join(tmpdir(), "clawsweeper-rubric-"));
  const rubricPath = join(dir, "rubric.md");
  writeFileSync(rubricPath, content, "utf8");
  return Promise.resolve()
    .then(() => fn(rubricPath))
    .finally(() => rmSync(dir, { recursive: true, force: true }));
}

function jsonResponse(body, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

describe("clawsweeper-vertex-review config and endpoints", () => {
  it("skips cleanly when required auth or PR config is missing", () => {
    const missingToken = resolveConfig({ ...BASE_ENV, GCP_ACCESS_TOKEN: "" });
    assert.ok(missingToken.skipReason);
    assert.match(missingToken.skipReason, /GCP_ACCESS_TOKEN/);

    const missingProject = resolveConfig({ ...BASE_ENV, CLAWSWEEPER_VERTEX_PROJECT: "" });
    assert.ok(missingProject.skipReason);
    assert.match(missingProject.skipReason, /CLAWSWEEPER_VERTEX_PROJECT/);

    const missingPr = resolveConfig({ ...BASE_ENV, PR_NUMBER: "not-a-number" });
    assert.ok(missingPr.skipReason);
    assert.match(missingPr.skipReason, /PR_NUMBER/);
  });

  it("uses defaults for model and location and builds regional or global Vertex endpoints", () => {
    const cfg = resolveConfig(BASE_ENV);
    assert.equal(cfg.skipReason, undefined);
    assert.equal(cfg.model, DEFAULT_MODEL);
    assert.equal(cfg.location, DEFAULT_LOCATION);

    assert.equal(
      buildVertexEndpoint({ project: "octogee", location: "us-central1", model: "gemini-2.5-pro" }),
      "https://us-central1-aiplatform.googleapis.com/v1/projects/octogee/locations/us-central1/publishers/google/models/gemini-2.5-pro:generateContent",
    );
    assert.equal(
      buildVertexEndpoint({ project: "octogee", location: "global", model: "gemini-2.5-flash" }),
      "https://aiplatform.googleapis.com/v1/projects/octogee/locations/global/publishers/google/models/gemini-2.5-flash:generateContent",
    );
  });

  it("truncates oversized diffs and includes a truncation notice", () => {
    const small = truncateDiff("diff --git a/a b/a\n", 100);
    assert.equal(small.truncated, false);
    assert.equal(small.text, "diff --git a/a b/a\n");

    const large = "a".repeat(250);
    const cut = truncateDiff(large, 100);
    assert.equal(cut.truncated, true);
    assert.ok(cut.text.includes("a".repeat(100)));
    assert.match(cut.text, /truncated.*250/i);
  });

  it("assembles Vertex request with rubric as systemInstruction and PR diff in user content", () => {
    const body = buildVertexRequestBody({
      rubric: "Check test quality.",
      repository: "octogee-ai/octogee-cloud",
      prNumber: 42,
      headSha: "abc1234",
      diff: "diff --git a/foo.ts b/foo.ts\n+export const x = 1;\n",
      maxDiffChars: 500,
    });
    assert.equal(body.systemInstruction.parts[0].text, "Check test quality.");
    const prompt = body.contents[0].parts[0].text;
    assert.match(prompt, /octogee-ai\/octogee-cloud#42/);
    assert.match(prompt, /abc1234/);
    assert.match(prompt, /\+export const x = 1;/);
    assert.equal(body.generationConfig.temperature, 0.1);
  });

  it("finds an existing sticky advisory comment and formats idempotent comment body", () => {
    assert.equal(findStickyCommentId([{ id: 1, body: "unrelated" }]), null);
    assert.equal(
      findStickyCommentId([
        { id: 10, body: "human review" },
        { id: 22, body: `${STICKY_MARKER}\nold review` },
      ]),
      22,
    );

    const formatted = formatAdvisoryComment({
      model: "gemini-2.5-pro",
      reviewText: "No actionable findings.",
      truncated: true,
      headSha: "abc1234",
    });
    assert.ok(formatted.startsWith(STICKY_MARKER));
    assert.match(formatted, /Advisory only/i);
    assert.match(formatted, /gemini-2.5-pro/);
    assert.match(formatted, /abc1234/);
    assert.match(formatted, /diff was truncated/i);
    assert.match(formatted, /No actionable findings\./);
  });
});

describe("clawsweeper-vertex-review runReview", () => {
  it("skips without calling fetch when auth is absent", async () => {
    let called = false;
    const result = await runReview({
      env: {},
      rubricPath: "/does/not/matter",
      fetchImpl: async () => {
        called = true;
        throw new Error("should not call fetch");
      },
    });
    assert.equal(result.skipped, true);
    assert.equal(called, false);
  });

  for (const { name, comments, model, action, write } of [
    {
      name: "posts a new sticky comment when none exists",
      comments: [],
      action: "created",
      write: `POST ${COMMENTS_PATH}`,
    },
    {
      name: "updates the existing sticky comment in place on rerun",
      comments: [{ id: 77, body: `${STICKY_MARKER}\nprevious` }],
      model: "gemini-2.5-flash",
      action: "updated",
      write: "PATCH /issues/comments/77",
    },
  ]) {
    it(name, async () => {
      const writes = [];
      await withRubric("# Rubric\nCheck behavior.\n", async (rubricPath) => {
        const result = await runReview({
          env: { ...BASE_ENV, CLAWSWEEPER_VERTEX_MODEL: model },
          rubricPath,
          fetchImpl: async (url, { method = "GET", body } = {}) => {
            if (url.endsWith("/pulls/42")) {
              return new Response("diff --git a/x.ts b/x.ts\n+const ok = true;\n", { status: 200 });
            }
            if (url.includes(":generateContent")) {
              assert.ok(url.includes(`/models/${model ?? DEFAULT_MODEL}:`));
              return jsonResponse({
                candidates: [{ content: { parts: [{ text: "No actionable findings." }] } }],
              });
            }
            if (url.includes(COMMENTS_PATH) && method === "GET") {
              return jsonResponse(comments);
            }
            writes.push({ call: `${method} ${url.slice(url.indexOf("/issues/"))}`, body });
            return jsonResponse({ id: 99 }, method === "POST" ? 201 : 200);
          },
        });
        assert.equal(result.skipped, false);
        assert.equal(result.action, action);
        assert.deepEqual(writes.map(({ call }) => call), [write]);
        assert.ok(JSON.parse(writes[0].body).body.includes(STICKY_MARKER));
      });
    });
  }
});
