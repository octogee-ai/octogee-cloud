package adminapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

func sleepAdmissionFixture(t *testing.T) *gatewayReleasePort {
	t.Helper()
	p := newGatewayReleasePort(t)
	p.user("uid-sleeptest", "sleeptest", "", nil)
	p.isolated("builder-sleeptest", "uid-sleeptest", "sleeptest", nil)
	p.assignment("builder-sleeptest", "uid-sleeptest", "sleeptest", "serving", 1)
	p.mirror("uid-sleeptest", "builder-sleeptest")
	p.release("builder-sleeptest", 1, "current")
	return p
}

// Run another controller between the authorized read and the admission write.
type wakeAdmissionRace struct {
	*PlatformSleepWakeStore
	afterRead func()
}

func (r *wakeAdmissionRace) CheckWakePreconditions(ctx context.Context, id, reason string) (*WakePreconditionState, error) {
	pre, err := r.PlatformSleepWakeStore.CheckWakePreconditions(ctx, id, reason)
	if err == nil && r.afterRead != nil {
		run := r.afterRead
		r.afterRead = nil
		run()
	}
	return pre, err
}

func TestPostgresSleepAdmissionEpoch(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	sleep := p.db.SleepState
	_, err := sleep.EnsureAwake(ctx, "builder-sleeptest", platformstate.SleepDriverGKEPodSnapshot, "", 100)
	p.check(err)
	freeze := func(name string, at int64) {
		epoch, err := sleep.BeginSleepPrep(ctx, "builder-sleeptest", "peer", at, at+100)
		p.check(err)
		p.check(sleep.CommitSleeping(ctx, "builder-sleeptest", epoch, name, "hash-current", 1, nil, map[string]string{"channel": name}, at+1))
	}
	freeze("older", 200)
	store := &wakeAdmissionRace{PlatformSleepWakeStore: &PlatformSleepWakeStore{Store: p.db}, afterRead: func() {
		epoch, err := sleep.BeginWake(ctx, "builder-sleeptest", "peer", 300, 400)
		p.check(err)
		p.check(sleep.CommitAwake(ctx, "builder-sleeptest", epoch, "", 310))
		freeze("newer", 400)
	}}
	driver := &fakeSleepDriver{restoreFn: func(_ context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
		if ref.ID != "newer" || target.LastSeenPosts["channel"] != "newer" {
			t.Errorf("restored a stale sleep cycle: snapshot=%q cursors=%v", ref.ID, target.LastSeenPosts)
		}
		return sleepdriver.WakeResult{Origin: "http://builder"}, nil
	}}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver, ThrashLimit: 1})
	if _, status, err := o.Wake(ctx, "builder-sleeptest", WakeRequest{Reason: "admin"}); err != nil || status != http.StatusOK || driver.restoreCalls.Load() != 1 {
		t.Fatalf("wake status=%d restore calls=%d err=%v", status, driver.restoreCalls.Load(), err)
	}
}

func TestPostgresSleepAdmissionScheduleClock(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	now, err := p.db.SleepState.DatabaseTime(ctx)
	p.check(err)
	p.check(p.db.Access.PutScheduleTicket(ctx, platformstate.GatewayTicket{TicketID: "untimed", UID: "uid-sleeptest", GatewayID: "builder-sleeptest", ExpiresAt: now + 60_000, Grant: map[string]any{"purpose": "owner-automation-schedule"}}))
	for _, skew := range []int64{120_000, -120_000} {
		driver := &fakeSleepDriver{}
		o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: &PlatformSleepWakeStore{Store: p.db}, Driver: driver, Now: func() time.Time { return time.UnixMilli(now + skew) }})
		_, status, err := o.TriggerSleep(ctx, "builder-sleeptest", "admin", false)
		if sleepErr, ok := err.(*SleepHTTPError); !ok || sleepErr.Code != "busy" || status != http.StatusConflict || driver.freezeCalls.Load() != 0 {
			t.Fatalf("skew=%d: live untimed automation must defer sleep: status=%d freeze=%d err=%v", skew, status, driver.freezeCalls.Load(), err)
		}
	}
}
