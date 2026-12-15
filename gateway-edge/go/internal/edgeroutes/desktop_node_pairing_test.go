package edgeroutes

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type pairingGateway struct {
	mu       sync.Mutex
	list     any
	listErr  error
	calls    []string
	approved []string
}

func (g *pairingGateway) invoke(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, method)
	switch method {
	case "node.pair.list":
		if g.listErr != nil {
			return nil, g.listErr
		}
		return json.Marshal(g.list)
	case "node.pair.approve":
		g.approved = append(g.approved, params["requestId"].(string))
		return json.RawMessage(`{"ok":true}`), nil
	}
	return nil, errors.New("unexpected method " + method)
}

func (g *pairingGateway) snapshot() ([]string, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...), append([]string(nil), g.approved...)
}

func writeDesktopNodeIdentity(t *testing.T, seed byte) (string, string) {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i)
	}
	sum := sha256.Sum256(key)
	deviceID := hex.EncodeToString(sum[:])
	path := filepath.Join(t.TempDir(), "identity.json")
	body := `{"deviceId":"` + deviceID + `","publicKey":"` + base64.RawURLEncoding.EncodeToString(key) + `"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, deviceID
}

func pendingNode(requestID, nodeID, displayName string, remoteIP any) map[string]any {
	req := map[string]any{"requestId": requestID, "nodeId": nodeID, "displayName": displayName, "commands": []any{"computer.act"}}
	if remoteIP != nil {
		req["remoteIp"] = remoteIP
	}
	return req
}

type pairingLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *pairingLog) log(message string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, message)
}

func (l *pairingLog) count(message string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if line == message {
			n++
		}
	}
	return n
}

func pairingDeps(gw *pairingGateway, identityPath string, logs *pairingLog) DesktopNodePairingDeps {
	if logs == nil {
		logs = &pairingLog{}
	}
	return DesktopNodePairingDeps{Invoke: gw.invoke, IdentityPath: identityPath, Log: logs.log}
}

func TestDesktopNodePairingApprovesOnlyTheDesktopNodeIdentity(t *testing.T) {
	path, deviceID := writeDesktopNodeIdentity(t, 1)
	otherID := strings.Repeat("ab", 32)
	gw := &pairingGateway{list: map[string]any{
		"pending": []any{
			pendingNode("req-desktop", deviceID, "octogee-desktop", "127.0.0.1"),
			pendingNode("req-desktop-v6", deviceID, "octogee-desktop", "::ffff:127.0.0.1"),
			pendingNode("req-desktop-unreported", deviceID, "octogee-desktop", nil),
			pendingNode("req-name-only", otherID, "octogee-desktop", nil),
			pendingNode("req-name-loopback", otherID, "octogee-desktop", "127.0.0.1"),
			pendingNode("req-remote", deviceID, "octogee-desktop", "10.0.0.9"),
			pendingNode("req-other-name", deviceID, "laptop", "127.0.0.1"),
			map[string]any{"requestId": "req-no-node", "displayName": "octogee-desktop", "remoteIp": "127.0.0.1"},
		},
		"paired": []any{},
	}}
	approved, err := ApproveDesktopNodePairing(context.Background(), pairingDeps(gw, path, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"req-desktop", "req-desktop-v6", "req-desktop-unreported"}
	if !reflect.DeepEqual(approved, want) {
		t.Fatalf("approved %v, want %v", approved, want)
	}
	if _, sent := gw.snapshot(); !reflect.DeepEqual(sent, want) {
		t.Fatalf("node.pair.approve sent for %v, want %v", sent, want)
	}
}

func TestDesktopNodePairingDoesNothingWithoutAnIdentityFile(t *testing.T) {
	gw := &pairingGateway{list: map[string]any{"pending": []any{pendingNode("req", strings.Repeat("ab", 32), "octogee-desktop", nil)}}}
	approved, err := ApproveDesktopNodePairing(context.Background(), pairingDeps(gw, filepath.Join(t.TempDir(), "missing.json"), nil))
	if err != nil || len(approved) != 0 {
		t.Fatalf("approved %v err %v", approved, err)
	}
	if calls, _ := gw.snapshot(); len(calls) != 0 {
		t.Fatalf("gateway called without a desktop identity: %v", calls)
	}
}

func TestDesktopNodePairingRefusesAnInvalidIdentityFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	if err := os.WriteFile(path, []byte(`{"deviceId":"`+strings.Repeat("ab", 32)+`","publicKey":"`+strings.Repeat("A", 43)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gw := &pairingGateway{list: map[string]any{"pending": []any{}}}
	if _, err := ApproveDesktopNodePairing(context.Background(), pairingDeps(gw, path, nil)); err == nil {
		t.Fatal("expected a fingerprint mismatch to be refused")
	}
	if calls, _ := gw.snapshot(); len(calls) != 0 {
		t.Fatalf("gateway called with an invalid identity: %v", calls)
	}
}

