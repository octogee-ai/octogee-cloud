package sysconfig

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestPreflightProjection(t *testing.T) {
	id := "octogee-alice-coach"
	baseline := map[string]any{"agents": map[string]any{"list": []any{map[string]any{"id": id}}}}
	before := cloneMap(baseline)
	desired := map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"name": "alice", "timeoutSeconds": 2.0}}}}
	for _, tc := range []struct {
		name      string
		issues    map[int][]string
		wantCalls int
		ok        bool
		omitted   bool
	}{
		{"clean", nil, 1, true, false},
		{"brackets", map[int][]string{1: {"agents.list[0].name"}}, 3, true, true},
		{"dots", map[int][]string{1: {"agents.list.0.name"}}, 3, true, true},
		{"baseline", map[int][]string{1: {"agents.list.0.name"}, 2: {"agents.list.0.name"}}, 2, false, false},
		{"unrelated", map[int][]string{1: {"agents.list.1.name"}}, 2, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := validateProjection(desired, baseline, []string{id}, true, func(b map[string]any) ([]string, error) {
				calls++
				if out := tc.issues[calls]; len(out) > 0 {
					return out, nil
				}
				if tc.omitted && calls == 3 {
					row := b["agents"].(map[string]any)["list"].([]any)[0].(map[string]any)
					if row["name"] != nil || row["timeoutSeconds"] != 2.0 {
						t.Fatalf("incorrect projection %v", row)
					}
				}
				return nil, nil
			})
			if tc.ok != (err == nil) || !reflect.DeepEqual(before, baseline) || calls != tc.wantCalls {
				t.Fatalf("baseline %v error %v calls %d want %d", baseline, err, calls, tc.wantCalls)
			}
			wantOmissions := []ConfigProjectionOmission{}
			if tc.omitted {
				wantOmissions = []ConfigProjectionOmission{{Path: "agents.entries." + id + ".name", Reason: "target_rejected"}}
			}
			if tc.ok && !reflect.DeepEqual(got, wantOmissions) {
				t.Fatalf("unexpected omissions %v want %v", got, wantOmissions)
			}
		})
	}
}

func TestRestorePreferencePatchSkipsValidationWhenNoFieldsDiffer(t *testing.T) {
	id := "octogee-alice-coach"
	baseline := map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"name": "alice"}}}}
	desired := map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"name": "alice"}}}}
	patch, omissions, err := RestorePreferencePatch(t.Context(), t.TempDir(), desired, baseline, []string{id}, false, func(k string) string {
		if k == "OPENCLAW_BIN" {
			return "/nonexistent/openclaw-should-not-run"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("RestorePreferencePatch failed: %v", err)
	}
	if len(patch) != 0 || len(omissions) != 0 {
		t.Fatalf("unexpected patch=%v omissions=%v", patch, omissions)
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

func TestPrivatePreflightSerializesConcurrentValidatorsAndBoundsPerRunTimeout(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"extensions", "npm"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	lockDir := filepath.Join(dir, "active.lock")
	validator := filepath.Join(dir, "openclaw")
	if err := os.WriteFile(validator, []byte(`#!/bin/sh
set -eu
if ! mkdir "`+lockDir+`" 2>/dev/null; then
  echo '{"valid":false,"issues":[{"path":"concurrent"}]}'
  exit 1
fi
sleep 0.15
rmdir "`+lockDir+`"
echo '{"valid":true}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	prev := privateValidationTimeout
	// Longer than one run on a busy machine, shorter than all of them in a row.
	privateValidationTimeout = 1600 * time.Millisecond
	t.Cleanup(func() { privateValidationTimeout = prev })

	const workers = 12
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = PreflightDurableConfig(t.Context(), dir, nil, map[string]any{}, nil, false, func(k string) string {
				if k == "OPENCLAW_BIN" {
					return validator
				}
				return ""
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
}

func TestPrivatePreflightTimeoutBudgetAndRecovery(t *testing.T) {
	if privateValidationTimeout < 90*time.Second || privateValidationTimeout > 120*time.Second {
		t.Fatalf("privateValidationTimeout = %v; want [90s, 120s] to tolerate slow applyConfig spikes while staying bounded", privateValidationTimeout)
	}
	dir := t.TempDir()
	for _, sub := range []string{"extensions", "npm"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(dir, "hang")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	validator := filepath.Join(dir, "openclaw")
	if err := os.WriteFile(validator, []byte(`#!/bin/sh
set -eu
if [ -f "`+marker+`" ]; then
  sleep 2
fi
echo '{"valid":true}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	prev := privateValidationTimeout
	privateValidationTimeout = 150 * time.Millisecond
	t.Cleanup(func() { privateValidationTimeout = prev })

	lookup := func(k string) string {
		if k == "OPENCLAW_BIN" {
			return validator
		}
		return ""
	}
	if _, err := PreflightDurableConfig(t.Context(), dir, nil, map[string]any{}, nil, false, lookup); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline exceeded when validator hangs, got %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	privateValidationTimeout = prev
	if _, err := PreflightDurableConfig(t.Context(), dir, nil, map[string]any{}, nil, false, lookup); err != nil {
		t.Fatalf("expected subsequent preflight to succeed after timeout released semaphore, got %v", err)
	}
}
