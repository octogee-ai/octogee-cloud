package mobilegateway

import (
	"context"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type Enrollments struct {
	mu         sync.Mutex
	sockets    map[string]map[*ws.Conn]string
	rotations  map[string]int
	settled    map[string]chan struct{}
	watchers   map[string]*watcher
	latest     map[string]*Binding
	closing    map[*ws.Conn]bool
	checkEvery time.Duration
}

func NewEnrollments() *Enrollments {
	return &Enrollments{sockets: map[string]map[*ws.Conn]string{}, rotations: map[string]int{}, settled: map[string]chan struct{}{},
		watchers: map[string]*watcher{}, latest: map[string]*Binding{}, closing: map[*ws.Conn]bool{}, checkEvery: 10 * time.Second}
}

type watcher struct {
	cancel context.CancelFunc
}

func (e *Enrollments) register(id string, conn *ws.Conn, broker Broker, rpc RPC) (func(role string), func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sockets[id] == nil {
		e.sockets[id] = map[*ws.Conn]string{}
	}
	if e.watchers[id] == nil {
		ctx, cancel := context.WithCancel(context.Background())
		w := &watcher{cancel: cancel}
		e.watchers[id] = w
		go e.watch(ctx, id, w, broker, rpc)
	}
	e.sockets[id][conn] = ""
	setRole := func(role string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if _, open := e.sockets[id][conn]; open {
			e.sockets[id][conn] = role
		}
	}
	release := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.sockets[id], conn)
		delete(e.closing, conn)
		if len(e.sockets[id]) == 0 {
			delete(e.sockets, id)
			delete(e.latest, id)
			if w := e.watchers[id]; w != nil {
				w.cancel()
				delete(e.watchers, id)
			}
		}
	}
	return setRole, release
}

func (e *Enrollments) watch(ctx context.Context, id string, w *watcher, broker Broker, rpc RPC) {
	ticker := time.NewTicker(e.checkEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := e.check(ctx, id, broker, rpc); err != nil && ctx.Err() == nil {
				e.mu.Lock()
				if e.watchers[id] == w {
					delete(e.watchers, id)
				}
				e.mu.Unlock()
				w.cancel()
				e.closeAll(id, "capability-revoked")
				return
			}
		}
	}
}

func (e *Enrollments) check(ctx context.Context, id string, broker Broker, rpc RPC) error {
	if err := e.settle(ctx, id); err != nil {
		return err
	}
	binding, err := broker.Call(ctx, "authorize", id, nil)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if e.sockets[id] != nil {
		e.latest[id] = binding
	}
	roles := map[string]bool{}
	for _, role := range e.sockets[id] {
		if role != "" {
			roles[role] = true
		}
	}
	e.mu.Unlock()
	if len(roles) == 0 {
		return nil
	}
	paired, err := rpc(ctx, "device.pair.list", map[string]any{})
	if err != nil {
		return err
	}
	for role := range roles {
		if err := checkNativeFrom(ctx, broker, rpc, e, binding, paired, role); err != nil {
			return err
		}
	}
	return nil
}

func (e *Enrollments) latestBinding(id string) *Binding {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.latest[id]
}

func (e *Enrollments) closeAll(id, reason string) {
	e.mu.Lock()
	conns := make([]*ws.Conn, 0, len(e.sockets[id]))
	for c := range e.sockets[id] {
		if !e.closing[c] {
			e.closing[c] = true
			conns = append(conns, c)
		}
	}
	e.mu.Unlock()
	for _, c := range conns {
		go func(c *ws.Conn) {
			_ = c.WriteClose(ws.ClosePolicyViolation, reason)
			c.Terminate()
		}(c)
	}
}

func (e *Enrollments) revoke(ctx context.Context, broker Broker, id string, closeDelay time.Duration) error {
	if _, err := broker.Call(ctx, "revoke", id, nil); err != nil {
		return err
	}
	closeAll := func() { e.closeAll(id, "mobile-device-revoked") }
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
