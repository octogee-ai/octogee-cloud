package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
)

// Keep the pre-authentication socket budget bounded. After the handshake,
// one reporting or collection identity cannot monopolize keep-alive slots.
// The role budgets also hold across overlapping pins during rotation.
const maxSockets = 48
const maxPerPin = 8
const maxPerReporter = 4

// net/http logs failed TLS handshakes synchronously, before StateClosed.
// Keep at most one pending diagnostic across all connections. Never send
// peer-controlled handshake details to the process log.
type transportLog struct{}

var logging = make(chan struct{}, 1)

func (transportLog) Write(p []byte) (int, error) {
	select {
	case logging <- struct{}{}:
		go func() {
			defer func() { <-logging }()
			_, _ = os.Stderr.WriteString("OpenShell HTTP transport error\n")
		}()
	default:
	}
	return len(p), nil
}

type connectionOwner struct{ tenant, worker string }

type connectionLimits struct {
	mu      sync.Mutex
	roles   map[string]string
	owners  map[string]connectionOwner
	sockets map[net.Conn]*socketLease
}

func newConnectionLimits(clients []service.Principal) *connectionLimits {
	l := &connectionLimits{roles: make(map[string]string), owners: make(map[string]connectionOwner), sockets: make(map[net.Conn]*socketLease)}
	for _, client := range clients {
		if der, err := hex.DecodeString(client.SHA256); err == nil && len(der) == sha256.Size {
			l.roles[string(der)] = client.Role
			if client.Role == "fleet" {
				l.roles[string(der)] = "controller"
			} // Share the existing 12 sockets.
			l.owners[string(der)] = connectionOwner{client.TenantID, client.WorkerID}
		}
	}
	return l
}

type socketLease struct {
	rejected, requested bool
	pin                 string
	timer               *time.Timer
	expiry              *time.Timer
	validUntil          time.Time
}

type transportKey struct{}

func connectionContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(service.ConnectionContext(ctx, conn), transportKey{}, conn)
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
		entry := new(socketLease)
		l.sockets[c] = entry
		entry.timer = time.AfterFunc(15*time.Second, func() { l.expireFirst(c, entry) })
		l.mu.Unlock()
	case http.StateClosed, http.StateHijacked:
		l.mu.Lock()
		if entry := l.sockets[c]; entry != nil {
			entry.timer.Stop()
			if entry.expiry != nil {
				entry.expiry.Stop()
			}
			delete(l.sockets, c)
		}
		l.mu.Unlock()
	}
}

func (l *connectionLimits) expireFirst(c net.Conn, entry *socketLease) {
	l.mu.Lock()
	if l.sockets[c] != entry || entry.requested {
		l.mu.Unlock()
		return
	}
	entry.rejected = true
	l.mu.Unlock()
	closeTransport(c)
}

func (l *connectionLimits) beginRequest(c net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.sockets[c]
	if entry == nil || entry.rejected || entry.pin == "" || !time.Now().Before(entry.validUntil) {
		return false
	}
	if !entry.requested {
		entry.requested = true
		entry.timer.Stop()
	}
	return true
}

// ClientHelloInfo.Context ends when HandshakeContext returns. Only at
// that point has TLS 1.3 checked key possession (VerifyConnection is too
// early). Charge even clients that never send an HTTP request.
func (l *connectionLimits) observeHandshake(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	ctx := hello.Context()
	conn, ok := ctx.Value(transportKey{}).(*tls.Conn)
	if !ok {
		return nil, errors.New("missing pool transport")
	}
	context.AfterFunc(ctx, func() {
		state := conn.ConnectionState()
		if l.authenticate(conn, &state) != nil {
			closeTransport(conn)
		}
	})
	return nil, nil
}

// A request can race the handshake callback. Admission is idempotent.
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
		if !l.beginRequest(conn) {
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
	if !ok || limit == 0 || current.rejected {
		return errors.New("unknown pool identity")
	}
	if current.pin == pin {
		return nil
	}
	if current.pin != "" {
		return errors.New("pool identity changed")
	}
	same, group, owner := 0, 0, 0
	for _, other := range l.sockets {
		if pin == other.pin {
			same++
		}
		if role == l.roles[other.pin] {
			group++
			if l.owners[pin] == l.owners[other.pin] {
				owner++
			}
		}
	}
	if same >= maxPerPin || group >= limit || (role == "reporter" && owner >= maxPerReporter) || (role == "worker" && owner >= maxPerPin) {
		current.rejected = true
		return errors.New("pool connection quota exhausted")
	}
	current.pin = pin
	current.validUntil = expiry
	current.expiry = time.AfterFunc(time.Until(expiry), func() { closeTransport(raw) })
	return nil
}
