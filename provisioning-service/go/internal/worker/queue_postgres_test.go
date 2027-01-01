package worker_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/resources"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/worker"
)

const (
	owner     = "owner"
	heldToken = "held-token"
)

type queueFixture struct {
	db    *store.Database
	store *store.ProvisioningStore
	queue *worker.WorkQueue
}

func newQueueFixture(t *testing.T) *queueFixture {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	conn, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	password := conn.Password
	if password == "" {
		password = "unused"
	}
	log := logger.NewWithWriters("test", logger.LevelError, io.Discard, io.Discard)
	schema := "queue_test_" + strings.ToLower(rand.Text())
	db, err := store.OpenDatabase(t.Context(), config.DatabaseSettings{
		Host: conn.Host, Port: int(conn.Port), Database: conn.Database, User: conn.User, Password: password,
		SSLMode: config.SSLModeDisable, PoolMax: 4,
	}, schema, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	if _, _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return &queueFixture{
		db:    db,
		store: store.NewProvisioningStore(db, time.Hour),
		queue: worker.NewWorkQueue(db, worker.QueueOptions{Holder: "replica", Log: log, Random: func() float64 { return 0.5 }}),
	}
}

func (f *queueFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.db.Pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

type workRow struct {
	State    string
	Attempts int
	Dirty    bool
	KeysOnly bool
}

type storedWork struct {
	workRow
	token        *string
	due, lease   time.Duration
	version      int64
	reason       *string
	succeeded    bool
	history      int
	latestResult string
}

func (f *queueFixture) read(t *testing.T) storedWork {
	t.Helper()
	var s storedWork
	var due, lease float64
	err := f.db.Pool.QueryRow(t.Context(), `SELECT w.state, w.attempts, w.dirty, w.keys_only, w.lease_token,
		extract(epoch FROM w.due_at - now())::float8, coalesce(extract(epoch FROM w.lease_expires_at - now()), 0)::float8,
		p.resource_version, w.last_error_reason, w.last_success_at IS NOT NULL,
		(SELECT count(*) FROM `+f.db.Table("attempts")+` a WHERE a.uid = w.uid),
		coalesce((SELECT result FROM `+f.db.Table("attempts")+` a WHERE a.uid = w.uid ORDER BY id DESC LIMIT 1), '')
		FROM `+f.db.Table("provisioning_work")+` w JOIN `+f.db.Table("provisionings")+` p USING (uid) WHERE uid = $1`, owner).
		Scan(&s.State, &s.Attempts, &s.Dirty, &s.KeysOnly, &s.token, &due, &lease, &s.version, &s.reason, &s.succeeded, &s.history, &s.latestResult)
	if err != nil {
		t.Fatal(err)
	}
	s.due, s.lease = time.Duration(due*float64(time.Second)), time.Duration(lease*float64(time.Second))
	return s
}

// seed replaces the only user with one whose work row is in the given state.
// The offset ages due_at, or the lease when the row is running.
func (f *queueFixture) seed(t *testing.T, row workRow, offset time.Duration, withKey bool) {
	t.Helper()
	f.exec(t, "DELETE FROM "+f.db.Table("provisionings"))
	if _, _, err := f.store.Put(t.Context(), owner, types.UserProvisioningSpec{Slug: owner, Email: "owner@example.com"}, 1, nil); err != nil {
		t.Fatal(err)
	}
	if withKey {
		holder, err := resources.ParseGitKeyHolder("gw-1/pod-a")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.store.PutGitKey(t.Context(), owner, holder, types.GitKeySpec{PublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA gw-1"}); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(t, `UPDATE `+f.db.Table("provisioning_work")+` SET state = $2, attempts = $3, dirty = $4, keys_only = $5,
		due_at = now() + make_interval(secs => $6),
		lease_holder = CASE WHEN $2 = 'running' THEN 'other' END,
		lease_token = CASE WHEN $2 = 'running' THEN $7 END,
		lease_expires_at = CASE WHEN $2 = 'running' THEN now() + make_interval(secs => $6) END
		WHERE uid = $1`, owner, row.State, row.Attempts, row.Dirty, row.KeysOnly, offset.Seconds(), heldToken)
}

func within(got, want, elapsed time.Duration) bool {
	const rounding = 5 * time.Millisecond
	return got <= want+rounding && got >= want-elapsed-rounding
}

func TestPostgresQueueClaimTransitions(t *testing.T) {
	f := newQueueFixture(t)
	const (
		past   = -time.Second
		future = time.Hour
	)
	for _, tc := range []struct {
		name     string
		before   workRow
		offset   time.Duration
		key      bool
		claimed  bool
		takeover bool
		after    workRow
		history  string
	}{
		{name: "queued and due", before: workRow{State: "queued", Attempts: 3, Dirty: true}, offset: past, claimed: true, after: workRow{State: "running", Attempts: 3}},
		{name: "queued for later", before: workRow{State: "queued"}, offset: future},
		{name: "retry due", before: workRow{State: "retrying", Attempts: 11}, offset: past, claimed: true, after: workRow{State: "running", Attempts: 11}},
		{name: "retry waiting", before: workRow{State: "retrying", Attempts: 1}, offset: future},
		{name: "resync due", before: workRow{State: "idle"}, offset: past, claimed: true, after: workRow{State: "running"}},
		{name: "resync waiting", before: workRow{State: "idle"}, offset: future},
		{name: "live lease", before: workRow{State: "running", Attempts: 2}, offset: 5 * time.Second},
		{name: "expired lease", before: workRow{State: "running", Dirty: true}, offset: past, claimed: true, takeover: true, after: workRow{State: "running", Attempts: 1}},
		{name: "expired lease, last attempt", before: workRow{State: "running", Attempts: 10}, offset: past, claimed: true, takeover: true, after: workRow{State: "running", Attempts: 11}},
		{name: "expired lease, attempts used up", before: workRow{State: "running", Attempts: 11, Dirty: true}, offset: past, after: workRow{State: "parked", Attempts: 12}, history: "parked"},
		{name: "expired key lease ignores the attempt limit", before: workRow{State: "running", Attempts: 11, Dirty: true, KeysOnly: true}, offset: past, claimed: true, takeover: true, after: workRow{State: "running", Attempts: 11, Dirty: true, KeysOnly: true}},
		{name: "parked", before: workRow{State: "parked", Attempts: 12}, offset: past},
		{name: "parked with an unregistered key", before: workRow{State: "parked", Attempts: 12}, offset: future, key: true, claimed: true, after: workRow{State: "running", Attempts: 12, KeysOnly: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.seed(t, tc.before, tc.offset, tc.key)
			before := f.read(t)
			started := time.Now()
			claims, err := f.queue.Claim(t.Context(), 4)
			if err != nil {
				t.Fatal(err)
			}
			got := f.read(t)
			elapsed := time.Since(started)

			want := tc.after
			changed := want != workRow{}
			if !changed {
				want = tc.before
			}
			if got.workRow != want || (got.version > before.version) != changed || got.latestResult != tc.history {
				t.Fatalf("stored %+v, want %+v (changed %v, history %q)", got, want, changed, tc.history)
			}
			if !tc.claimed {
				if len(claims) != 0 {
					t.Fatalf("claimed %+v", claims)
				}
				if changed && got.token != nil {
					t.Fatal("parked work still holds a lease")
				}
				if !changed && tc.before.State == "running" && (got.token == nil || *got.token != heldToken) {
					t.Fatal("a live lease changed hands")
				}
				return
			}
			if len(claims) != 1 || claims[0].UID != owner || claims[0].Takeover != tc.takeover || claims[0].KeysOnly != want.KeysOnly {
				t.Fatalf("claims %+v", claims)
			}
			if got.token == nil || *got.token != claims[0].LeaseToken || *got.token == heldToken || !within(got.lease, time.Minute, elapsed) {
				t.Fatalf("lease %v expires in %s", got.token, got.lease)
			}
			if again, err := f.queue.Claim(t.Context(), 4); err != nil || len(again) != 0 {
				t.Fatalf("claimed twice: %+v, %v", again, err)
			}
		})
	}
}

func TestPostgresQueueFinishTransitions(t *testing.T) {
	f := newQueueFixture(t)
	succeeded := worker.AttemptOutcome{Succeeded: true}
	transient := worker.AttemptOutcome{ErrorKind: hosts.HostErrorTransient, Reason: "ChatUserFailed", Message: "busy"}
	terminal := worker.AttemptOutcome{ErrorKind: hosts.HostErrorTerminal, Reason: "ChatUserFailed", Message: "refused"}
	const running = "running"
	for _, tc := range []struct {
		name     string
		before   workRow
		keyRetry time.Duration
		outcome  *worker.AttemptOutcome
		after    workRow
		delay    time.Duration
		history  string
	}{
		{name: "success", before: workRow{State: running, Attempts: 7}, outcome: &succeeded, after: workRow{State: "idle"}, delay: 6 * time.Hour, history: "succeeded"},
		{name: "success, key retry sooner", before: workRow{State: running}, keyRetry: 90 * time.Second, outcome: &succeeded, after: workRow{State: "idle"}, delay: 90 * time.Second, history: "succeeded"},
		{name: "success, spec changed meanwhile", before: workRow{State: running, Dirty: true}, outcome: &succeeded, after: workRow{State: "queued"}, history: "succeeded"},
		{name: "first transient failure", before: workRow{State: running}, outcome: &transient, after: workRow{State: "retrying", Attempts: 1}, delay: 5 * time.Second, history: "failed"},
		{name: "eleventh transient failure", before: workRow{State: running, Attempts: 10}, outcome: &transient, after: workRow{State: "retrying", Attempts: 11}, delay: 10 * time.Minute, history: "failed"},
		{name: "twelfth transient failure", before: workRow{State: running, Attempts: 11}, outcome: &transient, after: workRow{State: "parked", Attempts: 12}, history: "parked"},
		{name: "twelfth transient failure, spec changed meanwhile", before: workRow{State: running, Attempts: 11, Dirty: true}, outcome: &transient, after: workRow{State: "queued"}, history: "failed"},
		{name: "terminal failure", before: workRow{State: running}, outcome: &terminal, after: workRow{State: "parked", Attempts: 1}, history: "parked"},
		{name: "terminal failure, spec changed meanwhile", before: workRow{State: running, Dirty: true}, outcome: &terminal, after: workRow{State: "queued"}, history: "failed"},
		{name: "keys only", before: workRow{State: running, Attempts: 12, KeysOnly: true}, after: workRow{State: "parked", Attempts: 12}, delay: 6 * time.Hour},
		{name: "keys only, retry sooner than the floor", before: workRow{State: running, Attempts: 12, KeysOnly: true}, keyRetry: time.Second, after: workRow{State: "parked", Attempts: 12}, delay: time.Minute},
		{name: "keys only, spec changed meanwhile", before: workRow{State: running, Attempts: 12, KeysOnly: true, Dirty: true}, after: workRow{State: "queued"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.seed(t, tc.before, time.Minute, tc.keyRetry > 0)
			started := time.Now()
			if tc.keyRetry > 0 {
				f.exec(t, `UPDATE `+f.db.Table("git_keys")+` SET retry_after = now() + make_interval(secs => $1)`, tc.keyRetry.Seconds())
			}
			before := f.read(t)
			finish := func(token string) (worker.FinishResult, error) {
				if tc.outcome == nil {
					return f.queue.FinishParkedKeys(t.Context(), owner, token)
				}
				return f.queue.Finish(t.Context(), owner, token, worker.FinishInput{
					Generation: 1, Conditions: []types.ProvisioningCondition{}, Outcome: *tc.outcome,
					Attempt: worker.FinishAttemptRecord{Generation: 1, StartedAt: started, FinishedAt: started},
				})
			}

			var lost *store.LeaseLostError
			if _, err := finish("stale-token"); !errors.As(err, &lost) {
				t.Fatalf("a stale token finished the work: %v", err)
			}
			if got := f.read(t); got.workRow != before.workRow || got.version != before.version || got.history != 0 {
				t.Fatalf("a stale token changed the work: %+v", got)
			}

			result, err := finish(heldToken)
			if err != nil {
				t.Fatal(err)
			}
			got := f.read(t)
			if got.workRow != tc.after || result != (worker.FinishResult{State: tc.after.State, Attempts: tc.after.Attempts}) {
				t.Fatalf("stored %+v, returned %+v, want %+v", got.workRow, result, tc.after)
			}
			if !within(got.due, tc.delay, time.Since(started)) || got.token != nil || got.version <= before.version || got.latestResult != tc.history {
				t.Fatalf("due in %s, want %s; stored %+v", got.due, tc.delay, got)
			}
			failed := tc.outcome != nil && !tc.outcome.Succeeded
			if (got.reason != nil && *got.reason == "ChatUserFailed") != failed || got.succeeded != (tc.outcome == &succeeded) {
				t.Fatalf("reason %v, succeeded %v", got.reason, got.succeeded)
			}
			if _, err := finish(heldToken); !errors.As(err, &lost) {
				t.Fatalf("finished twice: %v", err)
			}
		})
	}
}

func TestPostgresQueueLeaseHolderOnly(t *testing.T) {
	f := newQueueFixture(t)
	for _, tc := range []struct {
		name, state, uid, token string
		held                    bool
	}{
		{name: "held", state: "running", uid: owner, token: heldToken, held: true},
		{name: "another token", state: "running", uid: owner, token: "stale-token"},
		{name: "work no longer running", state: "queued", uid: owner, token: heldToken},
		{name: "deleted user", state: "running", uid: "deleted", token: heldToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.seed(t, workRow{State: tc.state}, 5*time.Second, false)
			if tc.state != "running" {
				f.exec(t, `UPDATE `+f.db.Table("provisioning_work")+` SET lease_token = $1`, tc.token)
			}
			ran := false
			err := f.queue.Fenced(t.Context(), tc.uid, tc.token, func(pgx.Tx, func() (int64, error)) error {
				ran = true
				return nil
			})
			var lost *store.LeaseLostError
			if ran != tc.held || errors.As(err, &lost) == tc.held || (tc.held && err != nil) {
				t.Fatalf("fenced write ran %v, %v", ran, err)
			}
			started := time.Now()
			extended, err := f.queue.Heartbeat(t.Context(), tc.uid, tc.token)
			if err != nil || extended != tc.held {
				t.Fatalf("heartbeat %v, %v", extended, err)
			}
			if got := f.read(t).lease; within(got, time.Minute, time.Since(started)) != tc.held {
				t.Fatalf("lease expires in %s", got)
			}
		})
	}
}

func TestPostgresAttemptHistoryKeepsTheNewestFifty(t *testing.T) {
	f := newQueueFixture(t)
	f.seed(t, workRow{State: "queued"}, 0, false)
	record := func(uid string, generation int) {
		t.Helper()
		if err := f.queue.RecordLeaseLost(t.Context(), uid, worker.FinishAttemptRecord{Generation: generation}); err != nil {
			t.Fatal(err)
		}
	}
	for generation := range 53 {
		record(owner, generation)
	}
	record("deleted", 1)
	var count, oldest, newest int
	if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(*), min(generation), max(generation) FROM `+f.db.Table("attempts")+` WHERE result = 'lease-lost'`).Scan(&count, &oldest, &newest); err != nil {
		t.Fatal(err)
	}
	if count != 50 || oldest != 3 || newest != 52 {
		t.Fatalf("kept %d attempts, generations %d to %d", count, oldest, newest)
	}
}
