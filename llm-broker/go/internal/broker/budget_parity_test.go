package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

// Hold the winning call open while every other request completes admission.
// No sleeps, estimated time windows or live provider calls are needed.
func TestConcurrentSpendAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, rail                                     string
		parallel, maxTokens, inputTokens, outputTokens int
		interruption                                   model.FundedBudgetInterruption
	}{
		{"window", SpendWindowRailID, 5, 4000, 10000, 100, ""},
		{"funded", FundedBudgetRailID, 4, 2000, 100000, 10, model.InterruptionExhausted},
		{"funded awaiting an increase", FundedBudgetRailID, 6, 2000, 100000, 10, model.InterruptionAwaitingIncrease},
		{"single large output", SpendWindowRailID, 2, 64000, 1000, 100, ""},
		{"prepaid", PrepaidBalanceRailID, 4, 4000, 10000, 10, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstream, interrupted atomic.Int32
			release := make(chan struct{})
			tokenFile := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(tokenFile, []byte("webhook-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/interrupted" {
					body, _ := io.ReadAll(r.Body)
					if got, want := string(body), fmt.Sprintf(`{"reason":%q,"uid":"u1"}`, tc.interruption); got != want || r.Header.Get(k8sSATokenHeader) != "webhook-token" {
						t.Errorf("interruption webhook got %s with token %q, want %s", got, r.Header.Get(k8sSATokenHeader), want)
					}
					interrupted.Add(1)
					return
				}
				n := upstream.Add(1)
				if n == 1 {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"m%d","model":"claude-opus-4-6","usage":{"input_tokens":%d,"output_tokens":%d}}`, n, tc.inputTokens, tc.outputTokens)
			})
			h, ledger, _, cleanup := testBrokerEnv(t, handler, func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
				deps.RequireOwnerGrants = true
				deps.OnMeteringError = func(err error) { t.Errorf("metering: %v", err) }
				deps.OnBudgetInterruption = BudgetInterruptionWebhookHandler(func(string) string { return "http://webhook.pipe/interrupted" }, deps.HTTPClient, tokenFile)
			})
			defer cleanup()
			unblock := func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}
			defer unblock()

			ctx, now := t.Context(), h.now()
			grant := model.OwnerModelBrokerGrant{Rail: tc.rail}
			prompt := strings.Repeat("x", 400000)
			switch tc.rail {
			case SpendWindowRailID:
				grant.Limits.SpendWindowUsd = new(1.0)
				grant.Limits.SpendWeekUsd = new(5.0)
				if tc.maxTokens == 64000 {
					prompt = "short"
					grant.Limits = model.ModelBrokerTokenLimits{SpendWindowUsd: new(2.0)}
				}
			case PrepaidBalanceRailID:
				grant.PriceMultiplier = new(1.25)
				if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{OwnerUID: "u1", DeltaUsd: 0.8, IdempotencyKey: "initial", NowMs: now}); err != nil {
					t.Fatal(err)
				}
			case FundedBudgetRailID:
				binding := map[string]any{"grantId": "fixture"}
				expires := now + 600000
				grant.FundedBudget = &model.FundedBudget{OwnerUID: "u1", LedgerKey: "funded", LedgerBinding: binding, LedgerRetentionMs: 600000, CapUsd: 1, HardCapUsd: 1, ExpiresAtMs: expires}
				if tc.interruption == model.InterruptionAwaitingIncrease {
					grant.FundedBudget.HardCapUsd = 2
					grant.FundedBudget.NextCapIncreaseAtMs = new(now + 60000)
				}
				if _, err := ledger.UpsertFundedBudget(ctx, model.UpsertFundedBudgetInput{OwnerUID: "u1", LedgerKey: "funded", Binding: binding, ExpiresAtMs: expires, NowMs: now}); err != nil {
					t.Fatal(err)
				}
				_, err := ledger.Record(ctx, model.ModelBrokerUsageLedgerEntry{
					EventID: "initial", OwnerKey: "u1", CreatedAt: now, ExpiresAt: expires, ChargeUsd: 0.2, CostUsd: 0.2, Event: map[string]any{},
					FundedBudget: &model.ModelBrokerUsageLedgerFundedBudgetCharge{OwnerUID: "u1", LedgerKey: "funded", Binding: binding, ExpiresAtMs: expires},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ledger.PutOwnerGrant(ctx, "u1", grant, now); err != nil {
				t.Fatal(err)
			}

			body := fmt.Sprintf(`{"model":"claude-opus-4-6","max_tokens":%d,"messages":[{"role":"user","content":%q}]}`, tc.maxTokens, prompt)
			call := func() int {
				r := httptest.NewRequestWithContext(ctx, "POST", "/v1/messages", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer ogk_gw1_tok")
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			done := make(chan int, tc.parallel)
			for range tc.parallel {
				go func() { done <- call() }()
			}
			deadline := time.NewTimer(15 * time.Second)
			defer deadline.Stop()
			for i := range tc.parallel {
				want := 402
				if i == tc.parallel-1 {
					unblock()
					want = 200
				}
				select {
				case got := <-done:
					if got != want {
						t.Errorf("response %d: got %d, want %d", i, got, want)
					}
				case <-deadline.C:
					t.Fatal("broker did not complete simultaneous admissions")
				}
			}
			if upstream.Load() != 1 {
				t.Fatal("more than one request reached the provider")
			}
			if tc.interruption != "" && int(interrupted.Load()) != tc.parallel-1 {
				t.Fatalf("%d refusals were reported, want %d", interrupted.Load(), tc.parallel-1)
			}
			owner := "u1"
			if h.reservations.ReservedSpendUsd(model.WindowOwnerKey("gw1", &owner)) != 0 || h.reservations.ReservedBalanceUsd(PlatformBalanceLedger(owner)) != 0 || h.reservations.ReservedFundedBudgetUsd("funded") != 0 {
				t.Fatal("completed request still holds budget")
			}
			if tc.rail == SpendWindowRailID && call() != 200 {
				t.Fatal("follow-up turn failed after release")
			}
			if tc.rail == PrepaidBalanceRailID {
				balance, err := ledger.ReadBalance(ctx, "u1")
				if err != nil || balance <= 0 || balance >= 0.8 {
					t.Fatalf("unexpected remaining balance %v: %v", balance, err)
				}
			}
		})
	}
}

func TestFirstRequestReservationBlocksOverBudgetAndHonorsPriceMultiplier(t *testing.T) {
	upstreamCalled := false
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m1","model":"claude-opus-4-6","usage":{"input_tokens":10,"output_tokens":10}}`))
	})
	h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		deps.RequireOwnerGrants = true
	})
	defer cleanup()

	ctx, now := t.Context(), h.now()
	// 100k input tokens (0.50) + 4k max_tokens (0.10) on claude-opus-4-6 = 0.60 base, 0.75 with 1.25x multiplier.
	prompt := strings.Repeat("x", 400000)
	body := fmt.Sprintf(`{"model":"claude-opus-4-6","max_tokens":4000,"messages":[{"role":"user","content":%q}]}`, prompt)
	call := func() int {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer ogk_gw1_tok")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	// 1. SpendWindow (0.40) < projected (0.60) on very first request (held == 0) must deny with 402.
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:   SpendWindowRailID,
		Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(0.4)},
	}, now); err != nil {
		t.Fatal(err)
	}
	h.deps.GrantResolver.InvalidateOwner("u1")
	if got := call(); got != http.StatusPaymentRequired {
		t.Fatalf("first request exceeding spendWindowUsd: got %d, want 402", got)
	}

	// 2. SpendWeek (0.40) < projected (0.60) on very first request (held == 0) must deny with 402.
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:   SpendWindowRailID,
		Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(5.0), SpendWeekUsd: new(0.4)},
	}, now); err != nil {
		t.Fatal(err)
	}
	h.deps.GrantResolver.InvalidateOwner("u1")
	if got := call(); got != http.StatusPaymentRequired {
		t.Fatalf("first request exceeding spendWeekUsd: got %d, want 402", got)
	}

	// 3. FundedBudget (0.40 cap) < projected (0.60) on very first request (held == 0) must deny with 402.
	binding := map[string]any{"grantId": "g-first"}
	if _, err := ledger.UpsertFundedBudget(ctx, model.UpsertFundedBudgetInput{
		OwnerUID: "u1", LedgerKey: "fb-first", Binding: binding, ExpiresAtMs: now + 600000, NowMs: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail: FundedBudgetRailID,
		FundedBudget: &model.FundedBudget{
			OwnerUID: "u1", LedgerKey: "fb-first", LedgerBinding: binding,
			LedgerRetentionMs: 600000, CapUsd: 0.4, HardCapUsd: 0.4, ExpiresAtMs: now + 600000,
		},
	}, now); err != nil {
		t.Fatal(err)
	}
	h.deps.GrantResolver.InvalidateOwner("u1")
	if got := call(); got != http.StatusPaymentRequired {
		t.Fatalf("first request exceeding fundedBudget capUsd: got %d, want 402", got)
	}

	// 4. PrepaidBalance (0.70) > 1.0x base (0.60) BUT < 1.25x total (0.75) must deny with 402!
	if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID: "u1", DeltaUsd: 0.70, IdempotencyKey: "bal-070", NowMs: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:            PrepaidBalanceRailID,
		PriceMultiplier: new(1.25),
	}, now); err != nil {
		t.Fatal(err)
	}
	h.deps.GrantResolver.InvalidateOwner("u1")
	if got := call(); got != http.StatusPaymentRequired {
		t.Fatalf("first request exceeding prepaid balance after 1.25x multiplier: got %d, want 402", got)
	}
	if upstreamCalled {
		t.Fatal("over-budget first request must not reach upstream")
	}
}

