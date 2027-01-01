package pgstore

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

func TestEncryptorReadsStoredCredentials(t *testing.T) {
	const (
		key         = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
		laterKey    = "HyAeHRwbGhoZGBcWFRQTEhEQDw4NDAsKCQgHBgUEAwI="
		context     = "user_secrets:u1:mattermost"
		legacy      = "aes256gcm:v1:oKGio6SlpqeoqaqriRFJ3h4rDnTIEZH20J8rh506EkworiCFQAHl/ncbs61SgHtm98UxBfNgBLxOh1d3sxoymo0YcU5s/3b7fVf1yGVm"
		contextual  = "aes256gcm:v2:oKGio6SlpqeoqaqrAqkEaS9QhJm3YH07tJBs/5Z9Dl4qpWPTTxHouGIU7aYJ1g=="
		legacyPlain = `{"name":"db-pass","version":1,"value":"s3cr3t-v1"}`
	)
	current, err := NewRootKeyEncryptor(key, "")
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := NewRootKeyEncryptor(laterKey, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		enc     *Encryptor
		stored  string
		context []string
		want    DecryptedSecret
	}{
		{"legacy", current, legacy, nil, DecryptedSecret{Plaintext: legacyPlain}},
		{"legacy where a context is known", current, legacy, []string{context}, DecryptedSecret{Plaintext: legacyPlain, Stale: true}},
		{"contextual", current, contextual, []string{context}, DecryptedSecret{Plaintext: "personal-token-xyz"}},
		{"contextual after key rotation", rotated, contextual, []string{context}, DecryptedSecret{Plaintext: "personal-token-xyz", Stale: true}},
	} {
		if got, err := tc.enc.Open(tc.stored, tc.context...); err != nil || got != tc.want {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	if got, err := current.Open(contextual, "user_secrets:u2:mattermost"); err == nil {
		t.Errorf("another owner's context opened %+v", got)
	}
}

func TestEncryptorNodeCompatibilityAndKeyRotation(t *testing.T) {
	rawKey1 := make([]byte, 32)
	rawKey2 := make([]byte, 32)
	for i := range rawKey1 {
		rawKey1[i] = byte(i + 1)
		rawKey2[i] = byte(i + 101)
	}
	b64Key1 := base64.StdEncoding.EncodeToString(rawKey1)
	b64Key2 := base64.StdEncoding.EncodeToString(rawKey2)

	enc1, err := NewRootKeyEncryptor(b64Key1, "")
	if err != nil {
		t.Fatalf("NewRootKeyEncryptor: %v", err)
	}
	plaintext := "sk-ant-api03-roundtrip-secret"
	ctV2, err := enc1.Encrypt(plaintext, "secret-store-context")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	got, err := enc1.Decrypt(ctV2, "secret-store-context")
	if err != nil || got != plaintext {
		t.Fatalf("Decrypt(v2) = (%q, %v), want (%q, nil)", got, err, plaintext)
	}

	if _, err := enc1.Decrypt(ctV2, "other-context"); err == nil {
		t.Fatal("expected AAD mismatch to fail v2 decryption")
	}

	block, _ := aes.NewCipher(rawKey1)
	gcm, _ := cipher.NewGCM(block)
	iv := make([]byte, 12)
	_, _ = rand.Read(iv)
	sealedWithTag := gcm.Seal(nil, iv, []byte(plaintext), []byte("aes256gcm:v1:"))
	tag := sealedWithTag[len(sealedWithTag)-16:]
	cipherBytes := sealedWithTag[:len(sealedWithTag)-16]
	rawPayload := make([]byte, 0, len(iv)+len(tag)+len(cipherBytes))
	rawPayload = append(rawPayload, iv...)
	rawPayload = append(rawPayload, tag...)
	rawPayload = append(rawPayload, cipherBytes...)
	v1Payload := "aes256gcm:v1:" + base64.StdEncoding.EncodeToString(rawPayload)

	v1Out, err := enc1.Decrypt(v1Payload)
	if err != nil || v1Out != plaintext {
		t.Fatalf("Decrypt(v1) = (%q, %v), want (%q, nil)", v1Out, err, plaintext)
	}

	enc2WithPrev, err := NewRootKeyEncryptor(b64Key2, b64Key1)
	if err != nil {
		t.Fatalf("NewRootKeyEncryptor with previous: %v", err)
	}
	openedPrev, err := enc2WithPrev.Open(ctV2, "secret-store-context")
	if err != nil || openedPrev.Plaintext != plaintext || !openedPrev.Stale {
		t.Fatalf("Open with rotated previous key = (%+v, %v), want stale plaintext", openedPrev, err)
	}

	ring, err := NewSecretStoreKeyRing(b64Key2, b64Key1)
	if err != nil {
		t.Fatalf("NewSecretStoreKeyRing: %v", err)
	}
	k1Sum := sha256.Sum256(rawKey1)
	k2Sum := sha256.Sum256(rawKey2)
	if _, err := ring.Encryptor(hexEncode(k1Sum[:])); err != nil {
		t.Fatalf("expected previous key lookup to succeed: %v", err)
	}
	if ring.TargetKeyID != hexEncode(k2Sum[:]) {
		t.Fatalf("unexpected targetKeyID %s", ring.TargetKeyID)
	}
}

func hexEncode(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}

func TestDatabaseSettingsFromEnvironmentValidation(t *testing.T) {
	base := map[string]string{
		"PLATFORM_DB_HOST":     "10.0.0.5",
		"PLATFORM_DB_NAME":     "octogee",
		"PLATFORM_DB_USER":     "broker",
		"PLATFORM_DB_PASSWORD": "pw",
		"PLATFORM_DB_SSLMODE":  "verify-full",
	}
	get := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	s, err := DatabaseSettingsFromEnvironment(get(base))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.Port != 5432 || s.PoolMax != 10 {
		t.Fatalf("unexpected defaults: %+v", s)
	}

	badCA := cloneMap(base)
	badCA["PLATFORM_DB_SSLMODE"] = "require"
	badCA["PLATFORM_DB_CA_CERT"] = "pem"
	if _, err := DatabaseSettingsFromEnvironment(get(badCA)); err == nil {
		t.Fatal("expected error for CA_CERT with sslmode=require")
	}

	badIdent := cloneMap(base)
	badIdent["PLATFORM_DB_HOST"] = "/cloudsql/proj:us:inst"
	badIdent["PLATFORM_DB_TLS_SERVER_IDENTITY"] = "pg.internal"
	if _, err := DatabaseSettingsFromEnvironment(get(badIdent)); err == nil {
		t.Fatal("expected error for TLS_SERVER_IDENTITY with non-IP host")
	}

	goodIdent := cloneMap(base)
	goodIdent["PLATFORM_DB_TLS_SERVER_IDENTITY"] = "pg.internal"
	if s, err := DatabaseSettingsFromEnvironment(get(goodIdent)); err != nil || s.TLSServerIdentity != "pg.internal" {
		t.Fatalf("unexpected error for IP host + TLS_SERVER_IDENTITY: %v", err)
	}
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func TestSha256TtlLruCacheAndCachedTokenStore(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(1000)

	cache := NewSha256TtlLruCache[int](500, 2, nowMs.Load)
	cache.Set("a", 1, nowMs.Load())
	cache.Set("b", 2, nowMs.Load())
	if v, ok := cache.Get("a", nowMs.Load()); !ok || v != 1 {
		t.Fatalf("expected cache hit for a")
	}
	cache.Set("c", 3, nowMs.Load())
	if _, ok := cache.Get("b", nowMs.Load()); ok {
		t.Fatalf("expected LRU eviction of b")
	}
	nowMs.Store(1600)
	if _, ok := cache.Get("a", nowMs.Load()); ok {
		t.Fatalf("expected TTL expiry of a")
	}

	raw := NewInMemoryTokenStore()
	exp := int64(5000)
	owner := "u-1"
	tok := "ogk_gw1_secret"
	hash := HashBrokerToken(tok)
	raw.PutToken(tok, model.ModelBrokerTokenRecord{
		TokenHash:  hash,
		GatewayID:  "gw1",
		Provider:   model.ProviderAnthropic,
		Purpose:    model.PurposeModel,
		OwnerUID:   &owner,
		SecretName: "agent-model-token",
		ExpiresAt:  &exp,
	})

	cached := NewCachedTokenStore(raw, 1000, 10, nowMs.Load)
	lookup, err := cached.LookupToken(context.Background(), tok, 2000)
	if err != nil || lookup.Outcome != model.TokenLookupValid {
		t.Fatalf("LookupToken valid = (%+v, %v)", lookup, err)
	}
	if !cached.HasValidCachedToken(tok, 2500) {
		t.Fatal("expected HasValidCachedToken true")
	}

	raw.PutToken(tok, model.ModelBrokerTokenRecord{
		TokenHash:  hash,
		GatewayID:  "gw1",
		Provider:   model.ProviderAnthropic,
		Purpose:    model.PurposeModel,
		OwnerUID:   &owner,
		SecretName: "agent-model-token",
		ExpiresAt:  &exp,
		Revoked:    true,
	})
	lookupCached, _ := cached.LookupToken(context.Background(), tok, 2500)
	if lookupCached.Outcome != model.TokenLookupValid {
		t.Fatalf("expected cached valid record before TTL, got %s", lookupCached.Outcome)
	}
	cached.InvalidateOwner(owner)
	lookupRevoked, _ := cached.LookupToken(context.Background(), tok, 2500)
	if lookupRevoked.Outcome != model.TokenLookupRevoked {
		t.Fatalf("expected revoked after InvalidateOwner, got %s", lookupRevoked.Outcome)
	}
}

func TestInMemoryUsageLedgerContracts(t *testing.T) {
	checkUsageLedger(t, NewInMemoryUsageLedger())
}

// This module does not depend on core/go, so read its migrations from source.
func platformSchema(t *testing.T) string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../../../../core/go/platformstate/migrations.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ddl strings.Builder
	ast.Inspect(file, func(node ast.Node) bool {
		field, ok := node.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if name, ok := field.Key.(*ast.Ident); ok && name.Name == "SQL" {
			sql, err := strconv.Unquote(field.Value.(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			ddl.WriteString(sql + ";\n")
		}
		return true
	})
	if ddl.Len() == 0 {
		t.Fatal("found no platform migrations")
	}
	return ddl.String()
}

func TestPostgresUsageLedgerContracts(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	const schema = "broker_ledger_contract"
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+schema+"; SET LOCAL search_path TO "+schema+"; "+platformSchema(t)); err != nil {
		t.Fatal(err)
	}
	checkUsageLedger(t, NewPostgresUsageLedger(tx, schema))
}

func checkUsageLedger(t *testing.T, ledger UsageLedger) {
	t.Helper()
	ctx := t.Context()
	now := int64(1700000000000)
	uid := "owner-1"

	for _, tc := range []struct{ start, want int64 }{{now, 1}, {now, 2}, {now + 60000, 1}, {now, 2}} {
		if got, err := ledger.ReserveRequest(ctx, uid, tc.start); err != nil || got != tc.want {
			t.Fatalf("request at %d: count=%d want=%d err=%v", tc.start, got, tc.want, err)
		}
	}
	grant := model.OwnerModelBrokerGrant{Rail: "house"}
	if _, err := ledger.PutOwnerGrant(ctx, uid, grant, now); err != nil {
		t.Fatal(err)
	}
	if g, err := ledger.GetOwnerGrant(ctx, uid); err != nil || g == nil || g.Grant.Rail != grant.Rail || g.UpdatedAt != now {
		t.Fatalf("stored grant: %+v err=%v", g, err)
	}
	for _, want := range []bool{true, false} {
		if got, err := ledger.DeleteOwnerGrant(ctx, uid); err != nil || got != want {
			t.Fatalf("delete grant: deleted=%t want=%t err=%v", got, want, err)
		}
	}

	bal1, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID:       uid,
		DeltaUsd:       5.0,
		IdempotencyKey: "topup-1",
		NowMs:          now,
	})
	if err != nil || bal1.BalanceUsd != 5.0 || !bal1.Applied {
		t.Fatalf("unexpected AdjustBalance 1: %+v, err=%v", bal1, err)
	}
	balReplay, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID:       uid,
		DeltaUsd:       5.0,
		IdempotencyKey: "topup-1",
		NowMs:          now,
	})
	if err != nil || balReplay.Applied || balReplay.BalanceUsd != 5.0 {
		t.Fatalf("unexpected AdjustBalance replay: %+v, err=%v", balReplay, err)
	}

	stored, err := ledger.UpsertFundedBudget(ctx, model.UpsertFundedBudgetInput{
		LedgerKey:   "starter",
		OwnerUID:    uid,
		Binding:     map[string]any{"grantId": "g-1"},
		ExpiresAtMs: now + 86400000,
		NowMs:       now,
	})
	if err != nil || stored.OwnerUID != uid {
		t.Fatalf("UpsertFundedBudget: %+v, err=%v", stored, err)
	}
	if _, err := ledger.UpsertFundedBudget(ctx, model.UpsertFundedBudgetInput{
		LedgerKey:   "starter",
		OwnerUID:    "other-owner",
		Binding:     map[string]any{"grantId": "g-2"},
		ExpiresAtMs: now + 86400000,
		NowMs:       now,
	}); err == nil {
		t.Fatal("expected error on bound funded budget mismatch")
	} else {
		var conflict *model.FundedBudgetConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("expected FundedBudgetConflictError, got %T (%v)", err, err)
		}
	}

	ev := model.ModelBrokerUsageLedgerEntry{
		EventID:     "ev-1",
		OwnerKey:    uid,
		CreatedAt:   now,
		ExpiresAt:   now + 86400000,
		TotalTokens: 150,
		CostUsd:     0.5,
		ChargeUsd:   0.5,
		Event: map[string]any{
			"requestId":   "req-1",
			"model":       "claude-haiku-4-5",
			"totalTokens": 150,
			"costUsd":     0.5,
			"chargeUsd":   0.5,
		},
		SpendPeriods: []model.SpendPeriodEntry{
			{Period: model.PeriodWindow, StartMs: model.UsageWindowStartMs(now)},
			{Period: model.PeriodWeek, StartMs: model.WeekWindowStartMs(now)},
		},
		BalanceDebitOwner: &uid,
		FundedBudget: &model.ModelBrokerUsageLedgerFundedBudgetCharge{
			LedgerKey:   "starter",
			OwnerUID:    uid,
			Binding:     map[string]any{"grantId": "g-1"},
			ExpiresAtMs: now + 86400000,
		},
	}
	applied, err := ledger.Record(ctx, ev)
	if err != nil || !applied {
		t.Fatalf("Record 1: applied=%v err=%v", applied, err)
	}
	applied2, err := ledger.Record(ctx, ev)
	if err != nil || applied2 {
		t.Fatalf("Record idempotent: applied=%v err=%v", applied2, err)
	}

	balAfter, err := ledger.ReadBalance(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if balAfter != 4.5 {
		t.Fatalf("unexpected balance after debit: %v", balAfter)
	}
	fbAfter, err := ledger.ReadFundedBudgetLedger(ctx, "starter")
	if err != nil {
		t.Fatal(err)
	}
	if fbAfter.ChargeUsd != 0.5 || fbAfter.RequestCount != 1 {
		t.Fatalf("unexpected funded budget after record: %+v", fbAfter)
	}

	summary, err := ledger.ReadOwnerUsageSummary(ctx, uid, now)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Window.RequestCount != 1 || summary.BalanceUsd != 4.5 {
		t.Fatalf("unexpected owner summary: %+v", summary)
	}
	t.Run("reset preserves costs, purchased balance and funded ceiling", func(t *testing.T) {
		g := model.OwnerModelBrokerGrant{Rail: "prepaid_balance", Policy: model.ModelBrokerTokenPolicy{HouseFallback: true}, Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(0.25), SpendWeekUsd: new(1.0)}}
		if _, e := ledger.PutOwnerGrant(ctx, uid, g, now); e != nil {
			t.Fatal(e)
		}
		terms := ResetTerms{Actor: "admin", RequestID: "once", Rail: g.Rail, Window: 0.25, Week: 1}
		clock := func() int64 { return now }
		if sql, ok := ledger.(*PostgresUsageLedger); ok {
			// Fail the last write, after both spend periods have been updated.
			table := sql.tables.resets
			if _, err := sql.pool.Exec(ctx, "ALTER TABLE "+table+" ADD CONSTRAINT fail_receipt CHECK (request_id <> 'once')"); err != nil {
				t.Fatal(err)
			}
			if _, err := ledger.ResetAllowance(ctx, uid, terms, clock); err == nil || !strings.Contains(err.Error(), "fail_receipt") {
				t.Fatalf("expected receipt failure, got %v", err)
			}
			unchanged, err := ledger.ReadOwnerUsageSummary(ctx, uid, now)
			if err != nil || unchanged.Window.ChargeUsd != 0.5 || unchanged.Week.ChargeUsd != 0.5 {
				t.Fatalf("failed reset changed spend: %+v %v", unchanged, err)
			}
			if _, err := sql.pool.Exec(ctx, "ALTER TABLE "+table+" DROP CONSTRAINT fail_receipt"); err != nil {
				t.Fatal(err)
			}
		}
		r, e := ledger.ResetAllowance(ctx, uid, terms, clock)
		if e != nil || r.WeekCharge != 0.5 || r.WindowCharge != 0.5 {
			t.Fatal(r, e)
		}
		after, e := ledger.ReadOwnerUsageSummary(ctx, uid, now)
		if e != nil || after.Window.CostUsd != 0.5 || after.Week.ChargeUsd != 0 || after.Window.ChargeUsd != 0 || after.BalanceUsd != 4.5 {
			t.Fatal(after, e)
		}
		original, committed := terms, r
		replay, e := ledger.ResetAllowance(ctx, uid, terms, func() int64 { t.Fatal("replay sampled clock"); return 0 })
		if e != nil || r != replay {
			t.Fatal(replay, e)
		}
		g = model.OwnerModelBrokerGrant{Rail: "funded_budget", FundedBudget: &model.FundedBudget{OwnerUID: uid, LedgerKey: "starter", LedgerBinding: ev.FundedBudget.Binding, ExpiresAtMs: now + 10000, CapUsd: 4.8, HardCapUsd: 5}}
		if _, e = ledger.PutOwnerGrant(ctx, uid, g, now); e != nil {
			t.Fatal(e)
		}
		terms = ResetTerms{Actor: "admin", RequestID: "funded", Rail: g.Rail, LedgerKey: "starter"}
		r, e = ledger.ResetAllowance(ctx, uid, terms, clock)
		if e != nil || r.Cap != 5 || r.Spent != 0.5 {
			t.Fatal(r, e)
		}
		row, e := ledger.ReadFundedBudgetLedger(ctx, "starter")
		if e != nil || row.ResetFloorUsd != 5 || row.ChargeUsd != 0.5 {
			t.Fatal(row, e)
		}
		terms.RequestID = "expired"
		if _, e = ledger.ResetAllowance(ctx, uid, terms, func() int64 { return now + 10000 }); !errors.Is(e, ErrResetConflict) {
			t.Fatal("reset expired budget", e)
		}

		ev2 := ev
		ev2.EventID = "ev-2"
		ev2.BalanceDebitOwner = nil
		ev2.FundedBudget = nil
		if ok, err := ledger.Record(ctx, ev2); err != nil || !ok {
			t.Fatalf("second record: applied=%t err=%v", ok, err)
		}
		saved, err := ledger.ReadAllowanceReset(ctx, uid, original)
		if err != nil || saved != committed {
			t.Fatal(saved, err)
		}
		for _, field := range []string{"owner", "actor", "terms", "request"} {
			owner, other := uid, original
			switch field {
			case "owner":
				owner = "other"
			case "actor":
				other.Actor = "someone"
			case "terms":
				other.Week++
			case "request":
				other.RequestID = "missing"
			}
			if _, e := ledger.ReadAllowanceReset(ctx, owner, other); !errors.Is(e, ErrResetConflict) {
				t.Fatal(field, e)
			}
		}
		replayed, err := ledger.ResetAllowance(ctx, uid, original, func() int64 { t.Fatal("replacement plan evaluated on replay"); return 0 })
		if err != nil || replayed != committed {
			t.Fatal(replayed, err)
		}
		current, err := ledger.ReadOwnerUsageSummary(ctx, uid, now)
		if err != nil || current.Window.ChargeUsd != 0.5 || current.Week.ChargeUsd != 0.5 || current.BalanceUsd != 4.5 {
			t.Fatal(current, err)
		}
		budget, err := ledger.ReadFundedBudgetLedger(ctx, "starter")
		if err != nil || budget.ResetFloorUsd != 5 || budget.ChargeUsd != 0.5 {
			t.Fatal(budget, err)
		}
		page1, err := ledger.ListUsageEvents(ctx, model.ListUsageEventsInput{AfterSeq: 0, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(page1.Events) != 1 || page1.NextSeq != 1 {
			t.Fatalf("unexpected page1: %+v", page1)
		}
		page2, err := ledger.ListUsageEvents(ctx, model.ListUsageEventsInput{AfterSeq: page1.NextSeq, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(page2.Events) != 1 || page2.Events[0].EventID != "ev-2" {
			t.Fatalf("unexpected page2: %+v", page2)
		}
	})
	checkUsageLedgerSpendScope(t, ledger, now)
}

func checkUsageLedgerSpendScope(t *testing.T, ledger UsageLedger, now int64) {
	t.Helper()
	ctx := t.Context()
	window := model.UsageWindowStartMs(now)
	later := window + 5*3_600_000
	record := func(event, owner string, at, start int64, countsTowardSpend bool) {
		t.Helper()
		entry := model.ModelBrokerUsageLedgerEntry{EventID: event, OwnerKey: owner, CreatedAt: at, ExpiresAt: at + 1000, TotalTokens: 10, CostUsd: 1, ChargeUsd: 1, Event: map[string]any{}}
		if countsTowardSpend {
			entry.SpendPeriods = []model.SpendPeriodEntry{{Period: model.PeriodWindow, StartMs: start}}
		}
		if ok, err := ledger.Record(ctx, entry); err != nil || !ok {
			t.Fatalf("%s: applied=%t err=%v", event, ok, err)
		}
	}
	spent := func(owner string, start, want int64) {
		t.Helper()
		got, err := ledger.ReadSpend(ctx, owner, model.PeriodWindow, start)
		if err != nil || got.RequestCount != want || got.ChargeUsd != float64(want) {
			t.Fatalf("%s at %d: %+v, want %d calls, err=%v", owner, start, got, want, err)
		}
	}
	record("scope-1", "neighbor-a", now, window, true)
	record("scope-2", "neighbor-b", now, window, true)
	record("scope-3", "neighbor-a", now, window, false)
	spent("neighbor-a", window, 1)
	spent("neighbor-b", window, 1)
	record("scope-4", "neighbor-a", later, later, true)
	record("scope-5", "neighbor-a", now, window, true)
	spent("neighbor-a", later, 1)

	before, err := ledger.ReadFundedBudgetLedger(ctx, "starter")
	if err != nil {
		t.Fatal(err)
	}
	owner := "owner-1"
	foreign := model.ModelBrokerUsageLedgerEntry{EventID: "scope-6", OwnerKey: "neighbor-b", CreatedAt: now, ExpiresAt: now + 1000, TotalTokens: 10, CostUsd: 1, ChargeUsd: 1, Event: map[string]any{},
		SpendPeriods:      []model.SpendPeriodEntry{{Period: model.PeriodWindow, StartMs: window}},
		BalanceDebitOwner: &owner,
		FundedBudget:      &model.ModelBrokerUsageLedgerFundedBudgetCharge{LedgerKey: "starter", OwnerUID: "neighbor-b", Binding: map[string]any{"grantId": "g-1"}, ExpiresAtMs: now + 1000},
	}
	balance, err := ledger.ReadBalance(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := ledger.Record(ctx, foreign); ok || !errors.Is(err, ErrFundedLedgerMismatch) {
		t.Fatalf("another owner charged a funded budget: applied=%t err=%v", ok, err)
	}
	after, err := ledger.ReadFundedBudgetLedger(ctx, "starter")
	if err != nil || after.ChargeUsd != before.ChargeUsd || after.RequestCount != before.RequestCount {
		t.Fatalf("refused charge changed the budget: %+v err=%v", after, err)
	}
	if got, err := ledger.ReadBalance(ctx, owner); err != nil || got != balance {
		t.Fatalf("refused charge debited the balance: %v err=%v", got, err)
	}
	spent("neighbor-b", window, 1)

	// Replaying an existing event_id with a mismatched funded-budget owner/binding must STILL fail closed with ErrFundedLedgerMismatch.
	collidingMismatch := model.ModelBrokerUsageLedgerEntry{
		EventID:     "ev-1",
		OwnerKey:    "neighbor-b",
		CreatedAt:   now,
		ExpiresAt:   now + 1000,
		TotalTokens: 10,
		CostUsd:     1,
		ChargeUsd:   1,
		Event:       map[string]any{},
		FundedBudget: &model.ModelBrokerUsageLedgerFundedBudgetCharge{
			LedgerKey:   "starter",
			OwnerUID:    "neighbor-b",
			Binding:     map[string]any{"grantId": "g-wrong"},
			ExpiresAtMs: now + 1000,
		},
	}
	if ok, err := ledger.Record(ctx, collidingMismatch); ok || !errors.Is(err, ErrFundedLedgerMismatch) {
		t.Fatalf("expected colliding event_id with mismatched funded budget to fail closed with ErrFundedLedgerMismatch, got ok=%v err=%v", ok, err)
	}

	// Reusing an AdjustBalance idempotency key with a different owner or different delta must fail closed with ErrBalanceAdjustmentConflict.
	if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID:       "neighbor-b",
		DeltaUsd:       5.0,
		IdempotencyKey: "topup-1",
		NowMs:          now,
	}); !errors.Is(err, ErrBalanceAdjustmentConflict) {
		t.Fatalf("expected cross-owner idempotency key reuse to fail with ErrBalanceAdjustmentConflict, got %v", err)
	}
	if _, err := ledger.AdjustBalance(ctx, model.AdjustBalanceInput{
		OwnerUID:       owner,
		DeltaUsd:       99.0,
		IdempotencyKey: "topup-1",
		NowMs:          now,
	}); !errors.Is(err, ErrBalanceAdjustmentConflict) {
		t.Fatalf("expected mismatched-delta idempotency key reuse to fail with ErrBalanceAdjustmentConflict, got %v", err)
	}

	// Duplicate SpendPeriods in a single Record entry must fail closed.
	dupPeriods := model.ModelBrokerUsageLedgerEntry{
		EventID:     "dup-periods",
		OwnerKey:    "neighbor-a",
		CreatedAt:   now,
		ExpiresAt:   now + 1000,
		TotalTokens: 10,
		CostUsd:     0.1,
		ChargeUsd:   0.1,
		Event:       map[string]any{},
		SpendPeriods: []model.SpendPeriodEntry{
			{Period: model.PeriodWindow, StartMs: window},
			{Period: model.PeriodWindow, StartMs: window},
		},
	}
	if _, err := ledger.Record(ctx, dupPeriods); err == nil {
		t.Fatal("expected duplicate SpendPeriods in a single entry to fail closed")
	}
}

func newPipeHTTPClient(handler http.Handler) (*http.Client, func()) {
	srv := &http.Server{Handler: handler}
	ln := newPipeListener()
	go func() {
		_ = srv.Serve(ln)
	}()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return ln.dial(ctx)
			},
		},
	}
	cleanup := func() {
		_ = srv.Close()
		_ = ln.Close()
	}
	return client, cleanup
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, errors.New("listener closed")
	}
}

