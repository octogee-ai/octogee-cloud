package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
)

// Keep the pre-authentication socket budget bounded. After the handshake,
// one reporting or collection identity cannot monopolize keep-alive slots.
// The role budgets also hold across overlapping pins during rotation.
const maxSockets = 48
const maxPerPin = 8

type connectionLimits struct {
	mu      sync.Mutex
	roles   map[string]string
	sockets map[net.Conn]*socketLease
}

func newConnectionLimits(clients []service.Principal) *connectionLimits {
	l := &connectionLimits{roles: make(map[string]string), sockets: make(map[net.Conn]*socketLease)}
	for _, client := range clients {
		if der, err := hex.DecodeString(client.SHA256); err == nil && len(der) == sha256.Size {
			l.roles[string(der)] = client.Role
		}
	}
	return l
}

type socketLease struct {
	pin   string
	timer *time.Timer
}

type transportKey struct{}

func connectionContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, transportKey{}, conn)
}

func closeTransport(conn net.Conn) {
	if t, ok := conn.(*tls.Conn); ok {
		conn = t.NetConn()
	}
	_ = conn.Close()
}

func (l *connectionLimits) state(c net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		l.mu.Lock()
		if len(l.sockets) >= maxSockets {
			l.mu.Unlock()
			closeTransport(c)
			return
		}
		// Include TLS peers that keep a connection alive without ever
		// sending a complete HTTP request (including HTTP/2 pings).
		l.sockets[c] = &socketLease{timer: time.AfterFunc(15*time.Second, func() { closeTransport(c) })}
		l.mu.Unlock()
	case http.StateClosed, http.StateHijacked:
		l.mu.Lock()
		if entry := l.sockets[c]; entry != nil {
			entry.timer.Stop()
			delete(l.sockets, c)
		}
		l.mu.Unlock()
	}
}

// Charge the first HTTP request only after TLS has verified possession
// of the private key. TLS 1.3 VerifyConnection is too early for this.
func (l *connectionLimits) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, ok := r.Context().Value(transportKey{}).(net.Conn)
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if err := l.authenticate(conn, r.TLS); err != nil {
			closeTransport(conn)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (l *connectionLimits) authenticate(conn net.Conn, cs *tls.ConnectionState) error {
	if cs == nil || !cs.HandshakeComplete || len(cs.PeerCertificates) == 0 {
		return errors.New("incomplete pool handshake")
	}
	now := time.Now()
	var expiry time.Time
	for _, chain := range cs.VerifiedChains {
		if len(chain) == 0 || !chain[0].Equal(cs.PeerCertificates[0]) {
			continue
		}
		end := chain[0].NotAfter
		for _, cert := range chain {
			if now.Before(cert.NotBefore) {
				end = time.Time{}
				break
			}
			if cert.NotAfter.Before(end) {
				end = cert.NotAfter
			}
		}
		if end.After(expiry) {
			expiry = end
		}
	}
	if !expiry.After(now) {
		return errors.New("expired pool identity")
	}
	digest := sha256.Sum256(cs.PeerCertificates[0].Raw)
	return l.admit(conn, string(digest[:]), expiry)
}

func (l *connectionLimits) admit(raw net.Conn, pin string, expiry time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	role := l.roles[pin]
	limit := 0
	switch role {
	case "controller":
		limit = 12
	case "verifier":
		limit = 8
	case "worker":
		limit = 16
	case "reporter":
		limit = 8
	}
	current, ok := l.sockets[raw]
	if !ok || limit == 0 {
		return errors.New("unknown pool identity")
	}
	if current.pin == pin {
		return nil
	}
	if current.pin != "" {
		return errors.New("pool identity changed")
	}
	same, group := 0, 0
	for _, other := range l.sockets {
		if pin == other.pin {
			same++
		}
		if role == l.roles[other.pin] {
			group++
		}
	}
	if same >= maxPerPin || group >= limit {
		return errors.New("pool connection quota exhausted")
	}
	if !current.timer.Stop() {
		return errors.New("first request timed out")
	}
	current.pin = pin
	current.timer = time.AfterFunc(time.Until(expiry), func() { closeTransport(raw) })
	return nil
}
