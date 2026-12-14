package whiteboard

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const (
	MsgSync      uint64 = 0
	MsgAwareness uint64 = 1

	SyncStep1  uint64 = 0
	SyncStep2  uint64 = 1
	SyncUpdate uint64 = 2

	defaultIdleEvict = 300 * time.Second
	defaultHeartbeat = 30 * time.Second
)

type awarenessState struct {
	clock uint64
	state string
}

type roomConn struct {
	conn       *ws.Conn
	session    WsSession
	controlled map[uint64]struct{}
	alive      bool
}

type whiteboardRoom struct {
	updates         [][]byte
	awarenessStates map[uint64]awarenessState
	conns           map[*roomConn]struct{}
	evictTimer      *time.Timer
}

type CrdtServerOptions struct {
	IdleEvict time.Duration
	Heartbeat time.Duration
	Logger    *servicelogger.Logger
}

type CrdtServer struct {
	mu        sync.Mutex
	rooms     map[string]*whiteboardRoom
	idleEvict time.Duration
	heartbeat time.Duration
	logger    *servicelogger.Logger
	closed    bool
	stopCh    chan struct{}
}

func NewCrdtServer(opts CrdtServerOptions) *CrdtServer {
	idle := opts.IdleEvict
	if idle == 0 {
		idle = defaultIdleEvict
	}
	hb := opts.Heartbeat
	if hb == 0 {
		hb = defaultHeartbeat
	}
	s := &CrdtServer{
		rooms:     make(map[string]*whiteboardRoom),
		idleEvict: idle,
		heartbeat: hb,
		logger:    opts.Logger,
		stopCh:    make(chan struct{}),
	}
	if hb > 0 {
		go s.runHeartbeatLoop(hb)
	}
	return s
}

func (s *CrdtServer) runHeartbeatLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.heartbeatTick()
		}
	}
}

func (s *CrdtServer) heartbeatTick() {
	s.mu.Lock()
	var toClose []*roomConn
	var toPing []*roomConn
	for _, room := range s.rooms {
		for rc := range room.conns {
			if !rc.alive {
				toClose = append(toClose, rc)
				continue
			}
			rc.alive = false
			toPing = append(toPing, rc)
		}
	}
	s.mu.Unlock()

	for _, rc := range toClose {
		_ = rc.conn.Close()
	}
	for _, rc := range toPing {
		if !rc.conn.IsClosed() {
			_ = rc.conn.WritePing(nil)
		}
	}
}

func (s *CrdtServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.stopCh)
	var conns []*ws.Conn
	for _, room := range s.rooms {
		if room.evictTimer != nil {
			room.evictTimer.Stop()
		}
		for rc := range room.conns {
			conns = append(conns, rc.conn)
		}
	}
	s.rooms = make(map[string]*whiteboardRoom)
	s.mu.Unlock()

	for _, c := range conns {
		_ = c.WriteClose(1001, "server closed")
	}
}

func (s *CrdtServer) RoomCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rooms)
}

func (s *CrdtServer) ConnectionCount(roomKey string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.rooms[roomKey]
	if !ok {
		return 0
	}
	return len(room.conns)
}

func (s *CrdtServer) AttachSocket(conn *ws.Conn, session WsSession) {
	roomKey := session.WorkspaceSlug + "/" + session.ProjectSlug

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.WriteClose(1001, "server closed")
		return
	}
	room := s.rooms[roomKey]
	if room == nil {
		room = &whiteboardRoom{
			awarenessStates: make(map[uint64]awarenessState),
			conns:           make(map[*roomConn]struct{}),
		}
		s.rooms[roomKey] = room
	}
	if room.evictTimer != nil {
		room.evictTimer.Stop()
		room.evictTimer = nil
	}
	rc := &roomConn{
		conn:       conn,
		session:    session,
		controlled: make(map[uint64]struct{}),
		alive:      true,
	}
	room.conns[rc] = struct{}{}

	var initFrames [][]byte
	initFrames = append(initFrames, encodeSyncStep1([]byte{0}))
	for _, upd := range room.updates {
		initFrames = append(initFrames, encodeSyncStep2(upd))
	}
	if len(room.awarenessStates) > 0 {
		if aw := encodeAwarenessStates(room.awarenessStates); len(aw) > 0 {
			initFrames = append(initFrames, encodeAwarenessFrame(aw))
		}
	}
	s.mu.Unlock()

	conn.SetOnPong(func() {
		s.mu.Lock()
		rc.alive = true
		s.mu.Unlock()
	})

	for _, frame := range initFrames {
		if err := conn.WriteBinary(frame); err != nil {
			s.detach(roomKey, room, rc)
			_ = conn.Close()
			return
		}
	}

	for {
		opcode, data, err := conn.ReadMessage()
		if err != nil {
			s.detach(roomKey, room, rc)
			return
		}
		if opcode != ws.OpBinary || len(data) == 0 {
			if s.logger != nil {
				s.logger.Warn("whiteboard malformed frame", servicelogger.Fields{
					"room": roomKey,
					"uid":  session.UID,
				})
			}
			_ = conn.WriteClose(1008, "malformed whiteboard frame")
			s.detach(roomKey, room, rc)
			return
		}
		if err := s.handleBinaryFrame(roomKey, room, rc, data); err != nil {
			if s.logger != nil {
				s.logger.Warn("whiteboard malformed frame", servicelogger.Fields{
					"room":  roomKey,
					"uid":   session.UID,
					"error": err.Error(),
				})
			}
			_ = conn.WriteClose(1008, "malformed whiteboard frame")
			s.detach(roomKey, room, rc)
			return
		}
	}
}

