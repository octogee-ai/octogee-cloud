package whiteboard

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	WhiteboardWSPrefix = "/api/workspace/whiteboard/ws/"
	DefaultTicketTTL   = 30 * time.Second
)

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type WsSession struct {
	WorkspaceSlug string `json:"workspaceSlug"`
	ProjectSlug   string `json:"projectSlug"`
	UID           string `json:"uid"`
	Writable      bool   `json:"writable"`
}

type IssuedTicket struct {
	Ticket    string `json:"ticket"`
	ExpiresAt int64  `json:"expiresAt"`
}

type storedTicket struct {
	session   WsSession
	expiresAt int64
}

type TicketStore struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	entries map[string]storedTicket
}

type TicketStoreOptions struct {
	Now func() time.Time
	TTL time.Duration
}

func NewTicketStore(opts TicketStoreOptions) *TicketStore {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	return &TicketStore{
		now:     nowFn,
		ttl:     ttl,
		entries: make(map[string]storedTicket),
	}
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16],
	)
}

func (s *TicketStore) Issue(session WsSession) IssuedTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	nowMs := s.now().UnixMilli()
	for k, v := range s.entries {
		if v.expiresAt <= nowMs {
			delete(s.entries, k)
		}
	}
	ticket := newUUIDv4()
	expiresAt := nowMs + s.ttl.Milliseconds()
	s.entries[ticket] = storedTicket{session: session, expiresAt: expiresAt}
	return IssuedTicket{Ticket: ticket, ExpiresAt: expiresAt}
}

func (s *TicketStore) Redeem(ticket string) (WsSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[ticket]
	if !ok {
		return WsSession{}, false
	}
	delete(s.entries, ticket)
	if entry.expiresAt <= s.now().UnixMilli() {
		return WsSession{}, false
	}
	return entry.session, true
}

func ExtractWhiteboardTicket(pathname string) string {
	if !strings.HasPrefix(pathname, WhiteboardWSPrefix) {
		return ""
	}
	candidate := strings.TrimPrefix(pathname, WhiteboardWSPrefix)
	if !uuidRe.MatchString(candidate) {
		return ""
	}
	return candidate
}
