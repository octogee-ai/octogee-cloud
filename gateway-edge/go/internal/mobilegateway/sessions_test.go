package mobilegateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func (f *pairingFixture) operator() *ws.Conn {
	f.t.Helper()
	f.connect(phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "bootstrap"))
	c, hello := f.connect(phoneConnect(f.key, "operator", nativeNonce, "deviceToken", "operator-token"))
	if hello["ok"] != true {
		f.t.Fatalf("operator hello %v", hello)
	}
	return c
}

func (f *pairingFixture) send(c *ws.Conn, frame map[string]any) {
	raw, _ := json.Marshal(frame)
	_ = c.WriteText(string(raw))
}

func (f *pairingFixture) state() string {
	f.broker.mu.Lock()
	defer f.broker.mu.Unlock()
	return f.broker.binding.State
}

func TestMobileSocketMapsThePhonesDefaultSessionToItsConversation(t *testing.T) {
	f := newPairingFixture(t)
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "h1", "method": "chat.history", "params": map[string]any{"sessionKey": "main"}})
	canonical := "agent:octogee-walter-coach:mattermost:group:" + strings.Repeat("c", 26)
	if sent := <-f.requests; sent["params"].(map[string]any)["sessionKey"] != canonical {
		t.Fatalf("gateway received %v", sent)
	}
	if f.broker.fields["session"]["agentId"] != "octogee-walter-coach" {
		t.Fatalf("session lookup %v", f.broker.fields["session"])
	}
	reply := readFrame(t, c)
	payload := reply["payload"].(map[string]any)
	if payload["sessionKey"] != "main" || payload["sessions"].([]any)[0].(map[string]any)["key"] != "main" {
		t.Fatalf("phone received %v", reply)
	}
}

func TestMobileSocketRecordsTheOperatorTokenARotationIssues(t *testing.T) {
	f := newPairingFixture(t)
	f.rotation = make(chan struct{})
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "r1", "method": "device.token.rotate", "params": map[string]any{"deviceId": f.key.deviceID, "role": "operator"}})
	<-f.requests
	time.Sleep(150 * time.Millisecond)
	if state := f.state(); state != "active" {
		t.Fatalf("a re-check during the rotation left the enrollment %s", state)
	}
	close(f.rotation)
	if reply := readFrame(t, c); reply["payload"].(map[string]any)["token"] != "rotated-operator" {
		t.Fatalf("phone received %v", reply)
	}
	f.broker.mu.Lock()
	tokens := f.broker.binding.HTTPTokens
	f.broker.mu.Unlock()
	if len(tokens) != 1 || tokens[0].Hash != Digest("rotated-operator") || tokens[0].IssuedAtMs != 2 {
		t.Fatalf("recorded tokens %v", tokens)
	}
	time.Sleep(100 * time.Millisecond)
	if state := f.state(); state != "active" {
		t.Fatalf("enrollment %s after the rotation", state)
	}
}

func TestMobileSocketRevokesTheEnrollmentWhenTheNativeTokenIsWithheld(t *testing.T) {
	f := newPairingFixture(t)
	f.withhold = true
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "r1", "method": "device.token.rotate", "params": map[string]any{"deviceId": f.key.deviceID, "role": "operator"}})
	if reply := readFrame(t, c); reply["payload"].(map[string]any)["tokenDelivery"] != "withheld-cross-device" {
		t.Fatalf("phone received %v", reply)
	}
	if reason := closedWith(t, c); reason != "mobile-device-revoked" && reason != "capability-revoked" {
		t.Fatalf("close %q", reason)
	}
	if state := f.state(); state != "revoked" {
		t.Fatalf("state %s", state)
	}
}

func TestMobileSocketRevokesTheEnrollmentWhenThePhoneRemovesItsPairing(t *testing.T) {
	f := newPairingFixture(t)
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "p1", "method": "device.pair.remove", "params": map[string]any{"deviceId": f.key.deviceID}})
	if reason := closedWith(t, c); reason != "mobile-device-revoked" {
		t.Fatalf("close %q", reason)
	}
	if state := f.state(); state != "revoked" {
		t.Fatalf("state %s", state)
	}
}

func TestMobileTransportFinishesARotationWhoseRequestIdIsReused(t *testing.T) {
	enroll := NewEnrollments()
	tr := newTransport(&Binding{ID: enrollmentID, DeviceID: "device"}, &pairingBroker{fields: map[string]map[string]any{}}, nil, enroll, time.Now, "https://api.example.test", "/base", func(string) {})
	defer tr.stop()
	rotate := map[string]any{"type": "req", "id": "r1", "method": "device.token.rotate", "params": map[string]any{"deviceId": "device", "role": "operator"}}
	for i := 0; i < 2; i++ {
		if err := tr.ObserveRequest(rotate); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tr.AcceptFrame(context.Background(), map[string]any{"type": "res", "id": "r1", "ok": false}); err != nil {
		t.Fatal(err)
	}
	if enroll.rotating(enrollmentID) {
		t.Fatal("a rotation whose request id was reused stayed in progress")
	}
}

func TestMobileSocketRevokesTheEnrollmentWhenThePhoneRevokesItsToken(t *testing.T) {
	f := newPairingFixture(t)
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "v1", "method": "device.token.revoke", "params": map[string]any{"deviceId": f.key.deviceID, "role": "operator"}})
	if reason := closedWith(t, c); reason != "mobile-device-revoked" && reason != "capability-revoked" {
		t.Fatalf("close %q", reason)
	}
	if state := f.state(); state != "revoked" {
		t.Fatalf("state %s", state)
	}
}

func TestMobileSocketRefusesASessionForAnAgentThePlatformRefuses(t *testing.T) {
	f := newPairingFixture(t)
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "h1", "method": "chat.history", "params": map[string]any{"sessionKey": "agent:octogee-bob-coach:main"}})
	if reply := readFrame(t, c); reply["id"] != "h1" || reply["ok"] != false {
		t.Fatalf("phone received %v", reply)
	}
	select {
	case sent := <-f.requests:
		t.Fatalf("gateway received %v", sent)
	default:
	}
}
