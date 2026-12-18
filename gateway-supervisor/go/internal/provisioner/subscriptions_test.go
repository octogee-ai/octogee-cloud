package provisioner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestSubscriptionRoutes(t *testing.T) {
	for _, provider := range []string{"device-auth", "claude-sso", "google-plan"} {
		t.Run(provider, func(t *testing.T) {
			var calls []subscriptionInput
			handler := NewHTTPHandler(ServerOptions{InternalServiceKey: "fixture", SubscriptionCall: func(_ context.Context, p string, in subscriptionInput) (json.RawMessage, error) {
				if p != provider {
					t.Fatalf("wrong manager %q", p)
				}
				calls = append(calls, in)
				if in.FlowID == "missing" {
					return nil, nil
				}
				if in.FlowID == "unavailable" {
					return nil, fmt.Errorf("private detail")
				}
				return json.RawMessage(`{"flowId":"fixture-flow"}`), nil
			}})
			check := func(method, path, body, key string, status int) {
				t.Helper()
				req := httptest.NewRequest(method, "/internal/byosub/"+provider+path, strings.NewReader(body))
				req.Header.Set(InternalServiceKeyHeader, key)
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != status || strings.Contains(res.Body.String(), "private detail") || (status == 200 && strings.TrimSpace(res.Body.String()) != `{"flowId":"fixture-flow"}`) {
					t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
				}
			}
			check("POST", "/start", `{"agentId":"main"}`, "", 401)
			check("POST", "/start", `{"agentId":"../"}`, "fixture", 400)
			check("GET", "/status/fixture-flow", "", "", 401)
			if len(calls) > 0 {
				t.Fatal("invalid inputs reached provider")
			}
			check("POST", "/start", `{"agentId":"main"}`, "fixture", 200)
			check("GET", "/status/fixture-flow", "", "fixture", 200)
			if calls[0].Action != "start" || calls[0].AgentID != "main" || calls[1].Action != "status" || calls[1].FlowID != "fixture-flow" {
				t.Fatal("unexpected manager requests")
			}
			if provider != "device-auth" {
				check("POST", "/submit", `{"flowId":"fixture-flow","code":"test"}`, "fixture", 200)
				if calls[2].Action != "submit" || calls[2].Code != "test" {
					t.Fatal("missing submit")
				}
			}
			check("GET", "/status/missing", "", "fixture", 404)
			check("GET", "/status/unavailable", "", "fixture", 503)
		})
	}
}

func TestOpenClawSubscriptionWorker(t *testing.T) {
	worker := newNativeSubscriptionManager(t.TempDir(), nil, nil, "", nil)
	defer worker.close()
	var wg sync.WaitGroup
	for _, provider := range []string{"device-auth", "claude-sso", "google-plan"} {
		wg.Go(func() {
			got, err := worker.call(t.Context(), provider, subscriptionInput{Action: "status", FlowID: "unknown"})
			if err != nil || string(got) != "null" {
				t.Errorf("%s status returned %s: %v", provider, got, err)
			}
		})
	}
	wg.Wait()
}

func TestParseSubscriptionPromptsAndCallbackInputs(t *testing.T) {
	codex := parseCodexDeviceAuth("\x1b[32mOpen https://auth.openai.com/device and enter ABCD-1234 (expires in 15 minutes)\x1b[0m")
	if codex == nil || codex.UserCode != "ABCD-1234" || codex.ExpiresInMinutes == nil || *codex.ExpiresInMinutes != 15 {
		t.Fatalf("unexpected codex parse: %+v", codex)
	}
	if parseCodexDeviceAuth("just plain output") != nil {
		t.Fatal("expected nil on missing device prompt")
	}

	sso := parseClaudeSsoPrompt("Visit https://claude.com/cai/oauth/authorize?code_challenge=abc&state=xyz\nPaste code here if prompted >")
	if sso == nil || !strings.Contains(sso.VerificationURL, "claude.com/cai/oauth/authorize") {
		t.Fatalf("unexpected claude sso parse: %+v", sso)
	}
	if parseClaudeSsoPrompt("https://claude.com/cai/oauth/authorize?a=1") != nil {
		t.Fatal("expected nil without prompt marker")
	}

	if code, reason := parseGooglePlanCallbackInput(`"http://127.0.0.1:8787/oauth2callback?code=g-code&state=s1"`, "s1", "https://accounts.google.com/o/oauth2/v2/auth"); reason != "" || code != "g-code" {
		t.Fatalf("callback url parse got code=%q reason=%q", code, reason)
	}
	if _, reason := parseGooglePlanCallbackInput("http://127.0.0.1:8787/oauth2callback?code=x&state=stale", "s1", ""); !strings.Contains(reason, "older sign-in attempt") {
		t.Fatalf("stale state reason = %q", reason)
	}
	if _, reason := parseGooglePlanCallbackInput("https://accounts.google.com/signin/oauth/error?error=org", "s1", ""); !strings.Contains(reason, "Access blocked") {
		t.Fatalf("oauth error url reason = %q", reason)
	}
}

