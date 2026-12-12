# Ship a feature from one team conversation

Your orders application predates your current team. Support can correct
a shipping address until the warehouse locks the order. Customers want
the same option. Your goal is a production change that keeps the existing
fulfillment guarantee intact.

Run this with a product owner, a designer, a developer and the engineering
manager responsible for the release. Choose a pilot repository your team can
change, follow [connector setup](connectors.md) and run the two-person check
for [Slack](slack.md) or [Teams](teams.md). Adapt the names below to your
system. Use synthetic orders and addresses throughout.

## One feature, one thread, one working copy

Start a new thread for the feature. Mention the bot on **each** turn and
keep replies in that thread. A second thread gets separate conversation
history but shares these files. Finish or park the change before starting
another one.

**Product** starts with a decision, including the edge case.

> @Octogee Customers should be able to correct their own shipping address
> until fulfillment locks the order. Read the code under `repo/`. Find
> where Support can do this today. Show us the handler, write boundary and
> tests. Cite paths and flag anything you can't tell from the code. Wait
> before editing.

Check the cited code. If the warehouse owns the lock and your app has only
a delayed copy, resolve who can reject a late write before continuing.
The answer may change which service needs the fix.

**Design** describes what the customer should experience.

> @Octogee Show three states in the existing checkout pattern. Before the
> lock, let me edit and confirm. After it, explain how to contact Support.
> If the lock arrives while I’m typing, keep my input visible, announce the
> error to assistive technology and never show a success message. Write
> these decisions and open questions to `repo/docs/address-correction.md`.
> Leave personal address data out of logs and examples.

**Engineering** asks for a specific failure before a fix.

> @Octogee Find our concurrency test conventions. Add a test that opens the
> form, locks the order in a second transaction, then tries to save. Assert
> the stored address and warehouse event stream are unchanged. Cover an
> allowed correction and a different customer’s attempt too. Show the test
> paths and the command we should run. Stop there.

A developer runs the tests on a disposable copy without deployment
credentials. Record the failing assertion in the thread. The gateway has
file tools only. A claim that tests passed needs runner evidence.

> @Octogee The late-write test failed. Implement the smallest fix using
> the existing authorization and transaction patterns, then the UI states
> we agreed on. Preserve Support’s existing behavior. Summarize the diff,
> remaining risks and anything you couldn't verify.

**The manager** makes the release terms explicit.

> @Octogee Add a release checklist to the feature document. Require the
> race test, a keyboard walkthrough of the preview and review by the
> fulfillment owner. Stage the same artifact we’ll deploy. Start at 5%,
> stop on any accepted post-lock change, and link the rollback procedure.
> Identify missing automation. Leave our release workflows untouched.

## Make the agreement enforceable

Ask the operator to [inspect the diff, commit and publish a draft](github.md#inspect-and-commit-on-the-host).
Paste the PR URL and head SHA into the thread. Link the feature document
from the PR. Capture the decision in Git so a future engineer can find it
without access to the chat.

| Evidence | Who owns it | Where it is enforced |
| --- | --- | --- |
| The current diff meets the acceptance criteria | Product and design | Check the preview for the current head SHA. Record review in GitHub or your approval app. |
| An unauthorized customer and a late save both fail | Engineering | Required PR tests against the merge candidate, including the race and existing Support flow |
| The fulfillment owner reviewed the change | Engineering manager | Protected branch rules, required code owner review and stale approval dismissal |
| The reviewed artifact reaches production | Release automation | Build once after merge, bind the digest to the commit and promote that digest through environments |

These controls belong to the application repository. Protect workflow and
release adapter changes with separate ownership. Review what branch pushes
and draft PRs can trigger **before** the first publish. Run untrusted tests
without release secrets. A channel message cannot approve a protected PR.

## Automate the path after approval

Mark the draft ready after review of the changes. Enable automatic merge
under your repository’s rules. A protected `main` build should trigger the
release job. Give only that job deployment authority. The agent and the
operator’s GitHub token need none.

```mermaid
flowchart TD
  M["Protected merge"] --> B["Build image once and record digest"]
  B --> S["Stage that digest and exercise test orders"]
  S -->|Pass| C["5% production canary"]
  S -->|Fail| H["Stop before production"]
  C --> D{"Enough evidence and<br/>no late writes?"}
  D -->|Yes| P["Promote the same digest"]
  D -->|No or timed out| R["Restore previous release and verify"]
  P --> E["Post evidence to feature thread"]
  R --> E
  H --> E
```

Run the [example release policy](examples/software-factory/) in the Cloud
checkout with Node.js 24. It uses a local deployment simulator.

```bash
node --test docs/examples/software-factory/release.test.mjs
```

The example requires at least 100 eligible canary requests over at least
five minutes, at least 99% successful corrections and zero accepted
post-lock changes. It stops on missing evidence. Tune the window and
thresholds to your traffic. A low-volume service may need a longer window
or synthetic probes. A rollback cannot undo an incorrect shipment. Enforce
the lock in the write path regardless of rollout policy.

Implement the [adapter contract](examples/software-factory/README.md) for
your CI and deployer. Rehearse a failed canary in staging and verify the
previous version is serving before enabling production. Use your existing
notification integration to return the PR, commit, image digest, environment,
release result and dashboard link to the original thread, or paste them
manually during the pilot. The chat connectors don't install workflows or
send CI callbacks.

## Judge the pilot

Compare the last few changes of similar size with this pilot. Record time
from decision to preview, preview to merge, and merge to healthy production.
Count reopened decisions, failed releases and support corrections after
release. Review the diffs with the team. A faster preview is valuable only
if the warehouse still ships to the right place.
