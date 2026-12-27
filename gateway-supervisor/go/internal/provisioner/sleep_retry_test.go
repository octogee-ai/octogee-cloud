package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// These tests drive repeated signed HTTP requests against a single running
// supervisor. The transport can fail independently of the native lease.
type sleepRetryRPC struct {
	*sleepLifecycleFakeRPC
	status               string
	leaseStatusErr       error
	externalRefusal      error
	failEdgeWake         bool
	failActivity         bool
	lostReleaseReply     bool
	releasedLease        string
	failHealth           bool
	runtime              *RuntimeTracker
	serverRuntime        *RuntimeTracker
	duringStatus         func()
	duringDB             func()
	leaseIDs             []string
	activeLease          string
	podUID               string
	podUIDFile           string
	wakeUntil            int64
	omitWakeUntil        bool
	dir                  string
	restart              func()
	now                  func() time.Time
	failEdgeEpoch        int64
	edgeEpochs           []int64
	malformed            bool
	wakeSince            int64
	wakeCursor           string
	resumeErr, statusErr error
	edgeBusy             bool
	lostReplies          int
	requests             []string
}

func (r *sleepRetryRPC) GatewaySuspendPrepare(_ context.Context, requestID string) (GatewaySuspension, error) {
	r.record("gateway.suspend.prepare")
	r.requests = append(r.requests, requestID)
	id := "lease-" + requestID
	if r.activeLease != "" && r.activeLease != id {
		return GatewaySuspension{}, errors.New("previous lease still active")
	}
	if r.lostReplies > 0 {
		if r.externalRefusal == nil {
			r.activeLease = id
		}
		r.lostReplies--
		return GatewaySuspension{}, &OpenclawWireError{Code: "timeout", Message: "lost reply"}
	}
	if r.externalRefusal != nil {
		return GatewaySuspension{}, r.externalRefusal
	}
	if r.malformed {
		r.malformed = false
		return GatewaySuspension{Status: "ready"}, nil
	}
	r.activeLease = id
	return GatewaySuspension{Status: "ready", SuspensionID: id}, nil
}

func (r *sleepRetryRPC) GatewaySuspendStatus(_ context.Context, id string) (GatewaySuspension, error) {
	r.record("gateway.suspend.status")
	if r.duringStatus != nil {
		r.duringStatus()
	}
	if r.leaseStatusErr != nil {
		return GatewaySuspension{}, r.leaseStatusErr
	}
	if id == "" || id != r.activeLease {
		if r.activeLease == "" {
			return GatewaySuspension{Status: "running"}, nil
		}
		return GatewaySuspension{}, &OpenclawWireError{Code: "rpc-error", ServerCode: "INVALID_REQUEST", Message: "a different gateway suspension is prepared"}
	}
	return GatewaySuspension{Status: r.status, ExpiresAtMs: time.Now().Add(time.Minute).UnixMilli()}, nil
}

func (r *sleepRetryRPC) DatabaseSuspend(ctx context.Context, wal bool) (DatabaseSuspendResult, error) {
	result, err := r.sleepLifecycleFakeRPC.DatabaseSuspend(ctx, wal)
	if r.duringDB != nil {
		r.duringDB()
	}
	return result, err
}
func (r *sleepRetryRPC) GatewaySuspendResume(_ context.Context, id string) error {
	r.leaseIDs = append(r.leaseIDs, id)
	if id != "" && id == r.releasedLease && r.activeLease == "" {
		r.record("gateway.suspend.resume")
		return nil
	}
	if id == "" || id != r.activeLease {
		return errors.New("foreign lease")
	}
	if r.resumeErr == nil {
		r.activeLease = ""
	}
	r.record("gateway.suspend.resume")
	if r.lostReleaseReply {
		r.lostReleaseReply = false
		r.releasedLease = id
		return context.DeadlineExceeded
	}
	return r.resumeErr
}

func (r *sleepRetryRPC) MattermostStatus(ctx context.Context) (any, error) {
	if r.statusErr != nil {
		r.record("channels.status")
		return nil, r.statusErr
	}
	return r.sleepLifecycleFakeRPC.MattermostStatus(ctx)
}

func newSleepRetryHandler(t *testing.T) (*sleepRetryRPC, func(string, int64, bool, int) *httptest.ResponseRecorder) {
	t.Helper()
	return newSleepRetryHandlerAt(t, t.TempDir(), "isolated-pod-1")
}

func newSleepRetryHandlerAt(t *testing.T, dir, podUID string) (*sleepRetryRPC, func(string, int64, bool, int) *httptest.ResponseRecorder) {
	t.Helper()
	priv, pub := makeFleetKeyPair(t)
	rpc := &sleepRetryRPC{status: "ready", wakeSince: 950, wakeCursor: "wake-cursor", sleepLifecycleFakeRPC: &sleepLifecycleFakeRPC{
		mmSuspendRes:     MattermostSuspendResult{Suspended: true, SuspendedAtMs: 1000, LastSeenPostByChannel: map[string]string{"channel": "cursor"}},
		dbSuspendRes:     DatabaseSuspendResult{Suspended: true, WalCheckpointed: true},
		dbResumeRes:      DatabaseResumeResult{Resumed: true},
		mmResumeRes:      MattermostResumeResult{Resumed: true, ChannelsChecked: 1},
		cronReconcileRes: CronReconcileResult{Reconciled: true},
	}}
	lookup := func(k string) string {
		if k == "POD_UID" {
			return rpc.podUID
		}
		if k == "OCTOGEE_POD_UID_FILE" {
			return rpc.podUIDFile
		}
		if k == "GATEWAY_CLASS" {
			return "isolated"
		}
		return ""
	}
	edge := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		if req.URL.Path == "/internal/activity-summary" && rpc.failActivity {
			return nil, errors.New("edge unavailable")
		}
		if req.URL.Path == PostWakePath {
			var posted PostWakeRequest
			if err := json.NewDecoder(req.Body).Decode(&posted); err != nil {
				return nil, err
			}
			rpc.edgeEpochs = append(rpc.edgeEpochs, posted.Epoch)
			if rpc.failEdgeWake || posted.Epoch == rpc.failEdgeEpoch {
				rec.WriteHeader(http.StatusServiceUnavailable)
				return rec.Result(), nil
			}
		}
		_ = json.NewEncoder(rec).Encode(map[string]bool{"ok": true, "busy": rpc.edgeBusy})
		return rec.Result(), nil
	})}
	rpc.podUID = podUID
	rpc.dir = dir
	rpc.now = time.Now
	var handler http.Handler
	rpc.restart = func() {
		rpc.runtime = NewRuntimeTracker()
		serverRuntime := rpc.serverRuntime
		if serverRuntime == nil {
			serverRuntime = rpc.runtime
		}
		handler = NewHTTPHandler(ServerOptions{Runtime: serverRuntime,
			GatewayID: "gw", OpenClawDir: dir, PublicKey: pub, InternalServiceKey: randomUUID(), LookupEnv: lookup,
			Lifecycle:      NewLifecycleService("gw", "isolated", dir, true, "alice", nil, rpc, rpc.runtime, lookup, nil),
			SleepLifecycle: &SleepLifecycleOptions{HTTPClient: edge, Now: func() time.Time { return rpc.now() }}, ProbeHealthz: func(context.Context) bool { return !rpc.failHealth },
		})
	}
	rpc.restart()
	return rpc, func(path string, epoch int64, force bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		job := PrepareSleepJobID(epoch, "gw")
		var body any = PrepareSleepRequest{Epoch: epoch, GatewayID: "gw", Force: force}
		if path == PostWakePath {
			job = PostWakeJobID(epoch, "gw")
			seen := map[string]string{"channel": rpc.wakeCursor}
			includeCursor := true
			switch rpc.wakeCursor {
			case "empty":
				seen = map[string]string{}
			case "null":
				seen = nil
			case "omitted":
				includeCursor = false
			}
			until := rpc.wakeUntil
			if until == 0 {
				until = rpc.wakeSince + 1050
			}
			wake := map[string]any{"epoch": epoch, "gatewayId": "gw", "sleptAtMs": rpc.wakeSince}
			if includeCursor {
				wake["lastSeenPostByChannel"] = seen
			}
			if !rpc.omitWakeUntil {
				wake["wokeAtMs"] = until
			}
			body = wake
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, signedLifecycleRequest(t, priv, path, job, body))
		if rec.Code != want {
			t.Fatalf("%s epoch %d: want %d, got %d %s, calls %v", path, epoch, want, rec.Code, rec.Body.String(), rpc.callOrder)
		}
		return rec
	}
}

