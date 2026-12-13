package sysconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

var precommitCheckpointFailures = map[string]bool{
	"invalid-builder-slug":         true,
	"checkout-unavailable":         true,
	"openclaw-json-missing":        true,
	"remote-head-unavailable":      true,
	"non-fast-forward-conflict":    true,
	"status-check-failed":          true,
	"validation-failed":            true,
	"validation-restore-failed":    true,
	"platform-invariant-violation": true,
	"stage-failed":                 true,
	"sync-locked":                  true,
}

type AdoptionResult struct {
	Applied        bool
	ApprovalHash   string
	ChangedPaths   []string
	AcceptedCommit string
}

type AdoptionOptions struct {
	Slug           string
	SourcePath     string
	OpenClawDir    string
	LookupEnv      func(string) string
	ApproveHash    string
	HasApproveHash bool
	ValidateConfig func(configPath string) error
	WriteSecrets   func(ctx context.Context, openclawDir string, change mmsecrets.SecretChange) (bool, error)
	Checkpoint     func(slug string, opts SyncOptions) (SyncResult, error)
	Broker         *giteabroker.Client
	GitExec        GitExecFn
}

type AdoptionApprovalError struct{}

func (e *AdoptionApprovalError) Error() string {
	return "adoption approval hash does not match the validated candidate"
}

type AdoptionCheckpointError struct {
	LocalState      string
	CheckpointError error
	RollbackError   error
}

func (e *AdoptionCheckpointError) Error() string {
	return "config adoption checkpoint failed; local state is " + e.LocalState
}

type AdoptionLockError struct{}

func (e *AdoptionLockError) Error() string {
	return "config adoption cannot acquire the durable config writer lock"
}

type adoptionBaselineInfo struct {
	mode             string
	acceptedCommit   string
	localHead        string
	repositoryStatus string
}

type preparedAdoption struct {
	currentContents string
	currentSecrets  map[string]string
	nextSecrets     map[string]string
	contents        string
	approvalHash    string
	changedPaths    []string
}

func canRestoreAfterCheckpointFailure(res SyncResult) bool {
	if res.Committed || res.Pushed {
		return false
	}
	if res.Rejected {
		return true
	}
	code := res.ErrorCode
	if code == "" {
		code = res.Skipped
	}
	return precommitCheckpointFailures[code]
}

func readAdoptionSecrets(openclawDir string) (map[string]string, error) {
	secrets, err := mmsecrets.ReadSecrets(openclawDir)
	if err != nil {
		return nil, err
	}
	for _, val := range secrets {
		if val == "" {
			return nil, errors.New("Mattermost account secret store contains an invalid value")
		}
	}
	return secrets, nil
}

func setMattermostProviderPath(config map[string]any, providerPath string) {
	secrets, _ := config["secrets"].(map[string]any)
	if secrets == nil {
		return
	}
	providers, _ := secrets["providers"].(map[string]any)
	if providers == nil {
		return
	}
	provider, _ := providers["octogee-mattermost"].(map[string]any)
	if provider == nil {
		return
	}
	provider["path"] = providerPath
}

