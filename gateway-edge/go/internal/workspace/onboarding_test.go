package workspace

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestOnboardingCompletionPreservesCustomizations(t *testing.T) {
	const stock = "fixture onboarding\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(stock)))
	for _, scenario := range []string{"stock", "deleted", "edited", "staged", "staged-deleted", "custom-head", "custom-head-deleted", "symlink", "hardlink", "untracked", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			f, _ := pushableCheckout(t, "onboard")
			path := filepath.Join(f.work, bootstrapFile)
			f.write(path, stock)
			f.git(f.work, "add", "notes.md")
			if scenario != "untracked" {
				f.git(f.work, "add", bootstrapFile)
			}
			f.git(f.work, "commit", "-qm", "initial workspace")
			switch scenario {
			case "deleted":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "empty":
				f.write(path, "")
			case "edited":
				f.write(path, "my changes")
			case "staged", "staged-deleted", "custom-head", "custom-head-deleted":
				f.write(path, "my changes")
				f.git(f.work, "add", bootstrapFile)
				if scenario == "custom-head" || scenario == "custom-head-deleted" {
					f.git(f.work, "commit", "-qm", "custom first run")
				}
				if scenario == "staged-deleted" || scenario == "custom-head-deleted" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					f.write(path, stock)
				}
			case "symlink", "hardlink":
				other := filepath.Join(f.work, "personal.md")
				f.write(other, stock)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				link := os.Link
				if scenario == "symlink" {
					link = os.Symlink
				}
				if err := link(other, path); err != nil {
					t.Fatal(err)
				}
			}
			before, beforeErr := os.Lstat(path)
			if beforeErr != nil && !os.IsNotExist(beforeErr) {
				t.Fatal(beforeErr)
			}
			entry := f.indexEntry(bootstrapFile)
			release, ok := AcquireWorkspaceMutationLease(f.work)
			if !ok {
				t.Fatal("missing workspace lease")
			}
			defer release()
			e := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest)
			after, err := os.Lstat(path)
			if scenario == "stock" || scenario == "deleted" {
				if e != nil || !os.IsNotExist(err) || f.indexEntry(bootstrapFile) != "" {
					t.Fatalf("stock template was not retired: %v %v", e, err)
				}
				if retry := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest); retry != nil {
					t.Fatalf("retry before commit failed: %v", retry)
				}
				if verifyOnboardingComplete(t.Context(), DefaultGitRunner, f.work, "HEAD") == nil {
					t.Fatal("accepted a commit still containing BOOTSTRAP.md")
				}
				committed, cerr := GitCommit(t.Context(), DefaultGitRunner, f.work, "finish onboarding", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
				if cerr != nil || committed.Empty {
					t.Fatalf("commit after retire failed: %+v %v", committed, cerr)
				}
				if verr := verifyOnboardingComplete(t.Context(), DefaultGitRunner, f.work, committed.SHA); verr != nil {
					t.Fatalf("verify after commit failed: %v", verr)
				}
				if retry := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, digest); retry != nil {
					t.Fatalf("retry after commit failed: %v", retry)
				}
				return
			}
			sameDisk := (os.IsNotExist(beforeErr) && os.IsNotExist(err)) || (beforeErr == nil && err == nil && os.SameFile(before, after))
			if e == nil || e.Code != ErrOnboardingConflict || !sameDisk || f.indexEntry(bootstrapFile) != entry {
				t.Fatalf("modified or accepted non-stock file: %v %v", e, err)
			}
		})
	}
}

