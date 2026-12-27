package whiteboard

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUpgradeHandlerRejectsInvalidExpiredAndReusedTickets(t *testing.T) {
	now := time.Unix(1000, 0)
	tickets := NewTicketStore(TicketStoreOptions{
		Now: func() time.Time { return now },
		TTL: time.Second,
	})
	crdt := NewCrdtServer(CrdtServerOptions{Heartbeat: -1})
	defer crdt.Close()

	upgrader := NewUpgradeHandler(UpgradeHandlerDeps{
		Tickets:        tickets,
		Server:         crdt,
		AllowedOrigins: []string{"https://app.example.com"},
	})

	nonWB := httptest.NewRequest(http.MethodGet, "/internal/other/ws", nil)
	nonWBRec := httptest.NewRecorder()
	upgrader.ServeHTTP(nonWBRec, nonWB)
	if nonWBRec.Code != http.StatusUnauthorized {
		t.Fatalf("non-whiteboard status = %d, want 401", nonWBRec.Code)
	}

	malformed := httptest.NewRequest(http.MethodGet, WhiteboardWSPrefix+"not-a-uuid", nil)
	malformedRec := httptest.NewRecorder()
	upgrader.ServeHTTP(malformedRec, malformed)
	if malformedRec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed ticket status = %d, want 401", malformedRec.Code)
	}

	expired := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "demo", UID: "u1", Writable: true})
	now = now.Add(2 * time.Second)
	expiredReq := httptest.NewRequest(http.MethodGet, WhiteboardWSPrefix+expired.Ticket, nil)
	expiredRec := httptest.NewRecorder()
	upgrader.ServeHTTP(expiredRec, expiredReq)
	if expiredRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired ticket status = %d, want 401", expiredRec.Code)
	}

	singleUse := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "demo", UID: "u1", Writable: true})
	badOrigin := httptest.NewRequest(http.MethodGet, WhiteboardWSPrefix+singleUse.Ticket, nil)
	badOrigin.Header.Set("Origin", "https://evil.example.com")
	badOriginRec := httptest.NewRecorder()
	upgrader.ServeHTTP(badOriginRec, badOrigin)
	if badOriginRec.Code != http.StatusForbidden {
		t.Fatalf("bad origin status = %d, want 403", badOriginRec.Code)
	}

	peer := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+singleUse.Ticket, "https://app.example.com")
	defer peer.Close()

	reusedReq := httptest.NewRequest(http.MethodGet, WhiteboardWSPrefix+singleUse.Ticket, nil)
	reusedReq.Header.Set("Origin", "https://app.example.com")
	reusedRec := httptest.NewRecorder()
	upgrader.ServeHTTP(reusedRec, reusedReq)
	if reusedRec.Code != http.StatusUnauthorized {
		t.Fatalf("reused ticket status = %d, want 401", reusedRec.Code)
	}
}

