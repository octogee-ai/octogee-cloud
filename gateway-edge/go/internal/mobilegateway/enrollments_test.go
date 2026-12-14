package mobilegateway

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type switchBroker struct {
	mu     sync.Mutex
	refuse bool
}

func (b *switchBroker) set(refuse bool) {
	b.mu.Lock()
	b.refuse = refuse
	b.mu.Unlock()
}

func (b *switchBroker) Call(context.Context, string, string, map[string]any) (*Binding, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refuse {
		return nil, errors.New("refused")
	}
	return &Binding{ID: enrollmentID, State: "active"}, nil
}

func phoneSockets(t *testing.T) (dial func() (*ws.Conn, <-chan struct{})) {
	ln := ws.NewPipeListener()
	closed := make(chan chan struct{}, 4)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		done := <-closed
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				close(done)
				return
			}
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	return func() (*ws.Conn, <-chan struct{}) {
		done := make(chan struct{})
		closed <- done
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c, _, err := ws.Dial(ctx, "ws://pipe.local/", ws.DialOptions{DialContext: ln.DialContext})
		if err != nil {
			t.Fatal(err)
		}
		return c, done
	}
}

func TestMobileEnrollmentChecksASocketThatJoinsWhileAFailedCheckCloses(t *testing.T) {
	e := NewEnrollments()
	e.checkEvery = 20 * time.Millisecond
	broker := &switchBroker{}
	dial := phoneSockets(t)

	old, oldClosed := dial()
	_, releaseOld := e.register(enrollmentID, old, broker, nil)
	broker.set(true)
	select {
	case <-oldClosed:
	case <-time.After(time.Second):
		t.Fatal("a failed check left the socket open")
	}
	broker.set(false)

	joined, joinedClosed := dial()
	_, releaseJoined := e.register(enrollmentID, joined, broker, nil)
	defer releaseJoined()
	releaseOld()

	broker.set(true)
	select {
	case <-joinedClosed:
	case <-time.After(time.Second):
		t.Fatal("a socket that joined while the old ones closed was never checked again")
	}
}
