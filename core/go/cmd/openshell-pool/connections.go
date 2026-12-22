package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"sync"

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
	sockets map[net.Conn]string // raw transport -> pin, empty during handshake
}

func newConnectionLimits(clients []service.Principal) *connectionLimits {
	l := &connectionLimits{roles: make(map[string]string), sockets: make(map[net.Conn]string)}
	for _, client := range clients {
		if der, err := hex.DecodeString(client.SHA256); err == nil && len(der) == sha256.Size {
			l.roles[string(der)] = client.Role
		}
	}
	return l
}

func (l *connectionLimits) state(c net.Conn, state http.ConnState) {
	if state != http.StateNew && state != http.StateClosed && state != http.StateHijacked {
		return
	}
	raw := c
	if t, ok := c.(*tls.Conn); ok {
		raw = t.NetConn()
	}
	l.mu.Lock()
	if state != http.StateNew {
		delete(l.sockets, raw)
		l.mu.Unlock()
		return
	}
	full := len(l.sockets) >= maxSockets
	if !full {
		l.sockets[raw] = ""
	}
	l.mu.Unlock()
	if full {
		_ = c.Close()
	}
}

func (l *connectionLimits) forClient(base *tls.Config) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		raw := hello.Conn
		cfg := base.Clone()
		cfg.GetConfigForClient = nil
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 {
				return errors.New("unverified pool identity")
			}
			digest := sha256.Sum256(cs.PeerCertificates[0].Raw)
			return l.admit(raw, string(digest[:]))
		}
		return cfg, nil
	}
}

func (l *connectionLimits) admit(raw net.Conn, pin string) error {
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
	if !ok || current != "" || limit == 0 {
		return errors.New("unknown pool identity")
	}
	same, group := 0, 0
	for _, other := range l.sockets {
		if pin == other {
			same++
		}
		if role == l.roles[other] {
			group++
		}
	}
	if same >= maxPerPin || group >= limit {
		return errors.New("pool connection quota exhausted")
	}
	l.sockets[raw] = pin
	return nil
}
