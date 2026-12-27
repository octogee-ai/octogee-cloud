package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// These tests drive repeated signed HTTP requests against a single running
// supervisor. The transport can fail independently of the native lease.
type sleepRetryRPC struct {
	*sleepLifecycleFakeRPC
	status               string
	resumeErr, statusErr error
	edgeBusy             bool
	lostReplies          int
	requests             []string
}

func (r *sleepRetryRPC) GatewaySuspendPrepare(_ context.Context, requestID string) (GatewaySuspension, error) {
	r.record("gateway.suspend.prepare")
	r.requests = append(r.requests, requestID)
	if r.lostReplies > 0 {
		r.lostReplies--
		return GatewaySuspension{}, &OpenclawWireError{Code: "timeout", Message: "lost reply"}
	}
	return GatewaySuspension{Status: "ready", SuspensionID: "lease"}, nil
}

func (r *sleepRetryRPC) GatewaySuspendStatus(context.Context, string) (GatewaySuspension, error) {
	r.record("gateway.suspend.status")
	return GatewaySuspension{Status: r.status, ExpiresAtMs: time.Now().Add(time.Minute).UnixMilli()}, nil
}

func (r *sleepRetryRPC) GatewaySuspendResume(context.Context, string) error {
	r.record("gateway.suspend.resume")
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
	priv, pub := makeFleetKeyPair(t)
	dir := t.TempDir()
	rpc := &sleepRetryRPC{status: "ready", sleepLifecycleFakeRPC: &sleepLifecycleFakeRPC{
		mmSuspendRes:     MattermostSuspendResult{Suspended: true, SuspendedAtMs: 1000, LastSeenPostByChannel: map[string]string{"channel": "cursor"}},
		dbSuspendRes:     DatabaseSuspendResult{Suspended: true, WalCheckpointed: true},
		dbResumeRes:      DatabaseResumeResult{Resumed: true},
		mmResumeRes:      MattermostResumeResult{Resumed: true, ChannelsChecked: 1},
		cronReconcileRes: CronReconcileResult{Reconciled: true},
	}}
	lookup := func(k string) string {
		if k == "GATEWAY_CLASS" {
			return "isolated"
		}
		return ""
	}
	edge := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		_ = json.NewEncoder(rec).Encode(map[string]bool{"ok": true, "busy": rpc.edgeBusy})
		return rec.Result(), nil
	})}
	handler := NewHTTPHandler(ServerOptions{
		GatewayID: "gw", OpenClawDir: dir, PublicKey: pub, InternalServiceKey: randomUUID(), LookupEnv: lookup,
		Lifecycle:      NewLifecycleService("gw", "isolated", dir, true, "alice", nil, rpc, NewRuntimeTracker(), lookup, nil),
		SleepLifecycle: &SleepLifecycleOptions{HTTPClient: edge}, ProbeHealthz: func(context.Context) bool { return true },
	})
	return rpc, func(path string, epoch int64, force bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		job := PrepareSleepJobID(epoch, "gw")
		var body any = PrepareSleepRequest{Epoch: epoch, GatewayID: "gw", Force: force}
		if path == PostWakePath {
			job = PostWakeJobID(epoch, "gw")
			body = PostWakeRequest{Epoch: epoch, GatewayID: "gw", SleptAtMs: 950, WokeAtMs: 2000, LastSeenPostByChannel: map[string]string{"channel": "wake-cursor"}}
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
				rpc.coachDisconnected = true
			} else {
				rpc.statusErr = errors.New("status unavailable")
			}
			call(PostWakePath, 1, false, http.StatusServiceUnavailable)
			rpc.statusErr = nil
			rpc.coachDisconnected = false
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
	for _, name := range []string{"force-change", "new-edge-activity"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			rpc.edgeBusy = name == "force-change"
			call(PrepareSleepPath, 1, rpc.edgeBusy, http.StatusOK)
			rpc.edgeBusy = true
			rpc.callOrder = nil
			call(PrepareSleepPath, 1, false, http.StatusConflict)
			if !slices.Equal(rpc.callOrder, rollback) {
				t.Fatalf("unsafe cached preparation must be unwound: %v", rpc.callOrder)
			}
		})
	}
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
		call(PostWakePath, 1, false, http.StatusConflict)
	})
	for _, name := range []string{"interrupted-wake", "interrupted-cold-wake", "interrupted-db-wake"} {
		t.Run(name, func(t *testing.T) {
			rpc, call := newSleepRetryHandler(t)
			if name != "interrupted-cold-wake" {
				call(PrepareSleepPath, 1, false, http.StatusOK)
			}
			want := []string{"channels.mattermost.resume", "sessions.list"}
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
			if slices.Contains(rpc.callOrder, "database.resume") || len(rpc.requests) != 2 {
				t.Fatalf("uncertain lease admitted ordinary RPCs before resolution: %v", rpc.callOrder)
			}
			rpc.callOrder = nil
			call(path, 2, false, http.StatusOK)
			want := []string{"gateway.suspend.prepare", "gateway.suspend.resume", "database.resume", "channels.mattermost.resume"}
			if len(rpc.callOrder) < len(want) || !slices.Equal(rpc.callOrder[:len(want)], want) || len(rpc.requests) < 3 || rpc.requests[2] != PrepareSleepJobID(1, "gw") {
				t.Fatalf("lost original request identity or restore order: %v %v", rpc.callOrder, rpc.requests)
			}
		})
	}
}