func TestSleepLifecycleRetry(t *testing.T) {
	rollback := []string{"gateway.suspend.resume", "database.resume", "channels.mattermost.resume"}
	t.Run("interrupted-rollback", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.status = "draining"
		rpc.resumeErr = errors.New("resume unavailable")
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.callOrder = nil
		rpc.resumeErr = nil
		rpc.status = "ready"
		call(PrepareSleepPath, 1, false, http.StatusOK)
		if len(rpc.callOrder) < 3 || !slices.Equal(rpc.callOrder[:3], rollback) || len(rpc.mmResumeParams) != 1 || rpc.mmResumeParams[0].SinceMs != 1000 || rpc.mmResumeParams[0].LastSeenPostByChannel["channel"] != "cursor" {
			t.Fatalf("retry must restore the previous checkpoint before preflight: %v %+v", rpc.callOrder, rpc.mmResumeParams)
		}
	})
	t.Run("expired-lease", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.status = "running"
		rpc.callOrder = nil
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if !slices.Equal(rpc.callOrder, append([]string{"gateway.suspend.status"}, rollback...)) {
			t.Fatalf("expired lease must restore all services: %v", rpc.callOrder)
		}
		rpc.status = "ready"
		call(PrepareSleepPath, 2, false, http.StatusOK)
	})
	for _, name := range []string{"status-error", "duplicate-disconnect"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			if name == "duplicate-disconnect" {
				call(PostWakePath, 1, false, http.StatusOK)
				rpc.callOrder = nil
				rpc.coachDisconnected = true
			} else {
				rpc.statusErr = errors.New("status unavailable")
			}
			call(PostWakePath, 1, false, http.StatusServiceUnavailable)
			rpc.statusErr = nil
			rpc.coachDisconnected = false
			if name == "duplicate-disconnect" && slices.Contains(rpc.callOrder, "database.resume") {
				t.Fatalf("duplicate resumed database: %v", rpc.callOrder)
			}
			rpc.callOrder = nil
			call(PostWakePath, 1, false, http.StatusOK)
			if len(rpc.mmResumeParams) != 1 || len(rpc.cronCalls) != 1 || slices.Contains(rpc.callOrder, "database.resume") || !slices.Contains(rpc.callOrder, "channels.status") {
				t.Fatalf("probe retry must not repeat completed wake steps: %v, replays %d, reconciles %d", rpc.callOrder, len(rpc.mmResumeParams), len(rpc.cronCalls))
			}
		})
	}
	t.Run("external-refusal", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmSuspendRes = MattermostSuspendResult{ActiveExternalChannels: []string{"slack"}}
		rec := call(PrepareSleepPath, 1, false, http.StatusConflict)
		var busy PrepareSleepBusyResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &busy); err != nil || busy.Reason != "busy" || !slices.Contains(busy.Active, "external_channel_active") || len(rpc.mmResumeParams) != 0 || len(rpc.dbSuspendCheckWals) != 0 {
			t.Fatalf("clean refusal must leave channels running: %s %v", rec.Body.String(), rpc.callOrder)
		}
	})

}

func TestSleepLifecycleRecovery(t *testing.T) {
	t.Run("superseded-prepare", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.callOrder = nil
		call(PrepareSleepPath, 2, false, http.StatusOK)
		want := []string{"gateway.suspend.resume", "database.resume", "channels.mattermost.resume", "sessions.list"}
		if len(rpc.callOrder) < len(want) || !slices.Equal(rpc.callOrder[:len(want)], want) || len(rpc.requests) != 2 || rpc.requests[1] != PrepareSleepJobID(2, "gw") {
			t.Fatalf("new epoch failed to recover abandoned suspension before preflight: %v %v", rpc.callOrder, rpc.requests)
		}
		beforeRPC, beforeEdge := slices.Clone(rpc.callOrder), slices.Clone(rpc.edgeEpochs)
		call(PostWakePath, 1, false, http.StatusConflict)
		if !slices.Equal(rpc.callOrder, beforeRPC) || !slices.Equal(rpc.edgeEpochs, beforeEdge) || rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("stale wake disturbed a newer suspension")
		}
		if !slices.Equal(rpc.leaseIDs, []string{"lease-" + PrepareSleepJobID(1, "gw")}) || rpc.activeLease != "lease-"+PrepareSleepJobID(2, "gw") {
			t.Fatalf("wrong lease after takeover: active %s, released %v", rpc.activeLease, rpc.leaseIDs)
		}
		call(PostWakePath, 2, false, http.StatusOK)
		if rpc.activeLease != "" {
			t.Fatalf("lease still held after wake: %s", rpc.activeLease)
		}
	})
	for _, name := range []string{"interrupted-wake", "interrupted-cold-wake", "interrupted-db-wake"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			if name != "interrupted-cold-wake" {
				call(PrepareSleepPath, 1, false, http.StatusOK)
			}
			want := []string{"channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep", "sessions.list"}
			if name == "interrupted-db-wake" {
				rpc.dbResumeErr = errors.New("database unavailable")
				want = append([]string{"database.resume"}, want...)
			} else {
				rpc.mmResumeErr = errors.New("replay unavailable")
			}
			call(PostWakePath, 1, false, http.StatusServiceUnavailable)
			rpc.callOrder = nil
			rpc.mmResumeErr = nil
			rpc.dbResumeErr = nil
			rpc.edgeBusy = true
			call(PrepareSleepPath, 2, false, http.StatusConflict)
			if len(rpc.callOrder) < len(want) || !slices.Equal(rpc.callOrder[:len(want)], want) {
				t.Fatalf("clean deferral requires completing interrupted wake first: %v", rpc.callOrder)
			}
			if p := rpc.mmResumeParams[len(rpc.mmResumeParams)-1]; p.SinceMs != 950 || p.LastSeenPostByChannel["channel"] != "wake-cursor" {
				t.Fatalf("lost wake checkpoint: %+v", p)
			}
		})
	}
	for _, path := range []string{PrepareSleepPath, PostWakePath} {
		name := "lost-replies-prepare"
		if path == PostWakePath {
			name = "lost-replies-wake"
		}
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			rpc.lostReplies = 2
			call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
			if rpc.activeLease != "lease-"+PrepareSleepJobID(1, "gw") || slices.Contains(rpc.callOrder, "database.resume") || len(rpc.requests) != 2 {
				t.Fatalf("uncertain lease admitted ordinary RPCs before resolution: %v", rpc.callOrder)
			}
			rpc.callOrder = nil
			call(path, 2, false, http.StatusOK)
			want := []string{"gateway.suspend.prepare", "gateway.suspend.resume", "database.resume", "channels.mattermost.resume"}
			if !slices.Equal(rpc.leaseIDs, []string{"lease-" + PrepareSleepJobID(1, "gw")}) || len(rpc.callOrder) < len(want) || !slices.Equal(rpc.callOrder[:len(want)], want) || len(rpc.requests) < 3 || rpc.requests[2] != PrepareSleepJobID(1, "gw") {
				t.Fatalf("lost original request identity or restore order: %v %v", rpc.callOrder, rpc.requests)
			}
		})
	}
}

