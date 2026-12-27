package openshellservice

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"sync"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// Principal binds one verified leaf certificate to exactly one responsibility.
// SHA256 is the hex digest of the DER certificate. Remove the previous pin
// after rotation. The listener must terminate mTLS itself.
type Principal struct {
	SHA256   string `json:"sha256"`
	Role     string `json:"role"`
	WorkerID string `json:"workerId,omitempty"`
	TenantID string `json:"tenantId,omitempty"`
}

type API interface {
	Inspect(context.Context, string) (Status, error)
	Command(context.Context, pool.Command) (pool.Result, error)
	Verify(context.Context, pool.Receipt) (pool.Result, error)
	Reconcile(context.Context, string) error
	Recheck(context.Context, string, uint64) error
	Collect(context.Context, string, []usage.Event) error
	Report(context.Context, usage.Query) (usage.Report, error)
}

type handler struct {
	api            API
	clients        map[[32]byte]Principal
	parse, writing map[Principal]chan struct{}

	decodeReport, decodeCollect, decodeInspect, decodeVerify chan struct{}
	decodeRead, decodeProvider, decodeCommand                chan struct{}

	controller, renewal, provider, cleanup chan struct{}
	verification, report, collect          chan struct{}

	controllerInspectWriters, verifierInspectWriters, verificationWriters chan struct{}
	commandWriters, renewalWriters                                        chan struct{}
}

// ValidatePrincipals checks operator-provided roles and pins before starting
// a listener or committing any durable worker registration.
func ValidatePrincipals(clients []Principal) error {
	_, err := indexPrincipals(clients)
	return err
}

func indexPrincipals(clients []Principal) (map[[32]byte]Principal, error) {
	if len(clients) == 0 {
		return nil, errors.New("missing client identities")
	}
	indexed := make(map[[32]byte]Principal, len(clients))
	for _, p := range clients {
		pin, err := hex.DecodeString(p.SHA256)
		if err != nil || len(pin) != sha256.Size {
			return nil, errors.New("bad client fingerprint")
		}
		key := [32]byte(pin)
		if _, ok := indexed[key]; ok {
			return nil, errors.New("duplicate client fingerprint")
		}
		switch p.Role {
		case "controller", "fleet", "verifier", "worker", "reporter":
		default:
			return nil, errors.New("unknown client role")
		}
		if (p.Role == "worker") != (p.WorkerID != "") || (p.Role == "reporter") != (p.TenantID != "") {
			return nil, errors.New("client scope does not match role")
		}
		indexed[key] = p
	}
	return indexed, nil
}

type transportKey struct{}

// ConnectionContext preserves the HTTP/1 read deadline fallback through
// opaque middleware. Configure a finite Server.ReadTimeout as a backstop.
func ConnectionContext(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, transportKey{}, conn)
}

func NewHandler(api API, clients []Principal) (http.Handler, error) {
	if api == nil {
		return nil, errors.New("missing service")
	}
	indexed, err := indexPrincipals(clients)
	if err != nil {
		return nil, err
	}
	// A rotating pin shares its owner's parsing budget.
	parse := make(map[Principal]chan struct{})
	writing := make(map[Principal]chan struct{})
	for _, p := range clients {
		if p.Role == "reporter" || p.Role == "worker" {
			p.SHA256 = ""
			parse[p] = make(chan struct{}, 1)
			if p.Role == "reporter" {
				writing[p] = make(chan struct{}, 1)
			}
		}
	}
	// Separate controller and verifier capacity from bounded provider work,
	// event collection and memory-intensive reporting.
	h := &handler{
		api: api, clients: indexed, parse: parse, writing: writing, decodeReport: make(chan struct{}, 4), decodeCollect: make(chan struct{}, 4),
		decodeCommand:  make(chan struct{}, 4),
		decodeInspect:  make(chan struct{}, 2),
		decodeVerify:   make(chan struct{}, 2),
		decodeRead:     make(chan struct{}, 3),
		decodeProvider: make(chan struct{}, 4),
		verification:   make(chan struct{}, 2),
		controller:     make(chan struct{}, 3),
		renewal:        make(chan struct{}, 4),
		cleanup:        make(chan struct{}, 2),
		provider:       make(chan struct{}, 4),
		collect:        make(chan struct{}, 2),
		report:         make(chan struct{}, 1),
	}
	// Controller and verifier writer limits match the corresponding
	// operation capacity across pins. Slow inspections cannot occupy lifecycle or
	// verification writers, and stalled renewals cannot block releases.
	h.controllerInspectWriters = make(chan struct{}, cap(h.controller))
	h.verifierInspectWriters = make(chan struct{}, cap(h.cleanup))
	h.verificationWriters = make(chan struct{}, cap(h.verification))
	h.commandWriters = make(chan struct{}, cap(h.controller))
	h.renewalWriters = make(chan struct{}, cap(h.renewal))
	return h, nil
}

