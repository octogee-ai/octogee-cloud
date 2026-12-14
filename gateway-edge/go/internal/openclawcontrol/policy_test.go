package openclawcontrol

import (
	"encoding/json"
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
