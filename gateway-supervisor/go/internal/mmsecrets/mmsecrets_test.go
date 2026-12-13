package mmsecrets

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestSecretRefAndUpdate(t *testing.T) {
	ref, err := SecretRef("a/b~c")
	if err != nil {
		t.Fatalf("SecretRef: %v", err)
	}
	if ref.Source != "file" || ref.Provider != "octogee-mattermost" || ref.ID != "/a~1b~0c" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	if _, err := SecretRef("   "); err == nil {
		t.Fatal("expected error for blank account id")
	}

	dir := t.TempDir()
	ctx := context.Background()
	changed, err := UpdateMattermostAccountSecrets(ctx, dir, SecretChange{
		Set: map[string]string{
			"alice-coach":      "tok-1",
			"alice-proj-alpha": "tok-2",
		},
	})
	if err != nil || !changed {
		t.Fatalf("initial update: changed=%v err=%v", changed, err)
	}

	info, err := os.Stat(SecretsPath(dir))
	if err != nil {
		t.Fatalf("stat secrets: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%o, want 0600", info.Mode().Perm())
	}

	changed, err = UpdateMattermostAccountSecrets(ctx, dir, SecretChange{
		RemovePrefixes: []string{"alice-proj-"},
		Set: map[string]string{
			"alice-coach":     "tok-1",
			"alice-proj-beta": "tok-3",
		},
	})
	if err != nil || !changed {
		t.Fatalf("second update: changed=%v err=%v", changed, err)
	}

	got, err := ReadSecrets(dir)
	if err != nil {
		t.Fatalf("ReadSecrets: %v", err)
	}
	want := map[string]string{
		"alice-coach":     "tok-1",
		"alice-proj-beta": "tok-3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got=%v want=%v", got, want)
	}

	changed, err = UpdateMattermostAccountSecrets(ctx, dir, SecretChange{
		Set: map[string]string{"alice-coach": "tok-1"},
	})
	if err != nil || changed {
		t.Fatalf("noop update: changed=%v err=%v", changed, err)
	}
}

func TestExtractLegacyMattermostAccountSecrets(t *testing.T) {
	cfg := map[string]any{
		"channels": map[string]any{
			"mattermost": map[string]any{
				"accounts": map[string]any{
					"alice-coach": map[string]any{
						"botToken": "secret-a",
					},
					"legacy": map[string]any{
						"botToken": "${MM_BOT_TOKEN}",
					},
				},
			},
		},
	}
	extracted := ExtractLegacyMattermostAccountSecrets(cfg)
	if !reflect.DeepEqual(extracted, map[string]string{"alice-coach": "secret-a"}) {
		t.Fatalf("extracted=%v", extracted)
	}
	accounts := cfg["channels"].(map[string]any)["mattermost"].(map[string]any)["accounts"].(map[string]any)
	coach := accounts["alice-coach"].(map[string]any)
	refMap, ok := coach["botToken"].(map[string]any)
	if !ok || refMap["id"] != "/alice-coach" {
		t.Fatalf("botToken ref=%v", coach["botToken"])
	}
	if accounts["legacy"].(map[string]any)["botToken"] != "${MM_BOT_TOKEN}" {
		t.Fatalf("legacy token modified unexpectedly")
	}
}

func TestConcurrentUpdates(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "u-" + string(rune('a'+idx))
			if _, err := UpdateMattermostAccountSecrets(context.Background(), dir, SecretChange{
				Set: map[string]string{key: "val-" + key},
			}); err != nil {
				t.Errorf("concurrent update %s: %v", key, err)
			}
		}(i)
	}
	wg.Wait()
	got, err := ReadSecrets(dir)
	if err != nil {
		t.Fatalf("ReadSecrets: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 keys, got %d (%v)", len(got), got)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets", ".mattermost-accounts.lock")); !os.IsNotExist(err) {
		t.Fatalf("lock directory left behind: err=%v", err)
	}
}
