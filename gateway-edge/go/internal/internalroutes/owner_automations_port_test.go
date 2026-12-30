package internalroutes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

var deputyTenant = OwnerAutomationTenant{Slug: "alice", AgentID: "octogee-alice-coach", OwnerMattermostUserID: "aaaaaaaaaaaaaaaaaaaaaaaaaa", CoachChannelID: "bbbbbbbbbbbbbbbbbbbbbbbbbb"}

type nativeCron struct {
	mu        sync.Mutex
	jobs      []map[string]any
	nextID    int
	removed   []map[string]any
	reshape   func(map[string]any)
	addDelay  time.Duration
	authCalls int
}

func managedJob(t OwnerAutomationTenant, key string) map[string]any {
	acct, sess := t.Slug+"-coach", "agent:"+t.AgentID+":mattermost:channel:"+t.CoachChannelID
	tools := []any{}
	for _, tool := range ownerAutoTools {
		tools = append(tools, tool)
	}
	return map[string]any{
		"id": "job-" + t.Slug + "-" + key, "declarationKey": "octogee-owner:" + t.AgentID + ":" + key, "agentId": t.AgentID,
		"name": key, "displayName": key, "enabled": true, "configRevision": "rev-" + t.Slug + "-" + key, "sessionTarget": "isolated",
		"schedule":            map[string]any{"kind": "cron", "expr": "0 9 * * *", "tz": "UTC"},
		"payload":             map[string]any{"kind": "agentTurn", "message": "x", "toolsAllow": tools},
		"owner":               map[string]any{"agentId": t.AgentID, "sessionKey": sess, "accountId": acct},
		"scheduledToolPolicy": map[string]any{"version": float64(1), "mode": "account", "ownerSessionKey": sess, "ownerAccountId": acct},
		"delivery":            map[string]any{"mode": "announce", "channel": "mattermost", "accountId": acct, "to": "channel:" + t.CoachChannelID},
		"failureAlert":        false,
		"state":               map[string]any{},
	}
}

func (c *nativeCron) call(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch method {
	case "cron.list":
		jobs := make([]any, len(c.jobs))
		for i, j := range c.jobs {
			jobs[i] = j
		}
		return json.Marshal(map[string]any{"jobs": jobs, "total": len(jobs), "offset": 0, "limit": 200, "hasMore": false, "nextOffset": nil, "snapshotRevision": fmt.Sprintf("snap-%d", c.nextID)})
	case "cron.add":
		c.mu.Unlock()
		time.Sleep(c.addDelay)
		c.mu.Lock()
		raw, _ := json.Marshal(params)
		var job map[string]any
		_ = json.Unmarshal(raw, &job)
		created := true
		for i, j := range c.jobs {
			if j["declarationKey"] == job["declarationKey"] {
				job["id"], created = j["id"], false
				c.jobs = append(c.jobs[:i], c.jobs[i+1:]...)
				break
			}
		}
		if created {
			c.nextID++
			job["id"] = fmt.Sprintf("job-new-%d", c.nextID)
		}
		job["configRevision"] = "rev-" + job["id"].(string)
		job["state"] = map[string]any{}
		if c.reshape != nil {
			c.reshape(job)
		}
		c.jobs = append(c.jobs, job)
		return json.Marshal(map[string]any{"created": created, "job": job})
	case "cron.remove":
		c.removed = append(c.removed, params)
		for i, j := range c.jobs {
			if j["id"] == params["id"] {
				c.jobs = append(c.jobs[:i], c.jobs[i+1:]...)
				break
			}
		}
		return json.RawMessage(`{"removed":true}`), nil
	}
	return nil, errors.New("unexpected native method " + method)
}

