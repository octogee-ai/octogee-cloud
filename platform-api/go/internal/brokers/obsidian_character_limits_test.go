package brokers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func obsidianConnection(name, salt string) string {
	raw, _ := json.Marshal(ObsidianConnectionConfig{SchemaVersion: 1, VaultID: "v123", VaultName: name, HeadlessConfig: map[string]any{
		"vaultId": "v123", "vaultName": name, "host": "sync-1.obsidian.md", "encryptionVersion": 3,
		"encryptionKey": strings.Repeat("A", 43) + "=", "encryptionSalt": salt, "conflictStrategy": "merge",
	}})
	return string(raw)
}

func TestObsidianConnectionLimitsCountCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, vault, salt string
		valid             bool
	}{
		{"200 CJK characters in the vault name", strings.Repeat("あ", 200), "salt", true},
		{"201 CJK characters in the vault name", strings.Repeat("あ", 201), "salt", false},
		{"512 accented characters in the salt", "Notes", strings.Repeat("é", 512), true},
		{"513 accented characters in the salt", "Notes", strings.Repeat("é", 513), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseObsidianConnectionConfig(obsidianConnection(tc.vault, tc.salt))
			if (err == nil) != tc.valid || tc.valid && cfg.VaultName != tc.vault {
				t.Fatalf("ParseObsidianConnectionConfig err=%v, want valid=%v", err, tc.valid)
			}
		})
	}
}

func TestObsidianRemoteVaultNamesCountCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name  string
		vault string
		valid bool
	}{
		{"200 CJK characters", strings.Repeat("あ", 200), true},
		{"201 CJK characters", strings.Repeat("あ", 201), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vaults, err := ListObsidianRemoteVaults(context.Background(), "obs-token", func(context.Context, []string, string, time.Duration) (ObsidianCommandResult, error) {
				return ObsidianCommandResult{Stdout: "Vaults:\n  v123 \"" + tc.vault + "\" (us-east)\n"}, nil
			})
			if (err == nil) != tc.valid || tc.valid && (len(vaults) != 1 || vaults[0].Name != tc.vault) {
				t.Fatalf("ListObsidianRemoteVaults = %d vaults err=%v, want valid=%v", len(vaults), err, tc.valid)
			}
		})
	}
}
