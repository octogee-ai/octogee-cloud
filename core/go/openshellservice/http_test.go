package openshellservice_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// A real pool state receives commands here. Only the database-backed
// interfaces record the dispatch rather than touching a worker or ledger.
type backend struct {
	state     pool.State
	calls     []string
	collected []usage.Event
}

func (b *backend) Command(_ context.Context, c pool.Command) (pool.Result, error) {
	b.calls = append(b.calls, c.Op)
	return b.state.Apply(c, time.Now())
}
func (b *backend) Inspect(_ context.Context, id string) (service.Status, error) {
	b.calls = append(b.calls, "inspect:"+id)
	return service.Status{}, nil
}
func (b *backend) Verify(_ context.Context, r pool.Receipt) (pool.Result, error) {
	b.calls = append(b.calls, "verify:"+r.ID)
	return pool.Result{}, nil
}
func (b *backend) Reconcile(_ context.Context, id string) error {
	b.calls = append(b.calls, "reconcile:"+id)
	return fmt.Errorf("private worker detail")
}
func (b *backend) Recheck(_ context.Context, id string, _ uint64) error {
	b.calls = append(b.calls, "recheck:"+id)
	return nil
}
func (b *backend) Collect(_ context.Context, id string, events []usage.Event) error {
	b.collected = slices.Clone(events)
	b.calls = append(b.calls, "collect:"+id)
	return nil
}
func (b *backend) Report(_ context.Context, q usage.Query) (usage.Report, error) {
	b.calls = append(b.calls, "report:"+q.TenantID)
	return usage.Report{BuilderMS: 1250}, nil
}

func principal(role string) service.Principal {
	p := service.Principal{SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(role))), Role: role}
	if role == "worker" {
		p.WorkerID = "worker-a"
	}
	if role == "reporter" {
		p.TenantID = "tenant-a"
	}
	return p
}

// In-memory recorders never block on network I/O.
type deadlineWriter struct{ http.ResponseWriter }

func (w deadlineWriter) Unwrap() http.ResponseWriter    { return w.ResponseWriter }
func (deadlineWriter) SetReadDeadline(time.Time) error  { return nil }
func (deadlineWriter) SetWriteDeadline(time.Time) error { return nil }

func clientState(role string) *tls.ConnectionState {
	leaf := &x509.Certificate{Raw: []byte(role), NotAfter: time.Now().Add(time.Minute)}
	return &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
}

func post(h http.Handler, role, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "https://pool.test/v1/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Forwarded-Client-Cert", "controller")
	if role != "" {
		r.TLS = clientState(role)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(deadlineWriter{w}, r)
	return w
}

func TestAuthorizedPoolRoutes(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("controller"), principal("worker"), principal("reporter"), principal("verifier")})
	requireOK(t, err)
	for _, tc := range []struct {
		role, path, body, called string
		status                   int
	}{
		{"controller", "command", `{"op":"configure","resources":{"milliCPU":10,"memoryMiB":10,"diskMiB":10,"slots":1,"tasks":10,"inodes":10}}`, "configure", 200},
		{"controller", "command", `{"op":"reserve","placementId":"p1","epoch":1,"tenantId":"tenant-a","builderId":"b1","agentId":"a1","gatewayId":"shared-a","region":"test","resources":{"milliCPU":10,"memoryMiB":10,"diskMiB":10,"slots":1,"tasks":10,"inodes":10}}`, "reserve", 429},
		{"controller", "recheck", `{"placementId":"p2","removalGeneration":0}`, "recheck:p2", 204},
		{"controller", "reconcile", `{"placementId":"p1"}`, "reconcile:p1", 503},
		{"verifier", "inspect", `{"placementId":"p1"}`, "inspect:p1", 200},
		{"verifier", "verify", `{"id":"proof"}`, "verify:proof", 200},
		{"worker", "collect", `[{"workerId":"worker-a","environment":"test","version":1,"tenantId":"tenant-a","builderId":"b","bootId":"c","sequence":1,"placementId":"p1","epoch":1,"attemptId":"a","kind":"allocation_start"}]`, "collect:worker-a", 204},
		{"reporter", "report", `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`, "report:tenant-a", 200},
	} {
		b.calls = nil
		w := post(h, tc.role, tc.path, tc.body)
		if w.Code != tc.status || len(b.calls) != 1 || b.calls[0] != tc.called || strings.Contains(w.Body.String(), "private worker detail") {
			t.Fatalf("%s got %d %v %s", tc.path, w.Code, b.calls, w.Body.String())
		}
		if tc.status == 429 && w.Header().Get("Retry-After") == "" {
			t.Fatal("no capacity backoff")
		}
		if tc.path == "report" && !strings.Contains(w.Body.String(), `"builderMs":1250`) {
			t.Fatal("missing report")
		}
	}
}

type rejectedCommand struct {
	backend
	err error
}

func (b *rejectedCommand) Command(context.Context, pool.Command) (pool.Result, error) {
	return pool.Result{}, fmt.Errorf("rejected: %w", b.err)
}