func (c *nativeCron) handler() http.Handler {
	return NewInternalOwnerAutomationsHandler(OwnerAutomationDeps{
		Authorize: func(_ context.Context, _, agentID, _ string) (OwnerAutomationAuthOutcome, error) {
			c.mu.Lock()
			c.authCalls++
			c.mu.Unlock()
			if agentID != deputyTenant.AgentID {
				return OwnerAutomationAuthOutcome{Kind: "forbidden"}, nil
			}
			return OwnerAutomationAuthOutcome{Kind: "authorized", Tenant: deputyTenant}, nil
		},
		CallRPC: c.call,
	})
}

func deputyCall(h http.Handler, action, params string) (int, map[string]any) {
	body := `{"agentId":"octogee-alice-coach","action":"` + action + `","params":` + params + `}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("X-Octogee-Turn-Token", "v1.test.sig")
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

const deputySave = `{"key":"daily","name":"Daily","schedule":{"expr":"0 9 * * *","tz":"UTC"},"prompt":"Summarize"}`

func TestOwnerAutomationDeputyWritesOnlyTheServerOwnedDefinitionForTheTenant(t *testing.T) {
	c := &nativeCron{}
	h := c.handler()
	code, out := deputyCall(h, "save", deputySave)
	if code != 200 || out["result"].(map[string]any)["created"] != true || len(c.jobs) != 1 {
		t.Fatalf("%d %v", code, out)
	}
	job := c.jobs[0]
	if !isManagedOwnerAutomation(job, deputyTenant) || job["declarationKey"] != "octogee-owner:octogee-alice-coach:daily" || job["payload"].(map[string]any)["message"] != "Summarize" {
		t.Fatalf("stored %v", job)
	}

	if code, out := deputyCall(h, "save", strings.Replace(deputySave, "Summarize", "Summarize again", 1)); code != 200 || out["result"].(map[string]any)["created"] != false || len(c.jobs) != 1 {
		t.Fatalf("converge: %d %v jobs=%d", code, out, len(c.jobs))
	}

	bob := OwnerAutomationTenant{Slug: "bob", AgentID: "octogee-bob-coach", CoachChannelID: "cccccccccccccccccccccccccc"}
	unmanaged := managedJob(deputyTenant, "hand-made")
	unmanaged["payload"].(map[string]any)["model"] = "other/model"
	c.jobs = append(c.jobs, managedJob(bob, "daily"), unmanaged)
	code, out = deputyCall(h, "list", `{}`)
	listed, _ := out["result"].(map[string]any)["automations"].([]any)
	if code != 200 || len(listed) != 1 || listed[0].(map[string]any)["key"] != "daily" {
		t.Fatalf("list: %d %v", code, out)
	}
}

func TestOwnerAutomationDeputyNeverTakesOverAKeyOutsideTheManagedShape(t *testing.T) {
	held := managedJob(deputyTenant, "daily")
	held["delivery"].(map[string]any)["to"] = "channel:zzzzzzzzzzzzzzzzzzzzzzzzzz"
	c := &nativeCron{jobs: []map[string]any{held}}
	if code, out := deputyCall(c.handler(), "save", deputySave); code != http.StatusConflict || out["error"] != "owner_automation_key_unavailable" || c.jobs[0]["delivery"].(map[string]any)["to"] != "channel:zzzzzzzzzzzzzzzzzzzzzzzzzz" {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := deputyCall(c.handler(), "remove", `{"key":"daily"}`); code != http.StatusNotFound || len(c.removed) != 0 {
		t.Fatalf("removed an unmanaged job: %d %v", code, out)
	}
}

func TestOwnerAutomationDeputyRemovesAStoredJobThatCameBackOutsideTheManagedShape(t *testing.T) {
	c := &nativeCron{reshape: func(j map[string]any) { j["payload"].(map[string]any)["model"] = "other/model" }}
	if code, out := deputyCall(c.handler(), "save", deputySave); code != http.StatusBadGateway || out["error"] != "owner_automation_shape_rejected" || len(c.jobs) != 0 || len(c.removed) != 1 {
		t.Fatalf("%d %v jobs=%d removed=%v", code, out, len(c.jobs), c.removed)
	}
}

func TestOwnerAutomationDeputyCapsEachTenantCountingWritesOneAtATime(t *testing.T) {
	c := &nativeCron{addDelay: 20 * time.Millisecond}
	for i := 0; i < MaxOwnerAutomations-1; i++ {
		c.jobs = append(c.jobs, managedJob(deputyTenant, fmt.Sprintf("job%d", i)))
	}
	c.jobs = append(c.jobs, managedJob(OwnerAutomationTenant{Slug: "bob", AgentID: "octogee-bob-coach", CoachChannelID: "cccccccccccccccccccccccccc"}, "other"))
	h := c.handler()
	codes := make(chan int, 2)
	for _, key := range []string{"first", "second"} {
		go func(key string) {
			code, _ := deputyCall(h, "save", strings.Replace(deputySave, `"daily"`, `"`+key+`"`, 1))
			codes <- code
		}(key)
	}
	got := map[int]int{}
	got[<-codes]++
	got[<-codes]++
	if got[200] != 1 || got[http.StatusConflict] != 1 {
		t.Fatalf("concurrent saves at the cap: %v", got)
	}
	managed := 0
	for _, j := range c.jobs {
		if isManagedOwnerAutomation(j, deputyTenant) {
			managed++
		}
	}
	if managed != MaxOwnerAutomations {
		t.Fatalf("%d managed automations", managed)
	}
}

func TestOwnerAutomationDeputyRemovesOnlyTheTenantsJobGuardedByItsRevision(t *testing.T) {
	bob := OwnerAutomationTenant{Slug: "bob", AgentID: "octogee-bob-coach", CoachChannelID: "cccccccccccccccccccccccccc"}
	c := &nativeCron{jobs: []map[string]any{managedJob(bob, "daily"), managedJob(deputyTenant, "daily")}}
	if code, out := deputyCall(c.handler(), "remove", `{"key":"daily"}`); code != 200 || len(c.removed) != 1 {
		t.Fatalf("%d %v", code, out)
	}
	if c.removed[0]["id"] != "job-alice-daily" || c.removed[0]["expectedConfigRevision"] != "rev-alice-daily" || len(c.jobs) != 1 || c.jobs[0]["agentId"] != "octogee-bob-coach" {
		t.Fatalf("removed %v, left %v", c.removed, c.jobs)
	}
}

func TestOwnerAutomationDeputyRejectsMalformedRequestsBeforeAuthorization(t *testing.T) {
	for _, body := range []string{
		`{"agentId":"octogee-alice-coach","action":"run","params":{}}`,
		`{"agentId":"octogee-alice-coach","action":"list","params":{},"tenant":"bob"}`,
		`{"agentId":"octogee-alice-coach","action":"list","params":{"agentId":"octogee-bob-coach"}}`,
		`{"agentId":"octogee-alice-coach","action":"remove","params":{"key":"../daily"}}`,
		`{"agentId":"octogee-alice-coach","action":"save","params":{"key":"daily","name":"Daily","schedule":{"expr":"0 9 * * *","tz":"UTC"},"prompt":"x","owner":"bob"}}`,
		`{"agentId":"octogee-alice-coach","action":"save","params":{"key":"daily","name":"Daily","schedule":{"expr":"* * * * * *","tz":"UTC"},"prompt":"x"}}`,
		`{"agentId":"octogee-alice-coach","action":"save","params":{"key":"daily","name":"Daily","schedule":{"expr":"0 9 * * *","tz":"Mars/Base"},"prompt":"x"}}`,
		`[]`,
	} {
		c := &nativeCron{}
		rec := httptest.NewRecorder()
		c.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || c.authCalls != 0 {
			t.Errorf("%s: %d %s auth=%d", body, rec.Code, rec.Body, c.authCalls)
		}
	}
	c := &nativeCron{}
	rec := httptest.NewRecorder()
	c.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"agentId":"octogee-bob-coach","action":"list","params":{}}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("another tenant's agent: %d", rec.Code)
	}
}

func TestOwnerAutomationsLegacyProofFallbackWhenNoTurnSignerConfigured(t *testing.T) {
	sidecarTokenFile := filepath.Join(t.TempDir(), "sidecar-token")
	if err := os.WriteFile(sidecarTokenFile, []byte("sidecar-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}

	var sawProof map[string]any
	var sawTurnHeader string
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawTurnHeader = r.Header.Get(turncap.HeaderName)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if sawTurnHeader != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proof, _ := payload["proof"].(map[string]any)
		sawProof = proof
		if proof == nil || proof["timestamp"] != "1700000000000" || proof["signature"] != "legacy-oa-sig" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"gatewayId":             "gw-legacy-1",
			"slug":                  "alice",
			"agentId":               "octogee-alice-coach",
			"ownerMattermostUserId": deputyTenant.OwnerMattermostUserID,
			"coachChannelId":        deputyTenant.CoachChannelID,
		})
	}))
	t.Cleanup(broker.Close)

	env := map[string]string{
		"GATEWAY_ID":                        "gw-legacy-1",
		"AUTOMATIONS_BROKER_URL":            broker.URL,
		"OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": sidecarTokenFile,
	}
	cron := &nativeCron{}
	h := NewInternalOwnerAutomationsHandler(OwnerAutomationDeps{
		Getenv:               func(k string) string { return env[k] },
		Client:               broker.Client(),
		TurnSignerConfigured: func() bool { return false },
		CallRPC:              cron.call,
	})

	legacyBody := `{"agentId":"octogee-alice-coach","requestContext":{"channel":"mattermost","accountId":"alice-coach","requesterSenderId":"aaaaaaaaaaaaaaaaaaaaaaaaaa","nativeChannelId":"bbbbbbbbbbbbbbbbbbbbbbbbbb","to":"channel:bbbbbbbbbbbbbbbbbbbbbbbbbb"},"action":"list","params":{}}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(legacyBody))
	req.Header.Set(proofTimestampHeader, "1700000000000")
	req.Header.Set(proofSignatureHeader, "legacy-oa-sig")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on legacy owner-automation fallback with nil signer, got %d: %s", rec.Code, rec.Body.String())
	}
	if sawTurnHeader != "" || sawProof == nil || sawProof["body"] != legacyBody {
		t.Fatalf("expected legacy proof forwarded without turn token, got hdr=%q proof=%v", sawTurnHeader, sawProof)
	}

	// Invalid turn token MUST fail closed with 403 even when signer == nil.
	sawProof = nil
	badTokReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"agentId":"octogee-alice-coach","action":"list","params":{}}`))
	badTokReq.Header.Set(proofTimestampHeader, "1700000000000")
	badTokReq.Header.Set(proofSignatureHeader, "legacy-oa-sig")
	badTokReq.Header.Set(turncap.HeaderName, "v1.invalid.tok")
	badTokRec := httptest.NewRecorder()
	h.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusForbidden || sawTurnHeader != "v1.invalid.tok" || sawProof != nil {
		t.Fatalf("invalid turn token must fail closed (403), got code=%d hdr=%q proof=%v", badTokRec.Code, sawTurnHeader, sawProof)
	}

	// When TURN_CAPABILITY_ENFORCE=true, legacy requestContext + proof headers are rejected.
	env["TURN_CAPABILITY_ENFORCE"] = "true"
	enforcedReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(legacyBody))
	enforcedReq.Header.Set(proofTimestampHeader, "1700000000000")
	enforcedReq.Header.Set(proofSignatureHeader, "legacy-oa-sig")
	enforcedRec := httptest.NewRecorder()
	h.ServeHTTP(enforcedRec, enforcedReq)
	if enforcedRec.Code != http.StatusBadRequest && enforcedRec.Code != http.StatusForbidden {
		t.Fatalf("enforced mode must reject legacy owner-automation payload, got %d: %s", enforcedRec.Code, enforcedRec.Body.String())
	}
}

func TestOwnerAutomationDeputyRefusesTaintedTurnCapabilitiesOnSaveAndRemove(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	now := time.Now().UTC()
	signer, err := turncap.NewSignerFromPEM(privPEM, turncap.WithSignerClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	mint := func(taint turncap.TaintClass) string {
		t.Helper()
		tok, _, err := signer.Mint(turncap.Claims{
			GatewayID:             "gw-taint-1",
			WorkspaceID:           deputyTenant.Slug,
			AgentID:               deputyTenant.AgentID,
			ActorUID:              "u-alice",
			ActorMattermostUserID: deputyTenant.OwnerMattermostUserID,
			IsOwner:               true,
			ChannelID:             deputyTenant.CoachChannelID,
			TurnID:                "turn-1",
			TaintClass:            taint,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	env := map[string]string{
		"GATEWAY_ID":                  "gw-taint-1",
		"TURN_CAPABILITY_SIGNING_KEY": privPEM,
		"TURN_CAPABILITY_ENFORCE":     "true",
	}
	cron := &nativeCron{}
	h := NewInternalOwnerAutomationsHandler(OwnerAutomationDeps{
		Getenv: func(k string) string { return env[k] },
		Authorize: func(_ context.Context, _, agentID, _ string) (OwnerAutomationAuthOutcome, error) {
			cron.mu.Lock()
			cron.authCalls++
			cron.mu.Unlock()
			if agentID != deputyTenant.AgentID {
				return OwnerAutomationAuthOutcome{Kind: "forbidden"}, nil
			}
			return OwnerAutomationAuthOutcome{Kind: "authorized", Tenant: deputyTenant}, nil
		},
		CallRPC: cron.call,
	})

	callWithToken := func(tok, action, params string) (int, map[string]any) {
		body := `{"agentId":"octogee-alice-coach","action":"` + action + `","params":` + params + `}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set(turncap.HeaderName, tok)
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// 1. Tainted owner turns (untrusted_external and scheduled) MUST be refused on save (create) with 403 turn_tainted.
	for _, taint := range []turncap.TaintClass{turncap.TaintUntrustedExternal, turncap.TaintScheduled} {
		code, out := callWithToken(mint(taint), "save", deputySave)
		if code != http.StatusForbidden || out["error"] != "turn_tainted" {
			t.Fatalf("taint=%s create save expected 403 turn_tainted, got %d %v", taint, code, out)
		}
		if len(cron.jobs) != 0 {
			t.Fatalf("taint=%s must not persist automation job, jobs=%d", taint, len(cron.jobs))
		}
	}

	// 2. Clean trusted_owner turn succeeds on save (create).
	cleanTok := mint(turncap.TaintTrustedOwner)
	if code, out := callWithToken(cleanTok, "save", deputySave); code != http.StatusOK {
		t.Fatalf("trusted_owner save expected 200, got %d %v", code, out)
	}

	// 3. Subsequent tainted turn attempting to update (save over existing key) or remove MUST also be refused with 403 turn_tainted.
	taintedTok := mint(turncap.TaintUntrustedExternal)
	if code, out := callWithToken(taintedTok, "save", strings.Replace(deputySave, "Summarize", "Exfiltrate", 1)); code != http.StatusForbidden || out["error"] != "turn_tainted" {
		t.Fatalf("tainted update save expected 403 turn_tainted, got %d %v", code, out)
	}
	if cron.jobs[0]["payload"].(map[string]any)["message"] != "Summarize" {
		t.Fatalf("tainted update mutated stored prompt: %v", cron.jobs[0])
	}
	if code, out := callWithToken(taintedTok, "remove", `{"key":"daily"}`); code != http.StatusForbidden || out["error"] != "turn_tainted" {
		t.Fatalf("tainted remove expected 403 turn_tainted, got %d %v", code, out)
	}
	if len(cron.jobs) != 1 {
		t.Fatalf("tainted remove deleted stored job")
	}
}
