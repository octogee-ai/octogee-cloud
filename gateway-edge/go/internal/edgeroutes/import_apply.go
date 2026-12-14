package edgeroutes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

type importRepositoryOptions struct {
	SourceDir, SourceHead, TargetDir, DestinationHead, ImportID, ImportCommit, Slug string
	WorkspacePolicy                                                                 map[string]any
	StoreBlob                                                                       func(context.Context, string, []byte, string) (map[string]any, error)
	CleanupBlobs                                                                    func(context.Context) error
	NoPush                                                                          bool
	AcquireMutationLease                                                            func(context.Context) (func(), error)
	BeforeTargetUpdate                                                              func(context.Context) error
	Remote                                                                          workspace.GitRunner
}

type importRef struct{ name, sha string }

const importMain = "refs/heads/main"

func importRefRoot(id string) string { return "refs/octogee/imports/" + id + "/" }

func (g importGit) ref(ctx context.Context, ref string) (string, error) {
	out, err := g.git(ctx, "for-each-ref", "--format=%(refname) %(objectname)", ref)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(out) {
		name, sha, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && name == ref && gitSHARe.MatchString(sha) {
			return sha, nil
		}
	}
	return "", nil
}

func importRepositoryApplied(ctx context.Context, targetDir, importID string) (bool, error) {
	if !importIDRe.MatchString(importID) {
		return false, importFailure("invalid_import_id")
	}
	ref, err := (importGit{dir: targetDir}).ref(ctx, importRefRoot(importID)+"commit")
	return ref != "", err
}

func (g importGit) cleanMain(ctx context.Context) (string, error) {
	status, err := g.git(ctx, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if status != "" {
		return "", importFailure("destination_dirty")
	}
	branch, err := g.git(ctx, "symbolic-ref", "--short", "HEAD")
	if err != nil || branch != "main" {
		return "", importFailure("destination_branch")
	}
	return g.head(ctx)
}

func (o importRepositoryOptions) publish(ctx context.Context, refs []importRef) error {
	if o.NoPush {
		return nil
	}
	runner := o.Remote
	if runner == nil {
		runner = workspace.DefaultGitRunner
	}
	args := []string{"push", "--atomic", "origin"}
	verify := []string{"ls-remote", "--refs", "origin"}
	for _, ref := range refs {
		args = append(args, ref.sha+":"+ref.name)
		verify = append(verify, ref.name)
	}
	if _, err := runner(ctx, o.TargetDir, args, "", workspace.DefaultGitPushTimeout); err == nil {
		return nil
	}
	// A lost response can arrive after Gitea committed the push. Do not
	// restore the local checkout or delete blobs until the outcome is known.
	raw, err := runner(ctx, o.TargetDir, verify, "", workspace.DefaultGitTimeout)
	if err != nil {
		return importFailure("push_outcome_unknown")
	}
	observed := map[string]string{}
	for line := range strings.Lines(raw) {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok {
			observed[name] = sha
		}
	}
	for _, ref := range refs {
		if observed[ref.name] != ref.sha {
			return importFailure("git_command_failed")
		}
	}
	return nil
}

// Main and every receipt are compared and updated as a single transaction.
// Restoration is conditional on still owning the same refs.
func (g importGit) changeRefs(ctx context.Context, refs []importRef, prior string, restore bool) error {
	var input strings.Builder
	next := refs[0].sha
	if restore {
		prior, next = next, prior
	}
	fmt.Fprintf(&input, "update %s %s %s\n", importMain, next, prior)
	for _, r := range refs[1:] {
		op := "create"
		if restore {
			op = "delete"
		}
		fmt.Fprintf(&input, "%s %s %s\n", op, r.name, r.sha)
	}
	_, err := g.run(ctx, []byte(input.String()), 1024, "update-ref", "--stdin")
	return err
}

func importUncertain(err error) bool {
	var cause *AgentImportError
	return errors.As(err, &cause) && (cause.Code == "push_outcome_unknown" || cause.Code == "destination_restore_failed")
}

func (o importRepositoryOptions) promote(ctx context.Context, prior, denial string, refs []importRef, resume bool) error {
	var release func()
	if o.AcquireMutationLease != nil {
		var err error
		release, err = o.AcquireMutationLease(ctx)
		if err != nil {
			return err
		}
	} else {
		release, _ = workspace.AcquireWorkspaceMutationLease(o.TargetDir)
	}
	if release == nil {
		return importFailure("workspace_busy")
	}
	defer release()
	target := importGit{dir: o.TargetDir}
	current, err := target.cleanMain(ctx)
	if err != nil {
		return err
	}
	if current != prior {
		return importFailure(denial)
	}
	if resume {
		return o.publish(ctx, refs)
	}
	if o.BeforeTargetUpdate != nil {
		if err = o.BeforeTargetUpdate(ctx); err != nil {
			return err
		}
	}
	if err = target.changeRefs(ctx, refs, prior, false); err != nil {
		return err
	}
	next := refs[0].sha
	_, err = target.git(ctx, "read-tree", "-u", "-m", prior, next)
	updated := err == nil
	if updated {
		err = o.publish(ctx, refs)
	}
	if err == nil || importUncertain(err) {
		return err
	}
	restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if target.changeRefs(restore, refs, prior, true) != nil {
		return importFailure("destination_restore_failed")
	}
	if updated {
		if _, restoreErr := target.git(restore, "read-tree", "-u", "-m", next, prior); restoreErr != nil {
			return importFailure("destination_restore_failed")
		}
	}
	return err
}

func (g importGit) verifyImportReceipt(ctx context.Context, refs []importRef, parents, subject, denial string) error {
	for _, r := range refs[1:] {
		got, err := g.ref(ctx, r.name)
		if err != nil {
			return err
		}
		if got != r.sha {
			return importFailure(denial)
		}
	}
	message, err := g.git(ctx, "show", "-s", "--format=%P%n%s", refs[0].sha)
	if err != nil {
		return err
	}
	if message != parents+"\n"+subject {
		return importFailure(denial)
	}
	return nil
}

func applyImportRepository(ctx context.Context, o importRepositoryOptions) (string, string, error) {
	if !gitSHARe.MatchString(o.SourceHead) || !gitSHARe.MatchString(o.DestinationHead) {
		return "", "", importFailure("invalid_git_head")
	}
	if !importIDRe.MatchString(o.ImportID) {
		return "", "", importFailure("invalid_import_id")
	}
	source, target := importGit{dir: o.SourceDir}, importGit{dir: o.TargetDir}
	current, err := target.cleanMain(ctx)
	if err != nil {
		return "", "", err
	}
	head, err := source.head(ctx)
	if err != nil || head != o.SourceHead {
		return "", "", importFailure("source_changed")
	}
	if _, _, _, _, err = source.tracked(ctx, head); err != nil {
		return "", "", err
	}
	if _, blocked, err := source.history(ctx, head); err != nil {
		return "", "", err
	} else if blocked {
		return "", "", importFailure("unsafe_git_entry")
	}
	base := importRefRoot(o.ImportID)
	refs := []importRef{{importMain, current}, {base + "source", head}, {base + "commit", current}}
	if current != o.DestinationHead {
		if err = target.verifyImportReceipt(ctx, refs, o.DestinationHead+" "+head, "Import agent workspace ("+o.ImportID+")", "destination_changed"); err != nil {
			return "", "", err
		}
		return current, refs[1].name, o.promote(ctx, current, "destination_changed", refs, true)
	}
	commit, err := o.stage(ctx)
	if err == nil {
		refs[0].sha, refs[2].sha = commit, commit
		err = o.promote(ctx, current, "destination_changed", refs, false)
	}
	if err != nil {
		if !importUncertain(err) && o.CleanupBlobs != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if cleanupErr := o.CleanupBlobs(cleanup); cleanupErr != nil {
				return "", "", errors.Join(err, cleanupErr)
			}
		}
		return "", "", err
	}
	return commit, refs[1].name, nil
}

