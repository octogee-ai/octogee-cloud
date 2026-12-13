package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestNetworkDeadlines(t *testing.T) {
	t.Run("aborts unresponsive broker request so convergence can resume", func(t *testing.T) {
		client := &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					c1, c2 := net.Pipe()
					t.Cleanup(func() {
						_ = c1.Close()
						_ = c2.Close()
					})
					return c1, nil
				},
			},
		}
		_, err := BrokerPost(context.Background(), BrokerClientDeps{
			GatewayID: "b-x",
			APIUrl:    "http://broker.example",
			Metadata: &fakeMetadata{
				identityTokenFn: func(_ context.Context, aud string) (string, error) { return "id-" + aud, nil },
			},
			HTTPClient:    client,
			BrokerTimeout: 30 * time.Millisecond,
		}, "vm-runtime", map[string]any{})
		if err == nil || (!strings.Contains(err.Error(), "context deadline exceeded") && !strings.Contains(err.Error(), "Timeout")) {
			t.Fatalf("expected timeout error, got %v", err)
		}
	})

	t.Run("gives metadata and signed checkpoint uploads finite deadlines", func(t *testing.T) {
		metaClient := CreateMetadataClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if _, ok := req.Context().Deadline(); !ok {
				t.Fatal("unbounded metadata request")
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := metaClient.AccessToken(ctx); err == nil {
			t.Fatal("expected metadata access token error on cancelled deadline")
		}

		var uploadHasDeadline bool
		var uploadMethod string
		var uploadURL string
		mfs := newMockHomeFs()
		mfs.existsFn = func(p string) (bool, error) {
			return p == "/tmp/.home-checkpoint/snapshot/desktop-home", nil
		}
		mfs.mkdtempFn = func(string) (string, error) { return "/tmp/archive", nil }
		mfs.fileSizeFn = func(string) (int64, error) { return 1, nil }
		mfs.sha256Fn = func(string) (string, error) { return strings.Repeat("a", 64), nil }
		mfs.uploadBodyFn = func(string) (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader("x")), 1, nil
		}

		hcDeps := &HomeCheckpointDeps{
			BrokerClientDeps: BrokerClientDeps{
				GatewayID: "b-x",
				APIUrl:    "https://api.invalid",
				Metadata: &fakeMetadata{
					identityTokenFn: func(_ context.Context, _ string) (string, error) { return "fixture", nil },
				},
				HTTPClient: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/checkpoint-url") {
						return jsonResponse(200, map[string]any{
							"name":   "20260905T101500Z.tar.gz",
							"upload": map[string]any{"url": "https://storage.invalid/upload", "method": "PUT"},
						}), nil
					}
					uploadMethod = req.Method
					uploadURL = req.URL.String()
					deadline, ok := req.Context().Deadline()
					uploadHasDeadline = ok && time.Until(deadline) > 0
					<-req.Context().Done()
					return nil, req.Context().Err()
				}),
			},
			StateRoot:       "/tmp",
			Fs:              mfs,
			Now:             func() int64 { return 1000 },
			Log:             func(string, ...LogContext) {},
			LogError:        func(string, ...LogContext) {},
			Snapshot:        func(_ context.Context, work func() error) error { return work() },
			CaptureSnapshot: func(context.Context) error { return nil },
			DiscardSnapshot: func(context.Context) error { return nil },
			Shell:           &mockShell{fn: func(string, ...string) (ShellResult, error) { return ShellResult{}, nil }},
			TransferTimeout: 30 * time.Millisecond,
		}
		_, err := CheckpointHome(context.Background(), hcDeps, HomeScope{
			Slug:       "user-one",
			DataDir:    "/tmp/data",
			DesktopDir: "/tmp/desktop",
			Marker:     "/tmp/marker",
		}, true, nil)
		if err == nil {
			t.Fatal("expected upload timeout error")
		}
		if !uploadHasDeadline || uploadMethod != "PUT" || uploadURL != "https://storage.invalid/upload" {
			t.Fatalf("upload call mismatch: deadline=%v method=%s url=%s", uploadHasDeadline, uploadMethod, uploadURL)
		}
	})
}