func TestOmittedMaxTokensCappedToAffordableBudgetAndMultiCompletionRejected(t *testing.T) {
	var mu sync.Mutex
	var forwardedMaxTokens []float64
	release := make(chan struct{})

	const streams = 30
	settled := make(chan struct{}, streams)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mt, hasMT := payload["max_tokens"].(float64)
		mu.Lock()
		if hasMT {
			forwardedMaxTokens = append(forwardedMaxTokens, mt)
		} else {
			forwardedMaxTokens = append(forwardedMaxTokens, -1)
		}
		mu.Unlock()
		settled <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chat-cap","model":"gpt-5.4-mini","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	})

	h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		owner := "u1"
		deps.RequireOwnerGrants = true
		deps.UpstreamHeaderTimeoutMs = 5000
		tokens.PutToken("ogk_gw1_oai", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenAI,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-model-token",
		})
		tokens.PutToken("ogk_gw1_or", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenRouter,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-or-token",
		})
	})
	defer cleanup()

	ctx, now := t.Context(), h.now()
	if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID: "u1", DeltaUsd: 0.05, IdempotencyKey: "bal-005", NowMs: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:            PrepaidBalanceRailID,
		PriceMultiplier: new(1.25),
	}, now); err != nil {
		t.Fatal(err)
	}

	// Reject n > 1 on /v1/chat/completions with 400 Bad Request before reaching upstream.
	nReq := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4-mini","n":3,"messages":[{"role":"user","content":"hi"}]}`))
	nReq.Header.Set("Authorization", "Bearer ogk_gw1_oai")
	nReq.Header.Set("Content-Type", "application/json")
	nRec := httptest.NewRecorder()
	h.ServeHTTP(nRec, nReq)
	if nRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for n > 1 on /v1/chat/completions, got %d (%s)", nRec.Code, nRec.Body.String())
	}

	// Launch 30 concurrent streams with omitted max_tokens on a 0.05 balance.
	// gpt-5.4-mini output rate is 4.50/MTok (5.625/MTok at 1.25x), so 0.05 affords < 8,900 tokens total across ALL admitted streams!
	var admitted, denied atomic.Int32
	var wg sync.WaitGroup
	go func() {
		for range streams {
			<-settled
		}
		close(release)
	}()

	for range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			r.Header.Set("Authorization", "Bearer ogk_gw1_oai")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			switch w.Code {
			case http.StatusOK:
				admitted.Add(1)
			case http.StatusPaymentRequired:
				denied.Add(1)
				settled <- struct{}{}
			default:
				t.Errorf("unexpected status %d: %s", w.Code, w.Body.String())
				settled <- struct{}{}
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	caps := append([]float64(nil), forwardedMaxTokens...)
	mu.Unlock()

	if admitted.Load() < 1 || admitted.Load() > 3 || denied.Load() != streams-admitted.Load() {
		t.Fatalf("expected 1..3 admitted streams and rest 402 on 0.05 balance, got admitted=%d denied=%d", admitted.Load(), denied.Load())
	}
	var totalCappedTokens float64
	for _, c := range caps {
		if c <= 0 || c > 8900 {
			t.Fatalf("expected positive affordable max_tokens ceiling injected into upstream payload, got %v (all=%v)", c, caps)
		}
		totalCappedTokens += c
	}
	if totalCappedTokens > 8900 {
		t.Fatalf("sum of injected max_tokens across concurrent streams (%v) exceeds 0.05 balance capacity (~8888 tokens)", totalCappedTokens)
	}
}

