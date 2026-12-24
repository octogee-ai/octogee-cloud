package broker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	}{
		{"window", SpendWindowRailID, 5, 4000, 10000, 100},
		{"funded", FundedBudgetRailID, 4, 2000, 100000, 10},
		{"single large output", SpendWindowRailID, 2, 64000, 1000, 100},
		{"prepaid", PrepaidBalanceRailID, 4, 4000, 10000, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstream atomic.Int32
			release := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
