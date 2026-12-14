package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The desktop release job uses kubectl port-forward on a disposable pod.
// Only the local port-forward can connect. The client owns PostgreSQL TLS
// negotiation and certificate verification and no DB user is mounted here.
func runDesktopPostgres(ctx context.Context, host, port string) error {
	host, port = strings.TrimSpace(host), strings.TrimSpace(port)
	if port == "" {
		port = "5432"
	}
	n, err := strconv.Atoi(port)
	if host == "" || strings.ContainsAny(host, " /\\\t\r\n") || err != nil || n < 1 || n > 65535 {
		return errors.New("invalid platform database address")
	}
	address := net.JoinHostPort(host, strconv.Itoa(n))
	listener, err := net.Listen("tcp4", "127.0.0.1:15432")
	if err != nil {
		return err
	}
	defer listener.Close()
	var dialer net.Dialer
	dialer.Timeout = 10 * time.Second
	return serveDesktopPostgres(ctx, listener, func(ctx context.Context) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp", address)
	})
}

func serveDesktopPostgres(ctx context.Context, listener net.Listener, open func(context.Context) (net.Conn, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	defer active.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		client, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		active.Go(func() { desktopConnection(ctx, client, open) })
	}
}

func desktopConnection(ctx context.Context, client net.Conn, open func(context.Context) (net.Conn, error)) {
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	// Only accept PostgreSQL SSLRequest, as required by the release client.
	var request [8]byte
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(client, request[:]); err != nil || request != [8]byte{0, 0, 0, 8, 4, 210, 22, 47} {
		return
	}
	_ = client.SetReadDeadline(time.Time{})
	db, err := open(ctx)
	if err != nil {
		return
	}
	defer db.Close()
	closeDB := context.AfterFunc(ctx, func() { _ = db.Close() })
	defer closeDB()
	if _, err := db.Write(request[:]); err != nil {
		return
	}
	var answer [1]byte
	_ = db.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(db, answer[:]); err != nil || answer[0] != 'S' {
		return
	}
	_ = db.SetReadDeadline(time.Time{})
	if _, err := client.Write(answer[:]); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(db, client)
		_ = db.Close()
	}()
	_, _ = io.Copy(client, db)
	_ = client.Close()
	_ = db.Close()
	<-done
}
