package whiteboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

func TestTicketStoreLifecycleAndExtract(t *testing.T) {
	now := time.Unix(1000, 0)
	store := NewTicketStore(TicketStoreOptions{
		Now: func() time.Time { return now },
		TTL: 5 * time.Second,
	})
	session := WsSession{
		WorkspaceSlug: "acme",
		ProjectSlug:   "demo",
		UID:           "u1",
		Writable:      true,
	}
	first := store.Issue(session)
	if ExtractWhiteboardTicket(WhiteboardWSPrefix+first.Ticket) != first.Ticket {
		t.Fatalf("ExtractWhiteboardTicket failed for %s", first.Ticket)
	}
	got, ok := store.Redeem(first.Ticket)
	if !ok || got != session {
		t.Fatalf("expected valid redeem, got %v %+v", ok, got)
	}
	if _, ok := store.Redeem(first.Ticket); ok {
		t.Fatalf("expected single-use redeem to reject replay")
	}

	exp := store.Issue(session)
	now = now.Add(6 * time.Second)
	fresh := store.Issue(session)
	if _, ok := store.Redeem(exp.Ticket); ok {
		t.Fatalf("expected expired ticket rejection")
	}
	if _, ok := store.Redeem(fresh.Ticket); !ok {
		t.Fatalf("expected fresh ticket redeem")
	}

	if ExtractWhiteboardTicket("/other/"+fresh.Ticket) != "" {
		t.Fatalf("expected wrong prefix to return empty")
	}
	if ExtractWhiteboardTicket(WhiteboardWSPrefix+"not-a-uuid") != "" {
		t.Fatalf("expected invalid uuid to return empty")
	}
}

func TestTicketRouterPermissionsAndReadOnlyDowngrade(t *testing.T) {
	store := NewTicketStore(TicketStoreOptions{})
	verifier := func(_ context.Context, tok string) (middleware.AuthUser, error) {
		if tok == "u1" {
			return middleware.AuthUser{UID: "u1", WorkspaceSlug: "acme"}, nil
		}
		return middleware.AuthUser{}, errors.New("bad token")
	}

	archived := false
	h := NewTicketHandler(TicketRouterDeps{
		Tickets:     store,
		VerifyToken: verifier,
		ResolveTarget: func(_ context.Context, slug, proj, uid, _ string, access string) (TargetResolution, error) {
			if uid != "u1" || slug != "acme" || proj != "demo" {
				return TargetResolution{OK: false, Status: 403, Error: "Forbidden"}, nil
			}
			if archived && access == "write" {
				return TargetResolution{OK: false, Status: 409, Error: "Project is archived", Reason: "project_archived"}, nil
			}
			return TargetResolution{OK: true}, nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/whiteboard/ticket", strings.NewReader(`{"slug":"acme","project":"demo"}`))
	req.Header.Set("Authorization", "Bearer u1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ticket status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Ticket   string `json:"ticket"`
		Writable bool   `json:"writable"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.Writable || out.Ticket == "" {
		t.Fatalf("unexpected ticket response: %+v", out)
	}

	archived = true
	req2 := httptest.NewRequest(http.MethodPost, "/whiteboard/ticket", strings.NewReader(`{"slug":"acme","project":"demo"}`))
	req2.Header.Set("Authorization", "Bearer u1")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("archived read-only ticket status=%d", rec2.Code)
	}
	var out2 struct {
		Ticket   string `json:"ticket"`
		Writable bool   `json:"writable"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &out2)
	if out2.Writable {
		t.Fatalf("expected archived project to downgrade to writable=false")
	}
}

type hijackNetConn struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	br       *bufio.Reader
	hijacked bool
}

func (h *hijackNetConn) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return h.conn, bufio.NewReadWriter(h.br, bufio.NewWriter(h.conn)), nil
}

func dialWhiteboardPeer(t *testing.T, upgrader http.Handler, path, origin string) *ws.Conn {
	t.Helper()
	clientRaw, serverRaw := net.Pipe()
	t.Cleanup(func() {
		_ = clientRaw.Close()
		_ = serverRaw.Close()
	})
	go func() {
		br := bufio.NewReader(serverRaw)
		req, err := http.ReadRequest(br)
		if err != nil {
			_ = serverRaw.Close()
			return
		}
		rec := &hijackNetConn{
			ResponseRecorder: httptest.NewRecorder(),
			conn:             serverRaw,
			br:               br,
		}
		upgrader.ServeHTTP(rec, req)
		if !rec.hijacked {
			resp := rec.Result()
			_ = resp.Write(serverRaw)
			_ = serverRaw.Close()
		}
	}()
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := ws.Dial(ctx, "ws://whiteboard.local"+path, ws.DialOptions{
		Headers: hdr,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			return clientRaw, nil
		},
	})
	if err != nil {
		t.Fatalf("dial failed for %s: %v", path, err)
	}
	return conn
}

type peerFrame struct {
	op   byte
	data []byte
	err  error
}

