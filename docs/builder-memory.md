# Builder agent memory

Ask the Cart agent in the Control UI which checkout regression it verified in
Mattermost yesterday. It can search the earlier conversation, even if nobody
wrote a daily note. Billing and the workspace coach each search their own
history when asked the same question.

## Rebuilding a Builder

A planned Builder-to-Builder rebuild carries the workspace coach and each
active project agent's conversation history into fresh PostgreSQL stores.
The same transfer runs during a planned Shared-to-Shared rebuild for one
customer at a time. Each move uses the broker's recorded source stores and
the exact active agent roster after the source writer has been excluded.
Deploy the platform API before the gateway. Cross-class moves and recovery
without a live source use separate restore paths.

The source checkpoint verifies and embeds file-backed cold transcripts.
The destination copies session windows, participants, provenance, events,
archives and memory-forget exclusions. It verifies the transferred rows
before acknowledging the new stores. Replaying a restore accepts identical
rows and fails on a conflict. Memory Core builds search indexes from the
restored conversations using the destination's configured provider.

A source predating cold-file checkpointing must have its external cold
archives embedded before transfer. Missing files, a changed owner or an
incompatible history schema block activation. The gateway qualification test
exercises two restores and a retry, including a message added between them.

## What gets remembered

Octogee routes a conversation to the workspace or project agent's stable
OpenClaw ID. Bundled Memory Core indexes that agent's workspace memory files
and eligible session transcripts in its existing PostgreSQL agent store.
Switching channels or starting a new session keeps the agent ID. Creating a
different agent gives it a separate history. A project with several
participants shares the project agent's recollection across those conversations.

| Builder question | Where the agent looks |
| --- | --- |
| What did we agree last time? | `memory_search` with `corpus: "sessions"` retrieves earlier conversation excerpts. |
| What decisions have we kept? | `memory_search` with `corpus: "memory"` searches durable notes. `memory_get` reads the cited passage. |
| Did the fix actually ship? | Use the recalled commit, test run or release as a lead and check the underlying artifact. |

The union of these histories describes the builder's work. It remains distributed
by agent. A builder reviewing several projects can ask each agent in turn and
follow the evidence each supplies.

## Runtime configuration

Builder defaults index the `memory` and `sessions` sources with
`memory.search.experimental.sessionMemory`. OpenClaw's `agent` session visibility
scopes ordinary session lookup to the caller's agent ID. Existing `self`
visibility stays stricter. Normal Builder shell, desktop and repository access
continue to use the existing gateway permissions. Files committed to a project
are visible to its repository readers.

Fresh gateways get these defaults from the isolated template. Pre-boot applies
them to retained configurations and respects explicit memory sources,
providers and transcript opt-outs. The stock configuration adds no shared
index roots. A builder who configures `memory.search.extraPaths` is explicitly
adding those files to recall. Leave other agents' workspaces out of that list.

With platform embeddings enabled, the gateway issues each managed agent its
own embedding credential reference, including project agents created after
startup. Memory Core combines keyword and vector matches. An operator can
select `memory.search.provider: "none"` for keyword-only search. Indexing is
asynchronous. Check the selected agent with `openclaw memory status --agent
<id> --deep`; run `openclaw memory index --agent <id>` for an index refresh.
Existing Markdown and native session records remain the sources.

OpenClaw also offers private-conversation Active Memory and scheduled Dreaming.
The private-conversation shortcut excludes group channels such as project chat.
Explicit transcript search covers the Builder workflow; Dreaming can consolidate
durable facts under the builder's existing settings. See the [memory configuration
reference](https://docs.openclaw.ai/reference/memory-config) and
[Dreaming](https://docs.openclaw.ai/concepts/dreaming).
