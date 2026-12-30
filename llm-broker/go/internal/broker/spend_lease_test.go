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
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func newReplicaHandler(
	t *testing.T,
	state *pgstore.InMemoryStateStore,
	tokens *pgstore.InMemoryTokenStore,
	ledger *pgstore.InMemoryUsageLedger,
	leaseStore SpendLeaseStore,
	usageWrap func(UsageStore) UsageStore,
	upstream http.Handler,
	nowFn func() int64,
	onInterrupt FundedBudgetInterruptionHandler,
) (*BrokerHandler, func()) {
	t.Helper()
	upstreamCli, cleanup := newPipeServer(upstream)
	var usage UsageStore = NewLedgerUsageStore(ledger, nowFn)
	if usageWrap != nil {
		usage = usageWrap(usage)
	}
	deps := AppDeps{
		Store:      pgstore.NewCachedTokenStore(tokens, 30_000, 100, nowFn),
		UsageStore: usage,
		ProviderKeys: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic: "plat-ant-key",
		},
		ProviderUpstreamBaseURLs: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic: "http://anthropic.pipe",
		},
		HTTPClient:           upstreamCli,
		Now:                  nowFn,
		Rails:                PlatformRailRegistry(),
		OwnerResolver:        NewOwnerResolver(state, 30_000, 100, nowFn),
		GrantResolver:        NewCachedOwnerGrantResolver(state, ledger, PlatformRailRegistry(), model.ModelBrokerTokenLimits{}, 30_000, 100, nowFn, nil),
		SpendLeaseStore:      leaseStore,
		OnBudgetInterruption: onInterrupt,
	}
	h, err := NewBrokerHandler(deps)
	if err != nil {
		cleanup()
		t.Fatalf("NewBrokerHandler: %v", err)
	}
	return h, cleanup
}

func newSharedReplicaFixture(t *testing.T) (
	*pgstore.InMemoryStateStore,
	*pgstore.InMemoryTokenStore,
	*pgstore.InMemoryUsageLedger,
	*InMemorySpendLeaseStore,
	*atomic.Int64,
) {
	t.Helper()
	var nowMs atomic.Int64
	nowMs.Store(1_700_000_000_000)

	state := pgstore.NewInMemoryStateStore()
	tokens := pgstore.NewInMemoryTokenStore()
	ledger := pgstore.NewInMemoryUsageLedger()
	leaseStore := NewInMemorySpendLeaseStore(nowMs.Load)

	owner := "u1"
	slug := "owner-one"
	gw := "gw1"
	tokens.PutToken(testToken, model.ModelBrokerTokenRecord{
		GatewayID:  gw,
		Provider:   model.ProviderAnthropic,
		Purpose:    model.PurposeModel,
		OwnerUID:   &owner,
		SecretName: "agent-model-token",
	})
	state.Gateways[gw] = &model.GatewayAuthorization{
		GatewayID:    gw,
		GatewayClass: "isolated",
		OwnerUID:     &owner,
		BuilderSlug:  &slug,
	}
	state.Users[owner] = &model.PlatformUserRecord{
		UID:              owner,
		GatewayID:        &gw,
		Slug:             &slug,
		AccountLifecycle: &model.AccountLifecycle{Status: "active"},
	}
	return state, tokens, ledger, leaseStore, &nowMs
}

type admissionDB struct {
	pgx.Tx
	missing       string
	locked        bool
	freshSnapshot bool
	balance       float64
}

type admissionRow func(...any) error

func (row admissionRow) Scan(dest ...any) error { return row(dest...) }

func (db *admissionDB) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	db.locked = false
	db.freshSnapshot = opts.IsoLevel == pgx.ReadCommitted
	return db, nil
}

func (db *admissionDB) Commit(context.Context) error   { return nil }
func (db *admissionDB) Rollback(context.Context) error { return nil }

func (db *admissionDB) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "pg_advisory_xact_lock") {
		db.locked = true
	}
	if db.missing != "" && strings.Contains(sql, db.missing) {
		return pgconn.CommandTag{}, errors.New("missing relation")
	}
	return pgconn.CommandTag{}, nil
}

