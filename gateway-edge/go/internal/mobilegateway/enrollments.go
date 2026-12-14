package mobilegateway

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type Enrollments struct {
	mu        sync.Mutex
	sockets   map[string]map[*ws.Conn]struct{}
	rotations map[string]int
	settled   map[string]chan struct{}
	checks    map[string]*enrollmentCheck
	freshFor  time.Duration
}

type enrollmentCheck struct {
	mu      sync.Mutex
	binding *Binding
	paired  json.RawMessage
	at      time.Time
}

func NewEnrollments() *Enrollments {
	return &Enrollments{sockets: map[string]map[*ws.Conn]struct{}{}, rotations: map[string]int{}, settled: map[string]chan struct{}{},
		checks: map[string]*enrollmentCheck{}, freshFor: 5 * time.Second}
}

func (e *Enrollments) current(ctx context.Context, broker Broker, rpc RPC, id string) (*Binding, json.RawMessage, error) {
	e.mu.Lock()
	check := e.checks[id]
	if check == nil {
		check = &enrollmentCheck{}
		if len(e.sockets[id]) > 0 {
			e.checks[id] = check
		}
	}
	e.mu.Unlock()
	check.mu.Lock()
	defer check.mu.Unlock()
	if check.binding != nil && time.Since(check.at) < e.freshFor {
		return check.binding, check.paired, nil
	}
	check.binding = nil
	if err := e.settle(ctx, id); err != nil {
		return nil, nil, err
	}
	binding, err := broker.Call(ctx, "authorize", id, nil)
	if err != nil {
		return nil, nil, err
	}
	paired, err := rpc(ctx, "device.pair.list", map[string]any{})
	if err != nil {
		return nil, nil, err
	}
	check.binding, check.paired, check.at = binding, paired, time.Now()
	return binding, paired, nil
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
			delete(e.checks, id)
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
