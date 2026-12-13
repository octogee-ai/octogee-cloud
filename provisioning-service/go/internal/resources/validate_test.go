package resources

import (
	"testing"
	"time"
)

func TestApplyConditionsTransitionTime(t *testing.T) {
	t0 := time.Date(2026, 11, 15, 18, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 15, 18, 5, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 15, 18, 9, 0, 0, time.UTC)

	pending := PendingConditions([]string{"ChatReady", "Ready"}, t0)
	failed := ApplyConditions(pending, []ConditionUpdate{{
		Type: "ChatReady", Status: "False", Reason: "ChatUserFailed", Message: "503",
	}}, 1, t1)
	if failed[0].LastTransitionTime != "2026-11-15T18:05:00.000Z" || failed[0].ObservedGeneration != 1 {
		t.Fatalf("unexpected failed condition: %+v", failed[0])
	}

	stillFailed := ApplyConditions(failed, []ConditionUpdate{{
		Type: "ChatReady", Status: "False", Reason: "ChatTeamFailed",
	}}, 2, t2)
	if stillFailed[0].LastTransitionTime != "2026-11-15T18:05:00.000Z" || stillFailed[0].Reason != "ChatTeamFailed" || stillFailed[0].ObservedGeneration != 2 {
		t.Fatalf("unexpected updated condition: %+v", stillFailed[0])
	}
	if stillFailed[1] != pending[1] {
		t.Fatalf("expected Ready condition untouched: %+v", stillFailed[1])
	}
}

func TestParseSpecAndSameSpec(t *testing.T) {
	raw1 := map[string]any{
		"slug":        "lin",
		"displayName": map[string]any{"first": "Lin", "last": "Wu"},
		"email":       "lin@example.com",
		"avatarUrl":   nil,
		"chat": map[string]any{
			"teamDisplayName": "Lin",
			"defaultAgent":    map[string]any{"enabled": true},
		},
		"git": map[string]any{
			"repositories":           []any{"workspace"},
			"systemConfigRepository": true,
		},
		"agentIds":     []any{"main"},
		"unknownField": true,
	}
	raw2 := map[string]any{
		"slug":        "lin",
		"displayName": map[string]any{"first": "Lin", "last": "Wu"},
		"email":       "lin@example.com",
		"avatarUrl":   nil,
		"chat": map[string]any{
			"teamDisplayName": "Lin",
			"defaultAgent":    map[string]any{"enabled": true},
		},
		"git": map[string]any{
			"repositories":           []any{"workspace"},
			"systemConfigRepository": true,
		},
		"agentIds": []any{"main"},
	}

	s1, err := ParseUserProvisioningSpec(raw1)
	if err != nil {
		t.Fatalf("ParseUserProvisioningSpec raw1 failed: %v", err)
	}
	s2, err := ParseUserProvisioningSpec(raw2)
	if err != nil {
		t.Fatalf("ParseUserProvisioningSpec raw2 failed: %v", err)
	}
	if !SameSpec(s1, s2) {
		t.Fatalf("expected SameSpec to ignore unknown fields")
	}

	badSlug := map[string]any{
		"slug":        "Not A Slug",
		"displayName": map[string]any{"first": "Lin", "last": "Wu"},
		"email":       "",
		"avatarUrl":   nil,
		"chat":        map[string]any{"teamDisplayName": "Lin", "defaultAgent": map[string]any{"enabled": true}},
		"git":         map[string]any{"repositories": []any{"workspace"}, "systemConfigRepository": false},
		"agentIds":    []any{},
	}
	if _, err := ParseUserProvisioningSpec(badSlug); err == nil {
		t.Fatalf("expected error for invalid slug")
	}
}

func TestParseGitKeyHolderAndSourceRevision(t *testing.T) {
	h, err := ParseGitKeyHolder("gw-1/pod-a")
	if err != nil || h.GatewayID != "gw-1" || h.Holder != "gw-1/pod-a" {
		t.Fatalf("unexpected holder: %+v, err=%v", h, err)
	}
	if _, err := ParseGitKeyHolder("gw-1"); err == nil {
		t.Fatalf("expected error for missing slash")
	}
	if _, err := ParseGitKeyHolder("gw-1/BAD_POD"); err == nil {
		t.Fatalf("expected error for invalid pod name")
	}

	rev, err := ParseSourceRevision("9223372036854775807")
	if err != nil || rev != 9223372036854775807 {
		t.Fatalf("expected int64 max, got %d, err=%v", rev, err)
	}
	for _, bad := range []any{nil, 5.0, "", "-1", "1.5", "9223372036854775808"} {
		if _, err := ParseSourceRevision(bad); err == nil {
			t.Fatalf("expected sourceRevision error for %#v", bad)
		}
	}
}
