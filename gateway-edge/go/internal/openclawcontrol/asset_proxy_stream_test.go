package openclawcontrol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/metrics"
)

const (
	assetProxyTestToken = "gw-secret-token-0123456789abcdef"
	assetProxyTestPath  = "/api/g/gw-1/openclaw/__openclaw__/assistant-media?source=clip.mp4"
)

type assetProxyHarness struct {
	t      *testing.T
	edge   *httptest.Server
	cookie string
}

func startAssetProxy(t *testing.T, upstream http.HandlerFunc, configure func(*SurfaceOptions)) *assetProxyHarness {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	base, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	opts := SurfaceOptions{
		GatewayID:    "gw-1",
		RevisionID:   "gw-1",
		GatewayClass: "isolated",
		AppOrigin:    "https://app.example.com",
		APIOrigin:    "https://api.example.com",
		UpstreamBase: base,
		Broker:       &fakeControlBroker{},
		Getenv:       func(string) string { return "" },
		LoadGatewayToken: func(context.Context, string) (string, error) {
			return assetProxyTestToken, nil
		},
	}
	if configure != nil {
		configure(&opts)
	}
	surf, err := NewSurface(opts)
	if err != nil {
		t.Fatal(err)
	}
	handler := surf.HTTPHandler(2)
	launch := httptest.NewRecorder()
	handler.ServeHTTP(launch, httptest.NewRequest("GET", "/api/g/gw-1/openclaw/launch/"+strings.Repeat("a", 43), nil))
	if launch.Code != http.StatusSeeOther {
		t.Fatalf("launch status = %d body=%s", launch.Code, launch.Body.String())
	}
	edge := httptest.NewServer(handler)
	t.Cleanup(edge.Close)
	return &assetProxyHarness{t: t, edge: edge, cookie: strings.SplitN(launch.Header().Get("Set-Cookie"), ";", 2)[0]}
}

func (h *assetProxyHarness) get() *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.edge.URL+assetProxyTestPath, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Cookie", h.cookie)
	resp, err := h.edge.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

type upstreamBodyTransport struct {
	wrap func(io.ReadCloser) io.ReadCloser
}

func (t upstreamBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = t.wrap(resp.Body)
	return resp, nil
}

type readSizeRecorder struct {
	io.ReadCloser
	largest *atomic.Int64
}

func (r readSizeRecorder) Read(p []byte) (int, error) {
	for {
		seen := r.largest.Load()
		if int64(len(p)) <= seen || r.largest.CompareAndSwap(seen, int64(len(p))) {
			break
		}
	}
	return r.ReadCloser.Read(p)
}

type shortReads struct {
	io.Reader
	io.Closer
}

func TestAssetProxyDeliversABodyLargerThanSixteenMebibytes(t *testing.T) {
	payload := make([]byte, 20<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(payload)
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}, nil)

	resp := h.get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if resp.ContentLength != int64(len(payload)) {
		t.Fatalf("Content-Length = %d, want %d", resp.ContentLength, len(payload))
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %d of %d bytes: %v", len(got), len(payload), err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("body differs from upstream: got %d bytes, want %d", len(got), len(payload))
	}
}

func TestAssetProxyForwardsEachChunkBeforeTheNextIsProduced(t *testing.T) {
	const chunkSize = 64 << 10
	const chunks = 64
	const heldBack = len(assetProxyTestToken) - 1
	consumed := make(chan struct{})
	var largestRead atomic.Int64
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		for i := range chunks {
			_, _ = w.Write(bytes.Repeat([]byte{byte('a' + i%26)}, chunkSize))
			_ = http.NewResponseController(w).Flush()
			if i == chunks-1 {
				return
			}
			select {
			case <-consumed:
			case <-r.Context().Done():
				return
			}
		}
	}, func(opts *SurfaceOptions) {
		opts.HTTPTimeout = 3 * time.Second
		opts.Client = &http.Client{Transport: upstreamBodyTransport{wrap: func(body io.ReadCloser) io.ReadCloser {
			return readSizeRecorder{ReadCloser: body, largest: &largestRead}
		}}}
	})

	resp := h.get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: the proxy waited for the whole body before answering", resp.StatusCode)
	}
	received := 0
	for i := range chunks {
		want := (i+1)*chunkSize - heldBack
		if i == chunks-1 {
			want = chunks * chunkSize
		}
		part := make([]byte, want-received)
		if _, err := io.ReadFull(resp.Body, part); err != nil {
			t.Fatalf("chunk %d: read stopped at %d of %d bytes: %v", i, received, want, err)
		}
		received = want
		if i < chunks-1 {
			consumed <- struct{}{}
		}
	}
	if rest, err := io.ReadAll(resp.Body); err != nil || len(rest) != 0 {
		t.Fatalf("trailing read: %d bytes, err=%v", len(rest), err)
	}
	if got := largestRead.Load(); got > 64<<10 {
		t.Fatalf("largest upstream read buffer = %d bytes, want at most %d", got, 64<<10)
	}
}

