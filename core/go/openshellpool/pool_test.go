package openshellpool_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

var (
	start   = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	job     = pool.Resources{MilliCPU: 500, MemoryMiB: 1024, Tasks: 512, DiskMiB: 1024, Inodes: 5000, Slots: 1}
	twoJobs = pool.Resources{MilliCPU: 1000, MemoryMiB: 2048, Tasks: 1024, DiskMiB: 2048, Inodes: 10000, Slots: 2}
)

func request(id string) pool.Command {
	return pool.Command{Op: "reserve", PlacementID: id, TenantID: "tenant-a", BuilderID: "builder-a", GatewayID: "shared-abc", AgentID: "octogee-" + id + "-coach", Epoch: 1, Region: "us-central1", Resources: job}
}

func register(id string, r pool.Resources) pool.Command {
	return pool.Command{Op: "register", WorkerID: id, Realm: "api-" + id, Region: "us-central1", Resources: r}
}

func target(op string, p *pool.Placement) pool.Command {
	return pool.Command{Op: op, WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch}
}

func verify(p *pool.Placement) pool.Command {
	c := target("verify", p)
	c.Receipt = &pool.Receipt{ID: "proof-" + p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceName: p.WorkspaceName, WorkspaceID: p.WorkspaceID, VerifiedAt: p.FencedAt, AdminScope: true, Complete: true, Absent: true, Quiesced: true}
	return c
}

func apply(t testing.TB, s *pool.State, c pool.Command, now time.Time) pool.Result {
	t.Helper()
	result, err := s.Apply(c, now)
	if err != nil {
		t.Fatalf("%s failed: %v", c.Op, err)
	}
	return result
}

func reject(t *testing.T, s *pool.State, c pool.Command, now time.Time, want error) {
	t.Helper()
	expected := *s
	if now.After(expected.ObservedAt) {
		expected.ObservedAt = now.UTC()
	}
	before, err := json.Marshal(expected)
	requireOK(t, err)
	if _, err = s.Apply(c, now); !errors.Is(err, want) {
		t.Fatalf("%s got %v, want %v", c.Op, err, want)
	}
	if after, err := json.Marshal(s); err != nil || string(before) != string(after) {
		t.Fatalf("rejected %s changed durable state", c.Op)
	}
}

func setup(t testing.TB, cap pool.Resources) *pool.State {
	s := new(pool.State)
	apply(t, s, pool.Command{Op: "configure", Resources: twoJobs}, start)
	apply(t, s, register("worker-a", cap), start)
	return s
}

func TestDelayedConfigure(t *testing.T) {
	s := new(pool.State)
	c := pool.Command{Op: "configure", Resources: twoJobs}
	r := apply(t, s, c, start)
	apply(t, s, pool.Command{Op: "configure", ExpectedConfig: r.ConfigRevision, Resources: job}, start)
	reject(t, s, c, start, pool.ErrStale)
}

func TestRecoveryDoesNotReissueAnExpiredPlacement(t *testing.T) {
	s := setup(t, job)
	c := request("first")
	p := apply(t, s, c, start).Placement
	replay := apply(t, s, c, start.Add(time.Second)).Placement
	if replay.ExpiresAt != p.ExpiresAt {
		t.Fatal("retries extended uncertain create")
	}
	conflict := c
	conflict.BuilderID = "builder-b"
	reject(t, s, conflict, start.Add(time.Second), pool.ErrConflict)
	data, err := json.Marshal(s)
	requireOK(t, err)
	var restored pool.State
	if err = json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	now := p.ExpiresAt
	confirm := target("confirm", p)
	confirm.WorkspaceID = "uid-abc"
	reject(t, &restored, confirm, now, pool.ErrStale)
	reject(t, &restored, c, now, pool.ErrStale)
	if n := apply(t, &restored, pool.Command{Op: "sweep"}, now).Fenced; n != 1 {
		t.Fatalf("fenced %d", n)
	}
	reject(t, &restored, request("another"), now, pool.ErrCapacity)
	p2 := c
	p2.PlacementID = "replacement"
	p2.Epoch++
	reject(t, &restored, p2, now, pool.ErrConflict)
	pending := restored.Placements[c.PlacementID]
	apply(t, &restored, verify(&pending), now)
	apply(t, &restored, p2, now)
	reject(t, &restored, confirm, now, pool.ErrStale)
}

func TestRenewMustAdvanceExpiry(t *testing.T) {
	s := setup(t, job)
	p := apply(t, s, request("one"), start).Placement
	confirm := target("confirm", p)
	confirm.WorkspaceID = "uid-1"
	apply(t, s, confirm, start)
	renewal := target("renew", p)
	renewal.ExpiresAt = p.ExpiresAt
	reject(t, s, renewal, start, pool.ErrStale)

	now := start.Add(time.Microsecond)
	renewal.ExpiresAt = apply(t, s, renewal, now).Placement.ExpiresAt
	reject(t, s, renewal, now, pool.ErrStale)
}