// VerifiedChains describes the handshake. A persistent connection can
// outlive any of its issuers. Require one complete path valid at dispatch.
func validChain(chains [][]*x509.Certificate, now time.Time) bool {
chainsLoop:
	for _, chain := range chains {
		for _, cert := range chain {
			if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
				continue chainsLoop
			}
		}
		if len(chain) > 0 && chain[0].Equal(chains[0][0]) {
			return true
		}
	}
	return false
}

// Record transport interruptions before the streaming JSON decoder can
// consume a read error in More or return a syntax error on partial data.
type uploadBody struct {
	io.ReadCloser
	interrupted error
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if b.interrupted != nil {
		return 0, b.interrupted
	}
	n, err := b.ReadCloser.Read(p)
	// A syntax error with clean EOF is a bad request. A failure from the
	// underlying transport, including truncation, is safe to retry.
	if err != nil && err != io.EOF {
		b.interrupted = err
	}
	return n, err
}

// Match ResponseController.Flush without committing a success status.
// A buffering wrapper must expose Flush or forward through Unwrap.
func supportsFlush(w http.ResponseWriter) bool {
	for range 32 {
		switch x := w.(type) {
		case interface{ FlushError() error }, http.Flusher:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = x.Unwrap()
		default:
			return false
		}
	}
	return false
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	// Bound body reads independently of server-wide deadlines. An HTTP/1
	// background disconnect read must not time out during provider work.
	readUntil := time.Now().Add(10 * time.Second)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(readUntil) {
		readUntil = deadline
	}
	controller := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	// A backend may run to its deadline. Reserve a bounded second to
	// send its result, including a timeout response, before starting it.
	if controller.SetWriteDeadline(deadline.Add(time.Second)) != nil || controller.SetReadDeadline(readUntil) != nil {
		// Even ErrAbortHandler drains unread HTTP/1 bodies. Expire the
		// underlying read without affecting other HTTP/2 streams.
		if r.ProtoMajor == 1 {
			if conn, ok := r.Context().Value(transportKey{}).(net.Conn); ok {
				if conn.SetReadDeadline(time.Now()) != nil {
					_ = conn.Close()
				}
			}
			w.Header().Set("Connection", "close")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// Until EOF is verified, all early exits must terminate HTTP/1
	// without draining a stalled or malformed upload.
	bodyDone := false
	closeOnError := r.ProtoMajor == 1 && w.Header().Get("Connection") == ""
	if closeOnError {
		w.Header().Set("Connection", "close")
	}
	defer func() {
		if !bodyDone {
			_ = controller.SetReadDeadline(time.Now())
		}
	}()
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	leaf := r.TLS.VerifiedChains[0][0]
	p, ok := h.clients[sha256.Sum256(leaf.Raw)]
	if !ok || !validChain(r.TLS.VerifiedChains, time.Now()) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	lane := h.controller
	var operation, writers chan struct{}
	size := int64(16 << 10)
	switch p.Role {
	case "fleet":
		if r.URL.Path != "/v1/command" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		lane = h.decodeCommand
	case "controller":
		switch r.URL.Path {
		case "/v1/command":
			lane = h.decodeCommand
		case "/v1/inspect":
			lane, operation, writers = h.decodeRead, h.controller, h.controllerInspectWriters
		case "/v1/reconcile", "/v1/recheck":
			lane, operation = h.decodeProvider, h.provider
		default:
			w.WriteHeader(http.StatusForbidden)
			return
		}
	case "verifier":
		if r.URL.Path != "/v1/verify" && r.URL.Path != "/v1/inspect" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		lane, operation, writers = h.decodeInspect, h.cleanup, h.verifierInspectWriters
		if r.URL.Path == "/v1/verify" {
			lane, operation, writers = h.decodeVerify, h.verification, h.verificationWriters
		}
	case "worker":
		if r.URL.Path != "/v1/collect" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		lane, operation = h.decodeCollect, h.collect
		size = 512 << 10
	case "reporter":
		lane, operation = h.decodeReport, h.report
		if r.URL.Path != "/v1/report" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	p.SHA256 = ""
	scope := h.parse[p]
	if scope != nil {
		select {
		case scope <- struct{}{}:
			defer func() {
				if scope != nil {
					<-scope
				}
			}()
		default:
			if r.ProtoMajor == 1 {
				w.Header().Set("Connection", "close")
			}
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	select {
	case lane <- struct{}{}:
		defer func() {
			if lane != nil {
				<-lane
			}
		}()
	default:
		if r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
		}
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	// A parent can be canceled with no deadline change. Interrupt a blocked
	// read, then join the callback before resetting the connection deadline.
	interrupted := make(chan struct{})
	stopRead := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		_ = controller.SetReadDeadline(time.Now())
	})
	joinRead := sync.OnceFunc(func() {
		if !stopRead() {
			<-interrupted
		}
	})
	defer joinRead()
	upload := &uploadBody{ReadCloser: r.Body}
	rejectBody := func() {
		if ctx.Err() != nil || upload.interrupted != nil {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, upload, size))
	dec.DisallowUnknownFields()
	// Bound header and body reads, then let the operation context govern
	// provider work. HTTP/1 may already be watching for a disconnect.
	finishBody := func() bool {
		if dec.Decode(new(json.RawMessage)) != io.EOF {
			return false
		}
		joinRead()
		if err := controller.SetReadDeadline(time.Time{}); err != nil {
			upload.interrupted = err
			return false
		}
		bodyDone = true
		if closeOnError {
			w.Header().Del("Connection")
		}
		return true
	}
	decode := func(v any) bool { return dec.Decode(v) == nil && finishBody() }
	var dispatch func() (any, error)
	switch r.URL.Path {
	case "/v1/command":
		var c pool.Command
		if !decode(&c) || c.Receipt != nil {
			rejectBody()
			return
		}
		if p.Role == "fleet" {
			if !fleetCommand(c) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		} else if c.Op == "claim" || c.Op == "admit" || c.FleetClaim != "" || c.FleetBinding != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		operation, writers = h.controller, h.commandWriters
		switch c.Op {
		case "renew":
			operation, writers = h.renewal, h.renewalWriters
		case "claim", "admit", "configure", "register", "reserve", "release", "drain", "retire", "sweep":
		default:
			w.WriteHeader(http.StatusForbidden)
			return
		}
		dispatch = func() (any, error) { return h.api.Command(ctx, c) }
	case "/v1/reconcile", "/v1/recheck", "/v1/inspect":
		var req struct {
			PlacementID string  `json:"placementId"`
			Expected    *uint64 `json:"removalGeneration"`
		}
		if !decode(&req) || req.PlacementID == "" || (req.Expected != nil) != (r.URL.Path == "/v1/recheck") {
			rejectBody()
			return
		}
		switch r.URL.Path {
		case "/v1/inspect":
			dispatch = func() (any, error) { return h.api.Inspect(ctx, req.PlacementID) }
		case "/v1/recheck":
			dispatch = func() (any, error) { return nil, h.api.Recheck(ctx, req.PlacementID, *req.Expected) }
		case "/v1/reconcile":
			dispatch = func() (any, error) { return nil, h.api.Reconcile(ctx, req.PlacementID) }
		}
	case "/v1/verify":
		var receipt *pool.Receipt
		if !decode(&receipt) || receipt == nil {
			rejectBody()
			return
		}
		dispatch = func() (any, error) { return h.api.Verify(ctx, *receipt) }
	case "/v1/collect":
		// Stream and cap entries before appending. A small request containing
		// thousands of empty objects must never allocate an unbounded event slice.
		first, parseErr := dec.Token()
		if parseErr != nil || first != json.Delim('[') {
			rejectBody()
			return
		}
		var events []usage.Event
		for dec.More() {
			var e usage.Event
			if len(events) >= 256 || dec.Decode(&e) != nil {
				rejectBody()
				return
			}
			if e.WorkerID != p.WorkerID || e.Environment != "test" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if usage.Validate(e) != nil {
				rejectBody()
				return
			}
			events = append(events, e)
		}
		end, parseErr := dec.Token()
		if parseErr != nil || end != json.Delim(']') || len(events) == 0 || !finishBody() {
			rejectBody()
			return
		}
		dispatch = func() (any, error) { return nil, h.api.Collect(ctx, p.WorkerID, events) }
	case "/v1/report":
		writers = h.writing[p]
		var q usage.Query
		if !decode(&q) || q.BuilderID == "" || q.FromMS < 0 || q.ToMS <= q.FromMS {
			rejectBody()
			return
		}
		if p.TenantID != q.TenantID || q.Environment != "test" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		dispatch = func() (any, error) { return h.api.Report(ctx, q) }
	default:
		http.NotFound(w, r)
		return
	}
	// A client may have started sending the body just before a certificate
	// expired. Apply one authorization boundary across all operations.
	if !validChain(r.TLS.VerifiedChains, time.Now()) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// Slow readers never hold an operation slot. Release both parsing
	// budgets before entering the backend, including on a busy response.
	if operation != nil {
		if scope != nil {
			<-scope
			scope = nil
		}
		select {
		case operation <- struct{}{}:
			<-lane
			lane = operation
		default:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	// Reserve space before dispatch so a busy writer never drops the
	// result of a mutation. Hold it through the final flush.
	if writers != nil {
		if !supportsFlush(w) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		select {
		case writers <- struct{}{}:
			defer func() { <-writers }()
		default:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	if ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	out, err := dispatch()
	var response []byte
	if err == nil && out != nil {
		response, err = json.Marshal(out)
	}
	// Network backpressure must not consume an operation lane.
	<-lane
	lane = nil
	// Never include worker CLI errors or database details on the wire.
	switch {
	case errors.Is(err, ErrReportLimit):
		w.WriteHeader(http.StatusUnprocessableEntity)
	case errors.Is(err, pool.ErrInvalid):
		w.WriteHeader(http.StatusBadRequest)
	case errors.Is(err, pool.ErrCapacity):
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
	case errors.Is(err, pool.ErrStale):
		w.WriteHeader(http.StatusConflict)
	case errors.Is(err, pool.ErrConflict):
		// A concurrent renewal can finish before the next attempt.
		if operation == h.renewal {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(http.StatusConflict)
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	case out == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/json")
		// Interrupt a blocked write on peer or parent cancellation.
		// Join before relinquishing the writer or reusing the connection.
		interrupted := make(chan struct{})
		stop := context.AfterFunc(r.Context(), func() {
			defer close(interrupted)
			_ = controller.SetWriteDeadline(time.Now())
		})
		defer func() {
			if !stop() {
				<-interrupted
			}
		}()
		if _, err := w.Write(append(response, '\n')); err == nil {
			// Even small JSON responses can block on HTTP/2 flow control.
			// Keep the cancellation hook and writer slot until flushed.
			// Buffered middleware without Flush still needs the original
			// deadline for net/http to finish writing the response.
			if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				_ = controller.SetWriteDeadline(time.Now())
			}
		}
	}
}