func TestSleepLifecycleEpochs(t *testing.T) {
	for _, name := range []string{"resume-before-cron", "probe-before-cron", "cron-failure"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			interrupted := errors.New("interrupted")
			switch name {
			case "resume-before-cron":
				rpc.mmResumeErr = interrupted
			case "probe-before-cron":
				rpc.statusErr = interrupted
			case "cron-failure":
				rpc.cronReconcileErr = interrupted
			}
			call(PostWakePath, 1, false, http.StatusServiceUnavailable)
			rpc.mmResumeErr, rpc.statusErr, rpc.cronReconcileErr = nil, nil, nil
			rpc.callOrder = nil
			call(PrepareSleepPath, 2, false, http.StatusOK)
			cron := slices.Index(rpc.callOrder, "cron.reconcileAfterSleep")
			if cron < 0 || cron >= slices.Index(rpc.callOrder, "sessions.list") || rpc.cronCalls[len(rpc.cronCalls)-1] != [2]int64{950, 2000} {
				t.Fatalf("interrupted cron window must be reconciled before preparing: %v %v", rpc.callOrder, rpc.cronCalls)
			}
			if name != "resume-before-cron" && len(rpc.mmResumeParams) != 1 {
				t.Fatalf("repeated completed replay: %v", rpc.mmResumeParams)
			}
		})
	}
	t.Run("earlier-suspension", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmSuspendRes.LastSeenPostByChannel = nil
		rpc.resumeErr = errors.New("unavailable")
		rpc.status = "draining"
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.resumeErr = nil
		rpc.wakeSince = 1500
		call(PostWakePath, 1, false, http.StatusOK)
		if rpc.mmResumeParams[0].SinceMs != 1000 || rpc.cronCalls[0][0] != 1500 {
			t.Fatalf("different replay and scheduled job windows lost: %v %v", rpc.mmResumeParams, rpc.cronCalls)
		}
	})
	t.Run("retry-expired", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.status = "running"
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.status = "ready"
		call(PrepareSleepPath, 1, false, http.StatusOK)
		call(PostWakePath, 1, false, http.StatusOK)
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
	})
	t.Run("superseded-busy", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.edgeBusy = true
		call(PrepareSleepPath, 2, false, http.StatusConflict)
		rpc.edgeBusy = false
		rpc.callOrder = nil
		call(PostWakePath, 1, false, http.StatusConflict)
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 {
			t.Fatalf("older requests reached runtime: %v", rpc.callOrder)
		}
		call(PrepareSleepPath, 2, false, http.StatusOK)
	})
	t.Run("successive-wakes", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmResumeErr = errors.New("interrupted")
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.mmResumeErr = nil
		rpc.wakeSince = 3000
		rpc.wakeCursor = "second"
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}}) || len(rpc.mmResumeParams) != 3 || rpc.mmResumeParams[1].LastSeenPostByChannel["channel"] != "wake-cursor" || rpc.mmResumeParams[2].LastSeenPostByChannel["channel"] != "second" || rpc.mmResumeParams[2].SinceMs != 3000 {
			t.Fatalf("distinct wake windows were merged: %v %v", rpc.mmResumeParams, rpc.cronCalls)
		}
	})

	t.Run("missing-lease-id", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.malformed = true
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		key := PrepareSleepJobID(1, "gw")
		if !slices.Equal(rpc.requests, []string{key, key}) || !slices.Equal(rpc.callOrder[len(rpc.callOrder)-3:], []string{"gateway.suspend.resume", "database.resume", "channels.mattermost.resume"}) {
			t.Fatalf("malformed lease must be resolved first: %v %v", rpc.requests, rpc.callOrder)
		}
	})
}

func TestSleepLifecycleInterruptedTransitions(t *testing.T) {
	t.Run("retry-edge-wake", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeWake = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.failEdgeWake = false
		rpc.edgeBusy = true
		call(PrepareSleepPath, 2, false, http.StatusConflict)
		if !slices.Equal(rpc.edgeEpochs, []int64{1, 1}) || len(rpc.mmResumeParams) != 1 || len(rpc.cronCalls) != 1 {
			t.Fatalf("busy prepare skipped previous edge wake: %v %v", rpc.edgeEpochs, rpc.callOrder)
		}
	})
	t.Run("retain-failed-prerequisite", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.failEdgeWake = true
		rpc.callOrder = nil
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		call(PrepareSleepPath, 2, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 {
			t.Fatalf("released gateway before edge recovery: %v", rpc.callOrder)
		}
		rpc.failEdgeWake = false
		call(PrepareSleepPath, 2, false, http.StatusOK)
	})
	t.Run("unsupported-recovery", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.lostReplies = 1
		rpc.externalRefusal = &OpenclawWireError{Code: "rpc-error", ServerCode: "METHOD_NOT_FOUND", Message: "unsupported"}
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.requests) != 2 || !slices.Equal(rpc.callOrder[len(rpc.callOrder)-2:], []string{"database.resume", "channels.mattermost.resume"}) {
			t.Fatalf("unsupported gateway left services suspended: %v", rpc.callOrder)
		}
	})
	t.Run("independent-rollback", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.status = "draining"
		rpc.mmResumeErr = errors.New("rollback interrupted")
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.callOrder = nil
		rpc.mmResumeErr = nil
		rpc.wakeSince = 3000
		rpc.wakeCursor = "fresh"
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"channels.mattermost.resume", "database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}) || len(rpc.mmResumeParams) != 3 || rpc.mmResumeParams[1].SinceMs != 1000 || rpc.mmResumeParams[2].SinceMs != 3000 || rpc.mmResumeParams[2].LastSeenPostByChannel["channel"] != "fresh" {
			t.Fatalf("new wake reused unfinished rollback: %v %v", rpc.callOrder, rpc.mmResumeParams)
		}
	})
	t.Run("preserve-waiting-wake", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.cronReconcileErr = errors.New("unavailable")
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 3000
		rpc.wakeCursor = "second"
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.cronReconcileErr = nil
		rpc.cronCalls = nil
		call(PrepareSleepPath, 3, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}}) || len(rpc.mmResumeParams) != 2 || rpc.mmResumeParams[1].LastSeenPostByChannel["channel"] != "second" {
			t.Fatalf("lost blocked wake while advancing the epoch: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
	})
}

