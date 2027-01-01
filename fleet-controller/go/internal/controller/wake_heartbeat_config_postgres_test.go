package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

type wakeConfigGuest struct {
	mounted   string
	confirmed int64
	reports   int
	answer    func(context.Context) // Runs while the poll waits for this guest.
}

// wakeConfigFixture runs the real poll against guests that save a config
// report while the poll is between its read and its write.
type wakeConfigFixture struct {
	t      *testing.T
	db     *platformstate.Store
	d      deploymentReconciler
	poller *heartbeat.Poller
	guests map[string]*wakeConfigGuest
	logs   *bytes.Buffer
	now    time.Time
	boot   int64
}

func (f *wakeConfigFixture) skipped() []map[string]any {
	var out []map[string]any
	for line := range strings.Lines(f.logs.String()) {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["message"] == "gateway heartbeat not recorded" {
			out = append(out, entry)
		}
	}
	return out
}

func newWakeConfigFixture(t *testing.T, ids ...string) *wakeConfigFixture {
	t.Helper()
	db := testStore(t)
	f := &wakeConfigFixture{t: t, db: db, guests: map[string]*wakeConfigGuest{}, logs: &bytes.Buffer{}, now: time.Now()}
	f.boot = f.now.UnixMilli() - 60_000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := path.Base(r.URL.Path)
		guest := f.guests[id]
		var body map[string]any
		// Read to the end, or a client that gives up does not cancel the request.
		raw, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err != nil {
			t.Error(err)
		}
		if guest.answer != nil {
			guest.answer(r.Context())
		}
		if r.Context().Err() != nil {
			return
		}
		reply := map[string]any{"status": "ready", "gatewayId": id, "customers": []string{}}
		if guest.mounted != "" {
			reply["customers"], reply["coachMount"] = []string{guest.mounted}, strings.Repeat("a", 64)
			if body["wakeCoachSlug"] != nil {
				reply["coachConfirmedAt"] = guest.confirmed
			}
		}
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	for _, id := range ids {
		f.guests[id] = &wakeConfigGuest{confirmed: f.boot + 30_000}
		seedWakeGateway(t, db, id, "isolated", 1, "running")
		f.check(db.Users.Create(t.Context(), platformstate.NewUserRecord{UID: "uid-" + id, CreatedAt: 1}))
		rt := initialRegistry(id, 1)
		rt["lifecycle"], rt["runtime"] = "serving", "gce-vm"
		rt["vm"] = map[string]any{"instanceName": id, "internalIp": "127.0.0.1", "status": "RUNNING", "startedAt": f.boot}
		rt["vmInstance"] = map[string]any{"builderSlug": "user-" + id, "replicas": 1, "ownerUid": "uid-" + id}
		f.check(db.FleetRegistry.Create(t.Context(), rt))
	}
	f.d = deploymentReconciler{store: db, namespace: "fixture", now: func() time.Time { return f.now }, env: map[string]string{
		"FLEET_CONTROLLER_PRIVATE_KEY": testFleetPrivateKeyPEM(t), "FLEET_CONTROLLER_PORT": strings.TrimPrefix(server.URL, "http://127.0.0.1:")}}
	deps := f.d.heartbeatDeps(servicelogger.New("test", servicelogger.WithWriter(f.logs)))
	deps.EvictSlug = nil
	f.poller = heartbeat.NewPoller(deps)
	return f
}

func (f *wakeConfigFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *wakeConfigFixture) live(id string) *platformstate.FleetRegistryRecord {
	f.t.Helper()
	rec, err := f.db.FleetRegistry.Get(f.t.Context(), id)
	f.check(err)
	return rec
}