func TestOmittedMaxTokensUsesModelOrReservationCeilingAndSkipsDegradedFallback(t *testing.T) {
	var (
		mu            sync.Mutex
		lastModel     string
		lastMaxTokens *float64
		inFlightHold  float64
		checkHoldFn   func() float64
	)

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		lastModel, _ = payload["model"].(string)
		if mt, ok := payload["max_tokens"].(float64); ok {
			v := mt
			lastMaxTokens = &v
		} else {
			lastMaxTokens = nil
		}
		if checkHoldFn != nil {
			inFlightHold = checkHoldFn()
		}
		respModel := lastModel
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chat-ok","model":%q,"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`, respModel)
	})

	h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		owner := "u1"
		deps.RequireOwnerGrants = true
		deps.ProviderHouseModels = map[model.ModelBrokerProvider]string{
			model.ProviderOpenAI: "gpt-6-luna",
		}
		tokens.PutToken("ogk_gw1_oai", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenAI,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-model-token",
		})
		tokens.PutToken("ogk_gw1_or", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenRouter,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-or-token",
		})
	})
	defer cleanup()

	checkHoldFn = func() float64 {
		return h.reservations.ReservedBalanceUsd(PlatformBalanceLedger("u1"))
	}

	ctx, now := t.Context(), h.now()

	// 1. Well-funded owner omitting max_tokens must NOT be reduced to 4096; it should receive the 65536 reservation ceiling
	// (or model MaxOutputTokens when lower) and reserve that exact bounded amount while in flight.
	if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID: "u1", DeltaUsd: 25.0, IdempotencyKey: "ample-bal", NowMs: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:            PrepaidBalanceRailID,
		PriceMultiplier: new(1.25),
	}, now); err != nil {
		t.Fatal(err)
	}

	reqAmple := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"write a thorough analysis"}]}`))
	reqAmple.Header.Set("Authorization", "Bearer ogk_gw1_oai")
	reqAmple.Header.Set("Content-Type", "application/json")
	recAmple := httptest.NewRecorder()
	h.ServeHTTP(recAmple, reqAmple)
	if recAmple.Code != http.StatusOK {
		t.Fatalf("well-funded request failed: status=%d body=%s", recAmple.Code, recAmple.Body.String())
	}
	mu.Lock()
	gotAmpleMax := lastMaxTokens
	gotAmpleHold := inFlightHold
	mu.Unlock()
	if gotAmpleMax == nil || *gotAmpleMax != 65536 {
		var v any
		if gotAmpleMax != nil {
			v = *gotAmpleMax
		}
		t.Fatalf("expected well-funded omitted max_tokens to use 65536 ceiling (not 4096), got %v", v)
	}
	// 65536 tokens on gpt-6.3-astra (40/MTok output) * 1.25 multiplier > 3.20 reserved while in flight (whereas 4096 would only reserve ~0.20).
	if gotAmpleHold < 3.2 {
		t.Fatalf("expected in-flight reservation to match 65536 bounded ceiling (>3.20), got %v", gotAmpleHold)
	}

	// 1b. Well-funded owner calling a model whose catalog MaxOutputTokens (32768) is below 65536 is bounded at 32768.
	reqOR := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"aion-labs/aion-3.5","messages":[{"role":"user","content":"long answer"}]}`))
	reqOR.Header.Set("Authorization", "Bearer ogk_gw1_or")
	reqOR.Header.Set("Content-Type", "application/json")
	recOR := httptest.NewRecorder()
	h.ServeHTTP(recOR, reqOR)
	if recOR.Code != http.StatusOK {
		t.Fatalf("well-funded OpenRouter request failed: status=%d body=%s", recOR.Code, recOR.Body.String())
	}
	mu.Lock()
	gotORMax := lastMaxTokens
	mu.Unlock()
	if gotORMax == nil || *gotORMax != 32768 {
		var v any
		if gotORMax != nil {
			v = *gotORMax
		}
		t.Fatalf("expected omitted max_tokens on 32768-max model to be bounded at 32768, got %v", v)
	}

	// 2. Exhausted spend window with HouseFallback enabled and house model configured (and omitted max_tokens)
	// must degrade cleanly to gpt-6-luna without injecting a 1-token or truncated affordability cap.
	if err := h.deps.UsageStore.RecordUsage(ctx, ModelBrokerUsageRecordInput{
		EventID:                 "exhaust-win",
		RequestID:               "req-exhaust",
		Provider:                model.ProviderOpenAI,
		GatewayID:               "gw1",
		OwnerUID:                new("u1"),
		Model:                   "gpt-6.3-astra",
		Usage:                   model.AnthropicTokenUsage{InputTokens: 100000, OutputTokens: 25000},
		CacheWriteTTL:           model.CacheWrite5m,
		Method:                  http.MethodPost,
		Path:                    "/v1/chat/completions",
		UpstreamStatus:          http.StatusOK,
		Now:                     now,
		CountsTowardSpendWindow: true,
		PriceMultiplier:         1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:   SpendWindowRailID,
		Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(1.0)},
		Policy: model.ModelBrokerTokenPolicy{HouseFallback: true},
	}, now); err != nil {
		t.Fatal(err)
	}
	h.deps.GrantResolver.InvalidateOwner("u1")

	reqDeg := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"fallback turn"}]}`))
	reqDeg.Header.Set("Authorization", "Bearer ogk_gw1_oai")
	reqDeg.Header.Set("Content-Type", "application/json")
	recDeg := httptest.NewRecorder()
	h.ServeHTTP(recDeg, reqDeg)
	if recDeg.Code != http.StatusOK {
		t.Fatalf("expected exhausted window with HouseFallback to degrade and succeed, got %d (%s)", recDeg.Code, recDeg.Body.String())
	}
	mu.Lock()
	gotDegModel := lastModel
	gotDegMax := lastMaxTokens
	mu.Unlock()
	if gotDegModel != "gpt-6-luna" {
		t.Fatalf("expected degraded request to rewrite model to configured house model gpt-6-luna, got %q", gotDegModel)
	}
	if gotDegMax != nil {
		t.Fatalf("expected degraded house-model request with omitted max_tokens not to inject an affordability cap, got %v", *gotDegMax)
	}

	// 3. House-only degraded request (FreeTier with house SpendWindowUsd) omitting max_tokens also skips affordability capping.
	reqHouseOnly := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"free tier turn"}]}`))
	if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{
		Rail:   SpendWindowRailID,
		Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(2.0)},
		Policy: model.ModelBrokerTokenPolicy{FreeTier: true},
	}, now); err != nil {
		t.Fatal(err)
	}
	h.deps.GrantResolver.InvalidateOwner("u1")
	reqHouseOnly.Header.Set("Authorization", "Bearer ogk_gw1_oai")
	reqHouseOnly.Header.Set("Content-Type", "application/json")
	recHouseOnly := httptest.NewRecorder()
	h.ServeHTTP(recHouseOnly, reqHouseOnly)
	if recHouseOnly.Code != http.StatusOK {
		t.Fatalf("expected FreeTier house-only request to succeed, got %d (%s)", recHouseOnly.Code, recHouseOnly.Body.String())
	}
	mu.Lock()
	gotHouseOnlyMax := lastMaxTokens
	mu.Unlock()
	if gotHouseOnlyMax != nil {
		t.Fatalf("expected degraded FreeTier house-only request not to inject affordability cap, got %v", *gotHouseOnlyMax)
	}
}

func TestExplicitMaxTokensAboveAdmissionFloorLoweredToAffordable(t *testing.T) {
	const gatewayLimit = 524288
	type forwarded struct {
		fields map[string]float64
		hold   float64
	}
	for _, tc := range []struct {
		name     string
		provider model.ModelBrokerProvider
		path     string
		body     string
		fields   []string
		kept     map[string]float64
		balance  float64
		window   float64
		freeTier bool
		status   int
		minimum  float64
		maximum  float64
		holdUsd  float64
	}{
		{
			name: "small allowance keeps the main model", provider: model.ProviderMeta, path: "/v1/responses",
			body:   `{"model":"muse-ember-1.0","max_output_tokens":524288,"input":"hi"}`,
			fields: []string{"max_output_tokens"}, window: 0.246, status: http.StatusOK, minimum: 65536, maximum: gatewayLimit - 1,
		},
		{
			name: "ample allowance keeps the requested limit", provider: model.ProviderMeta, path: "/v1/responses",
			body:   `{"model":"muse-ember-1.0","max_output_tokens":524288,"input":"hi"}`,
			fields: []string{"max_output_tokens"}, window: 5, status: http.StatusOK, minimum: gatewayLimit, maximum: gatewayLimit,
		},
		{
			name: "allowance below the admission floor is refused", provider: model.ProviderMeta, path: "/v1/responses",
			body:   `{"model":"muse-ember-1.0","max_output_tokens":524288,"input":"hi"}`,
			window: 0.01, status: http.StatusPaymentRequired,
		},
		{
			name: "house model within an allowance", provider: model.ProviderOpenAI, path: "/v1/chat/completions",
			body:   `{"model":"gpt-6.3-astra","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_tokens"}, window: 3, freeTier: true, status: http.StatusOK, minimum: 65536, maximum: 65536,
		},
		{
			name: "prepaid max_tokens", provider: model.ProviderOpenAI, path: "/v1/chat/completions",
			body:   `{"model":"gpt-6.3-astra","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_tokens"}, balance: 3.50, status: http.StatusOK, minimum: 65536, maximum: 70000,
		},
		{
			name: "prepaid max_completion_tokens", provider: model.ProviderOpenAI, path: "/v1/chat/completions",
			body:   `{"model":"gpt-6.3-astra","max_completion_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_completion_tokens"}, balance: 3.50, status: http.StatusOK, minimum: 65536, maximum: 70000,
		},
		{
			name: "prepaid small max_tokens beside a large max_output_tokens", provider: model.ProviderOpenAI, path: "/v1/responses",
			body:   `{"model":"gpt-6.3-astra","max_tokens":1,"max_output_tokens":128000,"input":"hi"}`,
			fields: []string{"max_output_tokens"}, kept: map[string]float64{"max_tokens": 1}, balance: 3.50, status: http.StatusOK, minimum: 65536, maximum: 70000,
		},
		{
			name: "prepaid thinking budget within the lowered limit", provider: model.ProviderAnthropic, path: "/v1/messages",
			body:   `{"model":"claude-opus-4-8","max_tokens":128000,"thinking":{"type":"enabled","budget_tokens":32000},"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_tokens"}, balance: 2.50, status: http.StatusOK, minimum: 65536, maximum: 90000,
		},
		{
			name: "prepaid thinking budget above the lowered limit is refused", provider: model.ProviderAnthropic, path: "/v1/messages",
			body:    `{"model":"claude-opus-4-8","max_tokens":128000,"thinking":{"type":"enabled","budget_tokens":100000},"messages":[{"role":"user","content":"hi"}]}`,
			balance: 2.50, status: http.StatusPaymentRequired,
		},
		{
			name: "free output keeps the requested limit", provider: model.ProviderOpenRouter, path: "/v1/chat/completions",
			body:   `{"model":"google/gemma-4-31b-it:free","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_tokens"}, balance: 0.05, status: http.StatusOK, minimum: 128000, maximum: 128000,
		},
		{
			name: "prepaid extreme limit", provider: model.ProviderOpenAI, path: "/v1/chat/completions",
			body:   `{"model":"gpt-6.3-astra","max_tokens":1e308,"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_tokens"}, balance: 3.50, status: http.StatusOK, minimum: 65536, maximum: 70000,
		},
		{
			name: "prepaid limit that is covered", provider: model.ProviderOpenAI, path: "/v1/chat/completions",
			body:   `{"model":"gpt-6.3-astra","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`,
			fields: []string{"max_tokens"}, balance: 10, status: http.StatusOK, minimum: 128000, maximum: 128000, holdUsd: 6.40,
		},
		{
			name: "prepaid balance below the admission floor is refused", provider: model.ProviderOpenAI, path: "/v1/chat/completions",
			body:    `{"model":"gpt-6.3-astra","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`,
			balance: 1, status: http.StatusPaymentRequired,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []forwarded
			var hold func() float64
			var logged map[string]any
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]any
				_ = json.NewDecoder(r.Body).Decode(&payload)
				got := forwarded{fields: map[string]float64{}, hold: hold()}
				for _, field := range []string{"max_tokens", "max_output_tokens", "max_completion_tokens"} {
					if v, ok := payload[field].(float64); ok {
						got.fields[field] = v
					}
				}
				calls = append(calls, got)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"ok","usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20,"input_tokens":10,"output_tokens":10}}`))
			})
			h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
				owner := "u1"
				deps.RequireOwnerGrants = true
				deps.Log = func(event string, fields map[string]any) {
					if event == "llm-broker upstream request" {
						logged = fields
					}
				}
				tokens.PutToken("ogk_gw1_model", model.ModelBrokerTokenRecord{
					GatewayID: "gw1", Provider: tc.provider, Purpose: model.PurposeModel, OwnerUID: &owner, SecretName: "agent-model-token",
				})
			})
			defer cleanup()
			h.upstreamBaseURLs[model.ProviderMeta] = "http://meta.pipe"

			owner, ctx, now := "u1", t.Context(), h.now()
			grant := model.OwnerModelBrokerGrant{Rail: PrepaidBalanceRailID, PriceMultiplier: new(1.25)}
			budget, multiplier := tc.balance, 1.25
			hold = func() float64 { return h.reservations.ReservedBalanceUsd(PlatformBalanceLedger(owner)) }
			if tc.window > 0 {
				grant = model.OwnerModelBrokerGrant{Rail: SpendWindowRailID, Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(tc.window)}, Policy: model.ModelBrokerTokenPolicy{FreeTier: tc.freeTier}}
				budget, multiplier = tc.window, 1
				hold = func() float64 { return h.reservations.ReservedSpendUsd(model.WindowOwnerKey("gw1", &owner)) }
			} else if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{OwnerUID: owner, DeltaUsd: tc.balance, IdempotencyKey: "bal", NowMs: now}); err != nil {
				t.Fatal(err)
			}
			if _, err := ledger.PutOwnerGrant(ctx, owner, grant, now); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer ogk_gw1_model")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if tc.status != http.StatusOK {
				if len(calls) != 0 {
					t.Fatalf("refused request reached upstream: %v", calls)
				}
				return
			}
			if len(calls) != 1 || len(calls[0].fields) != len(tc.fields)+len(tc.kept) {
				t.Fatalf("forwarded = %v, want one request with %v and %v", calls, tc.fields, tc.kept)
			}
			for field, want := range tc.kept {
				if got := calls[0].fields[field]; got != want {
					t.Fatalf("%s = %v, want %v", field, got, want)
				}
			}
			for _, field := range tc.fields {
				limit := calls[0].fields[field]
				if limit < tc.minimum || limit > tc.maximum {
					t.Fatalf("%s = %v, want %v..%v", field, limit, tc.minimum, tc.maximum)
				}
				requested := *readRequestMetadata([]byte(tc.body)).MaxOutputTokens
				if limit < requested {
					got, _ := logged["requestedMaxOutputTokens"].(*float64)
					if got == nil || *got != requested || logged["maxOutputTokens"] != int64(limit) {
						t.Fatalf("log = %v, want the limit lowered from %v to %v", logged, requested, limit)
					}
				} else if _, found := logged["maxOutputTokens"]; found {
					t.Fatalf("log reports an unchanged limit as lowered: %v", logged)
				}
				want := EstimateRequestReservationUsd(EstimateRequestReservationInput{
					Provider: tc.provider, Model: readRequestMetadata([]byte(tc.body)).Model, BodyBytes: len(tc.body), MaxOutputTokens: &limit,
				}) * multiplier
				if got := calls[0].hold; math.Abs(got-want) > 1e-9 || got > budget+1e-9 || got < tc.holdUsd {
					t.Fatalf("held %v while forwarding %s=%v, want %v, at least %v and within budget %v", got, field, limit, want, tc.holdUsd, budget)
				}
			}
		})
	}
}

