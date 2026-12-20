package sysconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

var (
	portableAgentRuntimeFields = []string{
		"bootstrapMaxChars",
		"bootstrapTotalMaxChars",
		"thinkingDefault",
		"verboseDefault",
		"timeoutSeconds",
	}
	agentProjectionFields = [][]string{
		{"bootstrapMaxChars"},
		{"bootstrapTotalMaxChars"},
		{"thinkingDefault"},
		{"verboseDefault"},
		{"timeoutSeconds"},
		{"name"},
		{"persona"},
		{"identity", "name"},
		{"identity", "emoji"},
	}
	safeProjectionAgentIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	agentIDSlugPatternRe    = regexp.MustCompile(`^octogee-[a-z0-9][a-z0-9-]*-coach$`)
	unknownKeysMsgRe        = regexp.MustCompile(`^Unrecognized keys?: ("[A-Za-z][A-Za-z0-9]*"(?:, "[A-Za-z][A-Za-z0-9]*")*)$`)
	unknownKeyItemRe        = regexp.MustCompile(`"([A-Za-z][A-Za-z0-9]*)"`)
)

type ConfigProjectionOmission struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type ProjectedPending struct {
	Commit    string         `json:"commit"`
	Effective map[string]any `json:"effective"`
}

type ProjectedConfigState struct {
	Slug      string                     `json:"slug"`
	Revision  string                     `json:"revision"`
	AgentIDs  []string                   `json:"agentIds"`
	Effective map[string]any             `json:"effective"`
	Omissions []ConfigProjectionOmission `json:"omissions"`
	Pending   *ProjectedPending          `json:"pending,omitempty"`
}

func AgentIDBelongsToSlug(agentID, slug string) bool {
	if agentID == "octogee-"+slug+"-coach" {
		return true
	}
	projPrefix := "octogee-" + slug + "-proj-"
	return agentIDSlugPatternRe.MatchString(agentID) &&
		strings.HasPrefix(agentID, projPrefix) &&
		strings.HasSuffix(agentID, "-coach")
}

func AgentIDBelongsToConfigOwner(id, slug string) bool {
	owner := identity.ParseAgentID(id)
	return owner.Kind != identity.AgentKindUnknown && owner.Username == slug
}

func projectedConfigPath(openclawDir string) string {
	return filepath.Join(openclawDir, ".durable-config-projection.json")
}

func configRestoreReceiptPath(openclawDir, migrationID string) string {
	sum := sha256.Sum256([]byte(migrationID))
	return filepath.Join(openclawDir, ".durable-config-restore", hex.EncodeToString(sum[:])+".json")
}

func ReadProjectedConfigState(openclawDir, slug string) (*ProjectedConfigState, error) {
	raw, err := os.ReadFile(projectedConfigPath(openclawDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return nil, errors.New("Durable config projection state is malformed")
	}
	var state ProjectedConfigState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errors.New("Durable config projection state is malformed")
	}
	if state.Slug != slug || !gitSHARe.MatchString(state.Revision) || state.Effective == nil || state.Omissions == nil {
		return nil, errors.New("Durable config projection state is malformed")
	}
	if _, hasAgentIDs := rawMap["agentIds"].([]any); !hasAgentIDs {
		return nil, errors.New("Durable config projection state is malformed")
	}
	for _, id := range state.AgentIDs {
		if !AgentIDBelongsToConfigOwner(id, slug) {
			return nil, errors.New("Durable config projection state is malformed")
		}
	}
	for _, om := range state.Omissions {
		if om.Path == "" && !hasJSONField(rawMap["omissions"], "path") {
			return nil, errors.New("Durable config projection state is malformed")
		}
		if om.Reason != "target_rejected" {
			return nil, errors.New("Durable config projection state is malformed")
		}
	}
	if pendingRaw, hasPending := rawMap["pending"]; hasPending && pendingRaw != nil {
		if state.Pending == nil || !gitSHARe.MatchString(state.Pending.Commit) || state.Pending.Effective == nil {
			return nil, errors.New("Durable config projection state is malformed")
		}
	}
	return &state, nil
}