func TestRetryOnlyContendedRenewal(t *testing.T) {
	for _, tc := range []struct {
		op    string
		err   error
		retry string
	}{
		{"renew", pool.ErrConflict, "1"},
		{"renew", pool.ErrStale, ""},
		{"reserve", pool.ErrConflict, ""},
	} {
		h, err := service.NewHandler(&rejectedCommand{err: tc.err}, []service.Principal{principal("controller")})
		requireOK(t, err)
		w := post(h, "controller", "command", fmt.Sprintf(`{"op":"%s"}`, tc.op))
		if w.Code != 409 || w.Header().Get("Retry-After") != tc.retry {
			t.Fatalf("%s %v: status %d retry %q", tc.op, tc.err, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

func TestInterruptedCollectionRetries(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("worker")})
	requireOK(t, err)
	const row = `{"workerId":"worker-a","environment":"test","version":1,"tenantId":"tenant-a","builderId":"b","bootId":"c","sequence":1,"placementId":"p1","epoch":1,"attemptId":"a","kind":"allocation_start"}`
	for _, failure := range []error{context.DeadlineExceeded, context.Canceled, io.ErrUnexpectedEOF, net.ErrClosed} {
		for _, prefix := range []string{"", "[", "[{", "[" + row, "[" + row + "]"} {
			r := httptest.NewRequest("POST", "https://pool.test/v1/collect", io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(failure)))
			r.TLS = clientState("worker")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(deadlineWriter{w}, r)
			if w.Code != 503 || w.Header().Get("Retry-After") != "1" || len(b.calls) != 0 {
				t.Fatalf("%v at byte %d: status %d, calls %v", failure, len(prefix), w.Code, b.calls)
			}
		}
	}
	if got := post(h, "worker", "collect", "[{!"); got.Code != 400 || len(b.calls) != 0 {
		t.Fatal("accepted malformed batch", got.Code, b.calls)
	}
	if got := post(h, "worker", "collect", "["+row+"]"); got.Code != 204 || len(b.calls) != 1 {
		t.Fatal("retry failed", got.Code, b.calls)
	}
}

func TestCollectBoundedBatch(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("worker")})
	requireOK(t, err)
	events := make([]usage.Event, 257)
	for i := range events {
		events[i] = usage.Event{WorkerID: "worker-a", Environment: "test", Version: 1, TenantID: "tenant-a", BuilderID: "b", BootID: "c", Sequence: int64(i + 1), PlacementID: "p1", Epoch: 1, AttemptID: "a", Kind: usage.AllocationStart}
	}
	batch := func(rows []usage.Event) string {
		t.Helper()
		data, err := json.Marshal(rows)
		requireOK(t, err)
		return string(data)
	}
	w := post(h, "worker", "collect", batch(events[:256]))
	if w.Code != 204 || !slices.Equal(b.calls, []string{"collect:worker-a"}) || !slices.Equal(b.collected, events[:256]) {
		t.Fatalf("status %d calls %v, expected all 256 events in order, received %d", w.Code, b.calls, len(b.collected))
	}
	b.calls, b.collected = nil, nil
	mixed := slices.Clone(events[:2])
	mixed[1].WorkerID = "worker-b"
	for _, v := range []struct {
		batch string
		want  int
	}{
		{batch(events), 400},
		{batch(mixed), 403},
		{batch(events[:1]) + "{}", 400},
		{"[]", 400},
	} {
		w := post(h, "worker", "collect", v.batch)
		if w.Code != v.want || len(b.calls) != 0 || len(b.collected) != 0 {
			t.Fatalf("batch %d bytes status %d calls %v", len(v.batch), w.Code, b.calls)
		}
	}
}

func TestRejectUnverifiedOrOutOfScopeClient(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("controller"), principal("worker"), principal("reporter"), principal("verifier")})
	requireOK(t, err)
	for _, role := range []string{"verifier", "worker", "reporter"} {
		w := post(h, role, "recheck", `{"placementId":"p2","removalGeneration":0}`)
		if w.Code != http.StatusForbidden || len(b.calls) != 0 {
			t.Fatalf("%s recheck status %d calls %v", role, w.Code, b.calls)
		}
	}
	event := usage.Event{WorkerID: "worker-a", Environment: "test", Version: 1, TenantID: "tenant-a", BuilderID: "b", BootID: "c", Sequence: 1, PlacementID: "p1", Epoch: 1, AttemptID: "a", Kind: usage.AllocationStart}
	another := event
	another.WorkerID, another.Sequence = "worker-b", 2
	mixed, err := json.Marshal([]usage.Event{event, another})
	requireOK(t, err)
	for _, tc := range []struct {
		role, path, body string
		want             int
	}{
		{"", "command", `{"op":"sweep"}`, 403},
		{"unknown", "command", `{"op":"sweep"}`, 403},
		{"controller", "verify", `{"id":"proof"}`, 403},
		{"controller", "command", `{"op":"verify"}`, 403},
		{"controller", "command", `{"op":"confirm"}`, 403},
		{"controller", "command", `{"op":"exec"}`, 403},
		{"controller", "command", `{"op":"sweep","secret":"x"}`, 400},
		{"controller", "command", `{"op":"sweep"}{}`, 400},
		{"controller", "command", `{"op":"sweep"}` + strings.Repeat(" ", 1048576), 400},
		{"controller", "recheck", `{"placementId":"p2"}`, 400},
		{"controller", "recheck", `{"placementId":""}`, 400},
		{"reporter", "inspect", `{"placementId":"p1"}`, 403},
		{"verifier", "command", `{"op":"drain"}`, 403},
		{"worker", "collect", `[{"workerId":"worker-a","environment":"prod"}]`, 403},
		{"worker", "collect", string(mixed), 403},
		{"worker", "collect", `[{"workerId":"worker-a","environment":"test"},{"workerId":"worker-b","environment":"test"}]`, 400},
		{"worker", "collect", `[{"workerId":"worker-a","environment":"test"}]`, 400},
		{"verifier", "verify", "null", 400},
		{"worker", "report", `{"tenantId":"tenant-a","environment":"test"}`, 403},
	} {
		w := post(h, tc.role, tc.path, tc.body)
		if w.Code != tc.want || len(b.calls) != 0 {
			t.Errorf("%s %s %.60s: status %d, want %d, calls %v", tc.role, tc.path, tc.body, w.Code, tc.want, b.calls)
		}
	}
}