func (s *CrdtServer) handleBinaryFrame(roomKey string, room *whiteboardRoom, rc *roomConn, data []byte) error {
	r := newLib0Reader(data)
	msgType, err := r.readVarUint()
	if err != nil {
		return err
	}
	switch msgType {
	case MsgSync:
		syncType, err := r.readVarUint()
		if err != nil {
			return err
		}
		switch syncType {
		case SyncStep1:
			if _, err := r.readVarUint8Array(); err != nil {
				return err
			}
			s.mu.Lock()
			var replies [][]byte
			if len(room.updates) == 0 {
				replies = append(replies, encodeSyncStep2([]byte{0, 0}))
			} else {
				for _, upd := range room.updates {
					replies = append(replies, encodeSyncStep2(upd))
				}
			}
			s.mu.Unlock()
			for _, frame := range replies {
				if err := rc.conn.WriteBinary(frame); err != nil {
					return err
				}
			}
			return nil
		case SyncStep2, SyncUpdate:
			if !rc.session.Writable {
				return nil
			}
			upd, err := r.readVarUint8Array()
			if err != nil {
				return err
			}
			if err := validateYjsUpdateBytes(upd); err != nil {
				return err
			}
			s.mu.Lock()
			cp := make([]byte, len(upd))
			copy(cp, upd)
			room.updates = append(room.updates, cp)
			peers := otherConnsLocked(room, rc)
			s.mu.Unlock()

			frame := encodeSyncUpdate(cp)
			for _, peer := range peers {
				_ = peer.WriteBinary(frame)
			}
			return nil
		default:
			return errors.New("unknown sync message type")
		}
	case MsgAwareness:
		rawAw, err := r.readVarUint8Array()
		if err != nil {
			return err
		}
		entries, err := parseAwarenessUpdate(rawAw)
		if err != nil {
			return err
		}
		s.mu.Lock()
		changed := make(map[uint64]awarenessState)
		for _, e := range entries {
			if e.state == "null" {
				delete(rc.controlled, e.clientID)
				if _, exists := room.awarenessStates[e.clientID]; exists {
					delete(room.awarenessStates, e.clientID)
					changed[e.clientID] = e.awarenessState
				}
			} else {
				rc.controlled[e.clientID] = struct{}{}
				room.awarenessStates[e.clientID] = e.awarenessState
				changed[e.clientID] = e.awarenessState
			}
		}
		peers := otherConnsLocked(room, rc)
		s.mu.Unlock()

		if len(changed) > 0 {
			frame := encodeAwarenessFrame(encodeAwarenessStates(changed))
			for _, peer := range peers {
				_ = peer.WriteBinary(frame)
			}
		}
		return nil
	default:
		return errors.New("unknown message type")
	}
}

func (s *CrdtServer) detach(roomKey string, room *whiteboardRoom, rc *roomConn) {
	s.mu.Lock()
	if _, ok := room.conns[rc]; !ok {
		s.mu.Unlock()
		return
	}
	delete(room.conns, rc)

	removed := make(map[uint64]awarenessState)
	for cid := range rc.controlled {
		prev, ok := room.awarenessStates[cid]
		nextClock := uint64(1)
		if ok {
			nextClock = prev.clock + 1
		}
		delete(room.awarenessStates, cid)
		removed[cid] = awarenessState{clock: nextClock, state: "null"}
	}
	peers := otherConnsLocked(room, nil)

	if len(room.conns) == 0 && !s.closed {
		if room.evictTimer != nil {
			room.evictTimer.Stop()
		}
		idle := s.idleEvict
		room.evictTimer = time.AfterFunc(idle, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.rooms[roomKey] != room || len(room.conns) > 0 {
				return
			}
			delete(s.rooms, roomKey)
		})
	}
	s.mu.Unlock()

	if len(removed) > 0 && len(peers) > 0 {
		frame := encodeAwarenessFrame(encodeAwarenessStates(removed))
		for _, peer := range peers {
			_ = peer.WriteBinary(frame)
		}
	}
}

