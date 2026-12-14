package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
)

const (
	DesktopNodePairingInterval     = 5 * time.Second
	DesktopNodePairingIdleInterval = time.Minute
	DesktopNodePairingFastChecks   = 60
	desktopNodePairingCheckTimeout = 30 * time.Second
	desktopNodePairingFailureQuiet = time.Minute
)

type DesktopNodePairingDeps struct {
	Invoke       func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)
	Log          func(message string, fields map[string]any)
	IdentityPath string
	NodeName     string
}

type DesktopNodePairingLoop struct {
	DesktopNodePairingDeps
	Getenv       func(string) string
	Interval     time.Duration
	IdleInterval time.Duration
	Schedule     func(tick func(), every time.Duration) func()
}

type desktopNodePairingRequest struct {
	RequestID   string
	NodeID      string
	DisplayName string
	RemoteIP    string
	Commands    []string
}

func isLocalDesktopNodeAddress(address string) bool {
	return address == "" || strings.TrimPrefix(address, "::ffff:") == "127.0.0.1" || address == "::1"
}

func desktopNodePairingRequests(raw json.RawMessage, deviceID, nodeName string) ([]desktopNodePairingRequest, error) {
	var list struct {
		Pending []map[string]any `json:"pending"`
	}
	if err := json.Unmarshal(raw, &list); err != nil || list.Pending == nil {
		return nil, errors.New("node.pair.list returned no pending array")
	}
	var matching []desktopNodePairingRequest
	for _, entry := range list.Pending {
		requestID, _ := entry["requestId"].(string)
		if requestID == "" {
			return nil, errors.New("node.pair.list returned a pending request without a requestId")
		}
		req := desktopNodePairingRequest{RequestID: requestID}
		req.NodeID, _ = entry["nodeId"].(string)
		req.DisplayName, _ = entry["displayName"].(string)
		req.RemoteIP, _ = entry["remoteIp"].(string)
		if commands, ok := entry["commands"].([]any); ok {
			for _, c := range commands {
				if s, ok := c.(string); ok {
					req.Commands = append(req.Commands, s)
				}
			}
		}
		if req.NodeID == deviceID && req.DisplayName == nodeName && isLocalDesktopNodeAddress(req.RemoteIP) {
			matching = append(matching, req)
		}
	}
	return matching, nil
}

func ApproveDesktopNodePairing(ctx context.Context, deps DesktopNodePairingDeps) ([]string, error) {
	deviceID, err := ReadDesktopNodeIdentity(deps.IdentityPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	nodeName := deps.NodeName
	if nodeName == "" {
		nodeName = defaultDesktopNodeName
	}
	raw, err := deps.Invoke(ctx, "node.pair.list", map[string]any{})
	if err != nil {
		return nil, err
	}
	requests, err := desktopNodePairingRequests(raw, deviceID, nodeName)
	if err != nil {
		return nil, err
	}
	approved := []string{}
	for _, req := range requests {
		if _, err := deps.Invoke(ctx, "node.pair.approve", map[string]any{"requestId": req.RequestID}); err != nil {
			return approved, err
		}
		deps.Log("desktop node pairing approved", map[string]any{"requestId": req.RequestID, "node": req.DisplayName, "commands": req.Commands})
		approved = append(approved, req.RequestID)
	}
	return approved, nil
}

func scheduleDesktopNodePairing(tick func(), every time.Duration) func() {
	ticker := time.NewTicker(every)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ticker.C:
				tick()
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { ticker.Stop(); close(done) }) }
}

func StartDesktopNodePairing(opts DesktopNodePairingLoop) func() {
	if !vmroutes.IsGatewayVM(opts.Getenv) {
		return func() {}
	}
	schedule := opts.Schedule
	if schedule == nil {
		schedule = scheduleDesktopNodePairing
	}
	interval, idleInterval := opts.Interval, opts.IdleInterval
	if interval <= 0 {
		interval = DesktopNodePairingInterval
	}
	if idleInterval <= 0 {
		idleInterval = DesktopNodePairingIdleInterval
	}

	var mu sync.Mutex
	inFlight, idle, stopped := false, false, false
	checks, suppressed := 0, 0
	lastFailure, lastFailureAt := "", time.Time{}
	cancel := func() {}

	var tick func()
	settleIntoIdlePace := func() {
		if idle || stopped {
			return
		}
		idle = true
		cancel()
		cancel = schedule(tick, idleInterval)
	}
	tick = func() {
		mu.Lock()
		if inFlight || stopped {
			mu.Unlock()
			return
		}
		inFlight = true
		checks++
		mu.Unlock()
		go func() {
			ctx, done := context.WithTimeout(context.Background(), desktopNodePairingCheckTimeout)
			approved, err := ApproveDesktopNodePairing(ctx, opts.DesktopNodePairingDeps)
			done()
			mu.Lock()
			defer mu.Unlock()
			inFlight = false
			if err != nil {
				now := time.Now()
				if err.Error() != lastFailure || now.Sub(lastFailureAt) >= desktopNodePairingFailureQuiet {
					opts.Log("desktop node pairing check failed", map[string]any{"error": err.Error(), "repeatsSuppressed": suppressed})
					lastFailure, lastFailureAt, suppressed = err.Error(), now, 0
				} else {
					suppressed++
				}
			} else {
				lastFailure, suppressed = "", 0
				if len(approved) > 0 {
					settleIntoIdlePace()
				}
			}
			if checks >= DesktopNodePairingFastChecks {
				settleIntoIdlePace()
			}
		}()
	}

	mu.Lock()
	cancel = schedule(tick, interval)
	mu.Unlock()
	tick()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		stopped = true
		cancel()
	}
}