func TestReportScopeRequiresMatchingTenantAndEnvironment(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("reporter")})
	requireOK(t, err)
	for _, body := range []string{
		`{"tenantId":"tenant-b","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`,
		`{"tenantId":"tenant-a","builderId":"b","environment":"prod","fromMs":0,"toMs":3000}`,
	} {
		if w := post(h, "reporter", "report", body); w.Code != http.StatusForbidden || len(b.calls) != 0 {
			t.Fatalf("report %s status %d calls %v", body, w.Code, b.calls)
		}
	}
}

type delayedBody struct {
	io.Reader
	until  time.Time
	read   bool
	cancel context.CancelFunc
}

func (d *delayedBody) Read(buf []byte) (int, error) {
	d.read = true
	if d.cancel != nil {
		d.cancel()
	}
	time.Sleep(time.Until(d.until))
	return d.Reader.Read(buf)
}

func TestUnsupportedDeadlinesAndCancelledUpload(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("controller")})
	requireOK(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(struct{ http.ResponseWriter }{w}, r)
	}))
	srv.Config.ConnContext = service.ConnectionContext
	srv.Start()
	defer srv.Close()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	requireOK(t, err)
	defer conn.Close()
	requireOK(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = io.WriteString(conn, "POST /v1/inspect HTTP/1.1\r\nHost: fixture\r\nContent-Length: 10\r\n\r\n{")
	requireOK(t, err)
	buf := bufio.NewReader(conn)
	resp, err := http.ReadResponse(buf, nil)
	requireOK(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != 503 || !resp.Close {
		t.Fatal(resp)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	requireOK(t, err)
	if _, err := buf.ReadByte(); err != io.EOF {
		t.Fatal("opaque connection not released", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body := &delayedBody{Reader: strings.NewReader(`{"op":"sweep"}`), cancel: cancel}
	r := httptest.NewRequestWithContext(ctx, "POST", "https://pool.test/v1/command", body)
	r.TLS = clientState("controller")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(deadlineWriter{w}, r)
	if !body.read || w.Code != 503 || len(b.calls) != 0 {
		t.Fatal(w.Code, b.calls)
	}
}

func TestControllerExpiresDuringBodyRead(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("controller")})
	requireOK(t, err)
	body := &delayedBody{Reader: strings.NewReader(`{"op":"drain","workerId":"worker-a","realm":"alpha"}`)}
	r := httptest.NewRequest("POST", "https://pool.test/v1/command", body)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	body.until = time.Now().Add(250 * time.Millisecond)
	leaf := &x509.Certificate{Raw: []byte("controller"), NotAfter: body.until}
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	h.ServeHTTP(deadlineWriter{w}, r)
	if !body.read || w.Code != http.StatusForbidden || len(b.calls) != 0 {
		t.Fatalf("read %v status %d calls %v", body.read, w.Code, b.calls)
	}
}

func TestFailClosedOnAmbiguousIdentity(t *testing.T) {
	same := principal("controller")
	same.Role = "verifier"
	for _, cfg := range [][]service.Principal{
		nil, {principal("controller"), same}, {{Role: "worker", SHA256: same.SHA256}}, {{Role: "reporter", SHA256: same.SHA256}},
		{principal("unknown")}, {{Role: "controller", SHA256: "invalid"}},
	} {
		if _, err := service.NewHandler(new(backend), cfg); err == nil {
			t.Fatalf("accepted invalid config %v", cfg)
		}
	}
}

// Slow provider calls must leave the verifier free to finalize cleanup.
type busyProvider struct {
	backend
	started chan struct{}
	done    chan struct{}
}

func (b *busyProvider) Command(ctx context.Context, c pool.Command) (pool.Result, error) {
	if c.Op == "renew" {
		return pool.Result{}, b.wait(ctx)
	}
	return pool.Result{}, nil
}
func (b *busyProvider) Reconcile(ctx context.Context, id string) error {
	return b.wait(ctx)
}
func (b *busyProvider) Report(ctx context.Context, _ usage.Query) (usage.Report, error) {
	return usage.Report{}, b.wait(ctx)
}
func (b *busyProvider) Collect(ctx context.Context, _ string, _ []usage.Event) error {
	return b.wait(ctx)
}
func (b *busyProvider) wait(ctx context.Context) error {
	b.started <- struct{}{}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		return nil
	}
}

type largeReport struct{ backend }

func (*largeReport) Report(context.Context, usage.Query) (usage.Report, error) {
	return usage.Report{Sessions: make([]usage.Session, 1024)}, nil
}

type stalledWriter struct {
	*httptest.ResponseRecorder
	started chan int
	resume  chan struct{}
}

func (w stalledWriter) Write(data []byte) (int, error) {
	w.started <- len(data)
	<-w.resume
	return len(data), nil
}

type pipeResponse struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (p pipeResponse) SetReadDeadline(d time.Time) error  { return p.conn.SetReadDeadline(d) }
func (p pipeResponse) SetWriteDeadline(d time.Time) error { return p.conn.SetWriteDeadline(d) }
func (p pipeResponse) Write(data []byte) (int, error)     { return p.conn.Write(data) }

func TestSmallResponsesWaitForHTTP2Credit(t *testing.T) {
	for _, tc := range []struct{ role, path, body string }{
		{"reporter", "report", `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`},
		{"verifier", "inspect", `{"placementId":"p1"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			h, err := service.NewHandler(new(backend), []service.Principal{principal(tc.role)})
			requireOK(t, err)

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				r.TLS = clientState(tc.role)
				h.ServeHTTP(w, r.WithContext(ctx))
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()
			defer cancel()
			client := srv.Client()
			client.Timeout = 5 * time.Second
			// One byte reaches the peer, which withholds all subsequent window
			// updates by leaving the body unread. The JSON fits in net/http's
			// response buffer, so only an explicit flush waits for credit.
			client.Transport.(*http.Transport).HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 1}
			resp, err := client.Post(srv.URL+"/v1/"+tc.path, "application/json", strings.NewReader(tc.body))
			requireOK(t, err)
			defer resp.Body.Close()
			if resp.ProtoMajor != 2 || resp.StatusCode != 200 {
				t.Fatal(resp.Proto, resp.Status)
			}
			select {
			case <-done:
				t.Fatal("handler returned before flush")
			default:
			}
			if tc.role == "reporter" {
				if got := post(h, tc.role, tc.path, tc.body); got.Code != 429 {
					t.Fatal("report writer released before flush", got.Code)
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("cancellation did not release buffered response")
			}
			if got := post(h, tc.role, tc.path, tc.body); got.Code != 200 {
				t.Fatal("request after cancellation", got.Code)
			}
		})
	}
}

type stalledFlush struct {
	*httptest.ResponseRecorder
	started, resume chan struct{}
}

func (w stalledFlush) Flush() {
	close(w.started)
	<-w.resume
}

// Record successful lifecycle dispatches without requiring live placements.
type writerBackend struct{ backend }

func (b *writerBackend) Command(_ context.Context, c pool.Command) (pool.Result, error) {
	b.calls = append(b.calls, c.Op)
	return pool.Result{}, nil
}

func TestIndependentResponseWriters(t *testing.T) {
	b := new(writerBackend)
	clients := []service.Principal{principal("controller"), principal("verifier")}
	for _, p := range clients {
		p.SHA256 = principal(p.Role + "-new").SHA256
		clients = append(clients, p)
	}
	h, err := service.NewHandler(b, clients)
	requireOK(t, err)
	cases := []struct {
		role, path, body string
		limit            int
	}{
		{"controller", "inspect", `{"placementId":"p"}`, 3},
		{"verifier", "inspect", `{"placementId":"p"}`, 2},
		{"controller", "command", `{"op":"renew"}`, 4},
		{"controller", "command", `{"op":"sweep"}`, 3},
		{"verifier", "verify", `{"id":"proof"}`, 2},
	}
	// Keep every preceding set of writers stalled while admitting the next.
	t.Run("stalled", func(t *testing.T) {
		for _, tc := range cases {
			for range tc.limit {
				r := httptest.NewRequest("POST", "https://pool.test/v1/"+tc.path, strings.NewReader(tc.body))
				r.Header.Set("Content-Type", "application/json")
				r.TLS = clientState(tc.role)
				w := stalledFlush{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
				done := make(chan struct{})
				go func() { defer close(done); h.ServeHTTP(deadlineWriter{w}, r) }()
				defer func() { close(w.resume); <-done }()
				select {
				case <-w.started:
				case <-done:
					t.Fatalf("%s %s returned before flush with %d", tc.role, tc.body, w.Code)
				case <-time.After(2 * time.Second):
					t.Fatalf("%s %s never started flush", tc.role, tc.body)
				}
			}
			before := len(b.calls)
			for _, pin := range []string{tc.role, tc.role + "-new"} {
				w := post(h, pin, tc.path, tc.body)
				if w.Code != 429 || w.Header().Get("Retry-After") != "1" || len(b.calls) != before {
					t.Fatalf("%s %s over capacity status %d, dispatches %d", pin, tc.body, w.Code, len(b.calls)-before)
				}
			}
		}
		if w := post(h, "controller", "recheck", `{"placementId":"p","removalGeneration":0}`); w.Code != 204 {
			t.Fatal("stalled writers blocked cleanup", w.Code)
		}
	})
	for _, tc := range cases {
		if w := post(h, tc.role, tc.path, tc.body); w.Code != 200 {
			t.Fatalf("%s %s writer not released, status %d", tc.role, tc.body, w.Code)
		}
	}
}

func TestStalledReportReleasesTenantWriter(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", early), func(t *testing.T) {
			h, err := service.NewHandler(&largeReport{}, []service.Principal{principal("reporter")})
			requireOK(t, err)
			body := `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`
			var ctx context.Context
			var cancel context.CancelFunc
			if early {
				ctx, cancel = context.WithCancel(t.Context())
			} else {
				ctx, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
			}
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "POST", "https://pool.test/v1/report", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.TLS = clientState("reporter")
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(pipeResponse{httptest.NewRecorder(), conn}, req) }()
			first := make([]byte, 1)
			peer.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := peer.Read(first); err != nil {
				t.Fatal(err)
			}
			if early {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("stalled write survived deadline")
			}
			if got := post(h, "reporter", "report", body); got.Code != 200 {
				t.Fatal("tenant writer retained", got.Code)
			}
		})
	}
}

func TestStalledReportWriterDoesNotHoldReportSlot(t *testing.T) {
	a := principal("reporter")
	b := a
	b.TenantID = "tenant-b"
	b.SHA256 = principal("other").SHA256
	h, err := service.NewHandler(&largeReport{}, []service.Principal{a, b})
	requireOK(t, err)
	body := `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`
	r := httptest.NewRequest("POST", "https://pool.test/v1/report", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.TLS = clientState("reporter")
	w := stalledWriter{httptest.NewRecorder(), make(chan int, 1), make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(deadlineWriter{w}, r) }()
	defer func() { close(w.resume); <-done }()
	select {
	case n := <-w.started:
		if n < 4096 {
			t.Fatal("response too small")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing response")
	}
	if got := post(h, "reporter", "report", body); got.Code != 429 {
		t.Fatal("extra writer admitted", got.Code)
	}
	if got := post(h, "other", "report", strings.Replace(body, "tenant-a", "tenant-b", 1)); got.Code != 200 {
		t.Fatal("other owner blocked", got.Code)
	}
}

type stalledBody struct{ started, resume chan struct{} }

func (b stalledBody) Read([]byte) (int, error) {
	close(b.started)
	<-b.resume
	return 0, io.EOF
}
func TestSlowBodiesLeaveOtherOwnersAvailable(t *testing.T) {
	for _, tc := range []struct {
		role, path, body string
		want             int
	}{
		{"reporter", "report", `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`, 200},
		{"worker", "collect", `[{"workerId":"worker-a","environment":"test","version":1,"tenantId":"tenant-a","builderId":"b","bootId":"c","sequence":1,"placementId":"p1","epoch":1,"attemptId":"a","kind":"allocation_start"}]`, 204},
	} {
		t.Run(tc.role, func(t *testing.T) {
			first := principal(tc.role)
			rotated := first
			rotated.SHA256 = principal("rotation").SHA256
			other := first
			other.SHA256 = principal("other").SHA256
			if tc.role == "worker" {
				other.WorkerID = "worker-b"
			} else {
				other.TenantID = "tenant-b"
			}
			h, err := service.NewHandler(new(backend), []service.Principal{first, rotated, other})
			requireOK(t, err)
			b := stalledBody{make(chan struct{}), make(chan struct{})}
			r := httptest.NewRequest("POST", "https://pool.test/v1/"+tc.path, b)
			r.Header.Set("Content-Type", "application/json")
			r.TLS = clientState(tc.role)
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(deadlineWriter{httptest.NewRecorder()}, r) }()
			defer func() { close(b.resume); <-done }()
			select {
			case <-b.started:
			case <-done:
				t.Fatal("request never read body")
			case <-time.After(time.Second):
				t.Fatal("reader stalled")
			}
			if w := post(h, "rotation", tc.path, tc.body); w.Code != 429 {
				t.Fatal("rotation bypassed parsing quota", w.Code)
			}
			if w := post(h, "other", tc.path, strings.ReplaceAll(tc.body, "-a", "-b")); w.Code != tc.want {
				t.Fatal("other owner blocked", w.Code)
			}
		})
	}
}

func TestIndependentRequestBudgets(t *testing.T) {
	b := &busyProvider{started: make(chan struct{}, 1), done: make(chan struct{})}
	defer close(b.done)
	h, err := service.NewHandler(b, []service.Principal{principal("controller"), principal("verifier"), principal("worker"), principal("reporter")})
	requireOK(t, err)
	completed := make(chan int, 8)
	for _, v := range []struct {
		role, path, body string
		count            int
	}{
		{"reporter", "report", `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`, 1},
		{"worker", "collect", `[{"workerId":"worker-a","environment":"test","version":1,"tenantId":"tenant-a","builderId":"b","bootId":"c","sequence":1,"placementId":"p1","epoch":1,"attemptId":"a","kind":"allocation_start"}]`, 2},
		{"controller", "reconcile", `{"placementId":"test"}`, 4},
	} {
		for i := 0; i <= v.count; i++ {
			go func() { completed <- post(h, v.role, v.path, v.body).Code }()
			select {
			case <-b.started:
				if i == v.count {
					t.Fatalf("%s admitted excess request", v.path)
				}
			case code := <-completed:
				if i != v.count || code != 429 {
					t.Fatalf("%s request %d status %d", v.path, i, code)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("no response for %s", v.path)
			}
		}
	}
	if w := post(h, "controller", "command", `{"op":"sweep"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := post(h, "verifier", "verify", `{"id":"proof"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := post(h, "controller", "recheck", `{"placementId":"id","removalGeneration":0}`); w.Code != 429 {
		t.Fatal(w.Code)
	}
}

type overBudget struct{ backend }

func (*overBudget) Report(context.Context, usage.Query) (usage.Report, error) {
	return usage.Report{}, fmt.Errorf("reporting: %w", service.ErrReportLimit)
}
func TestExhaustedJournalDoesNotAdvertiseRetries(t *testing.T) {
	h, err := service.NewHandler(new(overBudget), []service.Principal{principal("reporter")})
	requireOK(t, err)
	w := post(h, "reporter", "report", `{"tenantId":"tenant-a","builderId":"b","environment":"test","fromMs":0,"toMs":3000}`)
	if w.Code != 422 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("status %d retry %s", w.Code, w.Header().Get("Retry-After"))
	}
}

func TestSlowRenewalsLeaveReleaseDrainAndSweepAvailable(t *testing.T) {
	b := &busyProvider{started: make(chan struct{}, 3), done: make(chan struct{})}
	defer close(b.done)
	h, err := service.NewHandler(b, []service.Principal{principal("controller")})
	requireOK(t, err)
	completed := make(chan int, 5)
	blocked := 0
	for range 5 {
		go func() { completed <- post(h, "controller", "command", `{"op":"renew"}`).Code }()
		select {
		case <-b.started:
			blocked++
		case status := <-completed:
			if status != 429 {
				t.Fatal(status)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("renewal hung")
		}
	}
	for _, op := range []string{"release", "drain", "sweep"} {
		if w := post(h, "controller", "command", fmt.Sprintf(`{"op":"%s"}`, op)); w.Code != 200 {
			t.Errorf("urgent %s rejected with %d", op, w.Code)
		}
	}
	if blocked != 4 {
		t.Fatalf("admitted %d simultaneous checks", blocked)
	}
}

type busyInspector struct{ busyProvider }

func (b *busyInspector) Inspect(ctx context.Context, _ string) (service.Status, error) {
	return service.Status{}, b.wait(ctx)
}
func TestRenewWhileInspectionsSaturated(t *testing.T) {
	b := &busyInspector{busyProvider{started: make(chan struct{}, 6), done: make(chan struct{})}}
	defer close(b.done)
	h, err := service.NewHandler(b, []service.Principal{principal("controller"), principal("verifier")})
	requireOK(t, err)
	done := make(chan int, 6)
	for i := range 6 {
		role := "controller"
		if i > 3 {
			role = "verifier"
		}
		path, body := "inspect", `{"placementId":"p"}`
		if i == 3 {
			if status := post(h, "controller", "command", `{"op":"release"}`).Code; status != 429 {
				t.Fatal(status)
			}
			path, body = "command", `{"op":"renew"}`
		}
		go func() { done <- post(h, role, path, body).Code }()
		select {
		case <-b.started:
		case status := <-done:
			t.Fatalf("%s rejected with %d", path, status)
		case <-time.After(2 * time.Second):
			t.Fatal("operation blocked")
		}
	}
	if w := post(h, "verifier", "verify", `{"id":"proof"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestVerifiedIssuerValidityPerRequest(t *testing.T) {
	h, err := service.NewHandler(&backend{}, []service.Principal{principal("controller")})
	requireOK(t, err)
	now := time.Now()
	leaf := &x509.Certificate{Raw: []byte("controller"), NotAfter: now.Add(time.Hour)}
	issuer := &x509.Certificate{NotAfter: now.Add(-time.Minute)}
	state := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf, issuer}, VerifiedChains: [][]*x509.Certificate{{leaf, issuer}}}
	check := func(want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "https://pool.test/v1/inspect", strings.NewReader(`{"placementId":"a"}`))
		r.Header.Set("Content-Type", "application/json")
		r.TLS = state
		w := httptest.NewRecorder()
		h.ServeHTTP(deadlineWriter{w}, r)
		if w.Code != want {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
	}
	check(403)
	issuer.NotBefore = now.Add(time.Minute)
	issuer.NotAfter = now.Add(time.Hour)
	check(403)
	state.VerifiedChains = append(state.VerifiedChains, []*x509.Certificate{leaf, {NotAfter: now.Add(time.Hour)}})
	check(200)
}

type slowInspection struct{ backend }

func (*slowInspection) Inspect(ctx context.Context, _ string) (service.Status, error) {
	select {
	case <-ctx.Done():
		return service.Status{}, ctx.Err()
	case <-time.After(350 * time.Millisecond):
		return service.Status{}, nil
	}
}
func TestOpaqueWriterRefusesUploadBeforeRead(t *testing.T) {
	h, err := service.NewHandler(new(backend), []service.Principal{principal("verifier")})
	requireOK(t, err)
	started, resume := make(chan struct{}), make(chan struct{})
	defer close(resume)
	req := httptest.NewRequest("POST", "https://pool.test/v1/inspect", stalledBody{started, resume})
	req.Header.Set("Content-Type", "application/json")
	req.TLS = clientState("verifier")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(struct{ http.ResponseWriter }{w}, req) }()
	select {
	case <-started:
		t.Fatal("unbounded read")
	case <-done:
		if w.Code != 503 {
			t.Fatal(w.Code)
		}
	case <-time.After(time.Second):
		t.Fatal("unbounded handler")
	}
}

func inspectionServer(h http.Handler, role string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 150*time.Millisecond)
		defer cancel()
		r.TLS = clientState(role)
		h.ServeHTTP(w, r.WithContext(ctx))
	}))
}