func TestSleepLifecycleIndeterminateResults(t *testing.T) {
	t.Run("transient-refusal", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.lostReplies = 1
		rpc.externalRefusal = &OpenclawWireError{Code: "rpc-error", ServerCode: "INTERNAL_ERROR", Message: "unavailable"}
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if slices.Contains(rpc.callOrder, "database.resume") {
			t.Fatalf("ordinary RPCs attempted before lease recovery: %v", rpc.callOrder)
		}
		rpc.externalRefusal = nil
		rpc.callOrder = nil
		call(PrepareSleepPath, 2, false, http.StatusOK)
		key := PrepareSleepJobID(1, "gw")
		if !slices.Equal(rpc.requests, []string{key, key, key, PrepareSleepJobID(2, "gw")}) || !slices.Equal(rpc.callOrder[:2], []string{"gateway.suspend.prepare", "gateway.suspend.resume"}) {
			t.Fatalf("recovery lost the idempotency key: %v %v", rpc.requests, rpc.callOrder)
		}
	})
	t.Run("failed-duplicate", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PostWakePath, 1, false, http.StatusOK)
		rpc.failEdgeWake = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		call(PrepareSleepPath, 2, true, http.StatusOK)
		if len(rpc.edgeEpochs) != 2 || len(rpc.mmResumeParams) != 1 || len(rpc.cronCalls) != 1 {
			t.Fatalf("failed duplicate invalidated completed wake: %v %v", rpc.edgeEpochs, rpc.callOrder)
		}
	})
}

func TestSleepLifecycleTakeover(t *testing.T) {
	for _, name := range []string{"after-replay", "after-cron", "after-database"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			switch name {
			case "after-replay":
				rpc.callOrder = nil
				rpc.coachDisconnected = true
			case "after-cron":
				rpc.failHealth = true
			case "after-database":
				rpc.mmResumeErr = errors.New("unavailable")
			}
			call(PostWakePath, 1, false, http.StatusServiceUnavailable)
			rpc.coachDisconnected = false
			rpc.failHealth = false
			rpc.mmResumeErr = nil
			rpc.callOrder = nil
			rec := call(PostWakePath, 2, false, http.StatusOK)
			var result PostWakeResponse
			wantResume := 1
			if name == "after-database" {
				wantResume = 2
			}
			if json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Epoch != 2 || !result.Ready || len(rpc.mmResumeParams) != wantResume || len(rpc.cronCalls) != 1 || slices.Contains(rpc.callOrder, "database.resume") {
				t.Fatalf("takeover repeated completed work: %v %v %v", rpc.callOrder, rpc.mmResumeParams, rpc.cronCalls)
			}
			call(PostWakePath, 1, false, http.StatusConflict)
		})
	}
	t.Run("conflicting-retry", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeWake = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.failEdgeWake = false
		rpc.wakeUntil = 2000
		rpc.wakeSince--
		call(PostWakePath, 1, false, http.StatusConflict)
		rpc.wakeSince++
		rpc.wakeCursor = "changed"
		call(PostWakePath, 1, false, http.StatusConflict)
		if len(rpc.mmResumeParams) != 0 {
			t.Fatal("accepted conflicting replay window")
		}
		rpc.wakeCursor = "wake-cursor"
		call(PostWakePath, 1, false, http.StatusOK)
	})
	t.Run("provisioning", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.duringStatus = func() { rpc.runtime.BeginSlugProvisioning("alice") }
		call(PrepareSleepPath, 1, true, http.StatusConflict)
		if !slices.Equal(rpc.callOrder[len(rpc.callOrder)-3:], []string{"gateway.suspend.resume", "database.resume", "channels.mattermost.resume"}) {
			t.Fatalf("failed to restore while project provisioning: %v", rpc.callOrder)
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	t.Run("bounded-outage", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeWake = true
		for epoch := int64(1); epoch <= 32; epoch++ {
			call(PostWakePath, epoch, false, http.StatusServiceUnavailable)
		}
		rpc.wakeSince = 3000
		call(PostWakePath, 33, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 5000
		call(PostWakePath, 34, false, http.StatusServiceUnavailable)
		rpc.failEdgeWake = false
		rpc.wakeSince = 3000
		call(PostWakePath, 33, false, http.StatusOK)
		rpc.wakeSince = 5000
		call(PostWakePath, 34, false, http.StatusOK)
		var starts []int64
		for _, p := range rpc.mmResumeParams {
			starts = append(starts, p.SinceMs)
		}
		if !slices.Equal(starts, []int64{950, 3000, 5000}) || !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}, {5000, 6050}}) {
			t.Fatalf("duplicate or missing takeover windows: %v %v", starts, rpc.cronCalls)
		}
	})
}

func TestSleepLifecycleAdmission(t *testing.T) {
	t.Run("invalid-request", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.externalRefusal = &OpenclawWireError{Code: "rpc-error", ServerCode: "INVALID_REQUEST", Message: "unsupported parameter"}
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if !slices.Equal(rpc.callOrder[len(rpc.callOrder)-2:], []string{"database.resume", "channels.mattermost.resume"}) {
			t.Fatalf("unsupported parameters stranded runtime: %v", rpc.callOrder)
		}
	})
	t.Run("late-provisioning", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.runtime.BeginSlugProvisioning("alice")
		if rpc.runtime.ActiveProvisioning() != 0 {
			t.Fatal("provisioning started after sleep readiness")
		}
		call(PostWakePath, 2, false, http.StatusOK)
		rpc.runtime.BeginSlugProvisioning("alice")
		if rpc.runtime.ActiveProvisioning() != 1 {
			t.Fatal("wake failed to restore provisioning")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	for _, name := range []string{"expired-at-commit", "expired-at-retry"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			if name == "expired-at-retry" {
				call(PrepareSleepPath, 1, false, http.StatusOK)
			}
			rpc.duringStatus = func() {
				// The lease is valid as status arrives and expires before commit.
				rpc.now = func() time.Time {
					rpc.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
					return time.Now()
				}
			}
			call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
			if len(rpc.mmResumeParams) != 1 {
				t.Fatalf("expired lease did not unwind: %v", rpc.callOrder)
			}
		})
	}
	t.Run("freed-slot", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeEpoch = 1
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 3000
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.failEdgeEpoch = 2
		rpc.wakeSince = 5000
		call(PostWakePath, 3, false, http.StatusServiceUnavailable)
		rpc.failEdgeEpoch = 0
		call(PrepareSleepPath, 4, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}, {5000, 6050}}) {
			t.Fatalf("lost incoming window after freeing a slot: %v", rpc.cronCalls)
		}
	})
	t.Run("provisioner-restart", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.restart()
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.leaseIDs, []string{"lease-" + PrepareSleepJobID(1, "gw")}) || slices.Index(rpc.callOrder, "gateway.suspend.resume") < 0 || slices.Index(rpc.callOrder, "gateway.suspend.resume") > slices.Index(rpc.callOrder, "database.resume") {
			t.Fatalf("restarted provisioner attempted restore before releasing the native lease: %v", rpc.callOrder)
		}
		rpc.restart()
		rpc.callOrder = nil
		call(PostWakePath, 3, false, http.StatusOK)
		if slices.Contains(rpc.callOrder, "gateway.suspend.resume") || slices.Contains(rpc.callOrder, "gateway.suspend.prepare") {
			t.Fatalf("released lease persisted: %v", rpc.callOrder)
		}
	})
	for _, name := range []string{"empty", "null", "omitted"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			call(PrepareSleepPath, 1, false, http.StatusOK)
			rpc.wakeCursor = name
			call(PostWakePath, 2, false, http.StatusOK)
			if rpc.mmResumeParams[0].LastSeenPostByChannel["channel"] != "cursor" {
				t.Fatalf("lost captured cursor: %v", rpc.mmResumeParams)
			}
		})
	}
}