func (db *admissionDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	return admissionRow(func(dest ...any) error {
		switch v := dest[0].(type) {
		case *bool:
			*v = false
		case *float64:
			if strings.Contains(sql, "model_broker_balances") {
				*v = 0.03
				if db.locked && db.freshSnapshot {
					*v = db.balance
				}
			}
		}
		return nil
	})
}

func TestPrepaidChargeCompletedWhileWaitingForLease(t *testing.T) {
	state, tokens, ledger, _, now := newSharedReplicaFixture(t)
	if _, err := ledger.AdjustBalance(t.Context(), model.AdjustBalanceInput{
		IdempotencyKey: "topup", OwnerUID: "u1", DeltaUsd: 0.03, NowMs: now.Load(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(t.Context(), "u1", model.OwnerModelBrokerGrant{Rail: PrepaidBalanceRailID}, now.Load()); err != nil {
		t.Fatal(err)
	}
	db := &admissionDB{}
	store := pgstore.NewPostgresSpendLeaseStore(db, "platform", now.Load)
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"after-topup","model":"claude-haiku-4-5","usage":{"input_tokens":12,"output_tokens":8}}`)
	})
	h, cleanup := newReplicaHandler(t, state, tokens, ledger, store, nil, upstream, now.Load, nil)
	defer cleanup()
	rec := brokerCall(h, "/v1/messages", testToken, messageFixture)
	if rec.Code != http.StatusPaymentRequired || calls.Load() != 0 {
		t.Fatalf("spent balance returned %d with %d upstream calls", rec.Code, calls.Load())
	}
	db.balance = 0.03
	rec = brokerCall(h, "/v1/messages", testToken, messageFixture)
	if rec.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("replenished balance returned %d with %d upstream calls: %s", rec.Code, calls.Load(), rec.Body)
	}
}

func TestBrokerReadinessRequiresLeaseTables(t *testing.T) {
	state, tokens, ledger, _, now := newSharedReplicaFixture(t)
	db := &admissionDB{}
	store := pgstore.NewPostgresSpendLeaseStore(db, "platform", now.Load)
	h, cleanup := newReplicaHandler(t, state, tokens, ledger, store, nil, http.NotFoundHandler(), now.Load, nil)
	defer cleanup()
	for _, missing := range []string{"model_broker_spend_leases", "model_broker_metering_holds", ""} {
		db.missing = missing
		ready := http.StatusServiceUnavailable
		if missing == "" {
			ready = http.StatusOK
		}
		for path, want := range map[string]int{"/readyz": ready, "/healthz": http.StatusOK} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != want {
				t.Errorf("missing %q: GET %s = %d, want %d", missing, path, rec.Code, want)
			}
		}
	}
}

func TestSharedSpendLeaseStoreEnforcesCombinedCapAcrossReplicas(t *testing.T) {
	t.Run("funded budget enforces combined cap while first replica request is in flight", func(t *testing.T) {
		state, tokens, ledger, leaseStore, nowMs := newSharedReplicaFixture(t)
		now := nowMs.Load()
		owner := "u1"
		binding := map[string]any{"grantId": "g-rep"}
		_, err := ledger.UpsertFundedBudget(t.Context(), model.UpsertFundedBudgetInput{
			LedgerKey:   "fb-rep",
			OwnerUID:    owner,
			Binding:     binding,
			ExpiresAtMs: now + 86_400_000,
			NowMs:       now,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ledger.PutOwnerGrant(t.Context(), owner, model.OwnerModelBrokerGrant{
			Rail: FundedBudgetRailID,
			FundedBudget: &model.FundedBudget{
				LedgerKey:           "fb-rep",
				OwnerUID:            owner,
				CapUsd:              0.03,
				HardCapUsd:          0.10,
				NextCapIncreaseAtMs: int64Ptr(now + 60_000),
				ExpiresAtMs:         now + 86_400_000,
				LedgerBinding:       binding,
			},
		}, now)
		if err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var upstreamCalls atomic.Int32
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if upstreamCalls.Add(1) == 1 {
				close(entered)
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-1","model":"claude-haiku-4-5","usage":{"input_tokens":100,"output_tokens":100}}`)
		})

		var interrupts atomic.Int32
		h1, cleanup1 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup1()
		h2, cleanup2 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, func(string, model.FundedBudgetInterruption) error {
			interrupts.Add(1)
			return nil
		})
		defer cleanup2()

		body := `{"model":"claude-haiku-4-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`
		var wg sync.WaitGroup
		var rec1 *httptest.ResponseRecorder
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec1 = brokerCall(h1, "/v1/messages", testToken, body)
		}()

		<-entered
		// While replica 1 holds ~0.0205 of the 0.0300 cap, replica 2 must deny a second ~0.0205 request.
		rec2 := brokerCall(h2, "/v1/messages", testToken, body)
		if rec2.Code != http.StatusPaymentRequired {
			t.Fatalf("replica 2 status = %d (%s), want 402", rec2.Code, rec2.Body.String())
		}
		if interrupts.Load() != 1 {
			t.Fatalf("expected budget interruption callback on replica 2 denial, got %d", interrupts.Load())
		}

		close(release)
		wg.Wait()
		if rec1.Code != http.StatusOK {
			t.Fatalf("replica 1 status = %d (%s), want 200", rec1.Code, rec1.Body.String())
		}

		// After replica 1 releases its lease and records minimal actual usage, replica 2 admits.
		rec3 := brokerCall(h2, "/v1/messages", testToken, body)
		if rec3.Code != http.StatusOK {
			t.Fatalf("replica 2 after replica 1 release status = %d (%s), want 200", rec3.Code, rec3.Body.String())
		}
	})

	t.Run("spend window enforces combined cap across replicas", func(t *testing.T) {
		state, tokens, ledger, leaseStore, nowMs := newSharedReplicaFixture(t)
		now := nowMs.Load()
		_, err := ledger.PutOwnerGrant(t.Context(), "u1", model.OwnerModelBrokerGrant{
			Rail:   SpendWindowRailID,
			Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: float64Ptr(0.03)},
			Policy: model.ModelBrokerTokenPolicy{HouseFallback: false},
		}, now)
		if err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-sw","model":"claude-haiku-4-5","usage":{"input_tokens":10,"output_tokens":10}}`)
		})

		h1, cleanup1 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup1()
		h2, cleanup2 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup2()

		body := `{"model":"claude-haiku-4-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`
		var wg sync.WaitGroup
		var rec1 *httptest.ResponseRecorder
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec1 = brokerCall(h1, "/v1/messages", testToken, body)
		}()

		<-entered
		rec2 := brokerCall(h2, "/v1/messages", testToken, body)
		if rec2.Code != http.StatusPaymentRequired {
			t.Fatalf("replica 2 spend_window status = %d (%s), want 402", rec2.Code, rec2.Body.String())
		}
		close(release)
		wg.Wait()
		if rec1.Code != http.StatusOK {
			t.Fatalf("replica 1 status = %d, want 200", rec1.Code)
		}
	})

	t.Run("prepaid balance enforces combined cap across replicas", func(t *testing.T) {
		state, tokens, ledger, leaseStore, nowMs := newSharedReplicaFixture(t)
		now := nowMs.Load()
		if _, err := ledger.AdjustBalance(t.Context(), model.AdjustBalanceInput{
			IdempotencyKey: "topup-rep",
			OwnerUID:       "u1",
			DeltaUsd:       0.03,
			NowMs:          now,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.PutOwnerGrant(t.Context(), "u1", model.OwnerModelBrokerGrant{
			Rail:   PrepaidBalanceRailID,
			Policy: model.ModelBrokerTokenPolicy{HouseFallback: false},
		}, now); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-bal","model":"claude-haiku-4-5","usage":{"input_tokens":10,"output_tokens":10}}`)
		})

		h1, cleanup1 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup1()
		h2, cleanup2 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup2()

		body := `{"model":"claude-haiku-4-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`
		var wg sync.WaitGroup
		var rec1 *httptest.ResponseRecorder
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec1 = brokerCall(h1, "/v1/messages", testToken, body)
		}()

		<-entered
		rec2 := brokerCall(h2, "/v1/messages", testToken, body)
		if rec2.Code != http.StatusPaymentRequired {
			t.Fatalf("replica 2 prepaid_balance status = %d (%s), want 402", rec2.Code, rec2.Body.String())
		}
		close(release)
		wg.Wait()
		if rec1.Code != http.StatusOK {
			t.Fatalf("replica 1 status = %d, want 200", rec1.Code)
		}
	})

	t.Run("spend window with house fallback degrades on replica 2 when replica 1 holds lease", func(t *testing.T) {
		state, tokens, ledger, leaseStore, nowMs := newSharedReplicaFixture(t)
		now := nowMs.Load()
		// claude-sonnet-4-6 with max_tokens=4096: one request fits in the 0.08 window, two exceed it.
		if _, err := ledger.PutOwnerGrant(t.Context(), "u1", model.OwnerModelBrokerGrant{
			Rail:   SpendWindowRailID,
			Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: float64Ptr(0.08)},
			Policy: model.ModelBrokerTokenPolicy{HouseFallback: true},
		}, now); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var sawDegradedModel atomic.Value
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "claude-sonnet-4-6") {
				close(entered)
				<-release
			} else {
				sawDegradedModel.Store(string(raw))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-deg","model":"claude-haiku-4-5","usage":{"input_tokens":10,"output_tokens":10}}`)
		})

		h1, cleanup1 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup1()
		h2, cleanup2 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup2()

		body := `{"model":"claude-sonnet-4-6","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`
		var wg sync.WaitGroup
		var rec1 *httptest.ResponseRecorder
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec1 = brokerCall(h1, "/v1/messages", testToken, body)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for replica 1 non-degraded request to reach upstream")
		}
		rec2 := brokerCall(h2, "/v1/messages", testToken, body)
		if rec2.Code != http.StatusOK {
			t.Fatalf("replica 2 degraded status = %d (%s), want 200", rec2.Code, rec2.Body.String())
		}
		gotBody, _ := sawDegradedModel.Load().(string)
		if !strings.Contains(gotBody, defaultHouseModel) {
			t.Fatalf("expected replica 2 to degrade to house model %q, got %s", defaultHouseModel, gotBody)
		}
		close(release)
		wg.Wait()
		if rec1.Code != http.StatusOK {
			t.Fatalf("replica 1 status = %d, want 200", rec1.Code)
		}
	})

	t.Run("metering hold propagates across replicas until flushed or expired", func(t *testing.T) {
		state, tokens, ledger, leaseStore, nowMs := newSharedReplicaFixture(t)
		now := nowMs.Load()
		if _, err := ledger.PutOwnerGrant(t.Context(), "u1", spendWindowGrant, now); err != nil {
			t.Fatal(err)
		}

		var upstreamCalls atomic.Int32
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-mh-1","model":"claude-haiku-4-5","usage":{"input_tokens":100,"output_tokens":50}}`)
		})

		var failStore1 *failingUsageStore
		h1, cleanup1 := newReplicaHandler(t, state, tokens, ledger, leaseStore, func(inner UsageStore) UsageStore {
			failStore1 = &failingUsageStore{UsageStore: inner}
			return failStore1
		}, upstream, nowMs.Load, nil)
		defer cleanup1()
		h2, cleanup2 := newReplicaHandler(t, state, tokens, ledger, leaseStore, nil, upstream, nowMs.Load, nil)
		defer cleanup2()

		failStore1.fail(-1)
		if rec := brokerCall(h1, "/v1/messages", testToken, messageFixture); rec.Code != http.StatusOK {
			t.Fatalf("replica 1 initial status = %d, want 200", rec.Code)
		}
		if upstreamCalls.Load() != 1 {
			t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
		}

		// Replica 2 must observe the distributed metering hold and return 503 without calling upstream.
		rec2 := brokerCall(h2, "/v1/messages", testToken, messageFixture)
		if rec2.Code != http.StatusServiceUnavailable || !strings.Contains(rec2.Body.String(), "model broker metering unavailable") {
			t.Fatalf("replica 2 during metering hold got %d (%s), want 503", rec2.Code, rec2.Body.String())
		}
		if upstreamCalls.Load() != 1 {
			t.Fatalf("replica 2 called upstream while metering hold was active: calls=%d", upstreamCalls.Load())
		}

		// Once replica 1's ledger recovers and flushes the pending record, replica 2 admits requests again.
		failStore1.fail(0)
		if rec := brokerCall(h1, "/v1/messages", testToken, messageFixture); rec.Code != http.StatusOK {
			t.Fatalf("replica 1 recovery status = %d, want 200", rec.Code)
		}
		if rec := brokerCall(h2, "/v1/messages", testToken, messageFixture); rec.Code != http.StatusOK {
			t.Fatalf("replica 2 after flush status = %d (%s), want 200", rec.Code, rec.Body.String())
		}
	})
}