func stalledInspection(t *testing.T, srv *httptest.Server, want int) {
	t.Helper()
	partialInspection(t, srv, want, "{")
}

func partialInspection(t *testing.T, srv *httptest.Server, want int, first string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
	requireOK(t, err)
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, "POST /v1/inspect HTTP/1.1\r\nHost: fixture\r\nContent-Type: application/json\r\nContent-Length: 10\r\n\r\n"+first); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != want || (want == 429 && !resp.Close) {
		t.Fatal(resp, err)
	}
	resp.Body.Close()
	if first == "!" && !resp.Close {
		t.Fatal("reused malformed upload")
	}
}

func TestMalformedStalledUpload(t *testing.T) {
	h, err := service.NewHandler(new(backend), []service.Principal{principal("verifier")})
	requireOK(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.TLS = clientState("verifier")
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	partialInspection(t, srv, 400, "!")
}

type cancelRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r cancelRead) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.cancel()
	}
	return n, err
}

func TestCancelDuringUpload(t *testing.T) {
	h, err := service.NewHandler(new(backend), []service.Principal{principal("verifier")})
	requireOK(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r.TLS = clientState("verifier")
		r.Body = cancelRead{r.Body, cancel}
		h.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer srv.Close()
	stalledInspection(t, srv, http.StatusServiceUnavailable)
}

func TestStalledUploadReleasesVerifierLane(t *testing.T) {
	h, err := service.NewHandler(new(backend), []service.Principal{principal("verifier")})
	requireOK(t, err)
	srv := inspectionServer(h, "verifier")
	defer srv.Close()
	for range 3 {
		stalledInspection(t, srv, http.StatusServiceUnavailable)
	}
}

type shortBodyDeadline struct{ http.ResponseWriter }

func (w shortBodyDeadline) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w shortBodyDeadline) SetReadDeadline(d time.Time) error {
	if !d.IsZero() {
		d = time.Now().Add(150 * time.Millisecond)
	}
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(d)
}