func (f *wakeConfigFixture) assign(id string) {
	f.t.Helper()
	uid, slug := "uid-"+id, "user-"+id
	f.check(f.db.Transaction(f.t.Context(), platformstate.TransactionOptions{Label: "wake.assign"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(f.t.Context(), platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(f.t.Context(), uid, map[string]any{"slug": slug, "gateway": map[string]any{"gatewayId": id}}, nil)
	}))
	f.guests[id].mounted = slug
}

// report replaces the config status the way the config endpoint does: the
// whole heartbeat, fenced on the revision it read.
func (f *wakeConfigFixture) report(id string) {
	guest := f.guests[id]
	guest.reports++
	err := f.db.Transaction(f.t.Context(), platformstate.TransactionOptions{Label: "wake.config"}, func(tx *platformstate.Store) error {
		rec, err := tx.FleetRegistry.Get(f.t.Context(), id)
		if err != nil {
			return err
		}
		rec.Heartbeat["configStatus"] = map[string]any{"state": "clean", "observedAt": guest.reports}
		return tx.FleetRegistry.Patch(f.t.Context(), id, map[string]any{"heartbeat": rec.Heartbeat}, &platformstate.FleetRegistryFence{Revision: rec.Revision})
	})
	if err != nil {
		f.t.Error(err)
	}
}

func (f *wakeConfigFixture) wantConfig(id string) {
	f.t.Helper()
	status := nestedMap(f.live(id).Heartbeat, "configStatus")
	if status["observedAt"] != float64(f.guests[id].reports) {
		f.t.Errorf("%s config status = %v, want report %d", id, status, f.guests[id].reports)
	}
}

func TestPostgresHeartbeatSurvivesConfigReports(t *testing.T) {
	const id = "gw-config"
	f := newWakeConfigFixture(t, id)
	f.guests[id].answer = func(context.Context) { f.report(id) }
	f.check(f.db.FleetRegistry.Patch(t.Context(), id, map[string]any{"heartbeat": map[string]any{}}, nil))
	last := int64(0)
	poll := func(round string) *platformstate.FleetRegistryRecord {
		t.Helper()
		f.now = f.now.Add(46 * time.Second) // Past the window that skips an unchanged heartbeat.
		f.check(f.poller.PollOnce(t.Context()))
		rec := f.live(id)
		at := number(rec.Heartbeat["lastHeartbeatAt"])
		if at <= last {
			t.Fatalf("%s: heartbeat was not recorded: %v", round, rec.Heartbeat)
		}
		last = at
		f.wantConfig(id)
		return rec
	}
	for range 3 {
		poll("empty computer")
	}
	f.assign(id)
	for range 3 {
		rec := poll("assigned computer")
		mounted, _ := rec.Heartbeat["mountedCustomers"].([]any)
		if len(mounted) != 1 || mounted[0] != "user-"+id || number(rec.Heartbeat["coachReadyForBoot"]) != f.boot {
			t.Fatalf("mount or chat proof was not recorded: %v", rec.Heartbeat)
		}
	}
	f.guests[id].mounted = ""
	if rec := poll("unmounted computer"); number(rec.Heartbeat["coachReadyForBoot"]) != 0 || rec.Heartbeat["coachMount"] != "" {
		t.Fatalf("unmount kept the chat proof: %v", rec.Heartbeat)
	}
	if skipped := f.skipped(); len(skipped) != 0 {
		t.Errorf("config reports skipped a heartbeat: %v", skipped)
	}
}

func TestPostgresHeartbeatSurvivesSilentGateway(t *testing.T) {
	healthy := []string{"gw-first", "gw-second"}
	f := newWakeConfigFixture(t, append([]string{"gw-silent"}, healthy...)...)
	answered := make(chan struct{}, len(healthy))
	for _, id := range healthy {
		f.assign(id)
		f.guests[id].answer = func(context.Context) { answered <- struct{}{} }
	}
	recorded := func(id string) bool {
		rec, err := f.db.FleetRegistry.Get(t.Context(), id)
		if err != nil {
			t.Error(err)
			return false
		}
		mounted, _ := rec.Heartbeat["mountedCustomers"].([]any)
		return len(mounted) == 1 && number(rec.Heartbeat["coachReadyForBoot"]) == f.boot
	}
	f.guests["gw-silent"].answer = func(ctx context.Context) {
		for range healthy {
			select {
			case <-answered:
			case <-ctx.Done():
				return
			}
		}
		for _, id := range healthy {
			f.report(id)
		}
		for _, id := range healthy {
			for !recorded(id) {
				select {
				case <-ctx.Done(): // The poll gave up first.
					t.Errorf("%s was not recorded while another gateway was silent", id)
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}
		panic(http.ErrAbortHandler) // Ends the silence without an answer.
	}
	f.check(f.poller.PollOnce(t.Context()))
	for _, id := range healthy {
		if !recorded(id) {
			t.Errorf("%s lost its heartbeat: %v", id, f.live(id).Heartbeat)
		}
		f.wantConfig(id)
	}
}

func TestPostgresHeartbeatPollEndsAnUnansweredRequest(t *testing.T) {
	t.Parallel()
	f := newWakeConfigFixture(t, "gw-silent", "gw-healthy")
	f.assign("gw-healthy")
	f.guests["gw-silent"].answer = func(ctx context.Context) { <-ctx.Done() }
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := f.poller.PollOnce(ctx); err != nil || ctx.Err() != nil {
		t.Fatalf("the poll did not end the request itself: %v, %v", err, ctx.Err())
	}
	if mounted, _ := f.live("gw-healthy").Heartbeat["mountedCustomers"].([]any); len(mounted) != 1 {
		t.Errorf("gw-healthy was not recorded: %v", f.live("gw-healthy").Heartbeat)
	}
}

// Another poll can commit a newer heartbeat before an observed unmount.
// Replaying the unmount must keep that heartbeat and the newest config report.
func TestPostgresReplayedUnmountKeepsNewestConfigReport(t *testing.T) {
	const id = "gw-replay"
	f := newWakeConfigFixture(t, id)
	f.assign(id)
	f.report(id)
	f.check(f.poller.PollOnce(t.Context()))
	if number(f.live(id).Heartbeat["coachReadyForBoot"]) != f.boot {
		t.Fatal("fixture has no chat proof")
	}
	deps := f.d.heartbeatDeps(nil)
	_, err := deps.ListGatewayIDs(t.Context())
	f.check(err)
	f.check(f.db.FleetRegistry.RecordHeartbeat(t.Context(), id, map[string]any{"version": "newer"}))
	f.report(id)
	checkObservation(t, true, deps.WriteHeartbeat(t.Context(), id, heartbeat.GatewayHeartbeatRecord{Status: "ready", HasAssignment: true}))
	rec := f.live(id)
	if number(rec.Heartbeat["coachReadyForBoot"]) != 0 || rec.Heartbeat["version"] != "newer" {
		t.Errorf("replayed unmount was lost or overwrote a newer heartbeat: %v", rec.Heartbeat)
	}
	f.wantConfig(id)
}

func TestPostgresSkippedHeartbeatIsLoggedOnce(t *testing.T) {
	const id = "gw-skipped"
	f := newWakeConfigFixture(t, id)
	f.assign(id)
	f.guests[id].answer = func(context.Context) { // A competing Fleet process records first.
		if err := f.db.FleetRegistry.RecordHeartbeat(t.Context(), id, map[string]any{"version": "other"}); err != nil {
			t.Error(err)
		}
	}
	poll := func(want int) {
		t.Helper()
		f.now = f.now.Add(5 * time.Second)
		f.check(f.poller.PollOnce(t.Context()))
		if got := f.skipped(); len(got) != want {
			t.Fatalf("got %d log entries, want %d: %v", len(got), want, got)
		}
	}
	for range 4 {
		poll(1)
	}
	entry := f.skipped()[0]
	if entry["gatewayId"] != id || entry["reason"] != "heartbeat changed" {
		t.Errorf("unexpected log entry %v", entry)
	}
	if raw, _ := json.Marshal(entry); strings.Contains(string(raw), "user-") || strings.Contains(string(raw), "uid-") {
		t.Errorf("log entry names the user: %s", raw)
	}
	f.now = f.now.Add(5 * time.Minute)
	poll(2)
	if got := f.skipped()[1]["skipped"]; got != float64(4) {
		t.Errorf("repeated entry counts %v skipped heartbeats, want 4", got)
	}
	for i, change := range []struct {
		reason string
		fields map[string]any
	}{
		{"VM changed", map[string]any{"vm": map[string]any{"instanceName": id, "internalIp": "127.0.0.1", "status": "RUNNING", "startedAt": f.boot + 1}}},
		{"gateway is not a VM", map[string]any{"runtime": "cluster"}},
	} {
		f.guests[id].answer = func(context.Context) {
			if err := f.db.FleetRegistry.Patch(t.Context(), id, change.fields, nil); err != nil {
				t.Error(err)
			}
		}
		poll(3 + i)
		if got := f.skipped()[2+i]["reason"]; got != change.reason {
			t.Errorf("skip was logged as %v, want %q", got, change.reason)
		}
	}
}

func TestPostgresInterruptedDepartureStreak(t *testing.T) {
	for _, mode := range []string{"skipped", "replayed unmount"} {
		t.Run(mode, func(t *testing.T) {
			const id, slug = "gw-departed", "departed"
			f := newWakeConfigFixture(t, id)
			if mode == "replayed unmount" {
				f.assign(id)
			}
			// The guest still reports a workspace absent from Fleet's assignment list.
			guest := f.guests[id]
			guest.mounted = slug
			deps := f.d.heartbeatDeps(servicelogger.New("test", servicelogger.WithWriter(f.logs)))
			evictions := 0
			deps.EvictSlug = func(_ context.Context, gatewayID, customer string) error {
				if gatewayID != id || customer != slug {
					t.Errorf("unexpected cleanup of %s on %s", customer, gatewayID)
				}
				evictions++
				return nil
			}
			poller := heartbeat.NewPoller(deps)
			poll := func(stage string, want int) {
				t.Helper()
				f.check(poller.PollOnce(t.Context()))
				poller.WaitBackgroundEvictions()
				if evictions != want {
					t.Fatalf("%s: got %d cleanup attempts, want %d", stage, evictions, want)
				}
			}
			poll("first departure", 0)
			f.now = f.now.Add(time.Minute) // Force the second observation past deduplication.
			guest.answer = func(ctx context.Context) {
				if err := f.db.FleetRegistry.RecordHeartbeat(ctx, id, map[string]any{"version": "newer"}); err != nil {
					t.Error(err)
				}
			}
			poll("competing writer", 0)
			if f.live(id).Heartbeat["version"] != "newer" {
				t.Fatal("competing heartbeat was lost")
			}
			guest.answer = nil
			poll("first departure after conflict", 0)
			last := f.live(id)
			f.now = time.UnixMilli(number(last.Heartbeat["lastHeartbeatAt"])).Add(5 * time.Second)
			poll("second consecutive departure", 1)
			if mode == "skipped" && f.live(id).Revision != last.Revision {
				t.Error("the unchanged, unassigned gateway should have been deduplicated")
			}
			if strings.Contains(f.logs.String(), "write gateway heartbeat failed") {
				t.Error("expected contention was logged as a write failure")
			}
		})
	}
}

func TestSkippedHeartbeatsForgetDeletedGateways(t *testing.T) {
	var skipped skippedHeartbeats
	logger := servicelogger.New("test", servicelogger.WithWriter(&bytes.Buffer{}))
	now := time.Now()
	for i := range 1000 {
		skipped.log(logger, fmt.Sprintf("gw-%d", i), "VM changed", now.Add(time.Duration(i)*time.Minute))
	}
	if got := len(skipped.recent); got > 10 {
		t.Errorf("%d entries remain after gateway churn", got)
	}
}
