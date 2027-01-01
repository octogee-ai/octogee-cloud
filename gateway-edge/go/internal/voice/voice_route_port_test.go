package voice

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func okNative(conn *ws.Conn, reqID, method string) {
	if method == "talk.session.create" {
		createdOK(conn, reqID)
		talkEvent(conn, `"type":"ready"`)
		return
	}
	_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
}

func silentNative(conn *ws.Conn, reqID, method string) {
	if method == "talk.session.create" {
		okNative(conn, reqID, method)
	}
}

var nativeSides = map[string]nativeScript{"answers": okNative, "stays silent": silentNative}

func withEachNative(t *testing.T, test func(*testing.T, nativeScript)) {
	t.Helper()
	for name, native := range nativeSides {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, native) })
		})
	}
}

func waitOutSilentNative(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { time.Sleep(30 * time.Second) })
}

func waitGrantRevoked(t *testing.T, b *fallbackBroker) {
	t.Helper()
	select {
	case <-b.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("grant never revoked")
	}
}

func TestVoiceMigrationHoldCountsCallsInTheirHandshakeAndOutlastsItsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var clockMu sync.Mutex
		now := time.Unix(1_700_000_000, 0)
		clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		broker := newFallbackBroker()
		broker.registry = NewVoiceMigrationRegistry(time.Hour, clock)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		broker.ready = func() bool {
			once.Do(func() { close(entered); <-release })
			return true
		}
		started := make(chan *fallbackRun, 1)
		go func() { started <- startFallbackRunWith(t, broker, false, true, okNative, sessionStart("")) }()
		<-entered
		if n, err := broker.registry.Hold("alice", "move-1"); err != nil || n != 1 {
			t.Fatalf("hold during the handshake counted %d calls (%v)", n, err)
		}
		if _, err := broker.registry.Resume("alice", "old-move"); err == nil {
			t.Fatal("another migration resumed a live hold")
		}
		close(release)
		run := <-started
		run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
		if n, _ := broker.registry.Hold("alice", "move-1"); n != 1 {
			t.Fatalf("hold counted %d calls", n)
		}
		clockMu.Lock()
		now = now.Add(holdTakeoverAfter + 59*time.Second)
		clockMu.Unlock()
		if broker.registry.Begin("alice", func() {}) != nil {
			t.Fatal("admission reopened once the takeover lease passed")
		}
		run.none(t, isFatalError)
		if err := run.client.Close(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			if n, _ := broker.registry.Hold("alice", "move-1"); n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("a closed call stayed counted under the hold")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

func TestNativeVoiceArchivesATimedOutCallWhileItsGrantIsStillActive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := newFallbackBroker()
		broker.grantTTL = voiceArchiveHeadroom + 300*time.Millisecond
		broker.rebind = func(b *VoiceGrantBinding) { b.ExpiresAt = time.Now().Add(voiceArchiveHeadroom).UnixMilli() }
		expires := time.Now().Add(broker.grantTTL)
		run := startFallbackRunWith(t, broker, true, false, okNative, sessionStart(""))
		run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
		native := <-run.native
		talkEvent(native, `"type":"transcript","role":"user","text":"Keep this record","final":true,"transcriptId":"voice:native:1"`)
		run.waitFor(t, func(ev map[string]any) bool {
			return isFatalError(ev) && ev["message"] == "This voice session expired. Start voice again."
		})
		waitGrantRevoked(t, broker)
		broker.mu.Lock()
		defer broker.mu.Unlock()
		if want := []string{"archive:relay-1", "end-grant"}; !reflect.DeepEqual(broker.journal, want) {
			t.Fatalf("journal %v", broker.journal)
		}
		if want := []VoiceArchiveEntry{{TranscriptID: "voice:native:1", Role: "user", Text: "Keep this record"}}; !reflect.DeepEqual(broker.archived, want) {
			t.Fatalf("archived %v", broker.archived)
		}
		if !broker.archTime.Add(5 * time.Second).Before(expires) {
			t.Fatalf("archived %v, too close to grant expiry %v", broker.archTime, expires)
		}
	})
}

func TestPlatformVoiceExposesNothingWhileItsGrantBindingIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := newFallbackBroker()
		broker.binding, broker.hold = make(chan struct{}), make(chan struct{})
		run := startFallbackRunWith(t, broker, false, true, okNative, sessionStart(""))
		<-broker.binding
		run.none(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
		run.relay.mu.Lock()
		stt := run.relay.stt
		run.relay.mu.Unlock()
		if stt != 0 {
			t.Fatalf("opened %d speech streams before the grant was bound", stt)
		}
		_ = run.client.Close()
		close(broker.hold)
		waitGrantRevoked(t, broker)
		run.relay.mu.Lock()
		defer run.relay.mu.Unlock()
		if run.relay.stt != 0 {
			t.Fatalf("a late binding opened %d speech streams for a closed call", run.relay.stt)
		}
	})
}

func TestPlatformVoiceRevokesTheGrantWhenItsBindingIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := newFallbackBroker()
		broker.rebind = func(b *VoiceGrantBinding) { b.SessionID = "another-session" }
		run := startFallbackRunWith(t, broker, false, true, okNative, sessionStart(""))
		run.waitFor(t, func(ev map[string]any) bool {
			return isFatalError(ev) && ev["message"] == "This voice conversation is not available. Reconnect from your current conversation."
		})
		waitGrantRevoked(t, broker)
		run.none(t, func(ev map[string]any) bool {
			return ev["type"] == "session.ready" || strings.Contains(fmt.Sprint(ev), strings.Repeat("a", 43))
		})
		select {
		case <-broker.ended:
			t.Fatal("grant revoked twice")
		default:
		}
	})
}