func TestHTTP1ReadDeadlineEndsWithBody(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	requireOK(t, err)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	requireOK(t, err)
	leaf, err := x509.ParseCertificate(der)
	requireOK(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	p := principal("controller")
	p.SHA256 = fmt.Sprintf("%x", sha256.Sum256(der))
	h, err := service.NewHandler(&slowInspection{}, []service.Principal{p})
	requireOK(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(shortBodyDeadline{w}, r) }))
	srv.TLS = &tls.Config{ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13}
	srv.Config.ReadTimeout = 150 * time.Millisecond
	srv.Config.ReadHeaderTimeout = 2 * time.Second
	srv.StartTLS()
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 3 * time.Second
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	resp, err := client.Post(srv.URL+"/v1/inspect", "application/json", strings.NewReader(`{"placementId":"a"}`))
	requireOK(t, err)
	defer resp.Body.Close()
	if resp.ProtoMajor != 1 || resp.StatusCode != 200 {
		t.Fatalf("%s: %s", resp.Proto, resp.Status)
	}
}

func TestReceiptDuringStalledReads(t *testing.T) {
	h, err := service.NewHandler(new(backend), []service.Principal{principal("verifier"), principal("controller")})
	requireOK(t, err)
	for _, tc := range []struct {
		role, path string
		n          int
	}{{"verifier", "inspect", 2}, {"controller", "inspect", 3}, {"controller", "reconcile", 4}} {
		for range tc.n {
			b := stalledBody{make(chan struct{}), make(chan struct{})}
			req := httptest.NewRequest("POST", "https://pool.test/v1/"+tc.path, b)
			req.Header.Set("Content-Type", "application/json")
			req.TLS = clientState(tc.role)
			done := make(chan struct{})
			go func() { defer close(done); h.ServeHTTP(deadlineWriter{httptest.NewRecorder()}, req) }()
			defer func() { close(b.resume); <-done }()
			select {
			case <-b.started:
			case <-time.After(time.Second):
				t.Fatal("inspection not started")
			}
		}
	}
	if w := post(h, "controller", "command", `{"op":"sweep"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := post(h, "verifier", "verify", `{"id":"proof"}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	srv := inspectionServer(h, "verifier")
	defer srv.Close()
	stalledInspection(t, srv, 429)
}

type timedOutInspection struct{ backend }

func (*timedOutInspection) Inspect(ctx context.Context, _ string) (service.Status, error) {
	<-ctx.Done()
	return service.Status{}, ctx.Err()
}

func TestBackendDeadlineStillSendsResponse(t *testing.T) {
	h, err := service.NewHandler(new(timedOutInspection), []service.Principal{principal("controller")})
	requireOK(t, err)
	srv := inspectionServer(h, "controller")
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 2 * time.Second
	resp, err := client.Post(srv.URL+"/v1/inspect", "application/json", strings.NewReader(`{"placementId":"a"}`))
	requireOK(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatal(resp.Status)
	}
}

type watchedDeadline struct {
	deadlineWriter
	read, write time.Time
}

func (w *watchedDeadline) SetReadDeadline(d time.Time) error  { w.read = d; return nil }
func (w *watchedDeadline) SetWriteDeadline(d time.Time) error { w.write = d; return nil }

// A deadline-aware middleware may leave final flushing to net/http.
type bufferedWriter struct {
	http.ResponseWriter
	deadline time.Time
}

func (*bufferedWriter) SetReadDeadline(time.Time) error      { return nil }
func (w *bufferedWriter) SetWriteDeadline(d time.Time) error { w.deadline = d; return nil }

func TestUnsupportedFlushRefusesDispatch(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("verifier")})
	requireOK(t, err)
	rec := httptest.NewRecorder()
	w := &bufferedWriter{ResponseWriter: rec}
	req := httptest.NewRequest("POST", "https://pool.test/v1/verify", strings.NewReader(`{"id":"proof"}`))
	req.TLS = clientState("verifier")
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, req)
	if len(b.calls) != 0 || !w.deadline.After(time.Now()) || rec.Code != 503 || rec.Body.Len() != 0 {
		t.Fatalf("dispatches %v, response %d, deadline %v", b.calls, rec.Code, w.deadline)
	}
}