func validateAdoptionCandidate(
	candidate map[string]any,
	secrets map[string]string,
	openclawDir string,
	validate func(string) error,
) error {
	validationDir, err := os.MkdirTemp(openclawDir, ".system-config-adoption-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(validationDir) }()
	if err := os.Chmod(validationDir, 0o700); err != nil {
		return err
	}
	validationSecretsPath := filepath.Join(validationDir, "mattermost-accounts.json")
	validationConfigPath := filepath.Join(validationDir, OpenClawConfigFilename)
	secretsBytes, err := marshalCleanIndentedJSON(secrets)
	if err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(validationSecretsPath, secretsBytes, 0o600); err != nil {
		return err
	}
	validationCandidate := cloneMap(candidate)
	setMattermostProviderPath(validationCandidate, validationSecretsPath)
	cfgBytes, err := marshalCleanIndentedJSON(validationCandidate)
	if err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(validationConfigPath, cfgBytes, 0o600); err != nil {
		return err
	}
	if validate != nil {
		return validate(validationConfigPath)
	}
	return nil
}

func changedJSONPaths(before, after any, prefix string) []string {
	if jsonEqual(before, after) {
		return nil
	}
	beforeMap, beforeIsMap := before.(map[string]any)
	afterMap, afterIsMap := after.(map[string]any)
	if !beforeIsMap || beforeMap == nil || !afterIsMap || afterMap == nil {
		if prefix != "" {
			return []string{prefix}
		}
		return []string{"root"}
	}
	keySet := map[string]bool{}
	for k := range beforeMap {
		keySet[k] = true
	}
	for k := range afterMap {
		keySet[k] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var paths []string
	for _, k := range keys {
		childPath := k
		if prefix != "" {
			childPath = prefix + "." + k
		}
		bVal, bOK := beforeMap[k]
		aVal, aOK := afterMap[k]
		if !bOK {
			paths = append(paths, changedJSONPaths(map[string]any{}, aVal, childPath)...)
			continue
		}
		if !aOK {
			paths = append(paths, changedJSONPaths(bVal, map[string]any{}, childPath)...)
			continue
		}
		paths = append(paths, changedJSONPaths(bVal, aVal, childPath)...)
	}
	return paths
}

func referencedMattermostSecretKey(value any) (string, bool) {
	obj, ok := value.(map[string]any)
	if !ok || obj == nil {
		return "", false
	}
	botToken, ok := obj["botToken"].(map[string]any)
	if !ok || botToken == nil {
		return "", false
	}
	canonical, err := mmsecrets.SecretRef("probe")
	if err != nil {
		return "", false
	}
	if botToken["source"] != canonical.Source || botToken["provider"] != canonical.Provider {
		return "", false
	}
	id, ok := botToken["id"].(string)
	if !ok || !strings.HasPrefix(id, "/") || len(id) < 2 {
		return "", false
	}
	unescaped := strings.ReplaceAll(strings.ReplaceAll(id[1:], "~1", "/"), "~0", "~")
	return unescaped, true
}

func desiredMattermostSecrets(candidate map[string]any, extracted, current map[string]string) map[string]string {
	channels, _ := candidate["channels"].(map[string]any)
	mm, _ := channels["mattermost"].(map[string]any)
	accounts, _ := mm["accounts"].(map[string]any)
	next := map[string]string{}
	for _, acc := range accounts {
		key, ok := referencedMattermostSecretKey(acc)
		if !ok {
			continue
		}
		if v, exists := extracted[key]; exists {
			next[key] = v
		} else if v, exists := current[key]; exists {
			next[key] = v
		}
	}
	return next
}

func secretChange(before, after map[string]string) mmsecrets.SecretChange {
	set := map[string]string{}
	for k, v := range after {
		if bv, exists := before[k]; !exists || bv != v {
			set[k] = v
		}
	}
	var remove []string
	for k := range before {
		if _, exists := after[k]; !exists {
			remove = append(remove, k)
		}
	}
	sort.Strings(remove)
	return mmsecrets.SecretChange{Set: set, Remove: remove}
}

func hasSecretChanges(change mmsecrets.SecretChange) bool {
	return len(change.Set) > 0 || len(change.Remove) > 0
}

type acceptedApprovalPayload struct {
	AcceptedCommit    string            `json:"acceptedCommit"`
	CurrentConfigHash string            `json:"currentConfigHash"`
	Candidate         string            `json:"candidate"`
	SecretDigests     map[string]string `json:"secretDigests"`
}

type unavailableApprovalPayload struct {
	UnavailableHead      string            `json:"unavailableHead"`
	RepositoryStatusHash string            `json:"repositoryStatusHash"`
	CurrentConfigHash    string            `json:"currentConfigHash"`
	Candidate            string            `json:"candidate"`
	SecretDigests        map[string]string `json:"secretDigests"`
}

func encodeCompactUnescapedJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func adoptionApprovalHash(contents string, secrets map[string]string, baseline adoptionBaselineInfo, currentContents string) (string, error) {
	secretDigests := make(map[string]string, len(secrets))
	for k, v := range secrets {
		sum := sha256.Sum256([]byte(v))
		secretDigests[k] = hex.EncodeToString(sum[:])
	}
	curSum := sha256.Sum256([]byte(currentContents))
	curHash := hex.EncodeToString(curSum[:])
	var payloadBytes []byte
	var err error
	if baseline.mode == "accepted" {
		payloadBytes, err = encodeCompactUnescapedJSON(acceptedApprovalPayload{
			AcceptedCommit:    baseline.acceptedCommit,
			CurrentConfigHash: curHash,
			Candidate:         contents,
			SecretDigests:     secretDigests,
		})
	} else {
		stSum := sha256.Sum256([]byte(baseline.repositoryStatus))
		payloadBytes, err = encodeCompactUnescapedJSON(unavailableApprovalPayload{
			UnavailableHead:      baseline.localHead,
			RepositoryStatusHash: hex.EncodeToString(stSum[:]),
			CurrentConfigHash:    curHash,
			Candidate:            contents,
			SecretDigests:        secretDigests,
		})
	}
	if err != nil {
		return "", err
	}
	finalSum := sha256.Sum256(payloadBytes)
	return "sha256:" + hex.EncodeToString(finalSum[:]), nil
}

func computeAdoptionBaseline(opts AdoptionOptions, targetPath string, lookup func(string) string) (adoptionBaselineInfo, error) {
	repoDir := filepath.Dir(targetPath)
	broker := opts.Broker
	if broker == nil {
		broker = giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	}
	execGit := systemConfigGitRunner(opts.Slug, broker, lookup, nil, opts.GitExec)
	localHead, headOK := execGit(repoDir, []string{"rev-parse", "HEAD"}, "")
	status := ReadFullStatus(opts.OpenClawDir)
	acceptedCommit, hasAccepted := status["acceptedCommit"].(string)
	if headOK && shortGitSHARe.MatchString(localHead) && hasAccepted && shortGitSHARe.MatchString(acceptedCommit) && localHead == acceptedCommit {
		return adoptionBaselineInfo{mode: "accepted", acceptedCommit: acceptedCommit}, nil
	}
	if headOK && shortGitSHARe.MatchString(localHead) && !hasAccepted && status["state"] == string(StateUnavailable) && status["bootRecovery"] == "unavailable" {
		repoStatus, stOK := execGit(repoDir, []string{"status", "--porcelain=v1", "--untracked-files=all"}, "")
		if stOK {
			return adoptionBaselineInfo{
				mode:             "unavailable",
				localHead:        localHead,
				repositoryStatus: repoStatus,
			}, nil
		}
	}
	return adoptionBaselineInfo{}, &AdoptionApprovalError{}
}

func prepareAdoption(opts AdoptionOptions, lookup func(string) string) (preparedAdoption, error) {
	targetPath := SystemConfigPath(opts.OpenClawDir)
	currentBytes, err := os.ReadFile(targetPath)
	if err != nil {
		return preparedAdoption{}, err
	}
	currentContents := string(currentBytes)
	baseline, err := computeAdoptionBaseline(opts, targetPath, lookup)
	if err != nil {
		return preparedAdoption{}, err
	}
	current, err := parseJSONObject(currentBytes)
	if err != nil && baseline.mode != "unavailable" {
		return preparedAdoption{}, err
	}
	if err != nil {
		current = nil
	}
	currentSecrets, err := readAdoptionSecrets(opts.OpenClawDir)
	if err != nil {
		return preparedAdoption{}, err
	}
	srcBytes, err := os.ReadFile(opts.SourcePath)
	if err != nil {
		return preparedAdoption{}, err
	}
	candidate, err := parseJSONObject(srcBytes)
	if err != nil {
		return preparedAdoption{}, errors.New("adoption source must contain a JSON object")
	}
	RemoveLegacyMacConfig(candidate, lookup)
	extracted := mmsecrets.ExtractLegacyMattermostAccountSecrets(candidate)
	if _, err := ReconcilePlatformInvariants(candidate, lookup); err != nil {
		return preparedAdoption{}, err
	}
	nextSecrets := desiredMattermostSecrets(candidate, extracted, currentSecrets)
	contentsBytes, err := marshalCleanIndentedJSON(candidate)
	if err != nil {
		return preparedAdoption{}, err
	}
	contents := string(contentsBytes)
	if err := validateAdoptionCandidate(candidate, nextSecrets, opts.OpenClawDir, opts.ValidateConfig); err != nil {
		return preparedAdoption{}, err
	}
	approvalHash, err := adoptionApprovalHash(contents, nextSecrets, baseline, currentContents)
	if err != nil {
		return preparedAdoption{}, err
	}
	changedPaths := []string{"root"}
	if current != nil {
		changedPaths = changedJSONPaths(current, candidate, "")
	}
	return preparedAdoption{
		currentContents: currentContents,
		currentSecrets:  currentSecrets,
		nextSecrets:     nextSecrets,
		contents:        contents,
		approvalHash:    approvalHash,
		changedPaths:    changedPaths,
	}, nil
}

func applyPreparedAdoption(opts AdoptionOptions, lookup func(string) string, targetPath string, adoption preparedAdoption) (AdoptionResult, error) {
	writeSecrets := opts.WriteSecrets
	if writeSecrets == nil {
		writeSecrets = mmsecrets.UpdateMattermostAccountSecrets
	}
	checkpointFn := opts.Checkpoint
	if checkpointFn == nil {
		checkpointFn = CheckpointDurableSystemConfigForSlug
	}
	applySecrets := secretChange(adoption.currentSecrets, adoption.nextSecrets)
	run := func() (AdoptionResult, error) {
		if hasSecretChanges(applySecrets) {
			if _, err := writeSecrets(context.Background(), opts.OpenClawDir, applySecrets); err != nil {
				return AdoptionResult{}, err
			}
		}
		if err := atomicfile.ReplaceFileAtomically(targetPath, []byte(adoption.contents), 0o600); err != nil {
			return AdoptionResult{}, err
		}
		res, err := checkpointFn(opts.Slug, SyncOptions{
			OpenClawDir:    opts.OpenClawDir,
			LookupEnv:      lookup,
			Source:         CommitSourceBootMigration,
			ValidateConfig: opts.ValidateConfig,
			LockHeld:       true,
			Broker:         opts.Broker,
			GitExec:        opts.GitExec,
		})
		if err != nil {
			return AdoptionResult{}, err
		}
		return AdoptionResult{
			Applied:        true,
			ApprovalHash:   adoption.approvalHash,
			ChangedPaths:   adoption.changedPaths,
			AcceptedCommit: res.AcceptedCommit,
		}, nil
	}
	res, err := run()
	if err == nil {
		return res, nil
	}
	var cpErr *SystemConfigCheckpointError
	if errors.As(err, &cpErr) && !canRestoreAfterCheckpointFailure(cpErr.Result) {
		return AdoptionResult{}, &AdoptionCheckpointError{LocalState: "committed-pending", CheckpointError: err}
	}
	if rErr := atomicfile.ReplaceFileAtomically(targetPath, []byte(adoption.currentContents), 0o600); rErr != nil {
		return AdoptionResult{}, &AdoptionCheckpointError{LocalState: "rollback-failed", CheckpointError: err, RollbackError: rErr}
	}
	rollbackSecrets := secretChange(adoption.nextSecrets, adoption.currentSecrets)
	if hasSecretChanges(rollbackSecrets) {
		if _, rErr := writeSecrets(context.Background(), opts.OpenClawDir, rollbackSecrets); rErr != nil {
			return AdoptionResult{}, &AdoptionCheckpointError{LocalState: "rollback-failed", CheckpointError: err, RollbackError: rErr}
		}
	}
	if errors.As(err, &cpErr) {
		return AdoptionResult{}, &AdoptionCheckpointError{LocalState: "restored", CheckpointError: err}
	}
	return AdoptionResult{}, err
}

func AdoptSystemConfig(opts AdoptionOptions) (AdoptionResult, error) {
	lookup := resolveEnvLookup(opts.LookupEnv)
	targetPath := SystemConfigPath(opts.OpenClawDir)
	preview, err := prepareAdoption(opts, lookup)
	if err != nil {
		return AdoptionResult{}, err
	}
	if !opts.HasApproveHash && opts.ApproveHash == "" {
		return AdoptionResult{
			Applied:      false,
			ApprovalHash: preview.approvalHash,
			ChangedPaths: preview.changedPaths,
		}, nil
	}
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: opts.OpenClawDir})
	if err != nil || lease == nil {
		return AdoptionResult{}, &AdoptionLockError{}
	}
	defer func() { _ = lease.Release() }()

	adoption, err := prepareAdoption(opts, lookup)
	if err != nil {
		return AdoptionResult{}, err
	}
	if opts.ApproveHash != adoption.approvalHash {
		return AdoptionResult{}, &AdoptionApprovalError{}
	}
	return applyPreparedAdoption(opts, lookup, targetPath, adoption)
}
