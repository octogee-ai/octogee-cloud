package broker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixtureOperator struct{ operatorRailImpl }

func (fixtureOperator) LogFields(_ model.OwnerModelBrokerGrant, g *GateDecision) map[string]any {
	decision := "none"
	if g != nil {
		decision = "forwarded"
	}
	return map[string]any{"servedDecision": decision}
}

func TestOperatorRequestSignals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		field  string
		want   any
	}{
		{"no key", 503, "reason", "no_key_configured"}, {"resolution error", 503, "reason", "key_resolution_failed"},
		{"request failed", 502, "errorCode", "ENOTFOUND"}, {"timeout", 504, "timeoutMs", int64(10)},
		{"upstream", 529, "upstreamStatus", 529}, {"operator cost", 200, "costUsd", float64(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			logs := map[string]map[string]any{}
			h, ledger, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(s *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, l *pgstore.InMemoryUsageLedger, d *AppDeps) {
				d.Rails = newRegistry([]ModelBrokerRail{fixtureOperator{}}, OperatorRailID)
				d.GrantResolver = NewCachedOwnerGrantResolver(s, l, d.Rails, model.ModelBrokerTokenLimits{}, 30000, 100, d.Now, nil)
				d.Log = func(name string, fields map[string]any) { names = append(names, name); logs[name] = fields }
				if tc.name == "no key" {
					delete(d.ProviderKeys, model.ProviderAnthropic)
				}
				if tc.name == "resolution error" {
					d.ProviderKeyResolver = resolverFunc(func(ResolveProviderKeyInput) (*ProviderKey, error) { return nil, errors.New("fixture-private") })
				}
				if tc.name == "timeout" {
					d.UpstreamHeaderTimeoutMs = 10
				}
				d.HTTPClient = &http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
					if tc.status == 503 {
						t.Error("unexpected request")
					}
					if tc.name == "timeout" {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					if tc.name == "request failed" {
						return nil, &net.OpError{Op: "fixture-private", Err: errors.New("ENOTFOUND")}
					}
					body := `{"id":"msg","model":"claude-sonnet-4-6","usage":{"input_tokens":1000000,"output_tokens":0}}`
					if tc.status != 200 {
						body = `{"error":"fixture-private"}`
					}
					return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
			})
			defer cleanup()
			w := brokerCall(h, "/v1/messages", testToken, messageFixture)
			if w.Code != tc.status {
				t.Fatalf("status %d", w.Code)
			}
			data, _ := json.Marshal(logs)
			for _, s := range []string{"fixture-private", "fixture-prompt", testToken, "plat-ant-key"} {
				if strings.Contains(string(data), s) {
					t.Error("unexpected diagnostic content")
				}
			}
			wantNames := []string{"llm-broker gate", "llm-broker upstream request", "llm-broker upstream failed"}
			if tc.status == 503 {
				wantNames = []string{"llm-broker provider refused"}
			}
			if tc.status == 200 {
				wantNames = []string{"llm-broker gate", "llm-broker upstream request", "llm-broker upstream headers", "llm-broker usage recorded"}
			}
			if !reflect.DeepEqual(names, wantNames) {
				t.Fatalf("log sequence = %v", names)
			}
			last := logs[names[len(names)-1]]
			if last[tc.field] != tc.want || last["gatewayId"] != "gw1" || last["provider"] != "anthropic" {
				t.Errorf("%s: %v", tc.field, last[tc.field])
			}
			if tc.status == 503 {
				if last["path"] != "/v1/messages" || last["requestModel"] != "claude-sonnet-4-6" || last["status"] != 503 {
					t.Error("refusal attribution")
				}
				return
			}
			id := logs["llm-broker upstream request"]["requestId"]
			if id == nil || id == "" || last["requestId"] != id {
				t.Error("uncorrelated request")
			}
			if tc.status == 504 && last["errorName"] != "UpstreamHeaderTimeoutError" {
				t.Error("missing timeout class")
			}
			if tc.status != 200 {
				return
			}
			gate := logs["llm-broker gate"]
			if gate["rail"] != "operator" || gate["servedDecision"] != "forwarded" || gate["decision"] != "forward" {
				t.Error("operator gate")
			}
			for key := range gate {
				if strings.Contains(strings.ToLower(key), "free") || strings.Contains(strings.ToLower(key), "credit") {
					t.Error("commercial field on operator gate", key)
				}
			}
			for key, want := range map[string]any{"rail": "operator", "servedDecision": "forwarded", "chargeUsd": float64(3), "totalTokens": float64(1000000), "balanceDebited": false, "countsTowardSpendWindow": true, "degraded": false, "keySource": "platform"} {
				if last[key] != want {
					t.Errorf("usage %s = %v", key, last[key])
				}
			}
			page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 2})
			if err != nil || len(page.Events) != 1 || page.Events[0].Event["chargeUsd"] != float64(3) || page.Events[0].Event["ownerUid"] != "u1" {
				t.Error("provider cost not recorded")
			}
			snap, err := h.deps.UsageStore.ReadWindowUsage(t.Context(), "gw1", strPtr("u1"), h.now())
			if err != nil || snap.RequestCount != 1 || snap.ChargeUsd != 3 {
				t.Errorf("window: %+v, err %v", snap, err)
			}
		})
	}
}