func TestSleepLifecycleStages(t *testing.T) {
	t.Run("during-suspension", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.duringDB = func() {
			if rpc.runtime.BeginSlugProvisioning("alice") {
				t.Fatal("provisioning ran against a suspended database")
			}
		}
		call(PrepareSleepPath, 1, false, http.StatusConflict)
	})
	t.Run("restart-during-suspension", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		// A crash can happen inside database.suspend before any error path.
		// Recover only the state already on disk at that point.
		snapshot := t.TempDir()
		rpc.duringDB = func() {
			if err := os.CopyFS(snapshot, os.DirFS(rpc.dir)); err != nil {
				t.Fatal(err)
			}
		}
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc, call = newSleepRetryHandlerAt(t, snapshot, rpc.podUID)
		if rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("provisioning ran against a suspended database")
		}
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}) || rpc.activeLease != "" || !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatalf("incomplete recovery after restart: %v %s", rpc.callOrder, rpc.activeLease)
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	t.Run("restart-after-release", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.mmResumeErr = errors.New("offline")
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.restart()
		if rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("lost reservation with Mattermost still suspended")
		}
		rpc.mmResumeErr = nil
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if len(rpc.callOrder) == 0 || rpc.callOrder[0] != "channels.mattermost.resume" {
			t.Fatalf("repeated completed restore: %v", rpc.callOrder)
		}
	})
	t.Run("cleanup-failure", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		marker := sleepIntentPath(t, rpc.dir)
		if err := os.Rename(marker, marker+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(marker, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(marker, "block"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		if len(rpc.mmResumeParams) != 1 || !slices.Contains(rpc.callOrder, "database.resume") {
			t.Fatalf("failed cleanup prevented service recovery: %v", rpc.callOrder)
		}
		if err := os.Rename(marker, marker+".blocked"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(marker+".saved", marker); err != nil {
			t.Fatal(err)
		}
		call(PostWakePath, 2, false, http.StatusOK)
		if len(rpc.mmResumeParams) != 1 {
			t.Fatal("cleanup retry duplicated replay")
		}
		rpc.restart()
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("cleanup retry left a suspended runtime on disk")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
		rpc.edgeBusy = true
		rpc.callOrder = nil
		call(PrepareSleepPath, 3, false, http.StatusConflict)
		if !slices.Equal(rpc.callOrder, []string{"sessions.list", "terminal.list"}) || rpc.activeLease != "" || len(rpc.mmResumeParams) != 1 {
			t.Fatalf("recovered a completed wake: %v", rpc.callOrder)
		}
	})
	t.Run("restart-cursor", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmSuspendRes.LastSeenPostByChannel = nil
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.restart()
		rpc.wakeSince = 1500
		call(PostWakePath, 2, false, http.StatusOK)
		if p := rpc.mmResumeParams[0]; p.SinceMs != 1000 || p.LastSeenPostByChannel["channel"] != "wake-cursor" {
			t.Fatalf("lost earlier boundary or Fleet cursor: %v", p)
		}
	})

}

func TestSleepLifecycleIdentity(t *testing.T) {
	t.Run("takeover-owner-retries", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.cronReconcileErr = errors.New("unavailable")
		call(PostWakePath, 21, false, http.StatusServiceUnavailable)
		rpc.wakeUntil = 2400
		call(PostWakePath, 22, false, http.StatusServiceUnavailable)
		rpc.cronReconcileErr = nil
		call(PostWakePath, 22, false, http.StatusOK)
		call(PostWakePath, 22, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {950, 2000}, {950, 2000}}) || len(rpc.mmResumeParams) != 1 {
			t.Fatalf("takeover changed the original cron interval or repeated replay: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
	})
	t.Run("empty-pod-identity", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.podUID = ""
		rpc.restart()
		marker := filepath.Join(rpc.dir, ".gateway-suspend-intent.json")
		if err := os.WriteFile(marker, []byte(`{"GatewayID":"gw","PodUID":"","Epoch":21,"SinceMs":900,"Through":"gateway"}`), 0600); err != nil {
			t.Fatal(err)
		}
		rpc.restart()
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("unowned marker reserved a cold runtime")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
		call(PostWakePath, 2, false, http.StatusOK)
		if len(rpc.requests) != 0 || len(rpc.leaseIDs) != 0 {
			t.Fatalf("recovered a stale cross-pod lease: %v %v", rpc.requests, rpc.leaseIDs)
		}
	})
}

func sleepIntentPath(t *testing.T, dir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, ".gateway-suspend-intent*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one intent file, got %v: %v", files, err)
	}
	return files[0]
}

func TestSleepLifecycleIntentRecovery(t *testing.T) {
	t.Run("unsupported-mattermost", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmSuspendErr = &OpenclawWireError{Code: "rpc-error", ServerCode: "METHOD_NOT_FOUND", Message: "unsupported"}
		rpc.mmResumeErr = rpc.mmSuspendErr
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.mmResumeParams) != 0 || !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatalf("definitive refusal left Mattermost recovery pending: %v", rpc.callOrder)
		}
		rpc.runtime.FinishSlugProvisioning("alice")
		rpc.restart()
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("unsupported suspend left a marker")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	t.Run("takeover-before-cron", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.dbResumeErr = context.DeadlineExceeded
		call(PostWakePath, 21, false, http.StatusServiceUnavailable)
		rpc.dbResumeErr = nil
		rpc.wakeUntil = 2400
		call(PostWakePath, 22, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2400}}) {
			t.Fatalf("cron did not cover the extended suspension: %v", rpc.cronCalls)
		}
	})
	t.Run("transient-read", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		path := sleepIntentPath(t, rpc.dir)
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		rpc.restart()
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
		call(PostWakePath, 2, false, http.StatusOK)
		if rpc.activeLease != "" || len(rpc.leaseIDs) != 1 {
			t.Fatalf("did not release original lease after read recovered: %v", rpc.callOrder)
		}
	})
	t.Run("independent-markers", func(t *testing.T) {
		old, oldCall := newSleepRetryHandler(t)
		oldCall(PrepareSleepPath, 1, false, http.StatusOK)
		replacement, newCall := newSleepRetryHandlerAt(t, old.dir, "replacement")
		newCall(PrepareSleepPath, 3, false, http.StatusOK)
		old.restart()
		oldCall(PostWakePath, 2, false, http.StatusOK)
		if old.activeLease != "" || !slices.Equal(old.leaseIDs, []string{"lease-" + PrepareSleepJobID(1, "gw")}) || replacement.activeLease != "lease-"+PrepareSleepJobID(3, "gw") {
			t.Fatalf("lost lease ownership across replacement: %v %v", old.leaseIDs, replacement.activeLease)
		}
		replacement.restart()
		newCall(PostWakePath, 4, false, http.StatusOK)
		if replacement.activeLease != "" || !slices.Equal(replacement.leaseIDs, []string{"lease-" + PrepareSleepJobID(3, "gw")}) {
			t.Fatalf("lost replacement lease: %v", replacement.callOrder)
		}
	})
	t.Run("restart-during-prerequisites", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.failEdgeWake = true
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.restart()
		rpc.callOrder = nil
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		call(PrepareSleepPath, 2, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 {
			t.Fatalf("stale request bypassed wake prerequisites: %v", rpc.callOrder)
		}
		rpc.failEdgeWake = false
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.leaseIDs, []string{"lease-" + PrepareSleepJobID(1, "gw")}) {
			t.Fatalf("wake takeover changed native identity: %v", rpc.leaseIDs)
		}
	})
	t.Run("missing-boot-identity", func(t *testing.T) {
		rpc, call := newSleepRetryHandlerAt(t, t.TempDir(), "")
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if slices.Contains(rpc.callOrder, "channels.mattermost.suspend") || len(rpc.requests) > 0 {
			t.Fatalf("started suspension without boot identity: %v", rpc.callOrder)
		}
		call(PostWakePath, 1, false, http.StatusOK)
	})
	t.Run("cold-reservation", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmResumeErr = context.DeadlineExceeded
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		if rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("provisioning started while cold replay was pending")
		}
		rpc.mmResumeErr = nil
		call(PostWakePath, 1, false, http.StatusOK)
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("completed replay did not release provisioning")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	t.Run("busy-cold-wake", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("could not start provisioning")
		}
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 {
			t.Fatalf("cold wake raced active provisioning: %v", rpc.callOrder)
		}
		rpc.runtime.FinishSlugProvisioning("alice")
		call(PostWakePath, 1, false, http.StatusOK)
	})
	t.Run("rollback-cursor", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.restart()
		rpc.edgeBusy = true
		call(PrepareSleepPath, 2, false, http.StatusConflict)
		if len(rpc.mmResumeParams) != 1 || rpc.mmResumeParams[0].LastSeenPostByChannel["channel"] != "cursor" {
			t.Fatalf("rollback lost the captured Mattermost cursor: %v", rpc.mmResumeParams)
		}
	})
}

