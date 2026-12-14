package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestDesktopPostgres(t *testing.T) {
	for _, tc := range [][2]string{{"", ""}, {"db", "65536"}, {"db", "0"}, {"db", "a"}} {
		if err := runDesktopPostgres(t.Context(), tc[0], tc[1]); err == nil {
			t.Fatal("invalid address accepted")
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	dbs := make(chan net.Conn, 3)
	go func() {
		done <- serveDesktopPostgres(ctx, listener, func(context.Context) (net.Conn, error) {
			c, s := net.Pipe()
			dbs <- s
			return c, nil
		})
	}()
	for _, test := range []string{"plaintext", "tls refused", "approved", "second client"} {
		client, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))
		send := func(c net.Conn, s string) {
			t.Helper()
			if _, err := io.WriteString(c, s); err != nil {
				t.Fatal(err)
			}
		}
		read := func(c net.Conn, s string) {
			t.Helper()
			buf := make([]byte, len(s))
			if _, err := io.ReadFull(c, buf); err != nil || string(buf) != s {
				t.Fatal(test, err)
			}
		}
		if test == "plaintext" {
			send(client, "badinput")
			if _, err := client.Read(make([]byte, 1)); err != io.EOF || len(dbs) != 0 {
				t.Fatal("non-SSL request reached backend", err)
			}
			continue
		}
		const request = "\x00\x00\x00\x08\x04\xd2\x16\x2f"
		send(client, request)
		var db net.Conn
		select {
		case db = <-dbs:
		case <-ctx.Done():
			t.Fatal("backend not opened")
		}
		defer db.Close()
		_ = db.SetDeadline(time.Now().Add(2 * time.Second))
		read(db, request)
		if test == "tls refused" {
			send(db, "N")
			if _, err := client.Read(make([]byte, 1)); err != io.EOF {
				t.Fatal("refusal leaked", err)
			}
			continue
		}
		send(db, "S")
		read(client, "S")
		send(client, "client")
		read(db, "client")
		send(db, "server")
		read(client, "server")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("active clients delayed shutdown")
	}
}
