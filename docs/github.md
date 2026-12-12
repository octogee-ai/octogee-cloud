# Review changes to an existing GitHub repository

The Slack and Teams installations use one repository and one shared working
copy. A developer, designer and manager can discuss a change in the selected
channel. Everyone who can direct the agent can influence the files the host
operator reviews. Use a channel whose members may see the code. A separate
chat thread still edits the same files.

## Connect the repository

Use Node 24 and Git on the operator host. Select an existing, nonempty
repository on github.com. Private repositories work when the token has access.
Choose a fine-grained token scoped to this repository, with **Contents** read
access for checkout. For publication, the operator needs **Contents** and
**Pull requests** read and write access. Your organization may require approval.
Keep the write token in your host secret manager until publication.

```sh
export GITHUB_REPO=your-org/your-repo
workspace="${OCTOGEE_HOME:-$HOME/.octogee-cloud}/workspace"
```

Supply `GITHUB_TOKEN` through the operator's environment. Follow the
[connector setup](connectors.md) for the other credentials and run
`./install.sh --target=slack` or `./install.sh --target=teams`.
`--check-only` checks local settings. The first checkout verifies repository
identity with GitHub, fetches the default branch over HTTPS and records
its exact commit. You can unset `GITHUB_TOKEN` once installation finishes.

The agent sees the files under `repo/` in its workspace. Try asking it to
“Find the address update handler in `repo/`. Add a regression test for
an order that locks during editing. List the files you changed.”
The default tools let it read and edit files. The operator runs Git on the
host. The gateway receives neither the GitHub token nor the Git directory.

## Inspect and commit on the host

Run these commands from the Cloud checkout. Set `GITHUB_REPO` and
`workspace` as above in each new shell. Stop the gateway while reviewing so
another message cannot change a file between inspection and commit.

```sh
gateway=octogee-slack  # or octogee-teams
docker stop "$gateway"
node deploy/connectors/github.mjs status "$workspace"
node deploy/connectors/github.mjs diff "$workspace"
```

Review additions and deletions, including new files, binary changes and CI
configuration. Run your own checks in an isolated environment without operator
credentials. Remove unintended changes before committing. The commit includes
all tracked changes and all new files Git does not ignore. It stays on the
host and uses the local identity `Octogee reviewer <review@localhost.invalid>`.

```sh
node deploy/connectors/github.mjs commit "$workspace" "Cover address edits during fulfillment lock"
```

## Publish for review

When ready, supply the write-capable `GITHUB_TOKEN` on the host. Review the
repository's push and pull request triggers first. Either event can start CI
even for a draft.

```sh
node deploy/connectors/github.mjs publish "$workspace"
unset GITHUB_TOKEN
docker start "$gateway"
```

Publication pushes the committed tip to a generated
`octogee/review-…` branch and prints the commit and draft PR URL. Subsequent
publishes update the branch for that open PR. If the push succeeds but the
API call fails, retry the same command. The connector never force-pushes,
merges or deploys. Mark the draft ready when appropriate. Your repository's
checks, approvals, merge settings and deployment workflows determine what
reaches production.

## Keep or replace a workspace

The operator owns `workspace/` and its sibling `github.git/` inside
`OCTOGEE_HOME`. Keep both private, back them up together and mount only
`workspace/` as the repository. Reusing the same checkout preserves pending
edits and commits. It does not pull upstream changes on restart.

Publication stops on pending changes, a changed default branch or base
commit, a replaced repository, a conflicting PR or a non-fast-forward push.
If the upstream branch advanced or review ended, keep the old directory,
choose a new `OCTOGEE_HOME`, and follow the connector reconfiguration steps.
Review and reapply any outstanding changes against the new base.
Submodules, nested repositories, Git LFS hydration, commit signing and
GitHub Enterprise Server URLs are outside this connector's scope.

The optional Enterprise installation uses the platform's own project,
membership and repository services. Its [team workflow](team-project.md)
uses different credentials and access controls. These host commands apply
only to the Slack and Teams installations.
