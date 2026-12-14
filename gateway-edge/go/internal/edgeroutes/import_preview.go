package edgeroutes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

type preparedImportSource struct {
	repoDir, head string
	cleanup       func()
	inspection    importMap
}

func (rt *defaultAgentImportRuntime) githubSource(ctx context.Context, owner, repo, branch string) (*preparedImportSource, error) {
	if !validBranchName(branch) || !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || strings.HasPrefix(repo, "-") || repo == "." || repo == ".." {
		return nil, importError("invalid_github_source", "GitHub owner, repository, or branch is invalid")
	}
	tok, err := rt.store.ReadGithubToken(ctx)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, importError("github_not_connected", "GitHub is not connected")
	}
	if strings.ContainsAny(tok, "\r\n") {
		return nil, importError("invalid_github_token", "GitHub OAuth token is invalid")
	}
	sz, err := rt.store.ReadGithubRepoSize(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	if sz > maxGithubRepoKiB {
		return nil, importError("archive_too_large", "GitHub repository exceeds the 128 MiB import limit")
	}
	tmpRoot, err := os.MkdirTemp("", "octogee-agent-import-github-")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpRoot) }
	repoDir := filepath.Join(tmpRoot, "source")
	credHelper := `credential.https://github.com.helper=!f() { test "$1" = get || exit 0; printf '%s\n' username=x-access-token password="$OCTOGEE_GITHUB_TOKEN"; }; f`
	cloneCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cloneCtx, "/usr/bin/git", workspace.WorkspaceGitHardeningPins()...)
	cmd.Args = append(cmd.Args, "-c", credHelper, "clone", "--quiet", "--single-branch", "--no-checkout", "--no-tags", "--branch="+branch, "--", fmt.Sprintf("https://github.com/%s/%s.git", owner, repo), repoDir)
	cmd.Dir = tmpRoot
	cmd.Env = workspace.WorkspaceGitEnv(map[string]string{"HOME": tmpRoot, "OCTOGEE_GITHUB_TOKEN": tok}, tmpRoot)
	if err := cmd.Run(); err != nil {
		cleanup()
		return nil, importError("github_clone_failed", "GitHub repository could not be cloned")
	}
	head, err := (importGit{dir: repoDir}).head(ctx)
	if err != nil {
		cleanup()
		return nil, importError("git_source_invalid", "GitHub source has no commit")
	}
	head, err = sanitizeImportHistory(ctx, repoDir, head)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &preparedImportSource{repoDir: repoDir, head: head, cleanup: cleanup}, nil
}

func (rt *defaultAgentImportRuntime) inspectSource(ctx context.Context, src *preparedImportSource) error {
	stats, err := inspectImportRepository(ctx, src.repoDir)
	if err != nil {
		return err
	}
	if stats["head"] != src.head {
		return importError("source_changed", "source changed during inspection")
	}
	findings, err := RunGitleaksScan(ctx, src.repoDir, GitleaksRunnerConfig{GitleaksBin: rt.gitleaksBin, ConfigPath: rt.gitleaksConfig})
	if err != nil {
		return err
	}
	if len(findings) > 0 {
		return &AgentImportError{Code: "secret_findings", Message: "Source repository contains potential secrets", Findings: findings}
	}
	src.inspection = stats
	return nil
}

func (rt *defaultAgentImportRuntime) prepareImportSource(ctx context.Context, plan importMap, importID string) (*preparedImportSource, error) {
	if !importIDRe.MatchString(importID) {
		return nil, importError("invalid_import_id", "invalid import ID")
	}
	source := importObj(plan["source"])
	var src *preparedImportSource
	switch source["kind"] {
	case "github":
		var err error
		src, err = rt.githubSource(ctx, importStr(source["owner"]), importStr(source["repo"]), importStr(source["branch"]))
		if err != nil {
			return nil, err
		}
	case "local":
		resp, err := rt.store.request(ctx, http.MethodGet, "/archives/"+importID, nil, nil)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
			return nil, importError("agent_import_broker_failed", "could not load local import archive")
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxImportArchiveBytes+1))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK || len(data) > maxImportArchiveBytes || sha256Prefixed(data) != source["archiveDigest"] {
			return nil, importError("local_archive_missing", "local import archive is missing or changed")
		}
		dir, head, _, _, cleanup, err := restoreLocalSource(ctx, data)
		if err != nil {
			return nil, err
		}
		src = &preparedImportSource{repoDir: dir, head: head, cleanup: cleanup}
	default:
		return nil, importError("import_plan_missing", "invalid import source")
	}
	if src.head != source["head"] {
		src.cleanup()
		return nil, importError("source_changed", "source changed after preview")
	}
	if err := rt.inspectSource(ctx, src); err != nil {
		src.cleanup()
		return nil, err
	}
	return src, nil
}

