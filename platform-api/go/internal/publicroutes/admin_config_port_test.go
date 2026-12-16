package publicroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type failingConfigReads struct {
	*fakePublicStore
	writes int
}

func (f *failingConfigReads) GetPlatformConfig(context.Context, string) (*platformstate.PlatformConfigEntry, error) {
	return nil, errors.New("platform state unavailable")
}

func (f *failingConfigReads) PutPlatformConfig(ctx context.Context, key string, val map[string]any, by string, at any) error {
	f.writes++
	return f.fakePublicStore.PutPlatformConfig(ctx, key, val, by, at)
}

type jsonConfigStore struct{ *fakePublicStore }

func (s jsonConfigStore) PutPlatformConfig(ctx context.Context, key string, val map[string]any, by string, at any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		return err
	}
	return s.fakePublicStore.PutPlatformConfig(ctx, key, stored, by, at)
}

func adminConfigCall(t *testing.T, store AdminStore, method, path, body string) (int, map[string]any) {
	t.Helper()
	h := NewAdminHandler(AdminDeps{Store: store, VerifyToken: testVerifier(map[string]middleware.AuthUser{"adm": {UID: "admin-1", IsAdmin: true}})})
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer adm")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

const allOffStages = `{"calendar":"off","gmail":"off","drive":"off","drive-full":"off","tasks":"off","contacts":"off"}`

func TestAdminPlatformConfigRefusesMalformedStoredDocs(t *testing.T) {
	for _, tc := range []struct {
		name, key, path string
		stored          map[string]any
	}{
		{"a model ref that is not a string", "models", "/platform-config", map[string]any{"freeTierModelRef": float64(42)}},
		{"a fallback ref that is neither a string nor null", "models", "/platform-config", map[string]any{"freeTierModelRef": "platform-openai/gpt-6-luna", "builderAgentFallbackModelRef": false}},
		{"the retired global connect stage", "connect", "/platform-connect-config", map[string]any{"googleStage": "allowlist", "googleAllowlistUids": []any{"uid-chris"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePublicStore()
			store.platConfig[tc.key] = &platformstate.PlatformConfigEntry{Key: tc.key, Value: tc.stored}
			if code, out := adminConfigCall(t, store, "GET", tc.path, ""); code != http.StatusConflict {
				t.Fatalf("served a malformed %s doc: %d %v", tc.key, code, out)
			}
		})
	}
}

func TestAdminPlatformConfigServesAStoredNullFallbackAsNull(t *testing.T) {
	store := newFakePublicStore()
	store.platConfig["models"] = &platformstate.PlatformConfigEntry{Key: "models", Value: map[string]any{"freeTierModelRef": "platform-openai/gpt-6-luna", "builderAgentFallbackModelRef": nil}}
	code, out := adminConfigCall(t, store, "GET", "/platform-config", "")
	if fallback, present := out["builderAgentFallbackModelRef"]; code != 200 || !present || fallback != nil {
		t.Fatalf("null fallback: %d %v", code, out["builderAgentFallbackModelRef"])
	}
}

func TestAdminConnectConfigStageOnlyUpdatesKeepTheStoredAllowlist(t *testing.T) {
	t.Run("preserves a well-formed stored allowlist", func(t *testing.T) {
		store := newFakePublicStore()
		store.platConfig["connect"] = &platformstate.PlatformConfigEntry{Key: "connect", Value: map[string]any{"googleStages": map[string]any{"calendar": "allowlist", "gmail": "off", "drive": "off", "drive-full": "off", "tasks": "off", "contacts": "off"}, "googleAllowlistUids": []any{"uid-chris", "uid-dan"}}}
		code, out := adminConfigCall(t, store, "PUT", "/platform-connect-config", `{"googleStages":`+allOffStages+`}`)
		if code != 200 || !reflect.DeepEqual(out["googleAllowlistUids"], []any{"uid-chris", "uid-dan"}) || !reflect.DeepEqual(store.platConfig["connect"].Value["googleAllowlistUids"], []string{"uid-chris", "uid-dan"}) {
			t.Fatalf("allowlist not preserved: %d %v", code, out)
		}
	})
	t.Run("refuses a malformed stored doc until a full update replaces it", func(t *testing.T) {
		store := jsonConfigStore{newFakePublicStore()}
		stored := map[string]any{"googleStage": "allowlist", "googleAllowlistUids": []any{"uid-chris"}}
		store.platConfig["connect"] = &platformstate.PlatformConfigEntry{Key: "connect", Value: stored}
		if code, out := adminConfigCall(t, store, "PUT", "/platform-connect-config", `{"googleStages":`+allOffStages+`}`); code != http.StatusConflict || out["error"] != "connect_config_invalid" {
			t.Fatalf("overwrote a malformed doc: %d %v", code, out)
		}
		if !reflect.DeepEqual(store.platConfig["connect"].Value, stored) {
			t.Fatalf("stored doc changed: %v", store.platConfig["connect"].Value)
		}
		code, out := adminConfigCall(t, store, "PUT", "/platform-connect-config", `{"googleStages":`+allOffStages+`,"googleAllowlistUids":["uid-chris"]}`)
		if code != 200 || !reflect.DeepEqual(store.platConfig["connect"].Value["googleAllowlistUids"], []any{"uid-chris"}) {
			t.Fatalf("a full PUT did not replace the malformed doc: %d %v", code, out)
		}
		if code, _ := adminConfigCall(t, store, "GET", "/platform-connect-config", ""); code != 200 {
			t.Fatalf("replaced doc still refused: %d", code)
		}
	})
	t.Run("does not replace the allowlist when the stored doc cannot be read", func(t *testing.T) {
		store := &failingConfigReads{fakePublicStore: newFakePublicStore()}
		if code, out := adminConfigCall(t, store, "PUT", "/platform-connect-config", `{"googleStages":`+allOffStages+`}`); code < 500 || store.writes != 0 {
			t.Fatalf("wrote after a failed read: %d %v writes=%d", code, out, store.writes)
		}
	})
}

func TestAdminConnectConfigRefusesInvalidStagesAndWritesNothing(t *testing.T) {
	for _, body := range []string{
		`{"googleStages":{"calendar":"off","gmail":"public","drive":"off","drive-full":"off","tasks":"off","contacts":"off"}}`,
		`{"googleStages":{"calendar":"off","gmail":"off","drive":"off","drive-full":"off","tasks":"off","contacts":"off","voice":"on"}}`,
		`{"googleStages":{"calendar":"on"}}`,
		`{"googleStage":"on"}`,
		`{"googleStages":` + allOffStages + `,"googleAllowlistUids":"uid-chris"}`,
	} {
		store := newFakePublicStore()
		if code, out := adminConfigCall(t, store, "PUT", "/platform-connect-config", body); code != 400 || out["error"] != "invalid_connect_config" || store.platConfig["connect"] != nil {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
}

func TestAdminModelConfigRefusesRefsOutsideTheCatalogAndWritesNothing(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"freeTierModelRef":"platform-openrouter/not/in-catalog"}`,
		`{"freeTierModelRef":"platform-openai/gpt-6-luna","builderAgentModelRef":"platform-openrouter/not/in-catalog"}`,
		`{"freeTierModelRef":"platform-openai/gpt-6-luna","builderAgentFallbackModelRef":"platform-openrouter/not/in-catalog"}`,
		`{"freeTierModelRef":"platform-openai/gpt-6-luna","opsAgentModelRef":"platform-openai/gpt-6-luna"}`,
	} {
		store := newFakePublicStore()
		if code, out := adminConfigCall(t, store, "PUT", "/platform-config", body); code != 400 || out["error"] != "invalid_model_ref" || store.platConfig["models"] != nil {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
}
