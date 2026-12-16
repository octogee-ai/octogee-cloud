package openclawcontrol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSanitizeServerFrameKeepsAnEmptyOperatorScopeListAsAList(t *testing.T) {
	frame := map[string]any{
		"type": "res",
		"id":   "connect-1",
		"ok":   true,
		"payload": map[string]any{
			"type": "hello-ok",
			"auth": map[string]any{"role": "operator", "scopes": []any{}, "deviceToken": "device-secret"},
		},
	}

	var got struct {
		Payload struct {
			Auth map[string]json.RawMessage `json:"auth"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(SanitizeServerFrame(frame, nil)), &got); err != nil {
		t.Fatal(err)
	}
	if scopes := string(got.Payload.Auth["scopes"]); scopes != "[]" {
		t.Fatalf("auth.scopes = %s, want []", scopes)
	}
	if _, ok := got.Payload.Auth["deviceToken"]; ok {
		t.Fatalf("auth kept deviceToken: %v", got.Payload.Auth)
	}
}

func TestSanitizeServerFrameMeasuresScopesInUTF16Units(t *testing.T) {
	cases := []struct {
		name  string
		scope string
		kept  bool
	}{
		{"128 two-byte characters", strings.Repeat("é", 128), true},
		{"129 two-byte characters", strings.Repeat("é", 129), false},
		{"64 astral characters", strings.Repeat("😀", 64), true},
		{"65 astral characters", strings.Repeat("😀", 65), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frame := map[string]any{
				"type": "res",
				"id":   "connect-1",
				"ok":   true,
				"payload": map[string]any{
					"type": "hello-ok",
					"auth": map[string]any{"role": "operator", "scopes": []any{tc.scope}},
				},
			}
			var got struct {
				Payload map[string]json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal([]byte(SanitizeServerFrame(frame, nil)), &got); err != nil {
				t.Fatal(err)
			}
			if _, kept := got.Payload["auth"]; kept != tc.kept {
				t.Fatalf("auth kept = %v, want %v", kept, tc.kept)
			}
		})
	}
}
