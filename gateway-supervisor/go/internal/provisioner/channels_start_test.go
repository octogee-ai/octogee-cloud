package provisioner

import (
	"context"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestChannelsStartOutlastsAStopThatIsStillRunning(t *testing.T) {
	id, err := LoadOrCreateDeviceIdentity(t.TempDir() + "/device.json")
	if err != nil {
		t.Fatal(err)
	}
	outcome := func(status, reason string) map[string]any {
		return map[string]any{"status": status, "reason": reason}
	}
	for _, tc := range []struct {
		name       string
		stopEnds   time.Duration
		startTakes time.Duration
		outcome    map[string]any
		calls      int
		failure    string
	}{
		{name: "it asks again until the stop is over", stopEnds: 10 * time.Second, outcome: outcome("started", ""), calls: 21},
		{name: "a slow start after the stop is not cut off", stopEnds: 14 * time.Second, startTakes: 20 * time.Second, outcome: outcome("started", ""), calls: 29},
		{name: "a stop that never ends is an error, not a started account", stopEnds: time.Hour, failure: "still stopping"},
		{name: "an account that already runs is asked once", outcome: outcome("retry", "task-owned"), calls: 1},
		{name: "a disabled account is asked once", outcome: outcome("skipped", "disabled"), calls: 1},
		{name: "a gateway without outcomes is asked once", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begin, calls := time.Now(), 0
				rpc := NewGatewayRPCClient(GatewayRPCOptions{
					URL: "ws://pipe.local:18789", Token: "fixture", Identity: &id,
					DialContext: func(context.Context, string, string) (net.Conn, error) {
						near, far := net.Pipe()
						go serveMockGatewayWS(far, 4, func(method string, params map[string]any) (bool, any, string) {
							if method != "channels.start" || params["accountId"] != "alice-coach" {
								return false, nil, "unexpected " + method
							}
							calls++
							reply := map[string]any{"channel": "mattermost", "accountId": "alice-coach", "started": true, "outcome": tc.outcome}
							if time.Since(begin) < tc.stopEnds {
								reply["outcome"] = outcome("retry", "stop-in-flight")
							} else {
								time.Sleep(tc.startTakes)
							}
							return true, reply, ""
						})
						return near, nil
					},
				})
				defer func() { _ = rpc.Close(); synctest.Wait() }()
				started, err := rpc.ChannelsStart(t.Context(), "mattermost", "alice-coach")
				if tc.failure != "" {
					if started || err == nil || !strings.Contains(err.Error(), tc.failure) {
						t.Fatalf("started %v: %v", started, err)
					}
					return
				}
				if err != nil || !started || calls != tc.calls {
					t.Fatalf("started %v after %d calls: %v", started, calls, err)
				}
			})
		})
	}
}
