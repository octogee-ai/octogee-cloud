package sysconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPreflightProjection(t *testing.T) {
	id := "octogee-alice-coach"
	baseline := map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": id}}}}
	before := cloneMap(baseline)
	desired := map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"name": "alice", "timeoutSeconds": 2.0}}}}
	for _, tc := range []struct {
		name, path string
		step       int
		ok         bool
	}{{"brackets", "agents.list[0].name", 2, true}, {"dots", "agents.list.0.name", 2, true}, {"baseline", "agents.list.0.name", 1, false}, {"unrelated", "agents.list.1.name", 2, false}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := validateProjection(desired, baseline, []string{id}, true, func(b map[string]any) ([]string, error) {
				calls++
				if calls == tc.step {
					return []string{tc.path}, nil
				}
				if calls == 3 {
					row := b["agents"].(map[string]any)["list"].([]any)[0].(map[string]any)
					if row["name"] != nil || row["timeoutSeconds"] != 2.0 {
						t.Fatalf("incorrect projection %v", row)
					}
				}
				return nil, nil
			})
			if tc.ok != (err == nil) || !reflect.DeepEqual(before, baseline) {
				t.Fatalf("baseline %v error %v", baseline, err)
			}
			if tc.ok && (calls != 3 || !reflect.DeepEqual(got, []ConfigProjectionOmission{{Path: "agents.entries." + id + ".name", Reason: "target_rejected"}})) {
				t.Fatalf("unexpected omissions %v calls %d", got, calls)
			}
		})
	}
}
func TestPrivatePreflight(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"extensions", "npm"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	validator := filepath.Join(dir, "openclaw")
	if err := os.WriteFile(validator, []byte(`#!/bin/sh
set -eu
test "$*" = "config validate --json"
test "$OPENCLAW_OFFLINE" = 1
test "$OPENCLAW_AGENT_STORE_DSN" = "postgresql://preflight:preflight@127.0.0.1:1/preflight"
test -f "$OPENCLAW_CONFIG_PATH"
echo '{"valid":true}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := PreflightDurableConfig(t.Context(), dir, nil, map[string]any{}, nil, false, func(k string) string {
		if k == "OPENCLAW_BIN" {
			return validator
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
}
