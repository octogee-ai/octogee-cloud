package provisioner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

// Model a context-aware local reader (the SQLite fallback invokes Node)
// and a temporary contention failure before the first successful read.
type pendingBirthRead struct {
	runtimerestore.AnchorOps
	busy bool
}

func (r *pendingBirthRead) ReadPostgresAgentAnchor(ctx context.Context, path string) (*runtimerestore.PostgresAnchor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.busy {
		r.busy = false
		return nil, unix.EAGAIN
	}
	return r.AnchorOps.ReadPostgresAgentAnchor(ctx, path)
}

func TestPostgresProjectBirthRejectsRetainedStoreAndSurvivesRestart(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN to run against disposable PostgreSQL")
	}
	ctx := t.Context()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer db.Close(ctx)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store := func(n int) fleetbroker.AgentAnchor {
		t.Helper()
		a := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-app1-coach", Schema: fmt.Sprintf("birth_%d_%d", db.PgConn().PID(), n), StoreID: fmt.Sprintf("11111111-1111-4111-8111-%012d", n)}
		_, err := db.Exec(ctx, "CREATE SCHEMA "+a.Schema+";CREATE TABLE "+a.Schema+".openclaw_schema_meta(store text,store_id text);CREATE TABLE "+a.Schema+".schema_meta(meta_key text,agent_id text)")
		must(err)
		_, err = db.Exec(ctx, "INSERT INTO "+a.Schema+".openclaw_schema_meta VALUES('agent',$1)", a.StoreID)
		must(err)
		_, err = db.Exec(ctx, "INSERT INTO "+a.Schema+".schema_meta VALUES('primary',$1)", a.AgentID)
		must(err)
		return a
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	restart := func() *LifecycleService {
		return &LifecycleService{mountAnchorOps: runtimerestore.NodeAnchorOps{LookupEnv: func(k string) string {
			if k == "OPENCLAW_AGENT_STORE_DSN" {
				return dsn
			}
			return ""
		}}}
	}
	const agent = "octogee-alice-proj-app1-coach"
	token := "token"
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "u1", ProjectAgents: []BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, StoreGeneration: "current"}}}
	check := func(root string, a fleetbroker.AgentAnchor, want string) {
		t.Helper()
		l := restart()
		must(runtimerestore.VerifyAgentAnchorInPostgres(ctx, l.mountAnchorOps, a))
		got, err := l.projectStoreBirths(ctx, root, snap, []fleetbroker.AgentAnchor{a}, nil)
		must(err)
		if got[a.StoreID] != want {
			t.Fatalf("proof for %s = %q want %q", a.Schema, got[a.StoreID], want)
		}
	}
	write := func(path string, a fleetbroker.AgentAnchor) {
		t.Helper()
		must(restart().mountAnchorOps.WriteAnchorTempFile(ctx, path, runtimerestore.PostgresAnchor{Schema: a.Schema, StoreID: a.StoreID}))
	}
	old := store(1)
	defer db.Exec(ctx, "DROP SCHEMA "+old.Schema+" CASCADE")
	fresh := store(2)
	defer db.Exec(ctx, "DROP SCHEMA "+fresh.Schema+" CASCADE")
	path := runtimerestore.AgentStorePath(root, agent)
	// A generation interrupted before initialization never owns the canonical file.
	stopped := restart()
	stopped.birthInit = func(_ context.Context, dir, id string) error {
		must(os.WriteFile(filepath.Join(dir, filepath.Base(path)), nil, 0600))
		return context.Canceled
	}
	if err := stopped.stageProjectBirth(ctx, path, agent, "previous", ctx.Err); !errors.Is(err, context.Canceled) || !untouchedProjectStore(path) {
		t.Fatal("unsealed file published")
	}
	starts := 0
	stage := func(root string, current func() error) error {
		l := restart()
		l.birthInit = func(_ context.Context, dir, id string) error {
			starts++
			write(filepath.Join(dir, filepath.Base(path)), fresh)
			return nil
		}
		return l.stageProjectBirth(ctx, runtimerestore.AgentStorePath(root, agent), agent, "current", current)
	}
	for _, interrupted := range []string{"empty", "unsealed"} {
		t.Run(interrupted, func(t *testing.T) {
			other := t.TempDir()
			dest := runtimerestore.AgentStorePath(other, agent)
			private := filepath.Join(filepath.Dir(dest), fmt.Sprintf(".octogee-birth-%x", sha256.Sum256([]byte("current"))))
			must(os.MkdirAll(private, 0700))
			if interrupted == "unsealed" {
				candidate := filepath.Join(private, filepath.Base(dest))
				write(candidate, old)
				if err := stage(other, ctx.Err); err == nil || !untouchedProjectStore(dest) {
					t.Fatal("unsealed candidate silently ignored or published")
				}
				if _, err := os.Stat(candidate); err != nil {
					t.Fatal("lost evidence", err)
				}
				return
			}
			lock, err := os.Open(private)
			must(err)
			defer lock.Close()
			must(unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
			if err := stage(other, ctx.Err); err == nil || !untouchedProjectStore(dest) {
				t.Error("active initializer was not protected")
			}
			must(lock.Close())
			must(stage(other, ctx.Err))
			if untouchedProjectStore(dest) {
				t.Fatal("empty interrupted directory blocked restart")
			}
			check(other, fresh, "current")
		})
	}
	starts = 0
	// A failed generation recheck leaves a sealed result for the next process.
	if err := stage(root, func() error { return staleSource }); !errors.Is(err, staleSource) || !untouchedProjectStore(path) {
		t.Fatal("publication after owner drift")
	}
	must(stage(root, ctx.Err))
	must(stage(root, ctx.Err))
	if starts != 1 {
		t.Fatal("retry initialized a duplicate store")
	}
	check(root, fresh, "current")
	check(root, old, "")
	// A clean native close can precede CLI timeout. A restart can verify
	// that committed anchor without creating another PostgreSQL store.
	timeoutRoot := filepath.Join(root, "timeout")
	timeoutPath := runtimerestore.AgentStorePath(timeoutRoot, agent)
	timed := restart()
	timed.birthInit = func(_ context.Context, dir, id string) error {
		write(filepath.Join(dir, filepath.Base(path)), fresh)
		return context.DeadlineExceeded
	}
	if err := timed.stageProjectBirth(ctx, timeoutPath, agent, "current", ctx.Err); !errors.Is(err, context.DeadlineExceeded) || !untouchedProjectStore(timeoutPath) {
		t.Fatal("failed CLI published")
	}
	must(stage(timeoutRoot, ctx.Err))
	if starts != 1 {
		t.Fatal("reallocated the committed anchor after a timeout")
	}
	check(timeoutRoot, fresh, "current")

	for _, phase := range []string{"cancel-after-write", "temporary-read", "cancel-before-publish"} {
		t.Run(phase, func(t *testing.T) {
			candidateRoot := filepath.Join(root, phase)
			dest := runtimerestore.AgentStorePath(candidateRoot, agent)
			mount, cancel := context.WithCancel(ctx)
			defer cancel()
			service := restart()
			service.mountAnchorOps = &pendingBirthRead{AnchorOps: service.mountAnchorOps, busy: phase == "temporary-read"}
			service.birthInit = func(_ context.Context, dir, id string) error {
				write(filepath.Join(dir, filepath.Base(path)), fresh)
				if phase == "cancel-after-write" {
					cancel()
				}
				return nil
			}
			err := service.stageProjectBirth(mount, dest, agent, "current", func() error {
				if phase == "cancel-before-publish" {
					cancel()
				}
				return nil
			})
			if phase == "temporary-read" {
				if err != nil || untouchedProjectStore(dest) {
					t.Fatalf("transient anchor read left the store unavailable: %v", err)
				}
			} else {
				if !untouchedProjectStore(dest) {
					t.Fatal("published despite cancellation")
				}
				if !errors.Is(err, context.Canceled) {
					t.Errorf("missing mount cancellation: %v", err)
				}
			}
			prior := starts
			if err := stage(candidateRoot, ctx.Err); err != nil {
				t.Fatalf("committed anchor could not resume: %v", err)
			}
			if starts != prior {
				t.Fatal("initialized again after committed anchor")
			}
			check(candidateRoot, fresh, "current")
		})
	}

	// The previous creator may replace by rename or write into the same inode.
	oldPath := filepath.Join(root, "retired")
	write(oldPath, old)
	oldBytes, err := os.ReadFile(oldPath)
	must(err)
	for _, inplace := range []bool{false, true} {
		other := filepath.Join(root, fmt.Sprint("late-", inplace))
		must(stage(other, ctx.Err))
		otherPath := runtimerestore.AgentStorePath(other, agent)
		if inplace {
			must(os.WriteFile(otherPath, oldBytes, 0600))
		} else {
			must(os.Rename(oldPath, otherPath))
		}
		must(stage(other, ctx.Err))
		check(other, old, "")
		retained, err := restart().mountAnchorOps.ReadPostgresAgentAnchor(ctx, otherPath)
		must(err)
		if retained == nil || retained.StoreID != old.StoreID {
			t.Fatal("replaced retained anchor")
		}
	}
	// The no-replace operation never clobbers a competing file.
	racing := filepath.Join(root, "racing")
	competing := runtimerestore.AgentStorePath(racing, agent)
	if err := stage(racing, func() error { write(competing, old); return nil }); err == nil {
		t.Fatal("concurrent file was overwritten")
	}
	check(racing, old, "")
	must(unix.Setxattr(path, birthAttr, []byte("current"), 0))
	check(root, fresh, "")
	must(unix.Removexattr(path, birthAttr))
	must(stage(root, ctx.Err))
	check(root, fresh, "")

	// After rehydration a verified broker registration is sufficient without
	// a local receipt. A mismatched recorded identity is never sufficient.
	for _, isolated := range []bool{false, true} {
		l := restart()
		l.Isolated = isolated
		l.LookupEnv = func(k string) string {
			if k == "OPENCLAW_STATE_DIR" {
				return root
			}
			return ""
		}
		current, err := l.projectRoster(ctx, snap, fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{fresh}}, true)
		must(err)
		if !current.ProjectAgents[0].Active() {
			t.Fatal("recorded restore was quarantined")
		}
		mismatch, err := l.projectRoster(ctx, snap, fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{old}}, true)
		must(err)
		if mismatch.ProjectAgents[0].Active() {
			t.Fatal("wrong store admitted on restore")
		}
		if _, err := l.projectRoster(ctx, snap, fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{old}}, false); err == nil {
			t.Fatal("mismatched identity passed final mount check")
		}
	}
}