func TestDesktopNodePairingRejectsMalformedLists(t *testing.T) {
	path, deviceID := writeDesktopNodeIdentity(t, 2)
	for _, list := range []any{
		map[string]any{"paired": []any{}},
		map[string]any{"pending": []any{map[string]any{"nodeId": deviceID, "displayName": "octogee-desktop"}}},
	} {
		gw := &pairingGateway{list: list}
		if _, err := ApproveDesktopNodePairing(context.Background(), pairingDeps(gw, path, nil)); err == nil {
			t.Fatalf("expected %v to be rejected", list)
		}
		if _, sent := gw.snapshot(); len(sent) != 0 {
			t.Fatalf("approved from a malformed list: %v", sent)
		}
	}
}

func TestDesktopNodePairingLoopDoesNothingOnAGatewayWithoutADesktop(t *testing.T) {
	path, deviceID := writeDesktopNodeIdentity(t, 3)
	gw := &pairingGateway{list: map[string]any{"pending": []any{pendingNode("req", deviceID, "octogee-desktop", "127.0.0.1")}}}
	for _, env := range []map[string]string{
		{"GATEWAY_CLASS": "shared", "GATEWAY_RUNTIME_KIND": "gce-vm"},
		{"GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "cluster"},
	} {
		scheduled := false
		stop := StartDesktopNodePairing(DesktopNodePairingLoop{
			DesktopNodePairingDeps: pairingDeps(gw, path, nil),
			Getenv:                 func(k string) string { return env[k] },
			Schedule:               func(func(), time.Duration) func() { scheduled = true; return func() {} },
		})
		stop()
		if scheduled {
			t.Fatalf("pairing loop scheduled on %v", env)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if calls, _ := gw.snapshot(); len(calls) != 0 {
		t.Fatalf("gateway called on a gateway without a desktop: %v", calls)
	}
}

func TestDesktopNodePairingLoopSlowsAfterApprovalAndReportsRepeatedFailuresOnce(t *testing.T) {
	path, deviceID := writeDesktopNodeIdentity(t, 4)
	vm := func(k string) string {
		return map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm"}[k]
	}

	gw := &pairingGateway{list: map[string]any{"pending": []any{pendingNode("req", deviceID, "octogee-desktop", "127.0.0.1")}}}
	var mu sync.Mutex
	var paces []time.Duration
	cancelled := 0
	stop := StartDesktopNodePairing(DesktopNodePairingLoop{
		DesktopNodePairingDeps: pairingDeps(gw, path, nil),
		Getenv:                 vm,
		Interval:               5 * time.Second,
		IdleInterval:           time.Minute,
		Schedule: func(_ func(), every time.Duration) func() {
			mu.Lock()
			paces = append(paces, every)
			mu.Unlock()
			return func() { mu.Lock(); cancelled++; mu.Unlock() }
		},
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(paces)
		mu.Unlock()
		if n == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	mu.Lock()
	if !reflect.DeepEqual(paces, []time.Duration{5 * time.Second, time.Minute}) || cancelled != 2 {
		t.Fatalf("paces %v cancelled %d", paces, cancelled)
	}
	mu.Unlock()

	failing := &pairingGateway{listErr: errors.New("gateway starting")}
	logs := &pairingLog{}
	var tick func()
	StartDesktopNodePairing(DesktopNodePairingLoop{
		DesktopNodePairingDeps: pairingDeps(failing, path, logs),
		Getenv:                 vm,
		Schedule:               func(fn func(), _ time.Duration) func() { tick = fn; return func() {} },
	})
	waitCalls := func(n int) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if calls, _ := failing.snapshot(); len(calls) >= n {
				time.Sleep(5 * time.Millisecond)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("expected %d checks", n)
	}
	waitCalls(1)
	tick()
	waitCalls(2)
	if n := logs.count("desktop node pairing check failed"); n != 1 {
		t.Fatalf("logged %d failures, want 1", n)
	}
}
