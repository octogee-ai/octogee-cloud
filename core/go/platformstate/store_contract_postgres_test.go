package platformstate

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresStoreContracts(t *testing.T) {
	db, cleanup := openTestPool(t, "go_store_contracts")
	defer cleanup()
	t.Run("fences", func(t *testing.T) {
		ctx := t.Context()
		const uid = "store-user"
		if err := db.Users.Create(ctx, NewUserRecord{UID: uid, CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
		current := map[string]any{"operationId": "pending"}
		for _, absent := range []any{map[string]any(nil), []any(nil), (*string)(nil), "absent"} {
			if err := db.Users.SetFence(ctx, uid, "computerRecovery", current, absent); err != nil {
				t.Fatalf("%T absent: %v", absent, err)
			}
			var mismatch *FenceMismatchError
			if err := db.Users.SetFence(ctx, uid, "computerRecovery", nil, absent); !errors.As(err, &mismatch) {
				t.Fatalf("%T overwrote existing fence: %v", absent, err)
			}
			if err := db.Users.SetFence(ctx, uid, "computerRecovery", nil, current); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("retention", func(t *testing.T) {
		ctx := t.Context()
		for _, status := range []string{"succeeded", "failed", "rolled-back"} {
			doc := map[string]any{"id": status, "kind": "rollout", "status": status, "createdAt": 1, "completedAt": 2000, "createdBy": "ci", "input": map[string]any{}}
			if err := db.Journal.CreateOperation(ctx, doc); err != nil {
				t.Fatal(err)
			}
			check := func(want int64) {
				t.Helper()
				op, err := db.Journal.GetOperation(ctx, status)
				if err != nil || op == nil {
					t.Fatal(err)
				}
				if want == 0 && op.ExpireAt != nil || want > 0 && (op.ExpireAt == nil || *op.ExpireAt != want) {
					t.Fatalf("%s expiry %v, want %d", status, op.ExpireAt, want)
				}
			}
			const retention = int64(30 * 24 * time.Hour / time.Millisecond)
			check(2000 + retention)
			if err := db.Journal.PatchOperation(ctx, status, map[string]any{"status": "pending", "completedAt": nil}, nil); err != nil {
				t.Fatal(err)
			}
			check(0)
			if err := db.Journal.PatchOperation(ctx, status, map[string]any{"status": status, "completedAt": int64(3000)}, nil); err != nil {
				t.Fatal(err)
			}
			check(3000 + retention)
		}
	})
	t.Run("transaction", func(t *testing.T) { testRowFailures(t, db) })
	t.Run("watches", func(t *testing.T) { testMultiplexedWatch(t, db) })
}

func testRowFailures(t *testing.T, db *Store) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var attempts atomic.Int32
	ready := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	results := make(chan error, 2)
	for i := range 2 {
		go func() {
			results <- WithTransaction(ctx, db.pool, db.schema, db.retry, TransactionOptions{Label: "deadlock"}, func(s Session) error {
				attempts.Add(1)
				if s.(*TxSession).Attempt() > 1 {
					return nil
				}
				var id int
				err := s.QueryRow(ctx, "first", "SELECT $1::int FROM pg_advisory_xact_lock(7612,$1)", i).Scan(&id)
				close(ready[i])
				if err != nil {
					return err
				}
				select {
				case <-ready[1-i]:
				case <-ctx.Done():
					return ctx.Err()
				}
				// The victim's first 40P01 is swallowed. A following read
				// can see only 25P02, which is not itself retryable.
				_ = s.QueryRow(ctx, "second", "SELECT $1::int FROM pg_advisory_xact_lock(7612,$1)", 1-i).Scan(&id)
				return s.QueryRow(ctx, "after", "SELECT 1").Scan(&id)
			})
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if attempts.Load() != 3 {
		t.Errorf("expected exactly one deadlock retry, got %d attempts", attempts.Load())
	}
	for _, raw := range []bool{false, true} {
		err := WithTransaction(ctx, db.pool, db.schema, db.retry, TransactionOptions{Label: "iteration"}, func(s Session) error {
			const sql = "SELECT 1/(2-n) FROM generate_series(1,2) AS n"
			var rows pgx.Rows
			var err error
			if raw {
				rows, err = s.QueryRaw(ctx, sql)
			} else {
				rows, err = s.Query(ctx, "read", sql)
			}
			if err == nil {
				for rows.Next() {
				}
			}
			return nil
		})
		if SQLState(err) != "22012" {
			t.Errorf("raw=%v lost first failure: %v", raw, err)
		}
	}
	err := WithTransaction(ctx, db.pool, db.schema, db.retry, TransactionOptions{Label: "missing"}, func(s Session) error {
		var n int
		if !errors.Is(s.QueryRow(ctx, "missing", "SELECT 1 WHERE FALSE").Scan(&n), pgx.ErrNoRows) {
			return errors.New("missing row expected")
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}

func testMultiplexedWatch(t *testing.T, db *Store) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cfg := db.pool.Config()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	app := "go-watch-" + MintOperationID()
	cfg.ConnConfig.RuntimeParams["application_name"] = app
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	subs := make([]*WatchSubscription, 12)
	for i := range subs {
		sub, err := Watch(ctx, pool, db.schema, WatchRequest{Aggregate: "operations", Filter: map[string]any{"statuses": []string{"pending"}}}, WatchOptions{PollInterval: 200 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		subs[i] = sub
	}
	read := func(sub *WatchSubscription, kind WatchEventKind) {
		t.Helper()
		select {
		case ev := <-sub.Events:
			if ev.Kind != kind {
				t.Fatalf("expected %s, got %s", kind, ev.Kind)
			}
		case err := <-sub.Errors:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatalf("watch starved single-connection pool waiting for %s", kind)
		}
	}
	for _, sub := range subs {
		read(sub, WatchEventSnapshot)
	}
	subs[0].Close()
	writer := NewStore(StoreOptions{Pool: pool, Schema: db.schema})
	err = writer.Journal.CreateOperation(ctx, map[string]any{"id": "notify", "kind": "rollout", "status": "pending", "createdAt": 1, "createdBy": "ci", "input": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range subs[1:] {
		read(sub, WatchEventChanges)
	}
	var listeners int
	err = db.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1 AND query LIKE 'LISTEN %'`, app).Scan(&listeners)
	if err != nil || listeners != 1 {
		t.Fatalf("%v listeners=%d", err, listeners)
	}
	for _, sub := range subs[1:] {
		sub.Close()
	}
	// Cancelling an in-flight poll can leave pgx destroying its connection
	// asynchronously. Prove the sole query slot is reusable within the deadline.
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("single-connection pool unavailable after closing watches: %v", err)
	}
}

func TestWatchNotificationRouting(t *testing.T) {
	t.Parallel()
	a, b, c := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1)
	l := listener{watches: map[chan struct{}]string{a: "gateways", b: "operations", c: "operations"}}
	l.notify("operations")
	l.notify("operations")
	if len(a) != 0 || len(b) != 1 || len(c) != 1 {
		t.Fatal("wrong aggregate or duplicate wake")
	}
	<-b
	l.notify("")
	if len(a) != 1 || len(b) != 1 || len(c) != 1 {
		t.Fatal("reconnect did not wake all watches")
	}
}
