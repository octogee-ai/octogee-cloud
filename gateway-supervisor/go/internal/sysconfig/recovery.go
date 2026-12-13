package sysconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

type CommitSource string

const (
	CommitSourceAutoWatch           CommitSource = "auto-watch"
	CommitSourceBootMigration       CommitSource = "boot-migration"
	CommitSourceRecovery            CommitSource = "recovery"
	CommitSourceMigrationCheckpoint CommitSource = "migration-checkpoint"
	CommitSourceMigrationRestore    CommitSource = "migration-restore"
)

type RecoveryOutcome string

const (
	RecoveryAccepted    RecoveryOutcome = "accepted"
	RecoveryRecovered   RecoveryOutcome = "recovered"
	RecoveryUnavailable RecoveryOutcome = "unavailable"
)

type RecoveryResult struct {
	Outcome             RecoveryOutcome
	AcceptedCommit      string
	RejectedCommit      string
	RecoveredFromCommit string
	ErrorCode           string
}

type RecoveryOptions struct {
	Slug           string
	OpenClawDir    string
	RepoDir        string
	ConfigPath     string
	LookupEnv      func(string) string
	GitExec        GitExecFn
	ValidateConfig func(configPath string) error
	Now            func() time.Time
	KeyPath        string
	AcceptCurrent  *bool
	ReadCommitBlob ReadCommitBlobFn
}

type RemoteConvergenceOutcome string

const (
	ConvergenceAdopted     RemoteConvergenceOutcome = "adopted"
	ConvergenceUnavailable RemoteConvergenceOutcome = "unavailable"
)

type RemoteConvergenceResult struct {
	Outcome       RemoteConvergenceOutcome
	AdoptedCommit string
	ErrorCode     string
}

type RemoteConvergenceOptions struct {
	Slug           string
	OpenClawDir    string
	RepoDir        string
	ConfigPath     string
	ExpectedCommit string
	LookupEnv      func(string) string
	GitExec        GitExecFn
	ValidateConfig func(configPath string) error
	KeyPath        string
	ReadCommitBlob ReadCommitBlobFn
}

type durableCandidate struct {
	config    []byte
	metadata  []byte
	gitignore []byte
}

func safeTrailerValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "unknown"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "unknown"
	}
	return out
}

func AttributedCommitArgs(subject string, source CommitSource, lookup func(string) string, migrationSourceCommit string) ([]string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if migrationSourceCommit != "" && !gitSHARe.MatchString(migrationSourceCommit) {
		return nil, errors.New("migration source commit must be a valid git SHA")
	}
	migrationTrailer := ""
	if migrationSourceCommit != "" {
		migrationTrailer = "\nOctogee-Migration-Source: " + migrationSourceCommit
	}
	body := fmt.Sprintf("Octogee-Config-Source: %s\nOctogee-Gateway: %s\nOpenClaw-Version: %s%s",
		source,
		safeTrailerValue(lookup("GATEWAY_ID")),
		safeTrailerValue(lookup("OPENCLAW_VERSION")),
		migrationTrailer,
	)
	return []string{"commit", "-m", subject, "-m", body}, nil
}

func writeRecoveryFile(filePath string, contents []byte) error {
	tmp := filePath + ".tmp"
	if err := os.WriteFile(tmp, contents, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(filePath, 0o600)
}

func parseJSONObject(contents []byte) (map[string]any, error) {
	var parsed any
	if err := json.Unmarshal(contents, &parsed); err != nil {
		return nil, err
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("openclaw.json must contain an object")
	}
	return obj, nil
}

func normalizeCandidate(
	candidate durableCandidate,
	candidatePath string,
	lookup func(string) string,
	validateConfig func(string) error,
	reconcile bool,
) (string, bool) {
	defer func() { _ = os.Remove(candidatePath) }()
	if err := AssertSystemConfigMetadata(string(candidate.metadata)); err != nil {
		return "", false
	}
	if err := AssertSystemConfigGitignore(string(candidate.gitignore)); err != nil {
		return "", false
	}
	config, err := parseJSONObject(candidate.config)
	if err != nil {
		return "", false
	}
	if reconcile {
		if _, err := ReconcilePlatformInvariants(config, lookup); err != nil {
			return "", false
		}
	}
	if err := AssertPlatformInvariants(config, lookup); err != nil {
		return "", false
	}
	normalized := string(candidate.config)
	if reconcile {
		raw, err := marshalIndentedJSON(config)
		if err != nil {
			return "", false
		}
		normalized = string(raw)
	} else if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}
	if err := writeRecoveryFile(candidatePath, []byte(normalized)); err != nil {
		return "", false
	}
	if validateConfig != nil {
		if err := validateConfig(candidatePath); err != nil {
			return "", false
		}
	}
	return normalized, true
}

