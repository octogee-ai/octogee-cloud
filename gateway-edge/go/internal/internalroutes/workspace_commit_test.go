package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func TestWorkspaceCommitLimitsEachCallerSocketSeparately(t *testing.T) {
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{Getenv: func(string) string { return "" }})
	commit := func(remoteAddr string) int {
		req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(`{}`))
		req.RemoteAddr = remoteAddr
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := range 1200 {
		if code := commit("10.0.0.1:40000"); code != http.StatusBadRequest {
			t.Fatalf("request %d from the first caller = %d, want 400", i+1, code)
		}
	}
	if code := commit("10.0.0.1:40001"); code != http.StatusTooManyRequests {
		t.Fatalf("request 1201 from the first caller = %d, want 429", code)
	}
	if code := commit("10.0.0.2:40000"); code != http.StatusBadRequest {
		t.Fatalf("first request from a second caller = %d, want 400", code)
	}
}

func TestWorkspaceCommitGroupsIPv6CallersByFiftySixBitPrefix(t *testing.T) {
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{Getenv: func(string) string { return "" }})
	commit := func(remoteAddr string) int {
		req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(`{}`))
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := range 1200 {
		if code := commit("[2001:db8:1:200::1]:40000"); code != http.StatusBadRequest {
			t.Fatalf("request %d = %d, want 400", i+1, code)
		}
	}
	if code := commit("[2001:db8:1:2ff:ffff::9]:40000"); code != http.StatusTooManyRequests {
		t.Fatalf("request from the same /56 = %d, want 429", code)
	}
	if code := commit("[2001:db8:1:300::1]:40000"); code != http.StatusBadRequest {
		t.Fatalf("request from another /56 = %d, want 400", code)
	}
}

func TestOnboardingRequiresTheWorkspaceCoachAndSignedIntent(t *testing.T) {
	verifiedToken := ""
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{VerifyProof: func(_ context.Context, _ CommitProofTarget, turnToken string) (workspace.CheckoutRepository, bool, error) {
		verifiedToken = turnToken
		return workspace.CheckoutRepository{}, false, nil
	}})
	for _, body := range []string{
		`{"slug":"alice","agentId":"octogee-alice-proj-app-coach","project":"app","completeOnboarding":true}`,
		`{"slug":"alice","agentId":"octogee-alice-coach","project":"app","completeOnboarding":true}`,
		`{"slug":"alice","agentId":"octogee-bob-coach","completeOnboarding":true}`,
		`{"slug":"alice","agentId":"octogee-alice-coach","completeOnboarding":"true"}`,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(body)))
		if w.Code != 400 || verifiedToken != "" {
			t.Fatal("unexpected completion scope", w.Code)
		}
	}
	body := `{"slug":"alice","agentId":"octogee-alice-coach","completeOnboarding":true}`
	req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(body))
	req.Header.Set("X-Octogee-Turn-Token", "v1.signed.token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 || verifiedToken != "v1.signed.token" {
		t.Fatal("completion bypassed turn token verification", w.Code, verifiedToken)
	}

	// Conflicting header and body turnToken MUST be rejected before broker lookup.
	verifiedToken = ""
	conflictReq := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(`{"slug":"alice","agentId":"octogee-alice-coach","turnToken":"v1.body.tok"}`))
	conflictReq.Header.Set("X-Octogee-Turn-Token", "v1.header.tok")
	cw := httptest.NewRecorder()
	h.ServeHTTP(cw, conflictReq)
	if cw.Code != http.StatusForbidden || verifiedToken != "" {
		t.Fatalf("expected 403 on conflicting header/body turnToken, got %d verified=%q", cw.Code, verifiedToken)
	}
}

func TestWorkspaceCommitLegacyProofFallbackWhenNoTurnSignerConfigured(t *testing.T) {
	sidecarTokenFile := filepath.Join(t.TempDir(), "sidecar-token")
	if err := os.WriteFile(sidecarTokenFile, []byte("sidecar-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newCommitCheckout(t, "")
	c.write("notes.md", "legacy commit content\n")

	var sawProof map[string]any
	var sawTurnHeader string
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawTurnHeader = r.Header.Get(turncap.HeaderName)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if sawTurnHeader != "" {
			// Reject invalid turn tokens strictly.
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proof, _ := payload["proof"].(map[string]any)
		sawProof = proof
		if proof == nil || proof["timestamp"] != "1700000000000" || proof["signature"] != "legacy-hmac-sig" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"repository": map[string]any{"kind": "workspace"}})
	}))
	t.Cleanup(broker.Close)

	env := map[string]string{
		"GATEWAY_ID":                        "gw-legacy-1",
		"WORKSPACE_COMMIT_PROOF_BROKER_URL": broker.URL,
		"OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": sidecarTokenFile,
		"CUSTOMERS_DIR":                     filepath.Join(c.root, "customers"),
	}
	h := NewWorkspaceCommitHandler(WorkspaceCommitDeps{
		Getenv:               func(k string) string { return env[k] },
		Client:               broker.Client(),
		Runner:               localRemoteGit,
		TurnSignerConfigured: func() bool { return false },
		Divert: func(context.Context, string, workspace.BlobTarget, bool, []string) workspace.DivertResult {
			return workspace.DivertResult{}
		},
	})

	// 1. No turn signer + legacy proof headers forwards legacy proof to broker and succeeds.
	rawBody := `{"slug":"alice","agentId":"octogee-alice-coach","message":"legacy save"}`
	req := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(rawBody))
	req.Header.Set(proofTimestampHeader, "1700000000000")
	req.Header.Set(proofSignatureHeader, "legacy-hmac-sig")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on legacy proof fallback with nil signer, got %d: %s", rec.Code, rec.Body.String())
	}
	if sawTurnHeader != "" || sawProof == nil || sawProof["body"] != rawBody {
		t.Fatalf("expected legacy proof forwarded without turn token, got hdr=%q proof=%v", sawTurnHeader, sawProof)
	}

	// 2. Invalid turn token alongside legacy headers MUST NOT fall back to legacy proof (403).
	sawProof = nil
	badTokReq := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(rawBody))
	badTokReq.Header.Set(proofTimestampHeader, "1700000000000")
	badTokReq.Header.Set(proofSignatureHeader, "legacy-hmac-sig")
	badTokReq.Header.Set(turncap.HeaderName, "v1.invalid.tok")
	badTokRec := httptest.NewRecorder()
	h.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusForbidden || sawTurnHeader != "v1.invalid.tok" || sawProof != nil {
		t.Fatalf("invalid turn token must fail closed (403), got code=%d hdr=%q proof=%v", badTokRec.Code, sawTurnHeader, sawProof)
	}

	// 3. When TURN_CAPABILITY_ENFORCE=true, legacy proof headers without a turn token fail closed (403).
	env["TURN_CAPABILITY_ENFORCE"] = "true"
	enforcedReq := httptest.NewRequest(http.MethodPost, "/commit", strings.NewReader(rawBody))
	enforcedReq.Header.Set(proofTimestampHeader, "1700000000000")
	enforcedReq.Header.Set(proofSignatureHeader, "legacy-hmac-sig")
	enforcedRec := httptest.NewRecorder()
	h.ServeHTTP(enforcedRec, enforcedReq)
	if enforcedRec.Code != http.StatusForbidden {
		t.Fatalf("enforced mode must reject legacy proof with 403, got %d: %s", enforcedRec.Code, enforcedRec.Body.String())
	}
}