func TestBufferedReportCannotEscapeWriterLimit(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("reporter")})
	requireOK(t, err)
	blocked := make(chan int, 1)
	resume := make(chan struct{})
	done := make(chan int, 1)
	defer func() { close(resume); <-done }()
	go func() {
		rec := httptest.NewRecorder()
		w := &bufferedWriter{ResponseWriter: rec}
		req := httptest.NewRequest("POST", "https://pool.test/v1/report", strings.NewReader(`{"environment":"test","tenantId":"tenant-a","builderId":"b","fromMs":0,"toMs":400}`))
		req.Header.Set("Content-Type", "application/json")
		req.TLS = clientState("reporter")
		h.ServeHTTP(w, req)
		// A downstream flush may stall indefinitely, outside the handler.
		blocked <- rec.Code
		<-resume
		done <- rec.Body.Len()
	}()
	select {
	case code := <-blocked:
		if code != 503 || len(b.calls) > 0 {
			t.Fatal(code, b.calls)
		}
	case <-time.After(time.Second):
		t.Fatal("middleware never regained control")
	}
}

func TestPerRequestDeadlines(t *testing.T) {
	b := &busyInspector{busyProvider{started: make(chan struct{}, 1), done: make(chan struct{})}}
	h, err := service.NewHandler(b, []service.Principal{principal("controller")})
	requireOK(t, err)
	w := &watchedDeadline{deadlineWriter: deadlineWriter{httptest.NewRecorder()}}
	req := httptest.NewRequest("POST", "https://pool.test/v1/inspect", strings.NewReader(`{"placementId":"a"}`))
	h.ServeHTTP(w, req)
	if !w.write.After(time.Now()) {
		t.Fatal("missing rejection deadline")
	}
	req.Header.Set("Content-Type", "application/json")
	req.TLS = clientState("controller")
	w.ResponseWriter = httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(w, req) }()
	defer func() { close(b.done); <-done }()
	select {
	case <-b.started:
		if !w.read.IsZero() {
			t.Fatal("read deadline at dispatch")
		}
	case <-time.After(time.Second):
		t.Fatal("missing dispatch")
	}
}

func requireOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestFleetRoleCannotAdministerPool(t *testing.T) {
	b := new(backend)
	h, err := service.NewHandler(b, []service.Principal{principal("fleet"), principal("controller")})
	requireOK(t, err)
	for _, tc := range []struct{ role, path, body string }{
		{"fleet", "command", `{"op":"configure"}`}, {"fleet", "command", `{"op":"reserve"}`},
		{"fleet", "command", `{"op":"release"}`}, {"fleet", "command", `{"op":"renew"}`},
		{"fleet", "command", `{"op":"sweep"}`}, {"fleet", "inspect", `{"placementId":"p1"}`},
		{"fleet", "verify", `{"id":"fake"}`}, {"controller", "command", `{"op":"claim"}`},
	} {
		if got := post(h, tc.role, tc.path, tc.body); got.Code != 403 || len(b.calls) != 0 {
			t.Fatalf("%+v returned %d, calls %v", tc, got.Code, b.calls)
		}
	}
	post(h, "fleet", "command", `{"op":"claim","agentId":"a","tenantId":"t","builderId":"b"}`)
	if !slices.Equal(b.calls, []string{"claim"}) {
		t.Fatalf("calls %v", b.calls)
	}
}