func historyCandidate(
	repoDir string,
	readBlob ReadCommitBlobFn,
	execGit GitExecFn,
	keyPath string,
	commit string,
) (durableCandidate, bool) {
	blobReader := readBlob
	if blobReader == nil {
		if execGit != nil {
			blobReader = func(_ string, ref, filename string) ([]byte, bool) {
				out, ok := execGit(repoDir, []string{"show", ref + ":" + filename}, keyPath)
				if !ok {
					return nil, false
				}
				return []byte(out), true
			}
		} else {
			blobReader = DefaultReadSystemConfigCommitBlob
		}
	}
	cfg, ok := blobReader(repoDir, commit, OpenClawConfigFilename)
	if !ok {
		return durableCandidate{}, false
	}
	meta, ok := blobReader(repoDir, commit, SystemConfigMetadataFilename)
	if !ok {
		return durableCandidate{}, false
	}
	ign, ok := blobReader(repoDir, commit, SystemConfigGitignoreFilename)
	if !ok {
		return durableCandidate{}, false
	}
	return durableCandidate{config: cfg, metadata: meta, gitignore: ign}, true
}

func restoreValidCommittedHead(
	repoDir, configPath, candidatePath, keyPath string,
	lookup func(string) string,
	execGit GitExecFn,
	readBlob ReadCommitBlobFn,
	validateConfig func(string) error,
	commit string,
) bool {
	if !gitSHARe.MatchString(commit) {
		return false
	}
	cand, ok := historyCandidate(repoDir, readBlob, execGit, keyPath, commit)
	if !ok {
		return false
	}
	if _, ok := normalizeCandidate(cand, candidatePath, lookup, validateConfig, false); !ok {
		return false
	}
	if err := writeRecoveryFile(filepath.Join(repoDir, SystemConfigMetadataFilename), cand.metadata); err != nil {
		return false
	}
	if err := writeRecoveryFile(filepath.Join(repoDir, SystemConfigGitignoreFilename), cand.gitignore); err != nil {
		return false
	}
	if err := writeRecoveryFile(configPath, cand.config); err != nil {
		return false
	}
	return true
}

