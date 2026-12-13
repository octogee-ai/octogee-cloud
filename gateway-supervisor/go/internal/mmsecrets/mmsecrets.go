package mmsecrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	MattermostAccountSecretProvider = "octogee-mattermost"
	secretsLockName                 = ".mattermost-accounts.lock"
	secretsLockTimeout              = 30 * time.Second
	secretsLockRetry                = 10 * time.Millisecond
)

type MattermostAccountSecretRef struct {
	Source   string `json:"source"`
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

func (r MattermostAccountSecretRef) AsMap() map[string]any {
	return map[string]any{
		"source":   r.Source,
		"provider": r.Provider,
		"id":       r.ID,
	}
}

func jsonPointerSegment(value string) string {
	s := strings.ReplaceAll(value, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}

func assertAccountID(accountID string) error {
	if strings.TrimSpace(accountID) == "" || strings.ContainsRune(accountID, '\x00') {
		return errors.New("Mattermost account id must be non-empty and contain no NUL bytes")
	}
	return nil
}

func SecretRef(accountID string) (MattermostAccountSecretRef, error) {
	if err := assertAccountID(accountID); err != nil {
		return MattermostAccountSecretRef{}, err
	}
	return MattermostAccountSecretRef{
		Source:   "file",
		Provider: MattermostAccountSecretProvider,
		ID:       "/" + jsonPointerSegment(accountID),
	}, nil
}

func SecretsPath(openclawDir string) string {
	return filepath.Join(openclawDir, "secrets", "mattermost-accounts.json")
}

func ReadSecrets(openclawDir string) (map[string]string, error) {
	filePath := SecretsPath(openclawDir)
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("%s must contain a JSON object", filePath)
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		s, ok := v.(string)
		if k == "" || !ok || s == "" {
			return nil, fmt.Errorf("%s contains an invalid Mattermost account secret", filePath)
		}
		out[k] = s
	}
	return out, nil
}

func writeSecrets(filePath string, secrets map[string]string) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(secrets, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.WriteFileStrictAtomically(filePath, data, 0o600)
}

func secretsSnapshot(secrets map[string]string) string {
	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([][2]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, [2]string{k, secrets[k]})
	}
	raw, _ := json.Marshal(pairs)
	return string(raw)
}

type SecretChange struct {
	Set            map[string]string
	Remove         []string
	RemovePrefixes []string
}

var (
	inProcMu    sync.Mutex
	inProcLocks = map[string]*sync.Mutex{}
)

func fileMutex(filePath string) *sync.Mutex {
	inProcMu.Lock()
	defer inProcMu.Unlock()
	m, ok := inProcLocks[filePath]
	if !ok {
		m = &sync.Mutex{}
		inProcLocks[filePath] = m
	}
	return m
}

func acquireSecretsLease(ctx context.Context, filePath string) (*sysconfiglease.SyncLease, error) {
	secretsDir := filepath.Dir(filePath)
	deadline := time.Now().Add(secretsLockTimeout)
	for {
		lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{
			OpenClawDir: secretsDir,
			LockName:    secretsLockName,
		})
		if err != nil {
			return nil, err
		}
		if lease != nil {
			return lease, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("timed out acquiring Mattermost account secrets lock for %s", filePath)
		}
		t := time.NewTimer(secretsLockRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func UpdateMattermostAccountSecrets(ctx context.Context, openclawDir string, change SecretChange) (bool, error) {
	filePath := SecretsPath(openclawDir)
	mu := fileMutex(filePath)
	mu.Lock()
	defer mu.Unlock()

	lease, err := acquireSecretsLease(ctx, filePath)
	if err != nil {
		return false, err
	}

	var changed bool
	opErr := func() error {
		secrets, err := ReadSecrets(openclawDir)
		if err != nil {
			return err
		}
		before := secretsSnapshot(secrets)
		for _, accountID := range change.Remove {
			if err := assertAccountID(accountID); err != nil {
				return err
			}
			delete(secrets, accountID)
		}
		for _, prefix := range change.RemovePrefixes {
			if prefix == "" {
				return errors.New("Mattermost account removal prefix must be non-empty")
			}
			for accountID := range secrets {
				if strings.HasPrefix(accountID, prefix) {
					delete(secrets, accountID)
				}
			}
		}
		for accountID, token := range change.Set {
			if err := assertAccountID(accountID); err != nil {
				return err
			}
			if token == "" {
				return fmt.Errorf("Mattermost account %s has an empty token", accountID)
			}
			secrets[accountID] = token
		}
		changed = secretsSnapshot(secrets) != before
		return writeSecrets(filePath, secrets)
	}()

	relErr := lease.Release()
	if opErr != nil && relErr != nil {
		return false, fmt.Errorf("Mattermost account secrets update and lock release failed for %s: %w", filePath, errors.Join(opErr, relErr))
	}
	if opErr != nil {
		return false, opErr
	}
	if relErr != nil {
		return false, relErr
	}
	return changed, nil
}

func ExtractLegacyMattermostAccountSecrets(config map[string]any) map[string]string {
	channels, ok := config["channels"].(map[string]any)
	if !ok || channels == nil {
		return map[string]string{}
	}
	mattermost, ok := channels["mattermost"].(map[string]any)
	if !ok || mattermost == nil {
		return map[string]string{}
	}
	accounts, ok := mattermost["accounts"].(map[string]any)
	if !ok || accounts == nil {
		return map[string]string{}
	}
	secrets := map[string]string{}
	for accountID, raw := range accounts {
		account, ok := raw.(map[string]any)
		if !ok || account == nil {
			continue
		}
		botToken, ok := account["botToken"].(string)
		if !ok || botToken == "" || botToken == "${MM_BOT_TOKEN}" {
			continue
		}
		ref, err := SecretRef(accountID)
		if err != nil {
			continue
		}
		secrets[accountID] = botToken
		account["botToken"] = ref.AsMap()
	}
	return secrets
}
