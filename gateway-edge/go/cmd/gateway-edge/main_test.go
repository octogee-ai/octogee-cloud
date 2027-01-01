package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestRunRequiresProdEnv(t *testing.T) {
	err := Run(context.Background(), Options{
		Getenv: func(k string) string {
			if k == "K8S_NAMESPACE" {
				return "octogee"
			}
			return ""
		},
		ListenFn: func(string, string) (net.Listener, error) {
			return ws.NewPipeListener(), nil
		},
		DisableBackgroundBoot: true,
	})
	if err == nil || !strings.Contains(err.Error(), "GCP_PROJECT_ID") {
		t.Fatalf("expected GCP_PROJECT_ID fatal error, got %v", err)
	}
}

func TestRunLifecycleOverPipe(t *testing.T) {
	ln := ws.NewPipeListener()
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- Run(ctx, Options{
			Getenv: func(k string) string {
				switch k {
				case "NODE_ENV":
					return "test"
				case "PUBLIC_APP_ORIGINS":
					return "https://app.example.com"
				}
				return ""
			},
			ListenFn: func(string, string) (net.Listener, error) {
				return ln, nil
			},
			Ready:                 ready,
			DisableBackgroundBoot: true,
		})
	}()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("Run exited before ready: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext, DisableKeepAlives: true}}
	resp, err := client.Get("http://pipe.local/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected Run error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Run shutdown")
	}
}

func TestRunKeepsAnIdleConnectionOpenForSeventyFiveSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := ws.NewPipeListener()
		defer ln.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{
				Getenv: func(k string) string {
					switch k {
					case "NODE_ENV":
						return "test"
					case "PUBLIC_APP_ORIGINS":
						return "https://app.example.com"
					}
					return ""
				},
				ListenFn:              func(string, string) (net.Listener, error) { return ln, nil },
				Ready:                 ready,
				DisableBackgroundBoot: true,
			})
		}()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("Run exited before ready: %v", err)
		}
		t.Cleanup(func() {
			cancel()
			<-done
		})

		conn, err := ln.DialContext(ctx, "tcp", "pipe.local")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		doHealth := func() int {
			t.Helper()
			if _, err := io.WriteString(conn, "GET /health HTTP/1.1\r\nHost: pipe.local\r\n\r\n"); err != nil {
				t.Fatalf("write GET /health: %v", err)
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read GET /health response: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.StatusCode
		}

		if code := doHealth(); code != http.StatusOK {
			t.Fatalf("initial GET /health = %d, want 200", code)
		}
		time.Sleep(74 * time.Second)
		if code := doHealth(); code != http.StatusOK {
			t.Fatalf("GET /health after 74s idle = %d, want 200", code)
		}
		idleSince := time.Now()
		if _, err := br.ReadByte(); err != io.EOF || time.Since(idleSince) != 75*time.Second {
			t.Fatalf("idle connection ended after %s with %v, want EOF after 75s", time.Since(idleSince), err)
		}
	})
}