func startPeerReader(conn *ws.Conn) <-chan peerFrame {
	ch := make(chan peerFrame, 32)
	go func() {
		for {
			op, data, err := conn.ReadMessage()
			ch <- peerFrame{op: op, data: data, err: err}
			if err != nil {
				close(ch)
				return
			}
		}
	}()
	return ch
}

func readPeerTimeout(t *testing.T, ch <-chan peerFrame, label string) peerFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatalf("%s channel closed unexpectedly", label)
		}
		return f
	case <-time.After(3 * time.Second):
		t.Fatalf("%s timed out waiting for frame", label)
		return peerFrame{}
	}
}

func TestUpgradeOriginTicketAndCrdtFanout(t *testing.T) {
	tickets := NewTicketStore(TicketStoreOptions{})
	crdt := NewCrdtServer(CrdtServerOptions{Heartbeat: -1, IdleEvict: 50 * time.Millisecond})
	defer crdt.Close()

	upgrader := NewUpgradeHandler(UpgradeHandlerDeps{
		Tickets:        tickets,
		Server:         crdt,
		AllowedOrigins: []string{"https://app.example.com"},
	})

	t1 := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "board", UID: "u1", Writable: true})
	badOriginReq := httptest.NewRequest(http.MethodGet, WhiteboardWSPrefix+t1.Ticket, nil)
	badOriginReq.Header.Set("Origin", "https://evil.example.com")
	badOriginRec := httptest.NewRecorder()
	upgrader.ServeHTTP(badOriginRec, badOriginReq)
	if badOriginRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad origin, got %d", badOriginRec.Code)
	}

	peer1 := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+t1.Ticket, "https://app.example.com")
	defer peer1.Close()
	p1Ch := startPeerReader(peer1)
	first := readPeerTimeout(t, p1Ch, "peer1 init")
	if first.err != nil || first.op != ws.OpBinary || !bytes.Equal(first.data, encodeSyncStep1([]byte{0})) {
		t.Fatalf("expected initial SyncStep1, got op=%d data=%v err=%v", first.op, first.data, first.err)
	}

	t2 := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "board", UID: "u2", Writable: true})
	peer2 := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+t2.Ticket, "https://app.example.com")
	defer peer2.Close()
	p2Ch := startPeerReader(peer2)
	_ = readPeerTimeout(t, p2Ch, "peer2 init")

	tRO := tickets.Issue(WsSession{WorkspaceSlug: "acme", ProjectSlug: "board", UID: "viewer", Writable: false})
	viewer := dialWhiteboardPeer(t, upgrader, WhiteboardWSPrefix+tRO.Ticket, "https://app.example.com")
	defer viewer.Close()
	vCh := startPeerReader(viewer)
	_ = readPeerTimeout(t, vCh, "viewer init")

	sampleUpdate := []byte{1, 2, 3, 4}
	if err := peer1.WriteBinary(encodeSyncUpdate(sampleUpdate)); err != nil {
		t.Fatalf("peer1 WriteBinary: %v", err)
	}
	p2Upd := readPeerTimeout(t, p2Ch, "peer2 update")
	if p2Upd.err != nil || !bytes.Equal(p2Upd.data, encodeSyncUpdate(sampleUpdate)) {
		t.Fatalf("peer2 did not receive update: got %v err=%v", p2Upd.data, p2Upd.err)
	}
	vUpd := readPeerTimeout(t, vCh, "viewer update")
	if vUpd.err != nil || !bytes.Equal(vUpd.data, encodeSyncUpdate(sampleUpdate)) {
		t.Fatalf("viewer did not receive update: got %v err=%v", vUpd.data, vUpd.err)
	}

	ignoredUpdate := []byte{9, 9, 9}
	_ = viewer.WriteBinary(encodeSyncUpdate(ignoredUpdate))
	awFrame := encodeAwarenessFrame(encodeAwarenessStates(map[uint64]awarenessState{
		77: {clock: 1, state: `{"user":"Alice"}`},
	}))
	_ = peer1.WriteBinary(awFrame)
	p2Aw := readPeerTimeout(t, p2Ch, "peer2 awareness")
	if p2Aw.err != nil || len(p2Aw.data) == 0 || p2Aw.data[0] != byte(MsgAwareness) {
		t.Fatalf("expected awareness frame on peer2, got %v err=%v", p2Aw.data, p2Aw.err)
	}
	vAw := readPeerTimeout(t, vCh, "viewer awareness")
	if vAw.err != nil || len(vAw.data) == 0 || vAw.data[0] != byte(MsgAwareness) {
		t.Fatalf("expected awareness frame on viewer, got %v err=%v", vAw.data, vAw.err)
	}

	if crdt.ConnectionCount("acme/board") != 3 {
		t.Fatalf("expected 3 connections, got %d", crdt.ConnectionCount("acme/board"))
	}

	_ = peer1.WriteClose(1000, "bye")
	_ = peer2.WriteClose(1000, "bye")
	_ = viewer.WriteClose(1000, "bye")

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if crdt.RoomCount() == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected idle room to be evicted, roomCount=%d", crdt.RoomCount())
}
