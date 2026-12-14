package broker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
					grant.Limits = model.ModelBrokerTokenLimits{SpendWindowUsd: new(0.4)}
				}
			case PrepaidBalanceRailID:
				grant.PriceMultiplier = new(1.25)
				if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{OwnerUID: "u1", DeltaUsd: 0.7, IdempotencyKey: "initial", NowMs: now}); err != nil {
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
				if err != nil || balance <= 0 || balance >= 0.7 {
					t.Fatalf("unexpected remaining balance %v: %v", balance, err)
				}
			}
		})
	}
}