func TestAssetProxyAllowsABodyThatTricklesPastTheIdleTimeout(t *testing.T) {
	const parts = 8
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		for i := range parts {
			_, _ = w.Write([]byte{byte('0' + i)})
			_ = http.NewResponseController(w).Flush()
			time.Sleep(200 * time.Millisecond)
		}
	}, func(opts *SurfaceOptions) { opts.HTTPTimeout = time.Second })

	resp := h.get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != "01234567" {
		t.Fatalf("body = %q, err=%v", got, err)
	}
}

func TestAssetProxyCutsABodyThatStalls(t *testing.T) {
	first := bytes.Repeat([]byte("x"), 4096)
	edgeMetrics := metrics.NewEdgeMetrics()
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(first)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}, func(opts *SurfaceOptions) {
		opts.HTTPTimeout = 300 * time.Millisecond
		opts.Metrics = edgeMetrics
	})

	started := time.Now()
	resp := h.get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatalf("stalled body ended cleanly after %d bytes", len(got))
	}
	if len(got) < len(first)-(len(assetProxyTestToken)-1) || !bytes.HasPrefix(first, got) {
		t.Fatalf("received %d bytes before the cut, want the first %d", len(got), len(first))
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("stalled body was cut after %s", elapsed)
	}
	rendered := edgeMetrics.Registry.Render()
	if !strings.Contains(rendered, `kind="asset",outcome="upstream_timeout"} 1`) || strings.Contains(rendered, `kind="asset",outcome="ok"`) {
		t.Fatalf("asset outcome not recorded as upstream_timeout:\n%s", rendered)
	}
}

func TestAssetProxyAnswersGatewayTimeoutWhenUpstreamNeverResponds(t *testing.T) {
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}, func(opts *SurfaceOptions) { opts.HTTPTimeout = 300 * time.Millisecond })

	resp := h.get()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(body), "openclaw-upstream-timeout") {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
}

func TestAssetProxyScrubsATokenSplitAcrossReads(t *testing.T) {
	body := "head " + assetProxyTestToken + assetProxyTestToken + " middle " + assetProxyTestToken[:10] + " " + assetProxyTestToken + " tail"
	want := strings.ReplaceAll(body, assetProxyTestToken, strings.Repeat("*", len(assetProxyTestToken)))
	for _, readSize := range []int{1, 2, 7, len(assetProxyTestToken) - 1, len(assetProxyTestToken), len(assetProxyTestToken) + 1} {
		t.Run(strconv.Itoa(readSize), func(t *testing.T) {
			h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/javascript")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				_, _ = io.WriteString(w, body)
			}, func(opts *SurfaceOptions) {
				opts.Client = &http.Client{Transport: upstreamBodyTransport{wrap: func(upstream io.ReadCloser) io.ReadCloser {
					return shortReads{Reader: fixedSizeReads(upstream, readSize), Closer: upstream}
				}}}
			})

			resp := h.get()
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("body = %q, want %q", got, want)
			}
			if resp.ContentLength != int64(len(body)) {
				t.Fatalf("Content-Length = %d, want %d", resp.ContentLength, len(body))
			}
		})
	}
}

func fixedSizeReads(r io.Reader, size int) io.Reader {
	if size == 1 {
		return iotest.OneByteReader(r)
	}
	return readerFunc(func(p []byte) (int, error) {
		if len(p) > size {
			p = p[:size]
		}
		return io.ReadFull(r, p)
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) {
	n, err := f(p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

func TestAssetProxyAddsNoContentTypeWhenUpstreamSentNone(t *testing.T) {
	h := startAssetProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Content-Type"] = nil
		_, _ = io.WriteString(w, "<!doctype html><html><body><p>media</p></body></html>")
	}, nil)

	resp := h.get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got, ok := resp.Header["Content-Type"]; ok {
		t.Fatalf("Content-Type = %q, want none", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
}
