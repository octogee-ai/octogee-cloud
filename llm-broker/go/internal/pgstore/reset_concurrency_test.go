package pgstore

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
)

func TestPostgresResetWaitsForMetering(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	writer, err := pgx.Connect(ctx, dsn)
	check(err)
	defer writer.Close(t.Context())
	reader, err := pgx.Connect(ctx, dsn)
	check(err)
	defer reader.Close(t.Context())
	resolver, err := pgx.Connect(ctx, dsn)
	check(err)
	defer resolver.Close(t.Context())
	schema := "reset_contract_" + strconv.Itoa(int(writer.PgConn().PID()))
	_, err = writer.Exec(ctx, "BEGIN; CREATE SCHEMA "+schema+"; SET LOCAL search_path TO "+schema+"; "+platformSchema(t)+"; COMMIT")
	check(err)
	defer writer.Exec(t.Context(), "DROP SCHEMA "+schema+" CASCADE")
	ledger := NewPostgresUsageLedger(reader, schema)
	const now = int64(1700000000000)
	for _, funded := range []bool{false, true} {
		uid := schema + strconv.FormatBool(funded)
		key := "spend:" + uid
		grant := model.OwnerModelBrokerGrant{Rail: "spend_window", Limits: model.ModelBrokerTokenLimits{SpendWindowUsd: new(1.0), SpendWeekUsd: new(3.0)}}
		terms := ResetTerms{Actor: "admin", RequestID: "delayed", Rail: grant.Rail, Window: 1, Week: 3}
		ev := model.ModelBrokerUsageLedgerEntry{EventID: uid, OwnerKey: uid, CreatedAt: now, ExpiresAt: now + 86400000, TotalTokens: 1, CostUsd: 0.5, ChargeUsd: 0.5, Event: map[string]any{"requestId": uid},
			SpendPeriods: []model.SpendPeriodEntry{{Period: model.PeriodWindow, StartMs: model.UsageWindowStartMs(now)}, {Period: model.PeriodWeek, StartMs: model.WeekWindowStartMs(now)}}}
		if funded {
			key = "funded:" + uid
			binding := map[string]any{"grantId": uid}
			_, err = ledger.UpsertFundedBudget(ctx, model.UpsertFundedBudgetInput{LedgerKey: uid, OwnerUID: uid, Binding: binding, ExpiresAtMs: now + 86400000, NowMs: now})
			check(err)
			grant = model.OwnerModelBrokerGrant{Rail: "funded_budget", FundedBudget: &model.FundedBudget{OwnerUID: uid, LedgerKey: uid, LedgerBinding: binding, ExpiresAtMs: now + 86400000, CapUsd: 2, HardCapUsd: 5}}
			terms = ResetTerms{Actor: "admin", RequestID: "delayed", Rail: grant.Rail, LedgerKey: uid}
			ev.FundedBudget = &model.ModelBrokerUsageLedgerFundedBudgetCharge{LedgerKey: uid, OwnerUID: uid, Binding: binding, ExpiresAtMs: now + 86400000}
			ev.SpendPeriods = nil
		}
		_, err = ledger.PutOwnerGrant(ctx, uid, grant, now-1)
		check(err)
		tx, err := writer.Begin(ctx)
		check(err)
		defer tx.Rollback(t.Context())
		wrong := terms
		if funded {
			wrong.LedgerKey = uid + "-other"
			_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "funded:"+wrong.LedgerKey)
			check(err)
		} else {
			wrong.Rail = "prepaid_balance"
		}
		// Record acquires the metering lock until its transaction commits.
		applied, err := NewPostgresUsageLedger(tx, schema).Record(ctx, ev)
		check(err)
		if !applied {
			t.Fatal("charge not applied")
		}
		short, stop := context.WithTimeout(ctx, 2*time.Second)
		_, err = ledger.ResetAllowance(short, uid, wrong, func() int64 { return now })
		stop()
		if !errors.Is(err, ErrResetConflict) {
			t.Fatalf("mismatched terms should conflict before metering lock: %v", err)
		}
		pid := int32(reader.PgConn().PID())
		var clock atomic.Int64
		clock.Store(now - model.ModelBrokerUsageWindowMs)
		var receipt Receipt
		done := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			var e error
			receipt, e = ledger.ResetAllowance(ctx, uid, terms, clock.Load)
			done <- e
		}()
		defer func() { cancel(); <-finished }()
		// Observe the actual advisory wait before committing the first charge.
		for {
			select {
			case e := <-done:
				t.Fatalf("reset bypassed %s lock: %v", key, e)
			case <-time.After(10 * time.Millisecond):
			}
			var blocked bool
			check(tx.QueryRow(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1)) AND EXISTS (SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)", pid).Scan(&blocked))
			if blocked {
				break
			}
		}
		// A resolution arriving before the reset commits must wait for the
		// same grant lock and report that reset, never cancel a live request.
		resolverPID := int32(resolver.PgConn().PID())
		var original Receipt
		resolved := make(chan error, 1)
		resolvingDone := make(chan struct{})
		go func(input ResetTerms) {
			defer close(resolvingDone)
			var e error
			original, e = NewPostgresUsageLedger(resolver, schema).ResolveAllowanceReset(ctx, uid, input)
			resolved <- e
		}(terms)
		defer func() { cancel(); <-resolvingDone }()
		for {
			select {
			case e := <-resolved:
				t.Fatalf("resolution overtook reset: %v", e)
			case <-time.After(10 * time.Millisecond):
			}
			var waiting bool
			check(tx.QueryRow(ctx, "SELECT $1::int = ANY(pg_blocking_pids($2))", pid, resolverPID).Scan(&waiting))
			if waiting {
				break
			}
		}
		clock.Store(now)
		check(tx.Commit(ctx))
		check(<-done)
		check(<-resolved)
		if original != receipt {
			t.Fatal("committed reset lost", original)
		}
		abandoned := terms
		abandoned.RequestID = "7b0e1c1e-5f0a-4c7e-9a43-2f6f2f0b8a11"
		for range 2 {
			decision, err := ledger.ResolveAllowanceReset(ctx, uid, abandoned)
			check(err)
			if !decision.Canceled {
				t.Fatal("missing cancellation")
			}
			if _, err = ledger.ResetAllowance(ctx, uid, abandoned, clock.Load); !errors.Is(err, ErrResetConflict) {
				t.Fatal("delayed reset applied", err)
			}
		}
		// A pre-cancellation Broker ignores unknown receipt fields. Its
		// replay decision depends solely on equality of stored and submitted
		// terms. Exercise that contract on the actual persisted JSON.
		legacyMatches := func(in ResetTerms) bool {
			var stored ResetTerms
			check(reader.QueryRow(ctx, "SELECT terms FROM "+schema+".model_broker_allowance_resets WHERE owner_uid=$1 AND request_id=$2", uid, in.RequestID).Scan(&stored))
			return stored == in
		}
		if !legacyMatches(terms) || legacyMatches(abandoned) {
			t.Fatal("legacy reader misclassified a reset decision")
		}
		other := abandoned
		other.Actor = "another"
		if _, e := ledger.ResolveAllowanceReset(ctx, uid, other); !errors.Is(e, ErrResetConflict) {
			t.Fatal("cancellation did not bind actor", e)
		}
		if receipt.ResetAt != now {
			t.Fatal("sampled clock before lock", receipt)
		}
		if funded {
			row, e := ledger.ReadFundedBudgetLedger(ctx, uid)
			check(e)
			if receipt.Spent != 0.5 || row.ResetFloorUsd != 2.5 || row.ChargeUsd != 0.5 {
				t.Fatal(receipt, row)
			}
		} else {
			s, e := ledger.ReadOwnerUsageSummary(ctx, uid, now)
			check(e)
			if receipt.WindowCharge != 0.5 || receipt.WeekCharge != 0.5 || s.Window.ChargeUsd != 0 || s.Week.ChargeUsd != 0 {
				t.Fatal(receipt, s)
			}
		}
		// Reverse the order. A charge started after the reset owns its locks
		// must remain visible when the reset commits.
		terms.RequestID = "first"
		ev.EventID += "-later"
		writerPID := int32(writer.PgConn().PID())
		later := make(chan error, 1)
		_, err = ledger.ResetAllowance(ctx, uid, terms, func() int64 {
			go func() {
				ok, e := NewPostgresUsageLedger(writer, schema).Record(ctx, ev)
				if e == nil && !ok {
					e = errors.New("later charge not recorded")
				}
				later <- e
			}()
			for {
				select {
				case e := <-later:
					t.Fatalf("charge bypassed reset: %v", e)
				case <-time.After(10 * time.Millisecond):
				}
				var waiting bool
				check(reader.QueryRow(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", writerPID).Scan(&waiting))
				if waiting {
					return now + 1
				}
			}
		})
		check(err)
		check(<-later)
		if funded {
			row, e := ledger.ReadFundedBudgetLedger(ctx, uid)
			check(e)
			if row.ChargeUsd != 1 || row.ResetFloorUsd != 2.5 {
				t.Fatal("unexpected later funded charge", row)
			}
		} else {
			s, e := ledger.ReadOwnerUsageSummary(ctx, uid, now+1)
			check(e)
			if s.Window.ChargeUsd != 0.5 || s.Week.ChargeUsd != 0.5 {
				t.Fatal("unexpected later charge", s)
			}
		}

	}
}
