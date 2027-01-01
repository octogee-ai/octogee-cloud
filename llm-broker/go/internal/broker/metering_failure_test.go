package broker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

type failingUsageStore struct {
	UsageStore
	mu           sync.Mutex
	remaining    int
	attempts     int
	attemptedAt  []time.Time
	fundedPurged bool
}

func (s *failingUsageStore) RecordUsage(ctx context.Context, input ModelBrokerUsageRecordInput) error {
	s.mu.Lock()
	s.attempts++
	s.attemptedAt = append(s.attemptedAt, time.Now())
	fail := s.remaining != 0
	if s.remaining > 0 {
		s.remaining--
	}
	purged := s.fundedPurged
	s.mu.Unlock()
	if fail {
		return errors.New("fixture ledger unavailable")
	}
	if purged && input.FundedBudget != nil {
		return pgstore.ErrFundedLedgerMismatch
	}
	return s.UsageStore.RecordUsage(ctx, input)
}

func (s *failingUsageStore) ReadFundedBudgetLedger(ctx context.Context, ref model.FundedBudget) (*model.FundedBudgetLedger, error) {
	s.mu.Lock()
	purged := s.fundedPurged
	s.mu.Unlock()
	if purged {
		return nil, nil
	}
	return s.UsageStore.ReadFundedBudgetLedger(ctx, ref)
}

func (s *failingUsageStore) purgeFundedLedger(purged bool) {
	s.mu.Lock()
	s.fundedPurged = purged
	s.mu.Unlock()
}

func (s *failingUsageStore) fail(n int) {
	s.mu.Lock()
	s.remaining = n
	s.attempts = 0
	s.mu.Unlock()
}

type meteringFailureEnv struct {
	h        *BrokerHandler
	ledger   *pgstore.InMemoryUsageLedger
	store    *failingUsageStore
	calls    atomic.Int32
	mu       sync.Mutex
	failures []error
	cleanup  func()
}

func (e *meteringFailureEnv) meteringErrors() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]error(nil), e.failures...)
}

func (e *meteringFailureEnv) events(t *testing.T) []model.ModelBrokerUsageEventCursorItem {
	t.Helper()
	page, err := e.ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

func newMeteringFailureEnv(t *testing.T, provider model.ModelBrokerProvider, grant model.OwnerModelBrokerGrant, reply func(n int32) string) *meteringFailureEnv {
	t.Helper()
	env := &meteringFailureEnv{}
	env.h, env.ledger, _, env.cleanup = testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, l *pgstore.InMemoryUsageLedger, d *AppDeps) {
		d.HTTPClient = &http.Client{Transport: fixtureTransport(func(*http.Request) (*http.Response, error) {
			body := reply(env.calls.Add(1))
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		tokens.PutToken(testToken, model.ModelBrokerTokenRecord{GatewayID: "gw1", OwnerUID: strPtr("u1"), Provider: provider, Purpose: model.PurposeModel, SecretName: "agent-model-token"})
		env.store = &failingUsageStore{UsageStore: d.UsageStore}
		d.UsageStore = env.store
		d.OnMeteringError = func(err error) {
			env.mu.Lock()
			env.failures = append(env.failures, err)
			env.mu.Unlock()
		}
		if grant.Rail != "" {
			if _, err := l.PutOwnerGrant(t.Context(), "u1", grant, d.Now()); err != nil {
				t.Fatal(err)
			}
		}
	})
	return env
}

var spendWindowGrant = model.OwnerModelBrokerGrant{Rail: SpendWindowRailID, Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(100.0)}}

func anthropicReply(n int32) string {
	return `{"id":"msg-` + string(rune('a'+n)) + `","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"output_tokens":100}}`
}

func TestUsageWriteRetriesTransientFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newMeteringFailureEnv(t, model.ProviderAnthropic, spendWindowGrant, anthropicReply)
		defer env.cleanup()
		env.store.fail(2)
		if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
		if env.store.attempts != 3 || len(env.events(t)) != 1 {
			t.Fatalf("attempts %d, events %d", env.store.attempts, len(env.events(t)))
		}
		at := env.store.attemptedAt
		if first, second := at[1].Sub(at[0]), at[2].Sub(at[1]); first != 100*time.Millisecond || second != 500*time.Millisecond {
			t.Fatalf("retried after %s and %s", first, second)
		}
		if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 || len(env.events(t)) != 2 {
			t.Fatalf("follow-up status %d, events %d", w.Code, len(env.events(t)))
		}
	})
}

