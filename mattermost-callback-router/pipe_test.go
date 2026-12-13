package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "tcp" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	addr   pipeAddr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

type pipeNetwork struct {
	mu       sync.RWMutex
	servers  map[string]*pipeListener
	nextPort atomic.Int32
}

func newPipeNetwork() *pipeNetwork {
	n := &pipeNetwork{servers: make(map[string]*pipeListener)}
	n.nextPort.Store(10000)
	return n
}

func (n *pipeNetwork) transport() *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			n.mu.RLock()
			ln, ok := n.servers[addr]
			n.mu.RUnlock()
			if !ok {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}
			serverConn, clientConn := net.Pipe()
			select {
			case ln.conns <- serverConn:
				return clientConn, nil
			case <-ln.closed:
				_ = serverConn.Close()
				_ = clientConn.Close()
				return nil, net.ErrClosed
			case <-ctx.Done():
				_ = serverConn.Close()
				_ = clientConn.Close()
				return nil, ctx.Err()
			}
		},
	}
}

func (n *pipeNetwork) client() *http.Client {
	return &http.Client{Transport: n.transport()}
}

type pipeServer struct {
	URL    string
	Port   int
	server *http.Server
	ln     *pipeListener
	net    *pipeNetwork
}

func (n *pipeNetwork) serve(t *testing.T, handler http.Handler) *pipeServer {
	t.Helper()
	port := int(n.nextPort.Add(1))
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln := &pipeListener{
		addr:   pipeAddr(addr),
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
	n.mu.Lock()
	n.servers[addr] = ln
	n.mu.Unlock()

	srv := newHTTPServer(addr, handler)
	go func() {
		_ = srv.Serve(ln)
	}()

	ps := &pipeServer{
		URL:    "http://" + addr,
		Port:   port,
		server: srv,
		ln:     ln,
		net:    n,
	}
	t.Cleanup(func() {
		n.mu.Lock()
		delete(n.servers, addr)
		n.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	return ps
}
