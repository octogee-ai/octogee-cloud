---
name: octogee-writing
description: "Write or edit octogee-cloud error messages, API responses, CLI/operator output, docs, PR descriptions, or agent instruction files (AGENTS.md, skills, review rubrics)."
---

# Writing for Octogee Cloud

Write like a calm colleague: state what happened, what it means for the reader, and what they can do next. Keep prose concise and factual.

## 1. Place the Reader

Name the reader (end user, operator, contributor, or coding agent), the surface (HTTP API error, CLI log, Helm/runbook doc, PR body, or `AGENTS.md`/skill), and the actions actually available on that surface.

## 2. Error Messages

- **Start with the real cause:** give each detectable failure its own plain sentence backed by producer facts. Use a generic fallback only when the cause is unknown.
- **Report work status honestly:** say whether state was saved, unchanged, not sent, or still running. Keep uncertain outcomes marked uncertain.
- **Offer a real next step:** suggest retrying only when retrying can succeed and respect any backoff window. Never imply automatic resend. Match the required access level accurately (read access ≠ admin access).
- **Two tiers of detail:** keep raw exceptions, SQL statements, stack traces, and internal service codes out of user-facing headlines. Keep structured diagnostics in redacted server logs or collapsible details.
- **Calm, direct wording:** avoid apologies, blame, alarm words, and vague labels (`invalid`, `illegal`, `forbidden`, `fatal`) — state the concrete problem or required condition. Never use "I" or its contractions in product-written errors.
- **Redact secrets:** never include tokens, keys, passwords, raw DSNs, or customer message content in errors, logs, or PR notes.

## 3. Agent Instructions (`AGENTS.md`, Skills, Review Rubrics)

- **One owner per rule:** put each rule in the nearest scoped `AGENTS.md` or owning skill. Other files link to it instead of duplicating prose.
- **Check if code/CI can enforce it first:** prefer types, linters, or deterministic checks (like `scripts/ci/check-test-hygiene.mjs`) over prose rules. Reserve instructions for judgment calls and non-obvious constraints.
- **Real paths and commands only:** verify every file path, script, flag, and link resolves in this repository.
- **Positive target behavior + completion criteria:** state what to do (pair hard guardrails with the target behavior) and end steps with a checkable criterion.
- **Stay compact:** keep root `AGENTS.md` short (one-line pointers to skills/docs); move detailed checklists into `.agents/skills/*/SKILL.md` or owning docs.
- **No stale or duplicate copies:** when changing a rule, remove weaker/conflicting copies in the same PR.

## 4. Docs and PR Descriptions

- Lead with the result or problem solved. Separate verified evidence, estimates, and unverified gaps.
- When editing user or operator docs, update existing guidance rather than adding parallel pages.
- For performance or bug-fix PRs, include exact commands run, before/after results, and any remaining risk.

## 5. Checks Before Finishing

- Every sentence is backed by verified code/command evidence.
- Every path, command, and markdown link resolves.
- No secrets, customer data, or stale duplicate rules were introduced.