func TestUnrecordedUsageHoldsOwnerUntilWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newMeteringFailureEnv(t, model.ProviderAnthropic, spendWindowGrant, anthropicReply)
		defer env.cleanup()
		env.store.fail(-1)
		if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
		if env.store.attempts != 3 || len(env.events(t)) != 0 {
			t.Fatalf("attempts %d, events %d", env.store.attempts, len(env.events(t)))
		}
		var unrecorded *UsageNotRecordedError
		errs := env.meteringErrors()
		if len(errs) == 0 || !errors.As(errs[len(errs)-1], &unrecorded) || unrecorded.Input.RequestID == "" || unrecorded.Input.Usage.InputTokens != 1000 {
			t.Fatalf("metering errors %v", errs)
		}
		w := brokerCall(env.h, "/v1/messages", testToken, messageFixture)
		if w.Code != 503 || !strings.Contains(w.Body.String(), "model broker metering unavailable") || env.calls.Load() != 1 {
			t.Fatalf("held owner: status %d, upstream calls %d", w.Code, env.calls.Load())
		}
		env.store.fail(0)
		if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 || env.calls.Load() != 2 {
			t.Fatalf("after recovery: status %d, upstream calls %d", w.Code, env.calls.Load())
		}
		events := env.events(t)
		if len(events) != 2 || events[0].Event["requestId"] != unrecorded.Input.RequestID {
			t.Fatalf("events %v", events)
		}
	})
}

func TestUsageWriteFailureLeavesUngatedOwnerAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newMeteringFailureEnv(t, model.ProviderAnthropic, model.OwnerModelBrokerGrant{}, anthropicReply)
		defer env.cleanup()
		env.store.fail(-1)
		for range 2 {
			if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 {
				t.Fatalf("status %d", w.Code)
			}
		}
		if env.calls.Load() != 2 || len(env.meteringErrors()) == 0 {
			t.Fatalf("upstream calls %d, errors %v", env.calls.Load(), env.meteringErrors())
		}
	})
}

func TestUnpricedUsageHoldsOwner(t *testing.T) {
	env := newMeteringFailureEnv(t, model.ProviderMeta, spendWindowGrant, func(int32) string {
		return `{"id":"resp-1","model":"muse-ember-9","usage":{"input_tokens":50,"output_tokens":20}}`
	})
	defer env.cleanup()
	body := `{"model":"muse-ember-1.0","input":"fixture-prompt"}`
	if w := brokerCall(env.h, "/v1/responses", testToken, body); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	var unrecorded *UsageNotRecordedError
	errs := env.meteringErrors()
	if len(env.events(t)) != 0 || len(errs) == 0 || !errors.As(errs[len(errs)-1], &unrecorded) || unrecorded.Input.Model != "muse-ember-9" {
		t.Fatalf("events %d, errors %v", len(env.events(t)), errs)
	}
	if w := brokerCall(env.h, "/v1/responses", testToken, body); w.Code != 503 || env.calls.Load() != 1 {
		t.Fatalf("held owner: status %d, upstream calls %d", w.Code, env.calls.Load())
	}
}

func TestFundedBudgetMismatchRecordsUsageAtCost(t *testing.T) {
	binding := map[string]any{"grantId": "fixture"}
	grant := model.OwnerModelBrokerGrant{Rail: FundedBudgetRailID, FundedBudget: &model.FundedBudget{OwnerUID: "u1", LedgerKey: "funded", LedgerBinding: binding, LedgerRetentionMs: 600000, CapUsd: 10, HardCapUsd: 10, ExpiresAtMs: 1700000000000 + 600000}}
	var env *meteringFailureEnv
	env = newMeteringFailureEnv(t, model.ProviderAnthropic, grant, func(n int32) string {
		if n == 1 {
			env.store.purgeFundedLedger(true)
		}
		return anthropicReply(n)
	})
	defer env.cleanup()
	if _, err := env.ledger.UpsertFundedBudget(t.Context(), model.UpsertFundedBudgetInput{OwnerUID: "u1", LedgerKey: "funded", Binding: binding, ExpiresAtMs: env.h.now() + 600000, NowMs: env.h.now()}); err != nil {
		t.Fatal(err)
	}
	if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	events := env.events(t)
	if len(events) != 1 || events[0].Event["fundedBudgetKey"] != nil || events[0].Event["costUsd"].(float64) <= 0 {
		t.Fatalf("events %v", events)
	}
	errs := env.meteringErrors()
	if len(errs) != 1 || !errors.Is(errs[0], pgstore.ErrFundedLedgerMismatch) {
		t.Fatalf("metering errors %v", errs)
	}
	if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 503 || env.calls.Load() != 1 {
		t.Fatalf("missing ledger: status %d, upstream calls %d", w.Code, env.calls.Load())
	}
	env.store.purgeFundedLedger(false)
	if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 || len(env.events(t)) != 2 {
		t.Fatalf("restored ledger: status %d, events %d", w.Code, len(env.events(t)))
	}
}