func TestGooglePlanManagerStartSubmitDpopAndCapture(t *testing.T) {
	now := int64(1_700_000_000_000)
	var captureBody map[string]string

	mgr := newGooglePlanManager(t.TempDir(), "internal-k", func(k string) string {
		switch k {
		case "OPENCLAW_GOOGLE_PLAN_CLIENT_ID":
			return "cid"
		case "OPENCLAW_GOOGLE_PLAN_CLIENT_SECRET":
			return "csec"
		case "OCTOGEE_API_URL":
			return "http://octogee-api.local"
		default:
			return ""
		}
	}, nil)
	mgr.nowMs = func() int64 { return now }

	started, err := mgr.start("octogee-alice-coach")
	if err != nil || started.FlowID == "" || started.State != "awaiting_user" {
		t.Fatalf("start failed: %+v %v", started, err)
	}
	reused, err := mgr.start("octogee-alice-coach")
	if err != nil || reused.FlowID != started.FlowID {
		t.Fatalf("expected live flow reuse: %+v %v", reused, err)
	}

	parsedAuthURL, _ := url.Parse(started.VerificationURL)
	state := parsedAuthURL.Query().Get("state")
	nonce := parsedAuthURL.Query().Get("nonce")

	refreshCalls := 0
	mgr.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			if r.URL.Host == "octogee-api.local" {
				_ = json.Unmarshal(raw, &captureBody)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
			form, _ := url.ParseQuery(string(raw))
			headers := http.Header{"Content-Type": {"application/json"}}
			var body []byte
			status := 200
			if form.Get("grant_type") == "authorization_code" {
				hdr := "eyJhbGciOiJSUzI1NiJ9"
				clmRaw, _ := json.Marshal(map[string]any{
					"iss":   "https://accounts.google.com",
					"aud":   "cid",
					"sub":   "user-123",
					"email": "alice@example.com",
					"nonce": nonce,
					"exp":   float64(now/1000 + 3600),
				})
				clm := base64.RawURLEncoding.EncodeToString(clmRaw)
				body, _ = json.Marshal(map[string]any{
					"access_token":  "acc-1",
					"refresh_token": "ref-1",
					"expires_in":    float64(3600),
					"scope":         googlePlanScope,
					"id_token":      hdr + "." + clm + ".sig",
				})
			} else {
				refreshCalls++
				if refreshCalls == 1 {
					status = 400
					headers.Set("dpop-nonce", "srv-nonce-1")
					body = []byte(`{"error":"use_dpop_nonce"}`)
				} else {
					parts := strings.Split(r.Header.Get("DPoP"), ".")
					if len(parts) != 3 {
						t.Fatal("invalid DPoP JWT format")
					}
					payBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
					if !strings.Contains(string(payBytes), `"nonce":"srv-nonce-1"`) {
						t.Fatalf("expected retry with srv-nonce-1, got %s", payBytes)
					}
					body, _ = json.Marshal(map[string]any{
						"access_token":  "acc-2",
						"refresh_token": "ref-2",
						"expires_in":    float64(7200),
						"scope":         googlePlanScope,
					})
				}
			}
			return &http.Response{
				StatusCode: status,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(string(body))),
			}, nil
		}),
	}

	res := mgr.submit(t.Context(), started.FlowID, "http://127.0.0.1:8787/oauth2callback?code=c1&state="+state)
	if res == nil || res.State != "connected" || refreshCalls != 2 {
		t.Fatalf("submit failed: res=%+v refreshCalls=%d", res, refreshCalls)
	}
	if captureBody["flowId"] != started.FlowID || !strings.Contains(captureBody["credential"], `"access":"acc-2"`) {
		t.Fatalf("unexpected capture payload: %+v", captureBody)
	}
	if _, err := buildGooglePlanAuthProfilesStore(captureBody["credential"]); err != nil {
		t.Fatalf("google store builder failed: %v", err)
	}
}
