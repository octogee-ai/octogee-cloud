package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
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
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixture(t)
		c := f.operator()
		f.send(c, map[string]any{"type": "req", "id": "h1", "method": "chat.history", "params": map[string]any{"sessionKey": "main"}})
		canonical := "agent:octogee-walter-coach:mattermost:group:" + strings.Repeat("c", 26)
		if sent := <-f.requests; sent["params"].(map[string]any)["sessionKey"] != canonical {
			t.Fatalf("gateway received %v", sent)
		}
		if session := f.broker.callFields("session"); session["agentId"] != "octogee-walter-coach" {
			t.Fatalf("session lookup %v", session)
		}
		reply := readFrame(t, c)
		payload := reply["payload"].(map[string]any)
		if payload["sessionKey"] != "main" || payload["sessions"].([]any)[0].(map[string]any)["key"] != "main" {
			t.Fatalf("phone received %v", reply)
		}
	})
}

func TestMobileSocketRecordsTheOperatorTokenARotationIssues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestMobileSocketRevokesTheEnrollmentWhenTheNativeTokenIsWithheld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestMobileSocketRevokesTheEnrollmentWhenThePhoneRemovesItsPairing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixture(t)
		c := f.operator()
		f.send(c, map[string]any{"type": "req", "id": "p1", "method": "device.pair.remove", "params": map[string]any{"deviceId": f.key.deviceID}})
		if reason := closedWith(t, c); reason != "mobile-device-revoked" {
			t.Fatalf("close %q", reason)
		}
		if state := f.state(); state != "revoked" {
			t.Fatalf("state %s", state)
		}
	})
}

func TestMobileSocketBridgesTheDesktopObserverItWasGranted(t *testing.T) {
	f := newPairingFixture(t)
	c := f.operator()
	f.send(c, map[string]any{"type": "req", "id": "d1", "method": "desktop.observe", "params": map[string]any{}})
	<-f.requests
	reply := readFrame(t, c)
	path, _ := reply["payload"].(map[string]any)["wsPath"].(string)
	prefix := "/g/walter/openclaw/mobile/" + enrollmentID + "/desktop/observe?token="
	if !strings.HasPrefix(path, prefix) {
		t.Fatalf("desktop observer result %v", reply)
	}

	forged, _, err := f.open("/api"+prefix+"forged", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reason := closedWith(t, forged); reason != "invalid-mobile-auxiliary" {
		t.Fatalf("forged ticket close %q", reason)
	}

	observer, _, err := f.open("/api"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := observer.WriteBinary([]byte("frame")); err != nil {
		t.Fatal(err)
	}
	_ = observer.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, data, err := observer.ReadMessage(); err != nil || string(data) != "frame" {
		t.Fatalf("observer echo %q %v", data, err)
	}

	again, _, err := f.open("/api"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reason := closedWith(t, again); reason != "invalid-mobile-auxiliary" {
		t.Fatalf("reused ticket close %q", reason)
	}

	f.broker.mu.Lock()
	f.broker.binding.State = "revoked"
	f.broker.mu.Unlock()
	_ = observer.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, err := observer.ReadMessage()
		if err == nil {
			continue
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			t.Fatal("observer outlived its enrollment")
		}
		break
	}
}

func (f *pairingFixture) checks() (int, int) {
	f.broker.mu.Lock()
	authorizes := 0
	for _, op := range f.broker.ops {
		if op == "authorize" {
			authorizes++
		}
	}
	f.broker.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	return authorizes, f.pairLists
}

func TestMobileSocketsOfOneEnrollmentShareOnePeriodicCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixtureChecking(t, 50*time.Millisecond)
		f.operator()
		time.Sleep(60 * time.Millisecond)
		authorizes, lists := f.checks()
		time.Sleep(500 * time.Millisecond)
		moreAuthorizes, moreLists := f.checks()
		if moreAuthorizes-authorizes > 11 || moreLists-lists > 11 {
			t.Fatalf("two sockets made %d authorize calls and %d device lists over ten checks", moreAuthorizes-authorizes, moreLists-lists)
		}
		if state := f.state(); state != "active" {
			t.Fatalf("enrollment %s", state)
		}
	})
}