func TestBrokerAdmissionAccounting(t *testing.T) {
	now := int64(10000)
	var reads countedState
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":2}}`)
	})
	h, _, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
		reads.InMemoryTokenStore = tokens
		d.Now = func() int64 { return now }
		d.Store = pgstore.NewCachedTokenStore(&reads, 30000, 100, d.Now)
		d.BodyLimitBytes = 1024
		d.PreAuthRateLimit = &PreAuthRateLimitConfig{Capacity: 10, RefillPerSecond: 1, InvalidCapacity: 2, InvalidRefillPerSecond: 0.5}
	})
	defer cleanup()
	send := func(addr, token, body string, code, wantReads int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("x-api-key", token)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code || reads.reads.tokens != wantReads || code == 429 && w.Header().Get("Retry-After") == "" {
			t.Fatalf("status=%d reads=%d want %d/%d", w.Code, reads.reads.tokens, code, wantReads)
		}
	}
	big := strings.Repeat("x", 4096)
	const local = "127.0.0.1:1000"
	const other = "127.0.0.2:1000"
	// Empty tokens fall back to clientIPKey and never hit the token store.
	send(local, "", big, 401, 0)
	send(local, "", big, 401, 0)
	send(local, "", big, 429, 0)
	// Tokenized requests are isolated per token hash on the same RemoteAddr.
	send(local, "fixture-1", messageFixture, 401, 1)
	send(local, "fixture-1", messageFixture, 401, 2)
	send(local, "fixture-1", big, 429, 2)
	send(local, testToken, messageFixture, 200, 3)
	// Exhausting an invalid token does not block a cached valid token or another token on the same IP.
	send(local, "ogk_gw1_bad1", messageFixture, 401, 4)
	send(local, "ogk_gw1_bad1", messageFixture, 401, 5)
	send(local, "ogk_gw1_bad1", messageFixture, 429, 5)
	send(local, testToken, messageFixture, 200, 5)
	// Advancing past refill restores the exhausted token's bucket.
	now += 4000
	send(local, "ogk_gw1_bad1", messageFixture, 401, 6)
	send(other, "ogk_gw1_bad2", messageFixture, 401, 7)
	send(local, testToken, messageFixture, 200, 7)
}