func rollbackImportRepository(ctx context.Context, o importRepositoryOptions) (string, error) {
	if !gitSHARe.MatchString(o.ImportCommit) || !gitSHARe.MatchString(o.DestinationHead) {
		return "", importFailure("invalid_git_head")
	}
	if !importIDRe.MatchString(o.ImportID) {
		return "", importFailure("invalid_import_id")
	}
	const denied = "rollback_window_closed"
	g := importGit{dir: o.TargetDir}
	current, err := g.cleanMain(ctx)
	if err != nil {
		return "", err
	}
	tree, err := g.git(ctx, "rev-parse", "--verify", o.DestinationHead+"^{tree}")
	if err != nil {
		return "", err
	}
	subject := "Rollback agent import (" + o.ImportID + ")"
	refs := []importRef{{importMain, current}, {importRefRoot(o.ImportID) + "rollback", current}}
	if current != o.ImportCommit {
		if err = g.verifyImportReceipt(ctx, refs, o.ImportCommit, subject, denied); err != nil {
			return "", err
		}
		actual, err := g.git(ctx, "rev-parse", "--verify", current+"^{tree}")
		if err != nil || tree != actual {
			return "", importFailure(denied)
		}
		return current, o.promote(ctx, current, denied, refs, true)
	}
	commit, err := g.commit(ctx, tree, subject, o.ImportCommit)
	if err != nil {
		return "", err
	}
	refs[0].sha, refs[1].sha = commit, commit
	if err = o.promote(ctx, current, denied, refs, false); err != nil {
		return "", err
	}
	return commit, nil
}
