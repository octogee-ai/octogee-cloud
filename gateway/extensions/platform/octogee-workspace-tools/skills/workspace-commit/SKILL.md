---
name: workspace-commit
description: Save (commit + push) your workspace right now. Use for an immediate confirmed checkpoint after finishing a task, completing onboarding, or whenever the user asks to save.
metadata: { "openclaw": { "emoji": "💾" } }
---

# Workspace Commit — save your work now

Use **`workspace_commit`** for an immediate confirmed checkpoint after finishing a
task, completing onboarding, or when the user says "save that". No shell required.

Shared runtimes periodically checkpoint the coach workspace and canonical Gitea
project checkouts. Dedicated runtimes autosave their project checkouts; their
coach workspace still needs an explicit commit. Deferred GitHub checkouts are
not saved by Shared runtimes. Changes since the last successful save remain
local, and a failed push leaves them unsaved remotely. The shutdown flush has a
deadline and cannot guarantee that an outstanding save finishes before exit.

## Finishing onboarding

After following the first-run instructions and saving the choices your user
actually made, the workspace coach can retire the original `BOOTSTRAP.md`
and save the setup in one call.

```
workspace_commit({ "message": "finished onboarding", "complete_onboarding": true })
```

Leave the file intact for this call. The platform checks that it still matches
the original template. Only confirm completion when both `pushed` and
`onboarding_complete` are true. Preserve customized instructions. Continue
helping with the user's request while setup is pending.

## How

```
workspace_commit({ "message": "optional summary of what changed" })
```

- **`message`** — optional. Defaults to `agent: workspace commit`. Keep it short and
  descriptive ("added the contact page", "finished onboarding setup").
- The workspace is taken from **your own identity** — you can only commit your own
  workspace; there's no slug to pass.

- **`delete_paths`** — optional. Deletes the files or folders you name and saves
  that together with your other changes. See "Deleting files".

It returns:

```json
{ "committed": true, "pushed": true, "nothing_to_commit": false, "commit": "0123456789abcdef0123456789abcdef01234567", "diverted_blobs": 0 }
```

- **`committed`** — whether there were changes to commit.
- **`pushed`** — whether the commit reached the remote.
- **`nothing_to_commit`** — `true` when the workspace was already clean (a clean no-op).
- **`commit`** — the full 40-character hash of the commit the remote branch is at
  after the save, including a clean no-op. Pass it to any later step that needs
  the exact pushed commit.
- **`diverted_blobs`** — how many binary files were moved into blob storage instead
  of being committed. Text is versioned in git; binaries are stored unversioned
  but backed up, and still show up in the Files view. You don't have to sort them
  yourself — just write the file where it belongs and commit.

## Deleting files

```
workspace_commit({ "message": "remove the old notes", "delete_paths": ["notes/old.md", "drafts"] })
```

Give exact paths relative to your workspace; patterns such as `*.md` do not work.
Only content from the last save can be deleted, so the delete can be undone from
history. Save new or edited files first, then delete them. If any path is
refused, nothing is deleted or saved, and the error names the path.

`deleted` lists each path with its number of files. Tell the user what you deleted.

Images and other binary files work differently in the two places. In a project,
they are deleted with their folder. In the main workspace, saving moves them to
storage (`diverted_blobs`) and out of the folder, and a delete leaves those
stored copies. If that matters to the user, say so.

`BOOTSTRAP.md`, `projects/` and `.files/` cannot be deleted this way. To delete
files of a project, use the project's own commit tool.

## When to use it

- ✅ After completing a meaningful chunk of work, to checkpoint it.
- ✅ When the user says "save," "commit," or "back that up."
- ✅ At the end of onboarding, once you've filled in your identity, to publish it.
- ✅ Before relying on a remote snapshot, check that the save reports `pushed: true`.

If the remote rejects the push, the tool fails explicitly. Do not tell the
user the checkpoint is saved remotely, and do not start work that consumes a
remote snapshot until a later `workspace_commit` succeeds with `pushed: true`.