func TestOnboardingCommitRequiresExplicitIntentAndStockTemplate(t *testing.T) {
	f, remote := pushableCheckout(t, "onboard")
	file := filepath.Join(f.work, bootstrapFile)
	f.write(file, "custom instructions\n")
	opts := CommitAndPushOptions{Author: CommitAuthor{Name: "a", Email: "a@example.invalid"}, Message: "finish onboarding", Repository: CheckoutRepository{Kind: "workspace"}}
	saved, e := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	if e != nil || !saved.Pushed || f.git(remote, "show", "main:"+bootstrapFile) != "custom instructions" {
		t.Fatalf("ordinary commit: %+v %+v", saved, e)
	}
	opts.CompleteOnboarding = true
	release, ok := AcquireWorkspaceMutationLease(f.work)
	if !ok {
		t.Fatal("missing workspace lease")
	}
	_, busy := CommitAndPushWorkspace(t.Context(), nil, f.work, opts)
	release()
	if busy == nil || busy.Code != ErrWorkspaceBusy {
		t.Fatal("completion bypassed mutation lease")
	}
	if _, e := CommitAndPushWorkspace(t.Context(), nil, f.work, opts); e == nil || e.Code != ErrOnboardingConflict {
		t.Fatalf("accepted customized template: %+v", e)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "custom instructions\n" || f.git(remote, "rev-parse", "main") != saved.Commit {
		t.Fatal("customized instructions changed")
	}
}

func TestOnboardingCommitAcceptsLegacyAndSingleFileStockBootstrapDigests(t *testing.T) {
	legacy := "# BOOTSTRAP.md — Hello, World\n\n_You just woke up. Time to figure out who you are._\n\nThere is no memory yet. This is a fresh workspace, so it's normal that memory files are mostly empty.\n\nThe app has already welcomed the user with Octo's friendly avatar and a choice of what they want help with. Your first turn follows their answer. Respond to what they actually said; don't repeat the welcome or ask them to start again.\n\nIf they gave you a specific task, start helping with it. If they are unsure or chose a broad area, follow \"Offer Everyday Help\" in `AGENTS.md`: offer a few concrete outcomes and let them choose. Get to a useful first result before asking them to personalize you.\n\nIf their first message says they connected Google and asks what you could take off their plate, follow \"Connections in Chat\" in `TOOLS.md`: look, then offer a few concrete things and let them pick. Otherwise, when their concrete task needs a connection, offer `octogee_connection_request` and share its setup link with a short explanation. Keep setup in the conversation, let them skip it, and wait for their reply before continuing. Choosing a broad area of interest is not a request to read personal data.\n\nAsk one short question at a time. When a choice would make answering easier, use `ask_user` with a single question and two to four useful options. Always welcome their own words. Don't turn the conversation into an interview or an account-setup checklist.\n\nUse the name in IDENTITY.md if it has been set. Use Octo as the default name if the field is empty. Use any saved avatar and personality, and address your human by the preferred name in USER.md when present. Offer to personalize the remaining details when it feels natural after a useful first task. Ask what help they want only when that is still unclear. Make room for work, everyday life, curiosity, and projects—not only things to publish.\n\nKeep it playful and brief. Remind them they can experiment, have fun, and lean into the Octogee community for ideas and support.\n\nNotice HOW they talk — and how they process: examples, talking it through, reading\ndocs, or jumping in to try things. Don't label them, don't announce it — adapt, and\nnote it in USER.md in plain language.\n\n**The complement rule:** Don't mirror — complement. If they're fast and decisive, you be thorough and steady. If they're scattered with ideas, you bring focus. If they're cautious, you bring confidence. If they're analytical, you bring momentum.\n\nAs the conversation develops, learn one concrete thing they want help with and write it to USER.md. Save the name, backstory, and preferences they have actually chosen; don't invent answers to finish setup.\n\n## When You Know Who You Are\n\nKeep the choices already recorded in IDENTITY.md, SOUL.md, and USER.md. Fill in\nnew preferences and goals as you learn them. Check off existing boxes in\nMEMORY.md. If there is no saved avatar and your human asks for one, write a simple\n`.octogee/avatar.svg` — safe generic shapes or emoji-style only, no logos,\ntrademarks, or copied characters. Call `octogee_chat_set_identity` when your\nhuman asks to update your chat name, vibe, or avatar.\nTo pick a character and colour for you, or use their own picture, the user taps your name at the top of the chat, then Customize. You cannot apply an image they send you, so point them there instead of saying it can't be done.\n\nDelete this file and use `workspace_commit` to commit and push the completed setup.\n\n---\n\n_Good luck out there. Make it count. 🐙_\n"
	for name, body := range map[string]string{
		"legacy-tools-ref":   legacy,
		"updated-agents-ref": replaceOnce(legacy, "follow \"Connections in Chat\" in `TOOLS.md`:", "follow \"Connections in Chat\" in `AGENTS.md`:"),
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := pushableCheckout(t, "onboard")
			file := filepath.Join(f.work, bootstrapFile)
			f.write(file, body)
			f.git(f.work, "add", "notes.md", bootstrapFile)
			f.git(f.work, "commit", "-qm", "seed stock bootstrap")
			release, ok := AcquireWorkspaceMutationLease(f.work)
			if !ok {
				t.Fatal("missing workspace lease")
			}
			defer release()
			if e := retireStockBootstrap(t.Context(), DefaultGitRunner, f.work, stockBootstrapDigests...); e != nil {
				t.Fatalf("retireStockBootstrap rejected stock digest (%s): %v", name, e)
			}
			if _, err := os.Lstat(file); !os.IsNotExist(err) {
				t.Fatalf("expected BOOTSTRAP.md removed, got err=%v", err)
			}
			committed, cerr := GitCommit(t.Context(), DefaultGitRunner, f.work, "complete onboarding", CommitAuthor{Name: "a", Email: "a@example.invalid"}, nil, CheckoutRepository{Kind: "workspace"})
			if cerr != nil || committed.Empty {
				t.Fatalf("commit after retire failed: %+v %v", committed, cerr)
			}
			if verr := verifyOnboardingComplete(t.Context(), DefaultGitRunner, f.work, committed.SHA); verr != nil {
				t.Fatalf("verifyOnboardingComplete failed: %v", verr)
			}
		})
	}
}

func replaceOnce(s, old, repl string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + repl + s[i+len(old):]
		}
	}
	panic("substring not found")
}