type balanceAfterAdmission struct {
	UsageStore
	reads int
	usd   float64
	err   error
}

func (s *balanceAfterAdmission) ReadBalance(ctx context.Context, ref model.BalanceLedgerRef) (float64, error) {
	s.reads++
	if s.reads > 1 {
		return s.usd, s.err
	}
	return s.UsageStore.ReadBalance(ctx, ref)
}

func TestExplicitMaxTokensFollowsBalanceChangeAfterAdmission(t *testing.T) {
	for _, tc := range []struct {
		name             string
		usd              float64
		err              error
		status           int
		minimum, maximum float64
	}{
		{name: "unreadable balance is refused", err: errors.New("balance unavailable"), status: http.StatusServiceUnavailable},
		{name: "reduced balance lowers the limit further", usd: 1, status: http.StatusOK, minimum: 19000, maximum: 20000},
		{name: "spent balance is refused", usd: 0, status: http.StatusPaymentRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var limits []float64
			var held float64
			var hold func() float64
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]any
				_ = json.NewDecoder(r.Body).Decode(&payload)
				limit, _ := payload["max_tokens"].(float64)
				limits = append(limits, limit)
				held = hold()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"ok","usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`))
			})
			h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
				owner := "u1"
				deps.RequireOwnerGrants = true
				deps.UsageStore = &balanceAfterAdmission{UsageStore: deps.UsageStore, usd: tc.usd, err: tc.err}
				tokens.PutToken("ogk_gw1_model", model.ModelBrokerTokenRecord{
					GatewayID: "gw1", Provider: model.ProviderOpenAI, Purpose: model.PurposeModel, OwnerUID: &owner, SecretName: "agent-model-token",
				})
			})
			defer cleanup()
			hold = func() float64 { return h.reservations.ReservedBalanceUsd(PlatformBalanceLedger("u1")) }
			ctx, now := t.Context(), h.now()
			if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{OwnerUID: "u1", DeltaUsd: 3.50, IdempotencyKey: "bal", NowMs: now}); err != nil {
				t.Fatal(err)
			}
			if _, err := ledger.PutOwnerGrant(ctx, "u1", model.OwnerModelBrokerGrant{Rail: PrepaidBalanceRailID, PriceMultiplier: new(1.25)}, now); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer ogk_gw1_model")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), tc.status)
			}
			if left := hold(); left != 0 {
				t.Fatalf("%v still held after the request", left)
			}
			if tc.status != http.StatusOK {
				if len(limits) != 0 {
					t.Fatalf("refused request reached upstream: %v", limits)
				}
				return
			}
			if len(limits) != 1 || limits[0] < tc.minimum || limits[0] > tc.maximum {
				t.Fatalf("forwarded limits = %v, want one in %v..%v", limits, tc.minimum, tc.maximum)
			}
			if held < 0.98*tc.usd || held > tc.usd {
				t.Fatalf("held %v for a balance of %v", held, tc.usd)
			}
		})
	}
}

func TestExplicitLimitLowersEveryOutputField(t *testing.T) {
	limit := int64(70000)
	got := rewriteRequestBody([]byte(`{"max_tokens":1,"max_output_tokens":128000,"max_completion_tokens":1e308,"input":"hi"}`), requestBodyRewrite{OutputTokenCeiling: &limit})
	var fields map[string]any
	if err := json.Unmarshal(got, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["max_tokens"] != 1.0 || fields["max_output_tokens"] != 70000.0 || fields["max_completion_tokens"] != 70000.0 || fields["input"] != "hi" {
		t.Fatalf("rewritten body = %s", got)
	}
}