func TestSleepLifecycleWakeJournal(t *testing.T) {
	t.Run("queued-restart", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.failEdgeWake = true
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 3000
		rpc.wakeCursor = "later"
		rpc.failEdgeWake = false
		rpc.cronReconcileErr = context.DeadlineExceeded
		call(PostWakePath, 3, false, http.StatusServiceUnavailable)
		rpc.restart()
		rpc.cronReconcileErr = nil
		rpc.callOrder = nil
		rpc.edgeBusy = true
		call(PrepareSleepPath, 4, false, http.StatusConflict)
		if !slices.Equal(rpc.callOrder, []string{"channels.status", "cron.reconcileAfterSleep", "database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep", "sessions.list", "terminal.list"}) || !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {950, 2000}, {3000, 4050}}) || len(rpc.mmResumeParams) != 2 {
			t.Fatalf("lost or repeated wake steps across restart: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
		if queued := rpc.mmResumeParams[1]; queued.SinceMs != 3000 || queued.LastSeenPostByChannel["channel"] != "later" {
			t.Fatalf("queued wake lost its replay boundary: %v", queued)
		}
	})
	t.Run("stale-preparation", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		call(PostWakePath, 2, false, http.StatusOK)
		rpc.restart()
		rpc.callOrder = nil
		call(PrepareSleepPath, 2, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 {
			t.Fatalf("prepared after completed wake: %v", rpc.callOrder)
		}
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"channels.status"}) {
			t.Fatalf("repeated completed work on restart: %v", rpc.callOrder)
		}
		call(PrepareSleepPath, 3, false, http.StatusOK)
	})
	t.Run("interrupted-rollback", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.status = "draining"
		rpc.mmResumeErr = context.DeadlineExceeded
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.restart()
		rpc.mmResumeErr = nil
		rpc.wakeSince = 3000
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"channels.mattermost.resume", "database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}) || len(rpc.mmResumeParams) != 3 || rpc.mmResumeParams[1].SinceMs != 1000 || rpc.mmResumeParams[2].SinceMs != 3000 {
			t.Fatalf("new wake inherited interrupted rollback: %v %v", rpc.callOrder, rpc.mmResumeParams)
		}
	})
	t.Run("empty-scan", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.mmResumeRes.ChannelsChecked = 0
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("empty scan blocked provisioning required to create channels")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
		rpc.restart()
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("restart blocked channel repair")
		}
		replays := len(rpc.mmResumeParams)
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.mmResumeParams) != replays {
			t.Fatal("replay overlapped active channel repair")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
		rpc.callOrder = nil
		rpc.mmResumeRes.ChannelsChecked = 1
		call(PostWakePath, 1, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}) || len(rpc.cronCalls) != 1 {
			t.Fatalf("wake must rescan before reconciling: %v %v", rpc.callOrder, rpc.cronCalls)
		}
	})
	t.Run("cron-takeover", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.cronReconcileErr = context.DeadlineExceeded
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.restart()
		rpc.wakeUntil = 2500
		rpc.cronReconcileErr = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {950, 2000}}) || len(rpc.mmResumeParams) != 1 {
			t.Fatalf("changed submitted interval or repeated replay: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
	})
}

func TestSleepLifecyclePrepareFence(t *testing.T) {
	t.Run("busy-restart", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.edgeBusy = true
		call(PrepareSleepPath, 2, false, http.StatusConflict)
		rpc.restart()
		rpc.edgeBusy = false
		rpc.callOrder = nil
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 {
			t.Fatalf("stale preparation entered preflight: %v", rpc.callOrder)
		}
		call(PrepareSleepPath, 3, false, http.StatusOK)
	})
	t.Run("conflicting-force", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, true, http.StatusOK)
		rpc.callOrder = nil
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.edgeBusy = true
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) > 0 || rpc.activeLease == "" {
			t.Fatalf("conflicting request disturbed acknowledged lease: %v", rpc.callOrder)
		}
		call(PrepareSleepPath, 1, true, http.StatusOK)
		call(PostWakePath, 2, false, http.StatusOK)
		if len(rpc.leaseIDs) != 1 {
			t.Fatalf("lost original lease: %v", rpc.leaseIDs)
		}
	})
	t.Run("lifecycle-tracker", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.serverRuntime = NewRuntimeTracker()
		rpc.restart()
		call(PrepareSleepPath, 1, false, http.StatusOK)
		if rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("lifecycle tracker allowed work while suspended")
		}
		call(PostWakePath, 2, false, http.StatusOK)
		if !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatal("lifecycle tracker remained reserved after wake")
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
}

func TestSleepLifecycleAcknowledgement(t *testing.T) {
	for _, name := range []string{"denied-provisioning", "restart", "restart-force-policy"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			first := call(PrepareSleepPath, 1, true, http.StatusOK)
			rpc.callOrder = nil
			if name != "denied-provisioning" {
				rpc.restart()
			}
			if rpc.runtime.BeginSlugProvisioning("alice") {
				t.Fatal("provisioning started under lease")
			}
			if name == "restart-force-policy" {
				call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
				if len(rpc.callOrder) != 0 {
					t.Fatalf("conflicting retry disturbed lease: %v", rpc.callOrder)
				}
			}
			retry := call(PrepareSleepPath, 1, true, http.StatusOK)
			if retry.Body.String() != first.Body.String() || !slices.Equal(rpc.callOrder, []string{"gateway.suspend.status"}) || rpc.activeLease == "" {
				t.Fatalf("retry changed acknowledged suspension: %v %s", rpc.callOrder, retry.Body.String())
			}
			call(PostWakePath, 2, false, http.StatusOK)
			if !slices.Equal(rpc.leaseIDs, []string{"lease-" + PrepareSleepJobID(1, "gw")}) {
				t.Fatalf("released unexpected leases: %v", rpc.leaseIDs)
			}
		})
	}
	t.Run("matching-rollback", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.status = "draining"
		rpc.mmResumeErr = context.DeadlineExceeded
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		rpc.restart()
		rpc.wakeSince = 1000
		rpc.wakeCursor = "cursor"
		rpc.mmResumeErr = nil
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}) || len(rpc.mmResumeParams) != 2 {
			t.Fatalf("matching takeover repeated completed restores: %v %v", rpc.callOrder, rpc.mmResumeParams)
		}
	})
}