func recoverFromHistory(
	opts RecoveryOptions,
	lookup func(string) string,
	execGit GitExecFn,
	keyPath string,
	rejectedCommit string,
	candidatePath string,
	history string,
) RecoveryResult {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	for _, rawCommit := range strings.Split(history, "\n") {
		commit := strings.TrimSpace(rawCommit)
		if commit == "" || !gitSHARe.MatchString(commit) {
			continue
		}
		cand, ok := historyCandidate(opts.RepoDir, opts.ReadCommitBlob, execGit, keyPath, commit)
		if !ok {
			continue
		}
		normalized, ok := normalizeCandidate(cand, candidatePath, lookup, opts.ValidateConfig, true)
		if !ok {
			continue
		}
		if err := writeRecoveryFile(opts.ConfigPath, []byte(normalized)); err != nil {
			continue
		}
		if err := writeRecoveryFile(filepath.Join(opts.RepoDir, SystemConfigMetadataFilename), cand.metadata); err != nil {
			continue
		}
		if err := writeRecoveryFile(filepath.Join(opts.RepoDir, SystemConfigGitignoreFilename), cand.gitignore); err != nil {
			continue
		}
		if _, ok := execGit(opts.RepoDir, []string{"add", OpenClawConfigFilename, SystemConfigMetadataFilename, SystemConfigGitignoreFilename}, keyPath); !ok {
			return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit, ErrorCode: "recovery-stage-failed"}
		}
		stamp := nowFn().UTC().Format("2006-01-02T15:04:05.000Z")
		commitArgs, err := AttributedCommitArgs("recovery: restore accepted openclaw config "+stamp, CommitSourceRecovery, lookup, "")
		if err != nil {
			return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit, ErrorCode: "recovery-commit-failed"}
		}
		if _, ok := execGit(opts.RepoDir, commitArgs, keyPath); !ok {
			return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit, ErrorCode: "recovery-commit-failed"}
		}
		if _, ok := execGit(opts.RepoDir, []string{"push", "origin", "main"}, keyPath); !ok {
			return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit, ErrorCode: "recovery-push-failed"}
		}
		acceptedCommit, ok := execGit(opts.RepoDir, []string{"rev-parse", "HEAD"}, keyPath)
		if !ok || acceptedCommit == "" {
			return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit, ErrorCode: "recovery-head-unavailable"}
		}
		return RecoveryResult{
			Outcome:             RecoveryRecovered,
			RejectedCommit:      rejectedCommit,
			RecoveredFromCommit: commit,
			AcceptedCommit:      acceptedCommit,
		}
	}
	return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit}
}

func isAttributedMigrationReplay(opts RemoteConvergenceOptions, lookup func(string) string, execGit GitExecFn, keyPath, commit string) bool {
	if !gitSHARe.MatchString(commit) || strings.TrimSpace(lookup("GATEWAY_ID")) == "" {
		return false
	}
	parent, ok := execGit(opts.RepoDir, []string{"rev-parse", commit + "^"}, keyPath)
	if !ok || parent != opts.ExpectedCommit {
		return false
	}
	message, ok := execGit(opts.RepoDir, []string{"show", "-s", "--format=%B", commit}, keyPath)
	if !ok {
		return false
	}
	lines := map[string]bool{}
	for _, line := range strings.Split(message, "\n") {
		lines[strings.TrimSpace(line)] = true
	}
	targetGateway := lines["Octogee-Gateway: "+safeTrailerValue(lookup("GATEWAY_ID"))]
	migrationCheckpoint := lines["Octogee-Config-Source: migration-checkpoint"] &&
		lines["Octogee-Migration-Source: "+opts.ExpectedCommit]
	bootCheckpoint := lines["Octogee-Config-Source: boot-migration"]
	return targetGateway && (migrationCheckpoint || bootCheckpoint)
}