func TestInMemorySpendLeaseStoreTTLExpiryAndValidation(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(10_000)
	store := NewInMemorySpendLeaseStore(nowMs.Load)
	ctx := t.Context()

	limit := func(pgstore.UsageLedger) (float64, error) { return 0.03, nil }
	lease1, ok, err := store.Reserve(ctx, "k1", 0.02, limit, 5*time.Second)
	if err != nil || !ok || lease1 == "" {
		t.Fatalf("Reserve 1 = (%q, %v, %v)", lease1, ok, err)
	}
	if _, ok2, err2 := store.Reserve(ctx, "k1", 0.02, limit, 5*time.Second); err2 != nil || ok2 {
		t.Fatalf("Reserve 2 should fail cap, got ok=%v err=%v", ok2, err2)
	}
	// Exact IEEE-754 boundary: 0.02 + 0.01 == 0.03.
	lease2, okExact, errExact := store.Reserve(ctx, "k1", 0.01, limit, 5*time.Second)
	if errExact != nil || !okExact || lease2 == "" {
		t.Fatalf("Reserve exact boundary = (%q, %v, %v)", lease2, okExact, errExact)
	}
	// Release is idempotent.
	if err := store.Release(ctx, lease1); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(ctx, lease1); err != nil {
		t.Fatal(err)
	}
	// Advance clock past lease2 TTL so it expires automatically.
	nowMs.Store(15_000)
	lease3, ok3, err3 := store.Reserve(ctx, "k1", 0.03, limit, 5*time.Second)
	if err3 != nil || !ok3 || lease3 == "" {
		t.Fatalf("Reserve after TTL expiry = (%q, %v, %v)", lease3, ok3, err3)
	}
	if _, okZero, errZero := store.Reserve(ctx, "k1", 0.01, func(pgstore.UsageLedger) (float64, error) { return 0, nil }, 5*time.Second); errZero != nil || okZero {
		t.Fatalf("Reserve with zero limit should fail, got ok=%v err=%v", okZero, errZero)
	}

	// Metering hold TTL expiry and explicit clear.
	if err := store.SetMeteringHold(ctx, "u1", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// Shorter TTL must not truncate longer active hold.
	if err := store.SetMeteringHold(ctx, "u1", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	nowMs.Store(18_000)
	if held, err := store.HasMeteringHold(ctx, "u1"); err != nil || !held {
		t.Fatalf("expected active hold at 18s, held=%v err=%v", held, err)
	}
	nowMs.Store(25_000)
	if held, err := store.HasMeteringHold(ctx, "u1"); err != nil || held {
		t.Fatalf("expected expired hold at 25s, held=%v err=%v", held, err)
	}
	if err := store.SetMeteringHold(ctx, "u1", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeteringHold(ctx, "u1", 0); err != nil {
		t.Fatal(err)
	}
	if held, err := store.HasMeteringHold(ctx, "u1"); err != nil || held {
		t.Fatalf("expected cleared hold, held=%v err=%v", held, err)
	}
	if _, _, err := store.Reserve(ctx, "", 1, limit, time.Second); err == nil {
		t.Fatal("expected error for empty lease key")
	}
}

func TestMultiReplicaOmittedMaxTokensSharesDistributedRemainingBudgetAndRejectsInvalidSettlements(t *testing.T) {
	state, tokens, ledger, leaseStore, nowMs := newSharedReplicaFixture(t)
	now := nowMs.Load()
	owner := "u1"
	tokens.PutToken("ogk_gw1_oai", model.ModelBrokerTokenRecord{
		GatewayID:  "gw1",
		Provider:   model.ProviderOpenAI,
		Purpose:    model.PurposeModel,
		OwnerUID:   &owner,
		SecretName: "agent-model-token",
	})
	// 0.05 balance at 1.25x multiplier affords ~8,888 output tokens total on gpt-5.4-mini across ALL replicas combined.
	if _, err := ledger.AdjustBalance(t.Context(), model.AdjustBalanceInput{
		IdempotencyKey: "topup-multi-oai",
		OwnerUID:       owner,
		DeltaUsd:       0.05,
		NowMs:          now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.PutOwnerGrant(t.Context(), owner, model.OwnerModelBrokerGrant{
		Rail:            PrepaidBalanceRailID,
		PriceMultiplier: new(1.25),
		Policy:          model.ModelBrokerTokenPolicy{HouseFallback: false},
	}, now); err != nil {
		t.Fatal(err)
	}

	// Also test explicit large max_tokens (128000 > 65536) across two replicas sharing 4.50 balance on gpt-6.3-astra:
	// Replica 1 holds ~3.20 (for ~64,000 tokens), leaving ~1.30 on Replica 2 (~26,000 tokens) instead of Replica 2 seeing full 4.50 and getting denied or double-spending!
	if _, err := ledger.AdjustBalance(t.Context(), model.AdjustBalanceInput{
		IdempotencyKey: "topup-astra",
		OwnerUID:       owner,
		DeltaUsd:       4.45, // total = 4.50
		NowMs:          now,
	}); err != nil {
		t.Fatal(err)
	}

	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var mu sync.Mutex
	var seenMaxTokens []float64
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		meta := readRequestMetadata(raw)
		mu.Lock()
		callIdx := len(seenMaxTokens) + 1
		mt := -1.0
		if meta.MaxOutputTokens != nil {
			mt = *meta.MaxOutputTokens
		}
		seenMaxTokens = append(seenMaxTokens, mt)
		mu.Unlock()
		if callIdx == 1 {
			close(entered1)
			<-release1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-multi","model":"gpt-6.3-astra","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`)
	})

	newOAIReplica := func() (*BrokerHandler, func()) {
		upstreamCli, cleanup := newPipeServer(upstream)
		h, err := NewBrokerHandler(AppDeps{
			Store:      pgstore.NewCachedTokenStore(tokens, 30_000, 100, nowMs.Load),
			UsageStore: NewLedgerUsageStore(ledger, nowMs.Load),
			ProviderKeys: map[model.ModelBrokerProvider]string{
				model.ProviderOpenAI: "plat-oai-key",
			},
			ProviderUpstreamBaseURLs: map[model.ModelBrokerProvider]string{
				model.ProviderOpenAI: "http://openai.pipe",
			},
			HTTPClient:      upstreamCli,
			Now:             nowMs.Load,
			Rails:           PlatformRailRegistry(),
			OwnerResolver:   NewOwnerResolver(state, 30_000, 100, nowMs.Load),
			GrantResolver:   NewCachedOwnerGrantResolver(state, ledger, PlatformRailRegistry(), model.ModelBrokerTokenLimits{}, 30_000, 100, nowMs.Load, nil),
			SpendLeaseStore: leaseStore,
		})
		if err != nil {
			cleanup()
			t.Fatal(err)
		}
		return h, cleanup
	}

	h1, cleanup1 := newOAIReplica()
	defer cleanup1()
	h2, cleanup2 := newOAIReplica()
	defer cleanup2()

	reqBody := `{"model":"gpt-6.3-astra","max_tokens":128000,"messages":[{"role":"user","content":"hi"}]}`
	var wg sync.WaitGroup
	var rec1 *httptest.ResponseRecorder
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec1 = brokerCall(h1, chatCompletionsPath, "ogk_gw1_oai", reqBody)
	}()

	<-entered1
	// While Replica 1 holds ~4.50 (lowered to ~89,999 tokens) on 4.50 balance, OR wait:
	// On 4.50 balance, 128000 tokens costs 128000 * 40/1e6 * 1.25 = 6.40 > 4.50, so Replica 1 lowers to ~89,999 tokens and reserves ~4.50!
	// Replica 2 must observe Replica 1's distributed reservation in SpendLeaseStore and deny with 402!
	rec2 := brokerCall(h2, chatCompletionsPath, "ogk_gw1_oai", reqBody)
	if rec2.Code != http.StatusPaymentRequired {
		t.Fatalf("expected replica 2 denied 402 when replica 1 holds entire 4.50 balance, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Add 2.00 more balance while Replica 1 is STILL in flight: now Replica 2 can afford ~39,999 tokens (lowering 128000 -> ~39,999) and MUST succeed instead of seeing stale unreserved 6.50 and failing Reserve!
	if _, err := ledger.AdjustBalance(t.Context(), model.AdjustBalanceInput{
		IdempotencyKey: "topup-astra-2",
		OwnerUID:       owner,
		DeltaUsd:       2.00,
		NowMs:          now,
	}); err != nil {
		t.Fatal(err)
	}
	rec3 := brokerCall(h2, chatCompletionsPath, "ogk_gw1_oai", reqBody)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected replica 2 to lower max_tokens to distributed remaining 2.00 budget and succeed 200, got %d: %s", rec3.Code, rec3.Body.String())
	}

	close(release1)
	wg.Wait()
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected replica 1 200, got %d", rec1.Code)
	}

	mu.Lock()
	caps := append([]float64(nil), seenMaxTokens...)
	mu.Unlock()
	if len(caps) != 2 || caps[1] >= 45000 || caps[1] < 35000 {
		t.Fatalf("expected replica 2 max_tokens lowered to ~40000 for 2.00 remaining distributed budget, got %v", caps)
	}

	// Settlement boundary validation: negative/NaN/Inf token counts, ReportedCostUsd, or ChargeUsd must fail closed.
	usageStore := NewLedgerUsageStore(ledger, nowMs.Load)
	negCharge := -0.5
	if err := usageStore.RecordUsage(t.Context(), ModelBrokerUsageRecordInput{
		EventID:        "bad-neg-charge",
		RequestID:      "r-bad-1",
		Provider:       model.ProviderAnthropic,
		GatewayID:      "gw1",
		OwnerUID:       &owner,
		Model:          "claude-haiku-4-5",
		Usage:          model.AnthropicTokenUsage{InputTokens: 10, OutputTokens: 10},
		Method:         http.MethodPost,
		Path:           "/v1/messages",
		UpstreamStatus: 200,
		ChargeUsd:      &negCharge,
	}); err == nil {
		t.Fatal("expected negative ChargeUsd settlement to fail closed")
	}
	negReported := -0.1
	if err := usageStore.RecordUsage(t.Context(), ModelBrokerUsageRecordInput{
		EventID:         "bad-neg-reported",
		RequestID:       "r-bad-2",
		Provider:        model.ProviderOpenRouter,
		GatewayID:       "gw1",
		OwnerUID:        &owner,
		Model:           "z-ai/glm-5.2",
		Usage:           model.AnthropicTokenUsage{InputTokens: 10, OutputTokens: 10},
		Method:          http.MethodPost,
		Path:            chatCompletionsPath,
		UpstreamStatus:  200,
		ReportedCostUsd: &negReported,
	}); err == nil {
		t.Fatal("expected negative ReportedCostUsd settlement to fail closed")
	}
	if err := usageStore.RecordUsage(t.Context(), ModelBrokerUsageRecordInput{
		EventID:        "bad-neg-tokens",
		RequestID:      "r-bad-3",
		Provider:       model.ProviderAnthropic,
		GatewayID:      "gw1",
		OwnerUID:       &owner,
		Model:          "claude-haiku-4-5",
		Usage:          model.AnthropicTokenUsage{InputTokens: -100, OutputTokens: 200},
		Method:         http.MethodPost,
		Path:           "/v1/messages",
		UpstreamStatus: 200,
	}); err == nil {
		t.Fatal("expected negative InputTokens settlement to fail closed")
	}
}
