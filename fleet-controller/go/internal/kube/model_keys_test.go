package kube

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"net/http"
	"testing"
)

type fixtureModelKeys struct{ record secretstore.SecretWrite }

func (m *fixtureModelKeys) ReadSecretWithLabels(_ context.Context, name, version string) (string, map[string]string, error) {
	if m.record.Name != name {
		return "", nil, &secretstore.SecretNotFoundError{}
	}
	return m.record.Value, m.record.Labels, nil
}
func (m *fixtureModelKeys) WriteSecret(_ context.Context, v secretstore.SecretWrite) (string, error) {
	m.record = v
	return "fixture", nil
}
func (m *fixtureModelKeys) DeleteSecret(_ context.Context, name string) (bool, error) {
	if m.record.Name != name {
		return false, errors.New("unexpected source")
	}
	m.record = secretstore.SecretWrite{}
	return true, nil
}

func verifyModelKeys(t *testing.T, client *Client, secrets map[string]map[string]any) {
	source := &fixtureModelKeys{}
	const name = "gateway-model-key-gw-1"
	valid := false
	issue, revoke := 0, 0
	e := ModelKeySecretEnsurer{Client: client, Source: source, IssueURL: "http://fixture/internal/model-keys/issue", RevokeURL: "http://fixture/internal/model-keys/revoke", Bearer: "fixture", HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body map[string]string
		if req.Header.Get("Authorization") != "Bearer fixture" || json.NewDecoder(req.Body).Decode(&body) != nil || body["gatewayId"] != "gw-1" || body["provider"] != "anthropic" || body["secretName"] != name || body["ownerUid"] != "owner" || len(body) != 4 {
			t.Fatal("unexpected broker contract")
		}
		switch req.URL.Path {
		case "/internal/model-keys/issue":
			issue++
			return makeJSONResponse(200, map[string]any{"value": "fixture", "provider": "anthropic", "capped": valid}), nil
		case "/internal/model-keys/revoke":
			revoke++
			return makeJSONResponse(200, map[string]any{"ok": true}), nil
		default:
			t.Fatal("unknown broker endpoint")
		}
		return nil, nil
	})}}
	check := func() error { return nil }
	run := func(eligible, expectChange, expectError bool) {
		t.Helper()
		changed, err := e.Sync(t.Context(), "octogee", "gw-1", "owner", eligible, check)
		if changed != expectChange || (err != nil) != expectError {
			t.Fatalf("sync changed=%t error=%v", changed, err)
		}
	}
	run(true, false, true)
	if source.record.Value != "" || secrets[name] != nil {
		t.Fatal("uncapped grant persisted")
	}
	valid = true
	run(true, true, false)
	run(true, false, false)
	data := secrets[name]["data"].(map[string]any)
	if data["anthropic_api_key"] != "Zml4dHVyZQ==" || issue != 2 {
		t.Fatal("missing or reissued grant")
	}
	delete(secrets, name)
	source.record.Labels["gateway_id"] = "other"
	run(true, false, false)
	if issue != 2 || secrets[name] != nil {
		t.Fatal("replaced or published invalid grant")
	}
	source.record.Labels["gateway_id"] = "gw-1"
	check = func() error { return errors.New("stale") }
	run(false, false, true)
	if revoke != 0 || source.record.Value == "" {
		t.Fatal("revoked after losing custody")
	}
	check = func() error { return nil }
	run(false, false, false)
	if revoke != 1 || source.record.Value != "" {
		t.Fatal("missing revocation")
	}
}
