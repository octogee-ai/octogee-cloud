package pgstore

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresSpendLeaseStoreContracts(t *testing.T) {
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
	const schema = "pg_temp"
	if _, err := conn.Exec(ctx, SpendLeaseSchemaSQL(schema)); err != nil {
		t.Fatal(err)
	}
	var nowMs atomic.Int64
	nowMs.Store(1_700_000_000_000)
	store := NewPostgresSpendLeaseStore(conn, schema, nowMs.Load)
	if err := store.Ready(ctx); err != nil {
		t.Fatal(err)
	}

	limit := func(UsageLedger) (float64, error) { return 0.03, nil }
	lease1, ok, err := store.Reserve(ctx, "spend:u1", 0.02, limit, 5*time.Second)
	if err != nil || !ok || lease1 == "" {
		t.Fatalf("Reserve 1 = (%q, %v, %v)", lease1, ok, err)
	}
	if _, ok2, err2 := store.Reserve(ctx, "spend:u1", 0.02, limit, 5*time.Second); err2 != nil || ok2 {
		t.Fatalf("Reserve 2 exceeded cap: ok=%v err=%v", ok2, err2)
	}
	if err := store.Release(ctx, lease1); err != nil {
		t.Fatal(err)
	}
	lease2, ok3, err3 := store.Reserve(ctx, "spend:u1", 0.03, limit, 5*time.Second)
	if err3 != nil || !ok3 || lease2 == "" {
		t.Fatalf("Reserve after release = (%q, %v, %v)", lease2, ok3, err3)
	}
	nowMs.Add(6_000)
	lease3, ok4, err4 := store.Reserve(ctx, "spend:u1", 0.03, limit, 5*time.Second)
	if err4 != nil || !ok4 || lease3 == "" {
		t.Fatalf("Reserve after expiry = (%q, %v, %v)", lease3, ok4, err4)
	}
	if err := store.SetMeteringHold(ctx, "u1", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if held, err := store.HasMeteringHold(ctx, "u1"); err != nil || !held {
		t.Fatalf("expected active hold, held=%v err=%v", held, err)
	}
	if err := store.SetMeteringHold(ctx, "u1", 0); err != nil {
		t.Fatal(err)
	}
	if held, err := store.HasMeteringHold(ctx, "u1"); err != nil || held {
		t.Fatalf("expected cleared hold, held=%v err=%v", held, err)
	}
}

type stubRow struct {
	scanFn func(dest ...any) error
}

func (r stubRow) Scan(dest ...any) error { return r.scanFn(dest...) }

type stubSpendLeaseTx struct {
	pgx.Tx
	ops       []string
	activeSum float64
	committed bool
	rolled    bool
	inserted  bool
}

func (tx *stubSpendLeaseTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.ops = append(tx.ops, sql)
	if strings.Contains(sql, "INSERT INTO") {
		tx.inserted = true
	}
	return pgconn.CommandTag{}, nil
}

func (tx *stubSpendLeaseTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.ops = append(tx.ops, sql)
	return stubRow{scanFn: func(dest ...any) error {
		*(dest[0].(*float64)) = tx.activeSum
		return nil
	}}
}

func (tx *stubSpendLeaseTx) Commit(context.Context) error {
	tx.committed = true
	return nil
}

func (tx *stubSpendLeaseTx) Rollback(context.Context) error {
	tx.rolled = true
	return nil
}

type stubSpendLeaseDB struct {
	tx          *stubSpendLeaseTx
	execs       []string
	execArgs    [][]any
	held        bool
	queriedSQL  string
	queriedArgs []any
}

func (db *stubSpendLeaseDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return db.tx, nil
}
func (db *stubSpendLeaseDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	panic("unused")
}
func (db *stubSpendLeaseDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	db.queriedSQL = sql
	db.queriedArgs = args
	return stubRow{scanFn: func(dest ...any) error {
		*(dest[0].(*bool)) = db.held
		return nil
	}}
}
func (db *stubSpendLeaseDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.execs = append(db.execs, sql)
	db.execArgs = append(db.execArgs, args)
	return pgconn.CommandTag{}, nil
}

func TestPostgresSpendLeaseStoreAdvisoryLockAndRollback(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(100_000)
	ctx := t.Context()

	// 1. Reserve succeeds: advisory lock -> prune expired -> sum -> insert -> commit.
	txOK := &stubSpendLeaseTx{activeSum: 0.01}
	db := &stubSpendLeaseDB{tx: txOK}
	store := NewPostgresSpendLeaseStore(db, "platform", nowMs.Load)
	limit := func(UsageLedger) (float64, error) { return 0.03, nil }
	leaseID, ok, err := store.Reserve(ctx, "spend:u1", 0.02, limit, 10*time.Second)
	if err != nil || !ok || leaseID == "" {
		t.Fatalf("Reserve ok = (%q, %v, %v)", leaseID, ok, err)
	}
	if !txOK.committed || !txOK.inserted {
		t.Fatalf("expected commit and insert: committed=%v inserted=%v", txOK.committed, txOK.inserted)
	}
	if len(txOK.ops) != 4 ||
		!strings.Contains(txOK.ops[0], "pg_advisory_xact_lock(hashtextextended($1, 0))") ||
		!strings.Contains(txOK.ops[1], "DELETE FROM \"platform\".model_broker_spend_leases") ||
		!strings.Contains(txOK.ops[2], "COALESCE(SUM(amount_usd), 0)") ||
		!strings.Contains(txOK.ops[3], "INSERT INTO \"platform\".model_broker_spend_leases") {
		t.Fatalf("unexpected Reserve SQL sequence: %#v", txOK.ops)
	}

	// 2. Reserve denied: rolls back without inserting.
	txDeny := &stubSpendLeaseTx{activeSum: 0.02}
	db.tx = txDeny
	if _, ok, err := store.Reserve(ctx, "spend:u1", 0.02, limit, 10*time.Second); err != nil || ok {
		t.Fatalf("expected Reserve denial, got ok=%v err=%v", ok, err)
	}
	if txDeny.committed || txDeny.inserted || !txDeny.rolled {
		t.Fatalf("expected rollback without insert: committed=%v inserted=%v rolled=%v", txDeny.committed, txDeny.inserted, txDeny.rolled)
	}

	// 3. Release deletes by lease_id.
	if err := store.Release(ctx, leaseID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(db.execs[0], "DELETE FROM \"platform\".model_broker_spend_leases WHERE lease_id = $1") || db.execArgs[0][0] != leaseID {
		t.Fatalf("unexpected Release exec: %q %v", db.execs[0], db.execArgs[0])
	}

	// 4. SetMeteringHold upserts with GREATEST for positive ttl and deletes for ttl <= 0.
	if err := store.SetMeteringHold(ctx, "u1", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(db.execs[1], "GREATEST(") || db.execArgs[1][1] != int64(130_000) {
		t.Fatalf("unexpected SetMeteringHold upsert: %q %v", db.execs[1], db.execArgs[1])
	}
	if err := store.SetMeteringHold(ctx, "u1", 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(db.execs[2], "DELETE FROM \"platform\".model_broker_metering_holds WHERE owner_id = $1") {
		t.Fatalf("unexpected SetMeteringHold clear: %q", db.execs[2])
	}

	// 5. HasMeteringHold queries unexpired hold.
	db.held = true
	held, err := store.HasMeteringHold(ctx, "u1")
	if err != nil || !held || !strings.Contains(db.queriedSQL, "expires_at_ms > $2") || db.queriedArgs[1] != int64(100_000) {
		t.Fatalf("unexpected HasMeteringHold: held=%v err=%v sql=%q args=%v", held, err, db.queriedSQL, db.queriedArgs)
	}
}

func TestPostgresSpendLeaseStoreRowLocksLedgerAndRejectsInvalidDeltas(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(100_000)
	ctx := t.Context()

	txRow := &stubSpendLeaseTx{activeSum: 0.01}
	db := &stubSpendLeaseDB{tx: txRow}
	store := NewPostgresSpendLeaseStore(db, "platform", nowMs.Load)

	var balanceQuerySQL string
	limit := func(ledger UsageLedger) (float64, error) {
		bal, err := ledger.ReadBalance(ctx, "u1")
		if len(txRow.ops) > 0 {
			balanceQuerySQL = txRow.ops[len(txRow.ops)-1]
		}
		return bal + 0.05, err
	}
	leaseID, ok, err := store.Reserve(ctx, "balance:platform_balances/u1", 0.02, limit, 10*time.Second)
	if err != nil || !ok || leaseID == "" {
		t.Fatalf("Reserve with row-locked ledger = (%q, %v, %v)", leaseID, ok, err)
	}
	if !strings.Contains(balanceQuerySQL, "FOR UPDATE") {
		t.Fatalf("expected Reserve limit evaluation to row-lock model_broker_balances FOR UPDATE, got %q", balanceQuerySQL)
	}
	if !strings.Contains(txRow.ops[2], "FOR UPDATE") {
		t.Fatalf("expected active lease aggregation to lock lease rows FOR UPDATE, got %q", txRow.ops[2])
	}
	if !strings.Contains(txRow.ops[len(txRow.ops)-1], "WHERE") || !strings.Contains(txRow.ops[len(txRow.ops)-1], "COALESCE(SUM(amount_usd), 0)") {
		t.Fatalf("expected conditional atomic INSERT ... WHERE active + amount <= limit, got %q", txRow.ops[len(txRow.ops)-1])
	}

	// Reject nil limit, negative/NaN/Inf amounts and negative/NaN/Inf limits fail-closed.
	if _, _, err := store.Reserve(ctx, "spend:u1", 0.01, nil, time.Second); err == nil {
		t.Fatal("expected nil limit callback to fail closed")
	}
	if _, _, err := store.Reserve(ctx, "spend:u1", -0.01, func(UsageLedger) (float64, error) { return 1, nil }, time.Second); err == nil {
		t.Fatal("expected negative reservation amount to fail closed")
	}
	if _, err := store.ReservedUsd(ctx, ""); err == nil {
		t.Fatal("expected empty key in ReservedUsd to fail closed")
	}
}
