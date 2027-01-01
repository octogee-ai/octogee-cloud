package sleepdriver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWarmClaimPolicyDelay(t *testing.T) {
	const second = time.Second
	for _, tc := range []struct {
		name                             string
		retry                            bool
		poll, delay, bind, timeout, want time.Duration
	}{
		{name: "default", bind: second, want: second},
		{name: "fast-poll", poll: 100 * time.Millisecond, want: 0},
		{name: "retry", retry: true, delay: 10 * second, bind: second, want: 10 * second},
		{name: "elapsed", delay: second, bind: 2 * second, want: 2 * second},
		{name: "cancel", delay: 10 * second, timeout: second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newFakeWarmKubeClient()
				pod := makeWarmPod("warm", "uid", "1", "10.0.0.1", "", "standby", "gw", "edge")
				if tc.retry {
					// State left by an interruption between reservation and the claim calls.
					labels := pod.Metadata.Labels
					labels["app"], labels[WarmPoolStateLabelKey] = "octogee-gateway", "claiming"
					labels["gateway-id"], labels["octogee.ai/claiming-instance"] = "gw-alice", "gw-alice"
				}
				k.pods["warm"] = pod
				k.secrets["gateway-auth-token-gw-alice"] = map[string]any{"data": map[string]any{"token": "YQ=="}}
				_, key, _ := generateTestEd25519KeypairPEM(t)
				var posts atomic.Int32
				var unbound bool
				start := time.Now()
				d, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
					Client: k, Bucket: "homes", FleetControllerPrivateKey: key,
					PollInterval: tc.poll, PolicySettleDelay: tc.delay,
					PreBindHook:    func(context.Context, WarmPodBindInfo) error { time.Sleep(tc.bind); return nil },
					PostFreezeHook: func(_ context.Context, _, _, uid string) error { unbound = uid == "uid"; return nil },
					HTTPClient: &http.Client{Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost {
							posts.Add(1)
							if elapsed := time.Since(start); elapsed != tc.want {
								t.Errorf("%s after %v, want %v", r.URL.Path, elapsed, tc.want)
							}
						}
						rec := httptest.NewRecorder()
						if r.Method == http.MethodGet && r.URL.Port() == "3001" {
							_, _ = rec.WriteString(`{"status":"ok"}`)
						} else {
							_, _ = rec.WriteString(`{"ok":true,"status":"ready"}`)
						}
						return rec.Result(), nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if tc.timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				_, err = d.Restore(ctx, GatewaySleepTarget{GatewayID: "gw-alice", Namespace: "gw-ns", GatewayImage: "gw", EdgeImage: "edge"}, SnapshotRef{})
				if tc.timeout > 0 {
					if elapsed := time.Since(start); elapsed != tc.timeout {
						t.Errorf("rollback after %v, want %v", elapsed, tc.timeout)
					}
					if !errors.Is(err, context.DeadlineExceeded) || posts.Load() != 0 || !unbound || len(k.pods) != 0 {
						t.Fatalf("cancelled claim: err=%v posts=%d unbound=%v pods=%d", err, posts.Load(), unbound, len(k.pods))
					}
				} else if err != nil || posts.Load() != 2 {
					t.Fatalf("claim: err=%v posts=%d", err, posts.Load())
				}
			})
		})
	}
}