func TestCrdtServerMalformedFramesAndDisconnectCleanup(t *testing.T) {
	tickets := NewTicketStore(TicketStoreOptions{})
	crdt := NewCrdtServer(CrdtServerOptions{Heartbeat: -1, IdleEvict: 80 * time.Millisecond})
	defer crdt.Close()

	upgrader := NewUpgradeHandler(UpgradeHandlerDeps{
		Tickets:        tickets,
		Server:         crdt,
		AllowedOrigins: []string{"https://app.example.com"},
	})

	healthyTicket := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "malformed", UID: "good", Writable: true})
	healthy := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+healthyTicket.Ticket, "https://app.example.com")
	defer healthy.Close()
	hCh := startPeerReader(healthy)
	_ = readPeerTimeout(t, hCh, "healthy init")

	badPayloads := []struct {
		text bool
		data []byte
	}{
		{false, []byte{}},
		{false, []byte{99, 1, 2, 3}},
		{false, []byte{byte(MsgSync), byte(SyncUpdate), 3, 255, 255, 255}},
		{true, []byte("plain-text-frame")},
	}
	for _, tc := range badPayloads {
		tok := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "malformed", UID: "rogue", Writable: true})
		rogue := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+tok.Ticket, "https://app.example.com")
		rCh := startPeerReader(rogue)
		_ = readPeerTimeout(t, rCh, "rogue init")
		if tc.text {
			_ = rogue.WriteText(tc.data)
		} else {
			_ = rogue.WriteBinary(tc.data)
		}
		var gotClose bool
		deadline := time.After(2 * time.Second)
		for !gotClose {
			select {
			case f, ok := <-rCh:
				if !ok {
					gotClose = true
					break
				}
				if f.err != nil {
					gotClose = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for rogue close")
			}
		}
		_ = rogue.Close()
	}

	sampleUpdate := []byte{4, 5, 6}
	if err := healthy.WriteBinary(encodeSyncUpdate(sampleUpdate)); err != nil {
		t.Fatalf("healthy WriteBinary failed: %v", err)
	}
	// Frames from one peer are handled in order, so this reply means the update is stored.
	if err := healthy.WriteBinary(encodeSyncStep1([]byte{0})); err != nil {
		t.Fatalf("healthy sync request failed: %v", err)
	}
	stored := readPeerTimeout(t, hCh, "healthy stored update")
	if stored.err != nil || !bytes.Equal(stored.data, encodeSyncStep2(sampleUpdate)) {
		t.Fatalf("update was not stored: %v %v", stored.data, stored.err)
	}

	observerTicket := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "malformed", UID: "obs", Writable: true})
	observer := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+observerTicket.Ticket, "https://app.example.com")
	defer observer.Close()
	oCh := startPeerReader(observer)
	_ = readPeerTimeout(t, oCh, "observer init")
	upd := readPeerTimeout(t, oCh, "observer initial update")
	if upd.err != nil || !bytes.Equal(upd.data, encodeSyncStep2(sampleUpdate)) {
		t.Fatalf("observer did not receive persisted update: %v %v", upd.data, upd.err)
	}

	_ = healthy.WriteBinary(encodeAwarenessFrame(encodeAwarenessStates(map[uint64]awarenessState{
		88: {clock: 1, state: `{"user":"Alice"}`},
	})))
	aw := readPeerTimeout(t, oCh, "observer awareness add")
	if aw.err != nil || len(aw.data) == 0 || aw.data[0] != byte(MsgAwareness) {
		t.Fatalf("expected awareness frame, got %v %v", aw.data, aw.err)
	}

	_ = healthy.WriteClose(1000, "bye")
	awRemove := readPeerTimeout(t, oCh, "observer awareness remove")
	if awRemove.err != nil || len(awRemove.data) == 0 || awRemove.data[0] != byte(MsgAwareness) {
		t.Fatalf("expected awareness removal frame, got %v %v", awRemove.data, awRemove.err)
	}

	_ = observer.WriteClose(1000, "bye")
	time.Sleep(25 * time.Millisecond)

	rejoinTicket := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "malformed", UID: "rejoin", Writable: true})
	rejoin := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+rejoinTicket.Ticket, "https://app.example.com")
	rCh := startPeerReader(rejoin)
	_ = readPeerTimeout(t, rCh, "rejoin init")
	rejoinUpd := readPeerTimeout(t, rCh, "rejoin update")
	if rejoinUpd.err != nil || !bytes.Equal(rejoinUpd.data, encodeSyncStep2(sampleUpdate)) {
		t.Fatalf("room was evicted prematurely: %v %v", rejoinUpd.data, rejoinUpd.err)
	}
	time.Sleep(100 * time.Millisecond)
	if crdt.RoomCount() != 1 {
		t.Fatalf("expected room to remain active after reconnect, roomCount=%d", crdt.RoomCount())
	}
	_ = rejoin.WriteClose(1000, "bye")
}