func (rt *defaultAgentImportRuntime) PreviewGithub(ctx context.Context, uid, slug, gatewayID string, policy importMap, owner, repo, branch string, artifacts importMap) (any, error) {
	if _, err := normalizedImportArtifacts(artifacts); err != nil {
		return nil, err
	}
	src, err := rt.githubSource(ctx, owner, repo, branch)
	if err != nil {
		return nil, err
	}
	defer src.cleanup()
	return rt.finishPreview(ctx, uid, slug, gatewayID, src, policy, importMap{"kind": "github", "owner": owner, "repo": repo, "branch": branch, "head": src.head}, artifacts, nil)
}

func (rt *defaultAgentImportRuntime) PreviewLocal(ctx context.Context, uid, slug, gatewayID string, policy importMap, archive []byte) (any, error) {
	dir, head, manifest, artifacts, cleanup, err := restoreLocalSource(ctx, archive)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	src := &preparedImportSource{repoDir: dir, head: head, cleanup: cleanup}
	source := importMap{"kind": "local", "head": head, "archiveDigest": sha256Prefixed(archive), "hadGit": manifest["hadGit"], "uncommittedFileCount": manifest["uncommittedFileCount"]}
	return rt.finishPreview(ctx, uid, slug, gatewayID, src, policy, source, artifacts, archive)
}

func (rt *defaultAgentImportRuntime) finishPreview(ctx context.Context, uid, slug, gatewayID string, src *preparedImportSource, policy, source, artifacts importMap, archive []byte) (any, error) {
	if err := rt.inspectSource(ctx, src); err != nil {
		return nil, err
	}
	target, head, clean, err := readWorkspaceStateForImport(ctx, slug, rt.getenv)
	if err != nil {
		return nil, err
	}
	if !clean {
		return nil, importError("destination_dirty", "commit or discard Octogee workspace changes before import")
	}
	original, err := normalizedImportArtifacts(artifacts)
	if err != nil {
		return nil, err
	}
	doctor, err := runDoctor(ctx, importObj(original["doctorCandidate"]), rt.getenv, rt.store.httpClient)
	if err != nil || !validImportDoctor(doctor) {
		doctor = importMap{"outcome": "failed", "doctorVersion": "unavailable", "changedPaths": []string{}, "diagnostics": []string{"doctor_unavailable"}}
	}
	config := planImportConfig(original, doctor, policy)
	comparison, err := compareImportWorkspaces(ctx, src.repoDir, target, policy)
	if err != nil {
		return nil, err
	}
	plan := importMap{"uid": uid, "slug": slug, "gatewayId": gatewayID, "source": source, "destinationHead": head, "artifacts": artifacts, "config": config, "workspacePolicy": policy}
	hash, err := importApprovalHash(plan, src.inspection, comparison)
	if err != nil {
		return nil, err
	}
	plan["approvalHash"] = hash
	for _, k := range []string{"commitCount", "fileCount", "totalBytes", "workspaceDigest"} {
		comparison[k] = src.inspection[k]
	}
	comparison["historyPreserved"] = source["kind"] == "github" || source["hadGit"] == true
	id := newImportUUID()
	preview := importMap{"id": id, "source": source, "destinationHead": head, "workspace": comparison, "doctor": doctor, "config": config, "workspacePolicy": policy, "approvalHash": hash}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	record := importMap{"id": id, "uid": uid, "slug": slug, "gatewayId": gatewayID, "status": "previewed", "source": source, "destinationHead": head, "approvalHash": hash, "preview": preview, "createdAt": now, "updatedAt": now, "completedAt": nil, "warnings": []string{}}
	if err = rt.store.jsonPut(ctx, "/plans/"+id, plan); err == nil && archive != nil {
		_, err = rt.store.jsonRequest(ctx, http.MethodPut, "/archives/"+id, map[string]string{"content-type": "application/zip"}, archive)
	}
	if err == nil {
		err = rt.store.jsonPut(ctx, "/records/"+id, record)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, cleanupErr := rt.store.jsonRequest(cleanup, http.MethodDelete, "/staging/"+id, nil, nil)
		return nil, errors.Join(err, cleanupErr)
	}
	return preview, nil
}