func otherConnsLocked(room *whiteboardRoom, exclude *roomConn) []*ws.Conn {
	out := make([]*ws.Conn, 0, len(room.conns))
	for rc := range room.conns {
		if rc != exclude {
			out = append(out, rc.conn)
		}
	}
	return out
}

type lib0Reader struct {
	data []byte
	pos  int
}

func newLib0Reader(data []byte) *lib0Reader {
	return &lib0Reader{data: data}
}

func (r *lib0Reader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *lib0Reader) readVarUint() (uint64, error) {
	var num uint64
	var shift uint
	for {
		b, err := r.readByte()
		if err != nil {
			return 0, err
		}
		num |= uint64(b&0x7F) << shift
		if (b & 0x80) == 0 {
			return num, nil
		}
		shift += 7
		if shift > 63 {
			return 0, errors.New("varUint overflow")
		}
	}
}

func (r *lib0Reader) readVarUint8Array() ([]byte, error) {
	n, err := r.readVarUint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.data)-r.pos) {
		return nil, io.ErrUnexpectedEOF
	}
	out := r.data[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

func (r *lib0Reader) readVarString() (string, error) {
	b, err := r.readVarUint8Array()
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func writeVarUint(buf *bytes.Buffer, v uint64) {
	for v > 0x7F {
		buf.WriteByte(byte(0x80 | (v & 0x7F)))
		v >>= 7
	}
	buf.WriteByte(byte(v))
}

func writeVarUint8Array(buf *bytes.Buffer, p []byte) {
	writeVarUint(buf, uint64(len(p)))
	buf.Write(p)
}

func writeVarString(buf *bytes.Buffer, s string) {
	writeVarUint8Array(buf, []byte(s))
}

func encodeSyncStep1(sv []byte) []byte {
	var buf bytes.Buffer
	writeVarUint(&buf, MsgSync)
	writeVarUint(&buf, SyncStep1)
	writeVarUint8Array(&buf, sv)
	return buf.Bytes()
}

func encodeSyncStep2(upd []byte) []byte {
	var buf bytes.Buffer
	writeVarUint(&buf, MsgSync)
	writeVarUint(&buf, SyncStep2)
	writeVarUint8Array(&buf, upd)
	return buf.Bytes()
}

func encodeSyncUpdate(upd []byte) []byte {
	var buf bytes.Buffer
	writeVarUint(&buf, MsgSync)
	writeVarUint(&buf, SyncUpdate)
	writeVarUint8Array(&buf, upd)
	return buf.Bytes()
}

func encodeAwarenessFrame(payload []byte) []byte {
	var buf bytes.Buffer
	writeVarUint(&buf, MsgAwareness)
	writeVarUint8Array(&buf, payload)
	return buf.Bytes()
}

type awarenessUpdateEntry struct {
	clientID uint64
	awarenessState
}

func parseAwarenessUpdate(raw []byte) ([]awarenessUpdateEntry, error) {
	r := newLib0Reader(raw)
	count, err := r.readVarUint()
	if err != nil {
		return nil, err
	}
	if count > 10000 {
		return nil, errors.New("too many awareness entries")
	}
	out := make([]awarenessUpdateEntry, 0, count)
	for range count {
		cid, err := r.readVarUint()
		if err != nil {
			return nil, err
		}
		clock, err := r.readVarUint()
		if err != nil {
			return nil, err
		}
		state, err := r.readVarString()
		if err != nil {
			return nil, err
		}
		out = append(out, awarenessUpdateEntry{
			clientID:       cid,
			awarenessState: awarenessState{clock: clock, state: state},
		})
	}
	return out, nil
}

func encodeAwarenessStates(states map[uint64]awarenessState) []byte {
	var buf bytes.Buffer
	writeVarUint(&buf, uint64(len(states)))
	for cid, st := range states {
		writeVarUint(&buf, cid)
		writeVarUint(&buf, st.clock)
		writeVarString(&buf, st.state)
	}
	return buf.Bytes()
}

func validateYjsUpdateBytes(upd []byte) error {
	if len(upd) < 2 {
		return errors.New("yjs update too short")
	}
	r := newLib0Reader(upd)
	if _, err := r.readVarUint(); err != nil {
		return err
	}
	return nil
}
