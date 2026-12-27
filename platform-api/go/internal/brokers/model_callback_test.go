package brokers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
)

func TestProductModelCallbackReadsRotatingProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	t.Setenv("PRODUCT_MODEL_ACCESS_TOKEN_PATH", path)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := os.ReadFile(path)
		if err != nil || r.Header.Get("Authorization") != "Bearer "+string(token) {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"policies":{"u":{"resolvedPolicy":{"modelAccess":"catalog","spendWeekUsd":10,"spendWindowUsd":1,"houseFallback":true,"toolAccess":true},"contextTemplateKey":"default","contextFilePolicy":{"templateKey":"default","removedFiles":[]}}}}`)
	}))
	defer h.Close()
	t.Setenv("PRODUCT_MODEL_ACCESS_URL", h.URL)
	reader := ProductModelAccessFromEnv(nil)
	for _, v := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ReadRuntimePolicies(context.Background(), []string{"u"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRuntimePoliciesDeduplicateBeforeBatching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projection")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var owners []string
	for i := range 101 {
		owners = append(owners, fmt.Sprintf("owner-%d", i))
	}
	batches := make(chan []string, 3)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			UIDs []string `json:"uids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		batches <- in.UIDs
		out := map[string]RuntimeModelPolicy{}
		for _, uid := range in.UIDs {
			out[uid] = fleetbroker.DefaultRuntimePolicy()
		}
		json.NewEncoder(w).Encode(map[string]any{"policies": out})
	}))
	defer h.Close()
	reader := HTTPProductModelAccess{Endpoint: h.URL, TokenPath: path, Client: h.Client()}
	ids := append([]string{owners[0]}, owners...)
	policies, err := reader.ReadRuntimePolicies(t.Context(), append(ids, owners[0]))
	if err != nil || len(policies) != 101 || len(batches) != 2 || !slices.Equal(<-batches, owners[:100]) || !slices.Equal(<-batches, owners[100:]) {
		t.Fatalf("policy batches=%d policies=%d err=%v", len(batches), len(policies), err)
	}
}

func TestRuntimePolicyDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projection")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status      int
		body, phase string
	}{
		{502, "unavailable-body", "callback"},
		{403, "rejected-body", "callback"},
		{200, "invalid-body", "decode"},
		{200, `{"policies":{"other":{}}}`, "validate"},
		{200, `{"policies":{"u1":{}}}`, "validate"},
	} {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); w.Write([]byte(tc.body)) }))
		reader := HTTPProductModelAccess{Endpoint: h.URL, TokenPath: path, Client: h.Client()}
		_, err := reader.ReadRuntimePolicies(t.Context(), []string{"u1"})
		h.Close()
		d, ok := errors.AsType[*fleetbroker.RuntimePolicyError](err)
		if !ok || d.Phase != tc.phase || d.Status != tc.status {
			t.Errorf("want %s %d, got %v", tc.phase, tc.status, err)
		}
	}
}

func TestRuntimePolicyRemovedFilesAllowlist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projection")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	serve := func(removedFiles []string) error {
		body, err := json.Marshal(map[string]any{
			"policies": map[string]any{
				"u1": map[string]any{
					"resolvedPolicy": map[string]any{
						"modelAccess":    "house_only",
						"spendWeekUsd":   0,
						"spendWindowUsd": 0,
						"houseFallback":  false,
						"toolAccess":     false,
					},
					"contextTemplateKey": "free",
					"contextFilePolicy": map[string]any{
						"templateKey":  "free",
						"removedFiles": removedFiles,
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}))
		defer h.Close()
		reader := HTTPProductModelAccess{Endpoint: h.URL, TokenPath: path, Client: h.Client()}
		_, err = reader.ReadRuntimePolicies(t.Context(), []string{"u1"})
		return err
	}

	for _, allowed := range [][]string{{}, {"BOOTSTRAP.md"}} {
		if err := serve(allowed); err != nil {
			t.Errorf("removedFiles=%v unexpectedly rejected: %v", allowed, err)
		}
	}

	for _, rejected := range [][]string{
		{"SOUL.md"},
		{"USER.md"},
		{"MEMORY.md"},
		{"IDENTITY.md"},
		{"BRIEF.md"},
		{"AGENTS.md"},
		{"TOOLS.md"},
		{"bootstrap.md"},
		{"../BOOTSTRAP.md"},
		{"BOOTSTRAP.md", "SOUL.md"},
	} {
		err := serve(rejected)
		d, ok := errors.AsType[*fleetbroker.RuntimePolicyError](err)
		if !ok || d.Phase != "validate" || d.Status != http.StatusOK {
			t.Errorf("removedFiles=%v: want validate 200 error, got %v", rejected, err)
		}
	}
}
