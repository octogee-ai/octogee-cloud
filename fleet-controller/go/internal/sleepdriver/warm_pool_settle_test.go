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
		name                       string
		retry                      bool
		delay, bind, timeout, want time.Duration
	}{
		{"default", false, 0, second, 0, 2500 * time.Millisecond},
		{"retry", true, 10 * second, second, 0, 10 * second},
		{"elapsed", false, second, 2 * second, 0, 2 * second},
		{"cancel", false, 10 * second, 0, second, 0},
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
					Client: k, Bucket: "homes", FleetControllerPrivateKey: key, PolicySettleDelay: tc.delay,
					PreBindHook:    func(context.Context, WarmPodBindInfo) error { time.Sleep(tc.bind); return nil },
					PostFreezeHook: func(context.Context, string, string) error { unbound = true; return nil },
					HTTPClient: &http.Client{Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost {
							posts.Add(1)
							if elapsed := time.Since(start); elapsed != tc.want {
								t.Errorf("%s after %v, want %v", r.URL.Path, elapsed, tc.want)
							}
						}
						rec := httptest.NewRecorder()
						_, _ = rec.WriteString(`{"ok":true,"status":"ready"}`)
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