func hasJSONField(list any, key string) bool {
	items, ok := list.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return false
		}
		if _, ok := m[key].(string); !ok {
			return false
		}
	}
	return true
}

func writeProjectedConfigState(openclawDir string, state ProjectedConfigState) error {
	if state.AgentIDs == nil {
		state.AgentIDs = []string{}
	}
	if state.Omissions == nil {
		state.Omissions = []ConfigProjectionOmission{}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomicfile.ReplaceFileAtomically(projectedConfigPath(openclawDir), raw, 0o600)
}

func RecordDurableConfigProjection(
	openclawDir, slug, revision string,
	agentIDs []string,
	effective map[string]any,
	omissions []ConfigProjectionOmission,
) error {
	if !identity.IsValidUsername(slug) || !gitSHARe.MatchString(revision) {
		return errors.New("Invalid durable config projection identity")
	}
	for _, id := range agentIDs {
		if !AgentIDBelongsToConfigOwner(id, slug) {
			return errors.New("Invalid durable config projection identity")
		}
	}
	state, err := ReadProjectedConfigState(openclawDir, slug)
	if err != nil {
		return err
	}
	if state != nil && (state.Revision != revision || state.Pending != nil) {
		return errors.New("Durable config projection has unrecognized writer state")
	}
	if omissions == nil {
		omissions = []ConfigProjectionOmission{}
	}
	snap, err := PreferencesSnapshot(effective, agentIDs)
	if err != nil {
		return err
	}
	copied := append([]string(nil), agentIDs...)
	return writeProjectedConfigState(openclawDir, ProjectedConfigState{
		Slug:      slug,
		Revision:  revision,
		AgentIDs:  copied,
		Effective: snap,
		Omissions: omissions,
	})
}

func RecordConfigRestoreOmissions(
	openclawDir, migrationID, slug, revision string,
	omissions []ConfigProjectionOmission,
) error {
	receipt := configRestoreReceiptPath(openclawDir, migrationID)
	if err := os.MkdirAll(filepath.Dir(receipt), 0o700); err != nil {
		return err
	}
	if omissions == nil {
		omissions = []ConfigProjectionOmission{}
	}
	raw, err := json.Marshal(map[string]any{
		"slug":      slug,
		"revision":  revision,
		"omissions": omissions,
	})
	if err != nil {
		return err
	}
	return atomicfile.ReplaceFileAtomically(receipt, raw, 0o600)
}

func HasSharedDurableConfigRestore(openclawDir, migrationID, slug string) (bool, error) {
	raw, err := os.ReadFile(configRestoreReceiptPath(openclawDir, migrationID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	var receipt struct {
		Slug     string `json:"slug"`
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return false, errors.New("Restored Shared config projection receipt changed")
	}
	if receipt.Slug != slug || !gitSHARe.MatchString(receipt.Revision) {
		return false, errors.New("Restored Shared config projection receipt changed")
	}
	return true, nil
}

func ReadConfigRestoreOmissions(openclawDir, migrationID, slug, revision string) ([]ConfigProjectionOmission, error) {
	raw, err := os.ReadFile(configRestoreReceiptPath(openclawDir, migrationID))
	if err != nil {
		return nil, err
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return nil, errors.New("Restored Shared config projection receipt changed")
	}
	var receipt struct {
		Slug      string                     `json:"slug"`
		Revision  string                     `json:"revision"`
		Omissions []ConfigProjectionOmission `json:"omissions"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, errors.New("Restored Shared config projection receipt changed")
	}
	if receipt.Slug != slug || receipt.Revision != revision || receipt.Omissions == nil {
		return nil, errors.New("Restored Shared config projection receipt changed")
	}
	for _, om := range receipt.Omissions {
		if om.Reason != "target_rejected" {
			return nil, errors.New("Restored Shared config projection receipt changed")
		}
	}
	if !hasJSONField(rawMap["omissions"], "path") {
		return nil, errors.New("Restored Shared config projection receipt changed")
	}
	return receipt.Omissions, nil
}

func ReadDurableConfigProjectionOmissions(openclawDir, slug, acceptedRevision string) ([]ConfigProjectionOmission, error) {
	state, err := ReadProjectedConfigState(openclawDir, slug)
	if err != nil {
		return nil, err
	}
	if state == nil || state.Revision != acceptedRevision || state.Pending != nil {
		return nil, errors.New("Restored config projection receipt is missing or no longer current")
	}
	return state.Omissions, nil
}

func HasDurableConfigProjection(openclawDir, slug string) (bool, error) {
	state, err := ReadProjectedConfigState(openclawDir, slug)
	if err != nil {
		return false, err
	}
	return state != nil, nil
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneValue(v)
	}
	return out
}

func readField(root any, field []string) (any, bool) {
	cur := root
	for _, key := range field {
		obj, ok := cur.(map[string]any)
		if !ok || obj == nil {
			return nil, false
		}
		val, exists := obj[key]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func writeField(obj map[string]any, field []string, value any, hasValue bool) {
	if len(field) == 0 {
		return
	}
	key := field[0]
	if len(field) == 1 {
		if !hasValue {
			delete(obj, key)
		} else {
			obj[key] = cloneValue(value)
		}
		return
	}
	child, ok := obj[key].(map[string]any)
	if !ok || child == nil {
		child = map[string]any{}
	}
	writeField(child, field[1:], value, hasValue)
	if len(child) > 0 {
		obj[key] = child
	} else {
		delete(obj, key)
	}
}

func agentPathInConfig(config map[string]any, id string) ([]string, error) {
	if entriesRaw, ok := readField(config, []string{"agents", "entries"}); ok {
		if entries, ok := entriesRaw.(map[string]any); ok && entries != nil {
			if rawEntry, exists := entries[id]; exists {
				if entry, ok := rawEntry.(map[string]any); ok && entry != nil {
					return []string{"agents", "entries", id}, nil
				}
			}
		}
	}
	listRaw, ok := readField(config, []string{"agents", "list"})
	if !ok {
		return nil, nil
	}
	list, ok := listRaw.([]any)
	if !ok {
		return nil, nil
	}
	var matching []int
	for idx, item := range list {
		rec, ok := item.(map[string]any)
		if ok && rec != nil && rec["id"] == id {
			matching = append(matching, idx)
		}
	}
	if len(matching) > 1 {
		return nil, errors.New("Durable config contains duplicate agent identity")
	}
	if len(matching) == 1 {
		return []string{"agents", "list", strconv.Itoa(matching[0])}, nil
	}
	return nil, nil
}

func readRosterField(config map[string]any, rosterPath, field []string) (any, bool) {
	if len(rosterPath) >= 3 && rosterPath[1] == "list" {
		idx, err := strconv.Atoi(rosterPath[2])
		if err != nil {
			return nil, false
		}
		listRaw, ok := readField(config, []string{"agents", "list"})
		if !ok {
			return nil, false
		}
		list, ok := listRaw.([]any)
		if !ok || idx < 0 || idx >= len(list) {
			return nil, false
		}
		full := append(append([]string(nil), rosterPath[3:]...), field...)
		return readField(list[idx], full)
	}
	full := append(append([]string(nil), rosterPath...), field...)
	return readField(config, full)
}

func writeRosterField(config map[string]any, fieldPath []string, value any, hasValue bool) {
	if len(fieldPath) >= 3 && fieldPath[1] == "list" {
		idx, err := strconv.Atoi(fieldPath[2])
		if err != nil {
			return
		}
		listRaw, ok := readField(config, []string{"agents", "list"})
		if !ok {
			return
		}
		list, ok := listRaw.([]any)
		if !ok || idx < 0 || idx >= len(list) {
			return
		}
		rec, ok := list[idx].(map[string]any)
		if !ok || rec == nil {
			return
		}
		writeField(rec, fieldPath[3:], value, hasValue)
		return
	}
	writeField(config, fieldPath, value, hasValue)
}

func projectionDefaultsPaths() [][]string {
	out := make([][]string, 0, len(portableAgentRuntimeFields)-1)
	for _, key := range portableAgentRuntimeFields {
		if key == "verboseDefault" {
			continue
		}
		out = append(out, []string{"agents", "defaults", key})
	}
	return out
}

type projectionField struct {
	path       []string
	reportPath string
	value      any
}

func fieldsToProject(desired, baseline map[string]any, agentIDs []string, includeDefaults bool) ([]projectionField, error) {
	var candidates []projectionField
	if includeDefaults {
		for _, p := range projectionDefaultsPaths() {
			val, exists := readField(desired, p)
			if !exists {
				continue
			}
			candidates = append(candidates, projectionField{
				path:       p,
				reportPath: strings.Join(p, "."),
				value:      val,
			})
		}
	}
	for _, id := range agentIDs {
		if !safeProjectionAgentIDRe.MatchString(id) {
			return nil, errors.New("Invalid target agent identity")
		}
		source, err := agentPathInConfig(desired, id)
		if err != nil {
			return nil, err
		}
		target, err := agentPathInConfig(baseline, id)
		if err != nil {
			return nil, err
		}
		if target == nil {
			return nil, errors.New("Config baseline is missing a required agent")
		}
		if source == nil {
			continue
		}
		for _, field := range agentProjectionFields {
			val, exists := readRosterField(desired, source, field)
			if !exists {
				continue
			}
			fullPath := append(append([]string(nil), target...), field...)
			reportSegments := append([]string{"agents", "entries", id}, field...)
			candidates = append(candidates, projectionField{
				path:       fullPath,
				reportPath: strings.Join(reportSegments, "."),
				value:      val,
			})
		}
	}
	filtered := make([]projectionField, 0, len(candidates))
	for _, item := range candidates {
		baseVal, baseExists := readRosterField(baseline, item.path, nil)
		if !baseExists || !jsonEqual(item.value, baseVal) {
			filtered = append(filtered, item)
		}
	}
	return filtered, nil
}

func PreferencesSnapshot(config map[string]any, agentIDs []string) (map[string]any, error) {
	entries := make(map[string]any, len(agentIDs))
	for _, id := range agentIDs {
		entries[id] = map[string]any{}
	}
	roster := map[string]any{
		"agents": map[string]any{
			"entries": entries,
		},
	}
	fields, err := fieldsToProject(config, roster, agentIDs, true)
	if err != nil {
		return nil, err
	}
	for _, field := range fields {
		writeRosterField(roster, field.path, field.value, true)
	}
	return roster, nil
}

func MergeProjectedConfigEdits(desired, projected, edited map[string]any, agentIDs []string) map[string]any {
	result := cloneMap(desired)
	for _, field := range projectionDefaultsPaths() {
		editedVal, editedOK := readField(edited, field)
		projVal, projOK := readField(projected, field)
		if editedOK != projOK || (editedOK && !jsonEqual(editedVal, projVal)) {
			writeField(result, field, editedVal, editedOK)
		}
	}
	for _, id := range agentIDs {
		livePath, err1 := agentPathInConfig(edited, id)
		prevPath, err2 := agentPathInConfig(projected, id)
		if err1 != nil || err2 != nil || livePath == nil || prevPath == nil {
			continue
		}
		desiredPath, err3 := agentPathInConfig(result, id)
		if err3 != nil {
			continue
		}
		for _, field := range agentProjectionFields {
			editedVal, editedOK := readRosterField(edited, livePath, field)
			prevVal, prevOK := readRosterField(projected, prevPath, field)
			if editedOK == prevOK && (!editedOK || jsonEqual(editedVal, prevVal)) {
				continue
			}
			if desiredPath == nil && !editedOK {
				continue
			}
			targetPrefix := desiredPath
			if targetPrefix == nil {
				targetPrefix = []string{"agents", "entries", id}
			}
			fullPath := append(append([]string(nil), targetPrefix...), field...)
			writeRosterField(result, fullPath, editedVal, editedOK)
		}
	}
	return result
}

func nativeValidationIssues(exitCode int, stdout []byte) ([]string, error) {
	var parsed any
	if err := json.Unmarshal(stdout, &parsed); err != nil {
		return nil, errors.New("Target native config validation produced no structured report")
	}
	report, ok := parsed.(map[string]any)
	if !ok || report == nil {
		return nil, errors.New("Target native config validation produced no structured report")
	}
	if exitCode == 0 && report["valid"] == true {
		return nil, nil
	}
	issuesRaw, hasIssues := report["issues"].([]any)
	if exitCode == 1 && report["valid"] == false && hasIssues && len(issuesRaw) > 0 {
		paths := make([]string, 0, len(issuesRaw))
		for _, rawIssue := range issuesRaw {
			issue, ok := rawIssue.(map[string]any)
			if !ok || issue == nil {
				return nil, errors.New("Target native config validation was inconclusive")
			}
			issuePath, ok := issue["path"].(string)
			if !ok || issuePath == "" {
				return nil, errors.New("Target native config validation was inconclusive")
			}
			msg, _ := issue["message"].(string)
			if unknownKeysMsgRe.MatchString(msg) {
				matches := unknownKeyItemRe.FindAllStringSubmatch(msg, -1)
				for _, m := range matches {
					key := m[1]
					if issuePath == key || strings.HasSuffix(issuePath, "."+key) {
						paths = append(paths, issuePath)
					} else {
						paths = append(paths, issuePath+"."+key)
					}
				}
				continue
			}
			paths = append(paths, issuePath)
		}
		return paths, nil
	}
	return nil, errors.New("Target native config validation was inconclusive")
}

var (
	privateValidationSem = make(chan struct{}, 1)
	// Tolerate openclaw config validate spikes under concurrent applyConfig load
	// (34-55s observed on shared targets) while still bounding wedged subprocesses.
	privateValidationTimeout = 90 * time.Second
)

func AssertPrivateRuntimeConfig(openclawDir string, config map[string]any, lookup func(string) string) error {
	issues, err := privateValidation(context.Background(), openclawDir, config, lookup, false)
	if err != nil {
		return err
	}
	if len(issues) > 0 {
		return errors.New("Native rejected the edited runtime config")
	}
	return nil
}
func privateValidation(ctx context.Context, openclawDir string, config map[string]any, lookup func(string) string, preflight bool) ([]string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	home, err := os.MkdirTemp("", "octogee-durable-config-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	state := filepath.Join(home, ".openclaw")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	for _, runtimeDir := range []string{"extensions", "npm"} {
		target := filepath.Join(openclawDir, runtimeDir)
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil {
			return nil, err
		}
		if err := os.Symlink(resolved, filepath.Join(state, runtimeDir)); err != nil {
			return nil, err
		}
	}
	configPath := filepath.Join(state, OpenClawConfigFilename)
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		return nil, err
	}
	select {
	case privateValidationSem <- struct{}{}:
		defer func() { <-privateValidationSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	runCtx, cancel := context.WithTimeout(ctx, privateValidationTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, resolveOpenClawBinary(lookup), "config", "validate", "--json")
	cmd.Dir = state
	env := map[string]string{
		"HOME":                 home,
		"OPENCLAW_HOME":        home,
		"OPENCLAW_OFFLINE":     "1",
		"OPENCLAW_STATE_DIR":   state,
		"OPENCLAW_CONFIG_PATH": configPath,
	}
	if preflight {
		env["OPENCLAW_AGENT_STORE_DSN"] = "postgresql://preflight:preflight@127.0.0.1:1/preflight"
	}
	cmd.Env = overrideEnv(env)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err = cmd.Run()
	code := 0
	if err != nil {
		if runCtx.Err() != nil {
			return nil, runCtx.Err()
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, errors.New("Native rejected the edited runtime config")
		}
		code = exitErr.ExitCode()
	}
	return nativeValidationIssues(code, stdout.Bytes())
}
func resolveOpenClawBinary(lookup func(string) string) string {
	if lookup != nil {
		if explicit := strings.TrimSpace(lookup("OPENCLAW_BIN")); explicit != "" {
			return explicit
		}
	}
	if _, err := os.Stat("/usr/local/bin/openclaw"); err == nil {
		return "/usr/local/bin/openclaw"
	}
	return "openclaw"
}

func overrideEnv(overrides map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[k]; replaced {
			continue
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, fmt.Sprintf("%s=%s", k, v))
	}
	return out
}