func TestMobileEnrollmentCheckContinuesAfterItsFirstSocketCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixtureChecking(t, 50*time.Millisecond)
		node, _ := f.connect(phoneConnect(f.key, "node", nativeNonce, "bootstrapToken", "bootstrap"))
		operator, hello := f.connect(phoneConnect(f.key, "operator", nativeNonce, "deviceToken", "operator-token"))
		if hello["ok"] != true {
			t.Fatalf("operator hello %v", hello)
		}
		_ = node.Close()
		time.Sleep(60 * time.Millisecond)
		f.broker.mu.Lock()
		f.broker.binding.State = "revoked"
		f.broker.mu.Unlock()
		start := time.Now()
		if reason := closedWith(t, operator); reason != "capability-revoked" {
			t.Fatalf("close %q", reason)
		}
		if waited := time.Since(start); waited > 150*time.Millisecond {
			t.Fatalf("remaining socket closed %v after revocation, interval 50ms", waited)
		}
	})
}

func TestMobileSocketRecordsARotationThatAnswersAfterItsRequestTimedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixtureWith(t, 100*time.Millisecond)
		f.rotation = make(chan struct{})
		c := f.operator()
		f.send(c, map[string]any{"type": "req", "id": "r1", "method": "device.token.rotate", "params": map[string]any{"deviceId": f.key.deviceID, "role": "operator"}})
		<-f.requests
		if reply := readFrame(t, c); reply["ok"] != false {
			t.Fatalf("phone received %v before the rotation answered", reply)
		}
		close(f.rotation)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			f.broker.mu.Lock()
			tokens := f.broker.binding.HTTPTokens
			f.broker.mu.Unlock()
			if len(tokens) == 1 && tokens[0].Hash == Digest("rotated-operator") {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("a rotation that answered late was never recorded")
	})
}

func (f *pairingFixture) brokerOps(op string) int {
	f.broker.mu.Lock()
	defer f.broker.mu.Unlock()
	n := 0
	for _, o := range f.broker.ops {
		if o == op {
			n++
		}
	}
	return n
}

func TestMobileSocketLooksUpTheDefaultConversationOncePerCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixtureChecking(t, 400*time.Millisecond)
		c := f.operator()
		history := func(id string) {
			f.send(c, map[string]any{"type": "req", "id": id, "method": "chat.history", "params": map[string]any{"sessionKey": "main"}})
			<-f.requests
			if reply := readFrame(t, c); reply["payload"].(map[string]any)["sessionKey"] != "main" {
				t.Fatalf("phone received %v", reply)
			}
		}
		for _, id := range []string{"h1", "h2", "h3"} {
			history(id)
		}
		if n := f.brokerOps("session"); n != 1 {
			t.Fatalf("%d session lookups for three requests before a check", n)
		}
		time.Sleep(600 * time.Millisecond)
		history("h4")
		if n := f.brokerOps("session"); n != 2 {
			t.Fatalf("%d session lookups after a check", n)
		}
	})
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
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixture(t)
		c := f.operator()
		f.send(c, map[string]any{"type": "req", "id": "v1", "method": "device.token.revoke", "params": map[string]any{"deviceId": f.key.deviceID, "role": "operator"}})
		if reason := closedWith(t, c); reason != "mobile-device-revoked" && reason != "capability-revoked" {
			t.Fatalf("close %q", reason)
		}
		if state := f.state(); state != "revoked" {
			t.Fatalf("state %s", state)
		}
	})
}

func TestMobileSocketRefusesASessionForAnAgentThePlatformRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestMobileSocketHoldsAPhoneToItsOwnInFlightLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPairingFixture(t)
		c := f.operator()
		f.unanswered.Store(true)
		for i := 0; i < openclawcontrol.MobileMaxInFlight; i++ {
			f.send(c, map[string]any{"type": "req", "id": fmt.Sprintf("h%d", i), "method": "health", "params": map[string]any{}})
		}
		f.send(c, map[string]any{"type": "req", "id": "over", "method": "health", "params": map[string]any{}})
		reply := readFrame(t, c)
		if reply["id"] != "over" || reply["ok"] != false || !strings.Contains(fmt.Sprint(reply["error"]), "inflight-limited") {
			t.Fatalf("phone received %v", reply)
		}
	})
}