func ConvergeSystemConfigToRemoteCommit(opts RemoteConvergenceOptions) RemoteConvergenceResult {
	if !gitSHARe.MatchString(opts.ExpectedCommit) {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "invalid-expected-commit"}
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	execGit := opts.GitExec
	if execGit == nil {
		execGit = systemConfigGitRunner(opts.Slug, nil, lookup, nil, nil)
	}
	keyPath := opts.KeyPath
	if _, ok := execGit(opts.RepoDir, []string{"fetch", "origin", "main"}, keyPath); !ok {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-fetch-failed"}
	}
	fetchedCommit, ok := execGit(opts.RepoDir, []string{"rev-parse", "FETCH_HEAD"}, keyPath)
	replayedTargetCommit := false
	adoptedCommit := ""
	if ok && fetchedCommit == opts.ExpectedCommit {
		adoptedCommit = fetchedCommit
	} else if ok && fetchedCommit != "" && isAttributedMigrationReplay(opts, lookup, execGit, keyPath, fetchedCommit) {
		adoptedCommit = fetchedCommit
		replayedTargetCommit = true
	} else {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-commit-mismatch"}
	}
	if head, ok := execGit(opts.RepoDir, []string{"rev-parse", "HEAD"}, keyPath); ok && head == adoptedCommit {
		return RemoteConvergenceResult{Outcome: ConvergenceAdopted, AdoptedCommit: adoptedCommit}
	}
	cand, ok := historyCandidate(opts.RepoDir, opts.ReadCommitBlob, execGit, keyPath, adoptedCommit)
	if !ok {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-durable-set-unavailable"}
	}
	candidatePath := filepath.Join(opts.OpenClawDir, "system_config.migration-converge-candidate.json")
	normalizedConfig, ok := normalizeCandidate(cand, candidatePath, lookup, opts.ValidateConfig, !replayedTargetCommit)
	if !ok {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-config-invalid"}
	}
	if _, ok := execGit(opts.RepoDir, []string{"reset", "--hard", adoptedCommit}, keyPath); !ok {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-adoption-failed"}
	}
	if err := atomicfile.ReplaceFileAtomically(opts.ConfigPath, []byte(normalizedConfig), 0o600); err != nil {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-adoption-failed"}
	}
	if err := atomicfile.ReplaceFileAtomically(filepath.Join(opts.RepoDir, SystemConfigMetadataFilename), cand.metadata, 0o600); err != nil {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-adoption-failed"}
	}
	if err := atomicfile.ReplaceFileAtomically(filepath.Join(opts.RepoDir, SystemConfigGitignoreFilename), cand.gitignore, 0o600); err != nil {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-adoption-failed"}
	}
	headAfter, ok := execGit(opts.RepoDir, []string{"rev-parse", "HEAD"}, keyPath)
	if !ok || headAfter != adoptedCommit {
		return RemoteConvergenceResult{Outcome: ConvergenceUnavailable, ErrorCode: "remote-adoption-unverified"}
	}
	return RemoteConvergenceResult{Outcome: ConvergenceAdopted, AdoptedCommit: adoptedCommit}
}

func RecoverSystemConfigHead(opts RecoveryOptions) RecoveryResult {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	execGit := opts.GitExec
	if execGit == nil {
		execGit = systemConfigGitRunner(opts.Slug, nil, lookup, nil, nil)
	}
	keyPath := opts.KeyPath
	rejectedCommit, ok := execGit(opts.RepoDir, []string{"rev-parse", "HEAD"}, keyPath)
	if !ok || rejectedCommit == "" {
		return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: "unknown", ErrorCode: "head-unavailable"}
	}
	candidatePath := filepath.Join(opts.OpenClawDir, "system_config.recovery-candidate.json")
	acceptCurrent := opts.AcceptCurrent == nil || *opts.AcceptCurrent
	if acceptCurrent {
		cfgBytes, err1 := os.ReadFile(opts.ConfigPath)
		metaBytes, err2 := os.ReadFile(filepath.Join(opts.RepoDir, SystemConfigMetadataFilename))
		ignBytes, err3 := os.ReadFile(filepath.Join(opts.RepoDir, SystemConfigGitignoreFilename))
		if err1 == nil && err2 == nil && err3 == nil {
			cand := durableCandidate{config: cfgBytes, metadata: metaBytes, gitignore: ignBytes}
			if _, ok := normalizeCandidate(cand, candidatePath, lookup, opts.ValidateConfig, false); ok {
				return RecoveryResult{Outcome: RecoveryAccepted, AcceptedCommit: rejectedCommit}
			}
		}
		_ = os.Remove(candidatePath)
	}
	if restoreValidCommittedHead(
		opts.RepoDir, opts.ConfigPath, candidatePath, keyPath,
		lookup, execGit, opts.ReadCommitBlob, opts.ValidateConfig, rejectedCommit,
	) {
		return RecoveryResult{Outcome: RecoveryAccepted, AcceptedCommit: rejectedCommit}
	}
	history, ok := execGit(opts.RepoDir, []string{"rev-list", "HEAD"}, keyPath)
	if !ok {
		return RecoveryResult{Outcome: RecoveryUnavailable, RejectedCommit: rejectedCommit, ErrorCode: "history-unavailable"}
	}
	return recoverFromHistory(opts, lookup, execGit, keyPath, rejectedCommit, candidatePath, history)
}

func durableFilesEqual(a, b durableCandidate) bool {
	return bytes.Equal(a.config, b.config) && bytes.Equal(a.metadata, b.metadata) && bytes.Equal(a.gitignore, b.gitignore)
}