func TestDrainRequiresCompleteCleanupBeforeRetireOrMove(t *testing.T) {
	s := setup(t, job)
	c := request("one")
	p := apply(t, s, c, start).Placement
	confirm := target("confirm", p)
	confirm.WorkspaceID = "uid-1"
	p = apply(t, s, confirm, start).Placement
	if !apply(t, s, confirm, start.Add(time.Second)).Placement.ConfirmedAt.Equal(start) {
		t.Fatal("replay changed the metering anchor")
	}
	retry := confirm
	retry.WorkspaceID = "uid-2"
	reject(t, s, retry, start.Add(time.Second), pool.ErrConflict)
	wrongOwner := target("release", p)
	wrongOwner.TenantID = "different"
	reject(t, s, wrongOwner, start.Add(time.Second), pool.ErrStale)
	renewal := target("renew", p)
	renewal.ExpiresAt = p.ExpiresAt
	active := apply(t, s, renewal, start.Add(time.Second)).Placement
	if !active.ExpiresAt.After(p.ExpiresAt) {
		t.Fatal("renewal failed")
	}
	now := start.Add(2 * time.Second)
	reject(t, s, renewal, now, pool.ErrStale)
	drain := pool.Command{Op: "drain", WorkerID: p.WorkerID, Realm: p.Realm}
	retire := drain
	retire.Op = "retire"
	reject(t, s, retire, now, pool.ErrConflict)
	if n := apply(t, s, drain, now).Fenced; n != 1 {
		t.Fatalf("fenced %d", n)
	}
	reject(t, s, retire, now, pool.ErrConflict)
	renewal.ExpiresAt = active.ExpiresAt
	reject(t, s, renewal, now, pool.ErrStale)
	reject(t, s, confirm, now, pool.ErrStale)
	pending := s.Placements[p.PlacementID]
	for _, invalidate := range []func(*pool.Receipt){
		func(r *pool.Receipt) { r.AdminScope = false },
		func(r *pool.Receipt) { r.Absent = false },
		func(r *pool.Receipt) { r.Complete = false },
		func(r *pool.Receipt) { r.Quiesced = false },
		func(r *pool.Receipt) { r.WorkspaceID = "uid-2" },
		func(r *pool.Receipt) { r.WorkspaceName = "default" },
		func(r *pool.Receipt) { r.WorkerID = "other" },
		func(r *pool.Receipt) { r.Realm = "old" },
		func(r *pool.Receipt) { r.Epoch++ },
		func(r *pool.Receipt) { r.PlacementID = "wrong" },
		func(r *pool.Receipt) { r.VerifiedAt = start },
		func(r *pool.Receipt) { r.VerifiedAt = now.Add(time.Second) },
	} {
		invalid := verify(&pending)
		invalidate(invalid.Receipt)
		reject(t, s, invalid, now, pool.ErrInvalid)
	}
	receipt := verify(&pending)
	// Persisting a receipt loses any process-local monotonic clock.
	wall := time.Now()
	receipt.Receipt.VerifiedAt = wall.Add(now.Sub(wall))
	apply(t, s, receipt, now)
	raw, err := json.Marshal(receipt)
	requireOK(t, err)
	var replay pool.Command
	requireOK(t, json.Unmarshal(raw, &replay))
	apply(t, s, replay, now)
	apply(t, s, retire, now)
	reject(t, s, register("worker-a", job), now, pool.ErrConflict)
	apply(t, s, register("worker-b", job), now)
	c.PlacementID = "new"
	reject(t, s, c, now, pool.ErrStale)
	c.Epoch++
	moved := apply(t, s, c, now).Placement
	if moved.WorkerID != "worker-b" || moved.WorkspaceName != pending.WorkspaceName || s.Placements[p.PlacementID].Receipt == nil {
		t.Fatal("lost placement history")
	}
}

func TestQuotaIsolationAndDeterministicPlacement(t *testing.T) {
	s := setup(t, twoJobs)
	apply(t, s, register("worker-b", twoJobs), start)
	wrongRegion := request("remote")
	wrongRegion.Region = "other"
	reject(t, s, wrongRegion, start, pool.ErrCapacity)
	a := apply(t, s, request("first"), start).Placement
	if a.WorkerID != "worker-a" {
		t.Fatal("expected stable tie-break")
	}
	b := apply(t, s, request("second"), start).Placement
	if b.WorkerID != a.WorkerID {
		t.Fatal("expected consolidation")
	}
	apply(t, s, target("release", a), start)
	reject(t, s, request("third"), start, pool.ErrCapacity)
	unrelated := request("other")
	unrelated.TenantID = "tenant-b"
	unrelated.BuilderID = "builder-b"
	if next := apply(t, s, unrelated, start).Placement; next.WorkerID != "worker-b" {
		t.Fatal("fenced capacity was prematurely reclaimed")
	}
}