type interruptedBody struct {
	data    string
	reached chan struct{}
	ctx     context.Context
	err     error
}

func (b *interruptedBody) Read(p []byte) (int, error) {
	if b.data != "" {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	if b.reached != nil {
		close(b.reached)
		b.reached = nil
	}
	if b.err != nil {
		return 0, b.err
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *interruptedBody) Close() error { return nil }

func TestInterruptedBufferedResponseRecordsEstimate(t *testing.T) {
	partial := `{"id":"msg-partial","model":"claude-sonnet-4-6","content":[{"type":"text","text":"` + strings.Repeat("B", 2000)
	request := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"` + strings.Repeat("C", 4000) + `"}]}`
	for _, tc := range []struct {
		name             string
		contentType      string
		data             string
		cancelBeforeBody bool
		upstreamErr      error
		status           int
		minOutput        float64
	}{
		{"client leaves while the body is read", "application/json", partial, false, nil, 0, 500},
		{"client leaves before the body is read", "application/json", "", true, nil, 0, 0},
		{"upstream body fails", "application/json", partial, false, io.ErrUnexpectedEOF, 502, 500},
		{"client leaves before the stream is read", "text/event-stream", "", true, nil, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reached := make(chan struct{})
			h, ledger, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
				d.HTTPClient = &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
					if tc.cancelBeforeBody {
						cancel()
					}
					body := &interruptedBody{data: tc.data, reached: reached, ctx: r.Context(), err: tc.upstreamErr}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.contentType}}, Body: body}, nil
				})}
			})
			defer cleanup()
			if !tc.cancelBeforeBody && tc.upstreamErr == nil {
				go func() {
					<-reached
					cancel()
				}()
			}
			req := httptest.NewRequestWithContext(clientCtx, "POST", "/v1/messages", strings.NewReader(request))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", testToken)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if tc.status != 0 && w.Code != tc.status {
				t.Fatalf("status %d", w.Code)
			}
			page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 2})
			if err != nil || len(page.Events) != 1 {
				t.Fatalf("events %d, err %v", len(page.Events), err)
			}
			e := page.Events[0].Event
			usage := e["usage"].(map[string]any)
			if usage["inputTokens"].(float64) < 1000 || usage["outputTokens"].(float64) < tc.minOutput || e["costUsd"].(float64) <= 0 {
				t.Errorf("estimate %v cost %v", usage, e["costUsd"])
			}
		})
	}
}

func TestHeldFundedUsageRecordsAtCostOnceLedgerIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		binding := map[string]any{"grantId": "fixture"}
		grant := model.OwnerModelBrokerGrant{Rail: FundedBudgetRailID, FundedBudget: &model.FundedBudget{OwnerUID: "u1", LedgerKey: "funded", LedgerBinding: binding, LedgerRetentionMs: 600000, CapUsd: 10, HardCapUsd: 10, ExpiresAtMs: 1700000000000 + 600000}}
		env := newMeteringFailureEnv(t, model.ProviderAnthropic, grant, anthropicReply)
		defer env.cleanup()
		if _, err := env.ledger.UpsertFundedBudget(t.Context(), model.UpsertFundedBudgetInput{OwnerUID: "u1", LedgerKey: "funded", Binding: binding, ExpiresAtMs: env.h.now() + 600000, NowMs: env.h.now()}); err != nil {
			t.Fatal(err)
		}
		env.store.fail(-1)
		if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 || len(env.events(t)) != 0 {
			t.Fatalf("status %d, events %d", w.Code, len(env.events(t)))
		}
		env.store.fail(0)
		env.store.purgeFundedLedger(true)
		if _, err := env.ledger.PutOwnerGrant(t.Context(), "u1", spendWindowGrant, env.h.now()); err != nil {
			t.Fatal(err)
		}
		env.h.deps.GrantResolver.InvalidateOwner("u1")
		if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 || env.calls.Load() != 2 {
			t.Fatalf("status %d, upstream calls %d", w.Code, env.calls.Load())
		}
		events := env.events(t)
		if len(events) != 2 || events[0].Event["fundedBudgetKey"] != nil || events[0].Event["costUsd"].(float64) <= 0 {
			t.Fatalf("events %v", events)
		}
		errs := env.meteringErrors()
		if !errors.Is(errs[len(errs)-1], pgstore.ErrFundedLedgerMismatch) {
			t.Fatalf("metering errors %v", errs)
		}
	})
}

type cancelAwareTokenStore struct {
	pgstore.TokenStore
	mu  sync.Mutex
	err error
}

func (s *cancelAwareTokenStore) LookupToken(ctx context.Context, rawToken string, nowMs int64) (model.ModelBrokerTokenLookup, error) {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return model.ModelBrokerTokenLookup{}, err
	}
	return s.TokenStore.LookupToken(ctx, rawToken, nowMs)
}

func TestClientCanceledRequestDoesNotReportMeteringError(t *testing.T) {
	t.Run("client disconnect during token lookup logs without metering error", func(t *testing.T) {
		var logs []string
		var meteringErrs []error
		var store *cancelAwareTokenStore
		h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
			store = &cancelAwareTokenStore{TokenStore: d.Store, err: context.Canceled}
			d.Store = store
			d.OnMeteringError = func(err error) { meteringErrs = append(meteringErrs, err) }
			d.Log = func(msg string, _ map[string]any) { logs = append(logs, msg) }
		})
		defer cleanup()

		clientCtx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequestWithContext(clientCtx, "POST", "/v1/messages", strings.NewReader(messageFixture))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", testToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		if len(meteringErrs) != 0 {
			t.Fatalf("expected no metering error on client-canceled context, got %v", meteringErrs)
		}
		if len(logs) == 0 {
			t.Fatalf("expected informational log for client cancellation")
		}
	})

	t.Run("unexpected context.Canceled while client is connected still reports metering error", func(t *testing.T) {
		var meteringErrs []error
		h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, d *AppDeps) {
			d.Store = &cancelAwareTokenStore{TokenStore: d.Store, err: context.Canceled}
			d.OnMeteringError = func(err error) { meteringErrs = append(meteringErrs, err) }
		})
		defer cleanup()

		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(messageFixture))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", testToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)

		if len(meteringErrs) != 1 || !errors.Is(meteringErrs[0], context.Canceled) {
			t.Fatalf("expected metering error when client context is still active, got %v", meteringErrs)
		}
	})

	t.Run("held billing record flush still reports context.Canceled as metering error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newMeteringFailureEnv(t, model.ProviderAnthropic, spendWindowGrant, anthropicReply)
			defer env.cleanup()
			// First call fails usage write and places the record in meteringHolds.
			env.store.fail(-1)
			if w := brokerCall(env.h, "/v1/messages", testToken, messageFixture); w.Code != 200 {
				t.Fatalf("status %d", w.Code)
			}
			before := len(env.meteringErrors())

			// Make RecordUsage return context.Canceled on a client-canceled follow-up request.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var canceledErrs []error
			env.h.deps.UsageStore = &cancelAwareUsageStore{UsageStore: env.store.UsageStore, err: context.Canceled}
			env.h.deps.OnMeteringError = func(err error) { canceledErrs = append(canceledErrs, err) }

			req := httptest.NewRequestWithContext(ctx, "POST", "/v1/messages", strings.NewReader(messageFixture))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", testToken)
			w := httptest.NewRecorder()
			env.h.ServeHTTP(w, req)

			if w.Code != 503 || len(canceledErrs) == 0 || !errors.Is(canceledErrs[len(canceledErrs)-1], context.Canceled) {
				t.Fatalf("expected held billing flush error to report metering error (before=%d): status=%d errs=%v", before, w.Code, canceledErrs)
			}
		})
	})
}

type cancelAwareUsageStore struct {
	UsageStore
	err error
}

func (s *cancelAwareUsageStore) RecordUsage(context.Context, ModelBrokerUsageRecordInput) error {
	return s.err
}
