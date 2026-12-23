package provisioner

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestChannelsStartOutlastsAStopThatIsStillRunning(t *testing.T) {
	client := func(t *testing.T, busy int32, outcome map[string]any, delay time.Duration) (*wsGatewayRPCClient, *atomic.Int32) {
		id, err := LoadOrCreateDeviceIdentity(t.TempDir() + "/device.json")
		if err != nil {
			t.Fatal(err)
		}
		var starts atomic.Int32
		rpc := NewGatewayRPCClient(GatewayRPCOptions{
			URL: "ws://pipe.local:18789", Token: "fixture", Identity: &id,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				near, far := net.Pipe()
				go serveMockGatewayWS(far, 4, func(method string, params map[string]any) (bool, any, string) {
					if method != "channels.start" || params["accountId"] != "alice-coach" {
						return false, nil, "unexpected " + method
					}
					reply := map[string]any{"channel": "mattermost", "accountId": "alice-coach", "started": true, "outcome": outcome}
					if starts.Add(1) <= busy {
						reply["outcome"] = map[string]any{"status": "retry", "reason": "stop-in-flight"}
					} else {
						time.Sleep(delay)
					}
					return true, reply, ""
				})
				return near, nil
			},
		})
		t.Cleanup(func() { _ = rpc.Close() })
		return rpc.(*wsGatewayRPCClient), &starts
	}

	t.Run("it asks again until the stop is over", func(t *testing.T) {
		rpc, starts := client(t, 2, map[string]any{"status": "started"}, 0)
		if started, err := rpc.ChannelsStart(t.Context(), "mattermost", "alice-coach"); err != nil || !started || starts.Load() != 3 {
			t.Fatalf("started %v after %d calls: %v", started, starts.Load(), err)
		}
	})
	t.Run("a stop that never ends is an error, not a started account", func(t *testing.T) {
		rpc, _ := client(t, 1000, nil, 0)
		rpc.stopSettle = 700 * time.Millisecond
		if started, err := rpc.ChannelsStart(t.Context(), "mattermost", "alice-coach"); started || err == nil || !strings.Contains(err.Error(), "still stopping") {
			t.Fatalf("started %v: %v", started, err)
		}
	})
	t.Run("a slow start after the stop is not cut off", func(t *testing.T) {
		rpc, _ := client(t, 1, map[string]any{"status": "started"}, 500*time.Millisecond)
		rpc.stopSettle = 700 * time.Millisecond
		if started, err := rpc.ChannelsStart(t.Context(), "mattermost", "alice-coach"); err != nil || !started {
			t.Fatalf("started %v: %v", started, err)
		}
	})
	for name, outcome := range map[string]map[string]any{
		"an account that already runs": {"status": "retry", "reason": "task-owned"},
		"a disabled account":           {"status": "skipped", "reason": "disabled"},
		"a gateway without outcomes":   nil,
	} {
		t.Run(name+" is asked once", func(t *testing.T) {
			rpc, starts := client(t, 0, outcome, 0)
			if _, err := rpc.ChannelsStart(t.Context(), "mattermost", "alice-coach"); err != nil || starts.Load() != 1 {
				t.Fatalf("%d calls: %v", starts.Load(), err)
			}
		})
	}
}