func TestSmallestResourceLimitsAdmissions(t *testing.T) {
	for _, constrain := range []func(*pool.Resources){
		func(r *pool.Resources) { r.Tasks-- }, func(r *pool.Resources) { r.DiskMiB-- },
		func(r *pool.Resources) { r.Inodes-- }, func(r *pool.Resources) { r.Slots-- },
		func(r *pool.Resources) { r.MemoryMiB-- }, func(r *pool.Resources) { r.MilliCPU-- },
	} {
		cap := twoJobs
		constrain(&cap)
		s := setup(t, cap)
		apply(t, s, request("one"), start)
		reject(t, s, request("two"), start, pool.ErrCapacity)
	}
	huge := twoJobs
	huge.MemoryMiB = math.MaxInt64
	s := setup(t, huge)
	apply(t, s, pool.Command{Op: "configure", ExpectedConfig: s.ConfigRevision, Resources: huge}, start)
	apply(t, s, request("first"), start)
	c := request("next")
	c.Resources.MemoryMiB = math.MaxInt64
	reject(t, s, c, start, pool.ErrCapacity)
	// The tenant now fits. Only the already occupied worker would overflow.
	c.TenantID = "tenant-b"
	reject(t, s, c, start, pool.ErrCapacity)
	c.Resources.MemoryMiB = 0
	reject(t, s, c, start, pool.ErrInvalid)
}

func BenchmarkPool(b *testing.B) {
	// One reservation per tenant on 100 four-slot workers. Timings exclude storage.
	cap := pool.Resources{MilliCPU: 2000, MemoryMiB: 4096, Tasks: 4096, DiskMiB: 16384, Inodes: 25000, Slots: 4}
	s := setup(b, cap)
	for i := 1; i < 100; i++ {
		apply(b, s, register(fmt.Sprintf("pool-%03d", i), cap), start)
	}
	for i := range 360 {
		id := fmt.Sprintf("t%d", i)
		c := request(id)
		c.TenantID = id
		apply(b, s, c, start)
	}
	b.Run("sweep-360", func(b *testing.B) {
		c := pool.Command{Op: "sweep"}
		for b.Loop() {
			apply(b, s, c, start)
		}
	})
	b.Run("replay-360", func(b *testing.B) {
		c := request("t91")
		c.TenantID = "t91"
		for b.Loop() {
			apply(b, s, c, start)
		}
	})
	b.Run("admit-confirm-fence-verify-360", func(b *testing.B) {
		// Include configuring the pool in each run. Count successful lifecycles
		// rather than individual transitions. No external calls or work are run.
		requests := make([]pool.Command, 360)
		for i := range requests {
			id := fmt.Sprintf("tenant%d", i)
			requests[i] = request(id)
			requests[i].TenantID = id
		}
		nodes := make([]pool.Command, 100)
		for i := range nodes {
			nodes[i] = register(fmt.Sprintf("node%03d", i), cap)
		}
		for b.Loop() {
			var state pool.State
			apply(b, &state, pool.Command{Op: "configure", Resources: cap}, start)
			for _, node := range nodes {
				apply(b, &state, node, start)
			}
			for _, c := range requests {
				p := apply(b, &state, c, start).Placement
				cmd := target("confirm", p)
				cmd.WorkspaceID = "uid-" + c.PlacementID
				apply(b, &state, cmd, start)
			}
			for _, c := range requests {
				current := state.Placements[c.PlacementID]
				release := apply(b, &state, target("release", &current), start)
				apply(b, &state, verify(release.Placement), start)
			}
		}
		b.ReportMetric(float64(b.N)*360/b.Elapsed().Seconds(), "placements/s")
	})
	b.Run("snapshot-360", func(b *testing.B) {
		for b.Loop() {
			if _, err := json.Marshal(s); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestRejectedExpirationSurvivesClockRollback(t *testing.T) {
	s := setup(t, job)
	c := request("one")
	p := apply(t, s, c, start).Placement
	confirm := target("confirm", p)
	confirm.WorkspaceID = "uid-1"
	apply(t, s, confirm, start)
	renew := target("renew", p)
	renew.ExpiresAt = p.ExpiresAt
	rev := s.Revision
	if _, err := s.Apply(renew, p.ExpiresAt); !errors.Is(err, pool.ErrStale) {
		t.Fatal("accepted expired renewal", err)
	}
	data, err := json.Marshal(s)
	requireOK(t, err)
	var restored pool.State
	requireOK(t, json.Unmarshal(data, &restored))
	for _, cmd := range []pool.Command{renew, confirm, c} {
		if _, err := restored.Apply(cmd, start.Add(time.Second)); !errors.Is(err, pool.ErrStale) {
			t.Fatal("clock rollback revived expired lease", cmd.Op, err)
		}
	}
	if restored.Revision != rev || apply(t, &restored, pool.Command{Op: "sweep"}, p.ExpiresAt).Fenced != 1 {
		t.Fatal("expiration changed revision or prevented later fencing")
	}
}

func requireOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