func TestAllowanceModelSelection(t *testing.T) {
	const chat = "/v1/chat/completions"
	for _, tc := range []struct {
		name, path, dial string
		code             int
	}{
		{"budget Gemini", chat, "", 200}, {"budget Claude", "/v1/messages", "", 200},
		{"dial Gemini", chat, gemini, 200}, {"incompatible", "/v1/messages", gemini, 402},
		{"unavailable", "/v1/messages", "unavailable", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelID := "claude-sonnet-5"
			want := haiku
			if tc.path == chat {
				modelID = "gemini-3.5-flash"
				want = gemini
			}
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.code != 200 {
					t.Error("wrong dial forwarded")
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				w.Header().Set("Content-Type", "application/json")
				if tc.path == chat {
					if body["model"] != gemini {
						t.Error("incorrect Gemini selection")
					}
					_, _ = io.WriteString(w, `{"id":"gem","model":"google/gemini-3.1-flash-lite","usage":{"prompt_tokens":5,"completion_tokens":4}}`)
				} else {
					if !strings.HasSuffix(r.URL.Path, haiku+":rawPredict") {
						t.Error("incorrect Claude selection")
					}
					_, _ = io.WriteString(w, `{"id":"claude","model":"claude-haiku-4-5","usage":{"input_tokens":5,"output_tokens":4}}`)
				}
			})
			h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, l *pgstore.InMemoryUsageLedger, d *AppDeps) {
				d.Vertex = vertexFixture()
				tokens.PutToken(testToken, model.ModelBrokerTokenRecord{GatewayID: "gw1", OwnerUID: strPtr("u1"), Provider: model.ProviderVertex, Purpose: model.PurposeModel, SecretName: "agent-model-token"})
				grant := model.OwnerModelBrokerGrant{Rail: SpendWindowRailID, Policy: model.ModelBrokerTokenPolicy{HouseFallback: true}, Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: float64Ptr(0)}}
				if tc.dial != "" {
					grant.Policy.FreeTier = true
					grant.Limits = model.ModelBrokerTokenLimits{}
					d.RequireHouseModelProvider = true
					d.ResolveHouseModel = func(context.Context) (*ResolvedHouseModel, error) {
						if tc.dial == "unavailable" {
							return nil, errors.New("fixture unavailable")
						}
						return &ResolvedHouseModel{Provider: "vertex", UpstreamModelID: tc.dial}, nil
					}
				}
				if _, err := l.PutOwnerGrant(t.Context(), "u1", grant, d.Now()); err != nil {
					t.Fatal(err)
				}
			})
			defer cleanup()
			w := brokerCall(h, tc.path, testToken, `{"model":"`+modelID+`","messages":[]}`)
			if w.Code != tc.code {
				t.Fatalf("%d %.110s", w.Code, w.Body.String())
			}
			if tc.code != 200 {
				return
			}
			events, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 2})
			if err != nil || len(events.Events) != 1 || events.Events[0].Event["degraded"] != true || events.Events[0].Event["model"] != want {
				t.Error("missing degraded usage")
			}
		})
	}
}

// Stop reading at the first complete output delta. The provider hasn't sent
// final usage yet, so the broker must account for the partial turn itself.
type disconnectedWriter struct{ *httptest.ResponseRecorder }

func (w disconnectedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestInterruptedTurnMetering(t *testing.T) {
	for _, tc := range []struct {
		provider           model.ModelBrokerProvider
		path, model, chunk string
		output             float64
	}{
		{"anthropic", "/v1/messages", "claude-sonnet-4-6", `data: {"type":"message_start","message":{"id":"partial","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"output_tokens":1}}}

data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"` + strings.Repeat("A", 4000) + `"}}`, 1000},
		{"openai", chatCompletionsPath, "gpt-5.4-mini", `data: {"id":"partial","model":"gpt-5.4-mini","choices":[{"delta":{"content":"` + strings.Repeat("B", 2000) + `"}}]}`, 500},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			h, l, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
				tokens.PutToken(testToken, model.ModelBrokerTokenRecord{Provider: tc.provider, GatewayID: "gw1", OwnerUID: strPtr("u1"), Purpose: model.PurposeModel, SecretName: "agent-model-token"})
				d.HTTPClient = &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.chunk + "\n\n"))}, nil
				})}
			})
			defer cleanup()
			req := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"model":"`+tc.model+`","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("C", 4000)+`"}]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", testToken)
			h.ServeHTTP(disconnectedWriter{httptest.NewRecorder()}, req)
			events, err := l.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 2})
			if err != nil || len(events.Events) != 1 {
				t.Fatalf("metering: %d %v", len(events.Events), err)
			}
			e := events.Events[0].Event
			usage := e["usage"].(map[string]any)
			if e["upstreamId"] != "partial" || e["costUsd"].(float64) <= 0 || usage["inputTokens"].(float64) < 1000 || usage["outputTokens"].(float64) < tc.output {
				t.Errorf("partial turn: %v cost=%v", usage, e["costUsd"])
			}
		})
	}
}
