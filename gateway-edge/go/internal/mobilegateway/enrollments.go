package mobilegateway

import (
	"context"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type Enrollments struct {
	mu        sync.Mutex
	sockets   map[string]map[*ws.Conn]struct{}
	rotations map[string]int
	settled   map[string]chan struct{}
}

func NewEnrollments() *Enrollments {
	return &Enrollments{sockets: map[string]map[*ws.Conn]struct{}{}, rotations: map[string]int{}, settled: map[string]chan struct{}{}}
}

func (e *Enrollments) register(id string, conn *ws.Conn) func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sockets[id] == nil {
		e.sockets[id] = map[*ws.Conn]struct{}{}
	}
	e.sockets[id][conn] = struct{}{}
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.sockets[id], conn)
		if len(e.sockets[id]) == 0 {
			delete(e.sockets, id)
		}
	}
}

func (e *Enrollments) revoke(ctx context.Context, broker Broker, id string, closeDelay time.Duration) error {
	if _, err := broker.Call(ctx, "revoke", id, nil); err != nil {
		return err
	}
	closeAll := func() {
		e.mu.Lock()
		conns := make([]*ws.Conn, 0, len(e.sockets[id]))
		for c := range e.sockets[id] {
			conns = append(conns, c)
		}
		e.mu.Unlock()
		for _, c := range conns {
			go func(c *ws.Conn) {
				_ = c.WriteClose(ws.ClosePolicyViolation, "mobile-device-revoked")
				c.Terminate()
			}(c)
		}
	}
	if closeDelay > 0 {
		time.AfterFunc(closeDelay, closeAll)
	} else {
		closeAll()
	}
	return nil
}

func (e *Enrollments) beginRotation(id string) func() {
	e.mu.Lock()
	if e.rotations[id] == 0 {
		e.settled[id] = make(chan struct{})
	}
	e.rotations[id]++
	e.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.rotations[id]--; e.rotations[id] == 0 {
				delete(e.rotations, id)
				close(e.settled[id])
				delete(e.settled, id)
			}
		})
	}
}

func (e *Enrollments) rotating(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rotations[id] > 0
}

func (e *Enrollments) settle(ctx context.Context, id string) error {
	for {
		e.mu.Lock()
		ch, ok := e.settled[id]
		e.mu.Unlock()
		if !ok {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