func TestSleepLifecycleResumeRetries(t *testing.T) {
	for _, name := range []string{"edge-busy", "edge-error", "status-error", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			call(PrepareSleepPath, 1, false, http.StatusOK)
			rpc.callOrder = nil
			switch name {
			case "edge-busy":
				rpc.edgeBusy = true
			case "edge-error":
				rpc.failActivity = true
			case "status-error":
				rpc.leaseStatusErr = errors.New("transport unavailable")
			case "cancelled":
				rpc.leaseStatusErr = context.Canceled
			}
			call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
			if rpc.activeLease == "" || len(rpc.leaseIDs) > 0 || len(rpc.mmResumeParams) > 0 || slices.Contains(rpc.callOrder, "database.resume") || rpc.runtime.BeginSlugProvisioning("alice") {
				t.Fatalf("retry released an acknowledged lease: %v", rpc.callOrder)
			}
			rpc.edgeBusy, rpc.failActivity, rpc.leaseStatusErr = false, false, nil
			rpc.callOrder = nil
			call(PrepareSleepPath, 1, false, http.StatusOK)
			if !slices.Equal(rpc.callOrder, []string{"gateway.suspend.status"}) {
				t.Fatalf("lease should only need revalidation: %v", rpc.callOrder)
			}
			call(PostWakePath, 2, false, http.StatusOK)
		})
	}
	t.Run("rollback-restart", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.resumeErr = context.DeadlineExceeded
		call(PrepareSleepPath, 2, false, http.StatusServiceUnavailable)
		rpc.restart()
		rpc.resumeErr = nil
		rpc.externalRefusal = errors.New("prepare unavailable")
		rpc.edgeBusy = true
		rpc.callOrder = nil
		call(PrepareSleepPath, 2, false, http.StatusConflict)
		if !slices.Equal(rpc.callOrder, []string{"gateway.suspend.resume", "database.resume", "channels.mattermost.resume", "sessions.list", "terminal.list"}) || rpc.activeLease != "" || !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatalf("rollback lost a known lease after restart: %v", rpc.callOrder)
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	t.Run("lost-release", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		rpc.lostReleaseReply = true
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		if rpc.activeLease != "" || len(rpc.mmResumeParams) != 0 || slices.Contains(rpc.callOrder, "database.resume") {
			t.Fatalf("expected released lease and pending restore: %v", rpc.callOrder)
		}
		rpc.restart()
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if !slices.Equal(rpc.callOrder, []string{"gateway.suspend.resume", "database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}) || !rpc.runtime.BeginSlugProvisioning("alice") {
			t.Fatalf("lost reply blocked remaining services: %v", rpc.callOrder)
		}
		rpc.runtime.FinishSlugProvisioning("alice")
	})
	for _, name := range []string{"refresh", "omitted"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			want := int64(2000)
			if name == "omitted" {
				now := time.Now()
				rpc.now = func() time.Time { return now }
				rpc.omitWakeUntil = true
				want = now.UnixMilli()
			}
			rpc.failEdgeWake = true
			call(PostWakePath, 1, false, http.StatusServiceUnavailable)
			rpc.failEdgeWake = false
			rpc.omitWakeUntil = false
			rpc.wakeUntil = want + 100
			call(PostWakePath, 1, false, http.StatusOK)
			if !slices.Equal(rpc.cronCalls, [][2]int64{{950, want}}) {
				t.Fatalf("changed accepted timestamp: %v", rpc.cronCalls)
			}
		})
	}
	t.Run("first-window", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failHealth = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 3000
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.failHealth = false
		rpc.wakeSince = 950
		call(PostWakePath, 3, false, http.StatusOK)
		call(PostWakePath, 3, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}}) || len(rpc.mmResumeParams) != 2 || rpc.mmResumeParams[1].SinceMs != 3000 {
			t.Fatalf("takeover repeated a completed replay: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
	})
	t.Run("takeover-first-window-extends-cron", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.coachDisconnected = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 3000
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.coachDisconnected = false
		rpc.wakeSince = 950
		rpc.wakeUntil = 2600
		call(PostWakePath, 3, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2600}, {3000, 4050}}) {
			t.Fatalf("takeover did not extend first window cron interval: %v", rpc.cronCalls)
		}
	})
	t.Run("takeover-completed-predecessor-after-successor-fails", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeWake = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.failEdgeWake = false
		rpc.failEdgeEpoch = 2
		rpc.wakeSince = 3000
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.failEdgeEpoch = 0
		rpc.wakeSince = 950
		call(PostWakePath, 3, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}}) || len(rpc.mmResumeParams) != 2 {
			t.Fatalf("takeover repeated completed predecessor replay or cron: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
	})
	t.Run("lost-prepare-recovered-lease-checkpointed", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.lostReplies = 1
		rpc.resumeErr = context.DeadlineExceeded
		call(PrepareSleepPath, 1, false, http.StatusServiceUnavailable)
		if len(rpc.requests) != 2 || len(rpc.leaseIDs) != 1 {
			t.Fatalf("expected initial prepare, recovery probe, and failed resume: %v %v", rpc.requests, rpc.leaseIDs)
		}
		rpc.restart()
		rpc.resumeErr = nil
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		if len(rpc.requests) != 2 || len(rpc.callOrder) == 0 || rpc.callOrder[0] != "gateway.suspend.resume" || rpc.activeLease != "" {
			t.Fatalf("restart re-probed prepare instead of releasing checkpointed lease: requests=%v calls=%v active=%q", rpc.requests, rpc.callOrder, rpc.activeLease)
		}
	})
	t.Run("snapshot-restore-restarted-provisioner", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 1, false, http.StatusOK)
		// Snapshot restored into a replacement pod whose provisioner restarts
		// under the new POD_UID while OpenClaw retains the native lease.
		rpc.podUID = "isolated-pod-2"
		rpc.restart()
		rpc.wakeCursor = "omitted"
		rpc.callOrder = nil
		call(PostWakePath, 2, false, http.StatusOK)
		wantOrder := []string{"gateway.suspend.status", "gateway.suspend.resume", "database.resume", "channels.mattermost.resume", "channels.status", "cron.reconcileAfterSleep"}
		if !slices.Equal(rpc.callOrder, wantOrder) || rpc.activeLease != "" || rpc.mmResumeParams[0].LastSeenPostByChannel["channel"] != "cursor" {
			t.Fatalf("restarted restored provisioner did not recover native lease: calls=%v active=%q mm=%v", rpc.callOrder, rpc.activeLease, rpc.mmResumeParams)
		}
		_ = sleepIntentPath(t, rpc.dir)
	})
	t.Run("snapshot-restore-transfers-owner-before-restart", func(t *testing.T) {
		for _, keepEnv := range []bool{false, true} {
			rpc, call := newSleepRetryHandler(t)
			call(PrepareSleepPath, 42, false, http.StatusOK)
			uidFile := filepath.Join(t.TempDir(), "pod-uid")
			if err := os.WriteFile(uidFile, []byte("isolated-pod-2\n"), 0600); err != nil {
				t.Fatal(err)
			}
			rpc.podUIDFile = uidFile
			rpc.resumeErr = context.DeadlineExceeded
			call(PostWakePath, 42, false, http.StatusServiceUnavailable)
			// Provisioner restarts either with the new POD_UID env or still
			// inheriting the frozen boot POD_UID while the UID file holds B.
			if !keepEnv {
				rpc.podUID = "isolated-pod-2"
			}
			rpc.restart()
			rpc.resumeErr = nil
			rpc.callOrder = nil
			call(PostWakePath, 42, false, http.StatusOK)
			if len(rpc.callOrder) == 0 || rpc.callOrder[0] != "gateway.suspend.resume" || rpc.activeLease != "" {
				t.Fatalf("transferred checkpoint did not survive restart (keepEnv=%v): calls=%v active=%q", keepEnv, rpc.callOrder, rpc.activeLease)
			}
			_ = sleepIntentPath(t, rpc.dir)
		}
	})
	t.Run("failed-prepare-drain-keeps-unready-wake-epoch", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeWake = true
		call(PostWakePath, 10, false, http.StatusServiceUnavailable)
		call(PrepareSleepPath, 11, false, http.StatusServiceUnavailable)
		rpc.failEdgeWake = false
		call(PostWakePath, 10, false, http.StatusOK)
	})
	t.Run("reclaim-retired-markers", func(t *testing.T) {
		pod1, call1 := newSleepRetryHandler(t)
		call1(PrepareSleepPath, 1, false, http.StatusOK)
		call1(PostWakePath, 2, false, http.StatusOK)
		pod2, call2 := newSleepRetryHandlerAt(t, pod1.dir, "isolated-pod-2")
		call2(PrepareSleepPath, 3, false, http.StatusOK)
		call2(PostWakePath, 4, false, http.StatusOK)
		marker := sleepIntentPath(t, pod2.dir)
		raw, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		var intent sleepLeaseIntent
		if err := json.Unmarshal(raw, &intent); err != nil || intent.PodUID != "isolated-pod-2" {
			t.Fatalf("expected only current owner marker, got %+v (%v)", intent, err)
		}
	})
	t.Run("reclaim-cold-boot-suspended-markers", func(t *testing.T) {
		pod1, call1 := newSleepRetryHandler(t)
		call1(PrepareSleepPath, 1, false, http.StatusOK)
		// Cold-boot replacement pod has no native lease; completing a later wake
		// reclaims pod1's stale suspended marker after confirming lease absence.
		pod2, call2 := newSleepRetryHandlerAt(t, pod1.dir, "isolated-pod-2")
		call2(PostWakePath, 2, false, http.StatusOK)
		marker := sleepIntentPath(t, pod2.dir)
		raw, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		var intent sleepLeaseIntent
		if err := json.Unmarshal(raw, &intent); err != nil || intent.PodUID != "isolated-pod-2" {
			t.Fatalf("expected pod1 suspended marker reclaimed, got %+v (%v)", intent, err)
		}
		// Another cold-boot replacement after pod2 prepares also reclaims pod2.
		call2(PrepareSleepPath, 3, false, http.StatusOK)
		pod3, call3 := newSleepRetryHandlerAt(t, pod1.dir, "isolated-pod-3")
		call3(PostWakePath, 4, false, http.StatusOK)
		marker = sleepIntentPath(t, pod3.dir)
		raw, err = os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		intent = sleepLeaseIntent{}
		if err := json.Unmarshal(raw, &intent); err != nil || intent.PodUID != "isolated-pod-3" {
			t.Fatalf("expected pod2 suspended marker reclaimed, got %+v (%v)", intent, err)
		}
	})
	t.Run("prepare-drain-retains-completed-predecessor-on-successor-failure", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		rpc.failEdgeWake = true
		call(PostWakePath, 1, false, http.StatusServiceUnavailable)
		rpc.wakeSince = 3000
		call(PostWakePath, 2, false, http.StatusServiceUnavailable)
		rpc.failEdgeWake = false
		rpc.failEdgeEpoch = 2
		// Prepare drains window 1 (succeeds) then fails on window 2.
		call(PrepareSleepPath, 3, false, http.StatusServiceUnavailable)
		rpc.failEdgeEpoch = 0
		rpc.wakeSince = 950
		rpc.wakeUntil = 2500
		call(PostWakePath, 4, false, http.StatusOK)
		if !slices.Equal(rpc.cronCalls, [][2]int64{{950, 2000}, {3000, 4050}}) || len(rpc.mmResumeParams) != 2 {
			t.Fatalf("takeover after failed prepare drain repeated window 1: %v %v", rpc.cronCalls, rpc.mmResumeParams)
		}
	})
	t.Run("snapshot-restore-rejects-stale-wake", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PrepareSleepPath, 5, false, http.StatusOK)
		rpc.podUID = "isolated-pod-2"
		rpc.restart()
		rpc.callOrder = nil
		call(PostWakePath, 4, false, http.StatusConflict)
		if rpc.activeLease != "lease-"+PrepareSleepJobID(5, "gw") || slices.Contains(rpc.callOrder, "gateway.suspend.resume") {
			t.Fatalf("stale wake disturbed adopted snapshot lease: active=%q calls=%v", rpc.activeLease, rpc.callOrder)
		}
		rpc.callOrder = nil
		call(PostWakePath, 5, false, http.StatusOK)
		if rpc.activeLease != "" || !slices.Equal(rpc.leaseIDs, []string{"lease-" + PrepareSleepJobID(5, "gw")}) {
			t.Fatalf("matching wake did not release adopted lease: active=%q leases=%v", rpc.activeLease, rpc.leaseIDs)
		}
	})
	t.Run("reclaim-preserves-unfinished-foreign-markers", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			intent sleepLeaseIntent
		}{
			{
				name: "database",
				intent: sleepLeaseIntent{
					Through: suspendedDatabase, GatewayID: "gw", PodUID: "old-pod", Epoch: 1, SinceMs: 900,
				},
			},
			{
				name: "mattermost",
				intent: sleepLeaseIntent{
					Through: suspendedMattermost, GatewayID: "gw", PodUID: "old-pod", Epoch: 1, SinceMs: 900,
				},
			},
			{
				name: "unresolved-gateway",
				intent: sleepLeaseIntent{
					Through: suspendedGateway, GatewayID: "gw", PodUID: "old-pod", Epoch: 1, SinceMs: 900,
				},
			},
			{
				name: "unready-wake",
				intent: sleepLeaseIntent{
					Through: servicesRunning, GatewayID: "gw", PodUID: "old-pod", Epoch: 1,
					Wakes: []wakeCheckpoint{newWakeCheckpoint(PostWakeRequest{Epoch: 1, GatewayID: "gw", SleptAtMs: 900})},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				oldPath := markerPathFor(dir, "gw", "old-pod")
				raw, err := json.Marshal(tc.intent)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(oldPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				_, call := newSleepRetryHandlerAt(t, dir, "new-pod")
				call(PostWakePath, 5, false, http.StatusOK)
				if _, err := os.Stat(oldPath); err != nil {
					t.Fatalf("reclaimed unfinished %s marker: %v", tc.name, err)
				}
			})
		}
	})
	t.Run("prepare-checkpoint-error-preserves-earlier-epoch", func(t *testing.T) {
		rpc, call := newSleepRetryHandler(t)
		call(PostWakePath, 10, false, http.StatusOK)
		marker := sleepIntentPath(t, rpc.dir)
		if err := os.Rename(marker, marker+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(marker, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(marker, "block"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		call(PrepareSleepPath, 11, false, http.StatusServiceUnavailable)
		if err := os.RemoveAll(marker); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(marker+".saved", marker); err != nil {
			t.Fatal(err)
		}
		rpc.callOrder = nil
		call(PrepareSleepPath, 10, false, http.StatusServiceUnavailable)
		if len(rpc.callOrder) != 0 {
			t.Fatalf("stale prepare bypassed preserved wake fence: %v", rpc.callOrder)
		}
		call(PostWakePath, 10, false, http.StatusOK)
		if len(rpc.mmResumeParams) != 1 || len(rpc.cronCalls) != 1 || slices.Contains(rpc.callOrder, "database.resume") {
			t.Fatalf("replayed completed wake after failed prepare checkpoint: calls=%v mm=%v cron=%v", rpc.callOrder, rpc.mmResumeParams, rpc.cronCalls)
		}
	})
}