func (l *pipeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr{}
}

func (l *pipeListener) dial(ctx context.Context) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.conns <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, errors.New("listener closed")
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

func TestSecretManagerStoreAndGCPTokenSourceOverPipe(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})
	credsFile := filepath.Join(t.TempDir(), "sa.json")
	credsJSON, _ := json.Marshal(map[string]any{
		"client_email": "broker@example.invalid",
		"private_key":  string(pemBytes),
		"token_uri":    "http://oauth.pipe/token",
	})
	if err := os.WriteFile(credsFile, credsJSON, 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}

	var tokenCalls atomic.Int32
	client, cleanup := newPipeHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token" && r.Method == http.MethodPost:
			tokenCalls.Add(1)
			body, _ := io.ReadAll(r.Body)
			if len(body) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "gcp-sa-tok-1",
				"expires_in":   3600,
			})
		case r.URL.Path == "/v1/projects/p1/secrets/my-secret/versions/latest:access":
			if r.Header.Get("Authorization") != "Bearer gcp-sa-tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payload": map[string]any{
					"data": base64.StdEncoding.EncodeToString([]byte("secret-value-1")),
				},
			})
		case r.URL.Path == "/v1/projects/p1/secrets/missing/versions/latest:access":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cleanup()

	ts := NewGCPTokenSource(client, func(k string) string {
		if k == "GOOGLE_APPLICATION_CREDENTIALS" {
			return credsFile
		}
		return ""
	})
	store := NewSecretManagerStore("p1", "http://secretmanager.pipe", client, ts)
	val, err := store.ReadSecret(context.Background(), "my-secret", "")
	if err != nil || val != "secret-value-1" {
		t.Fatalf("ReadSecret = (%q, %v), want (%q, nil)", val, err, "secret-value-1")
	}
	if _, err := store.ReadSecret(context.Background(), "missing", "latest"); !IsSecretNotFound(err) {
		t.Fatalf("expected SecretNotFoundError, got %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected cached GCP access token reuse (1 call), got %d", tokenCalls.Load())
	}
}

func TestRequiredTLSUsesServerIdentity(t *testing.T) {
	cfg, err := buildTLSConfig(DatabaseSettings{Host: "database.example", SSLMode: SSLRequire})
	if err != nil || cfg == nil || cfg.ServerName != "database.example" || cfg.InsecureSkipVerify {
		t.Fatalf("required TLS must verify the configured database host: %v", err)
	}
}
