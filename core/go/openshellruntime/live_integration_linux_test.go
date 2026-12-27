package openshellruntime_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	live "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
	"golang.org/x/sys/unix"
)

// One process owns the runtime and one owns the meter and test collector.
// See scripts/ops/qualify-openshell-runtime.sh. Only placement inventory and
// the jobs are fixtures. Neither process fabricates any usage observation.
func TestLiveRuntimeCollection(t *testing.T) {
	raw := os.Getenv("OPENSHELL_RUNTIME_FIXTURE")
	if raw == "" {
		t.Skip("requires the isolated dual-UID runtime fixture")
	}
	start, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || os.Getegid() != 65532 || !producer.ValidPeerUID(uint32(os.Geteuid())) {
		t.Fatal("invalid runtime fixture")
	}
	cfg, h, req := setupRuntime(t)
	cfg.Lifecycle.Socket = "/tmp/observe/events.sock"
	p := h.lease
	p.ConfirmedAt = time.Unix(start, 0).UTC()
	p.ReservedAt = p.ConfirmedAt.Add(-time.Second)
	p.ExpiresAt = p.ConfirmedAt.Add(pool.LeaseDuration)
	other := p
	other.PlacementID, other.WorkspaceID = "second", "other-space"
	second := req
	second.PlacementID, second.WorkspaceID = other.PlacementID, other.WorkspaceID
	second.SessionID, second.WorkloadID = "second-session", "second-work"
	audit := p
	audit.BuilderID, audit.PlacementID, audit.WorkspaceID = "operator", "audit", "audit-space"
	check := live.Request{TenantID: audit.TenantID, BuilderID: audit.BuilderID, Epoch: audit.Epoch,
		PlacementID: audit.PlacementID, WorkspaceID: audit.WorkspaceID, WorkloadID: "inventory", SessionID: "audit-session"}
	leases := inventory{p.PlacementID: p, other.PlacementID: other, audit.PlacementID: audit}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	switch os.Geteuid() {
	case 59244:
		if err := os.Mkdir("/tmp/observe", 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod("/tmp/observe", 0750); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		stopped := make(chan error, 1)
		task, stop := context.WithCancel(ctx)
		defer stop()
		work := func(job context.Context, q live.Request) error {
			switch q {
			case req:
				close(started)
				<-job.Done()
				return job.Err()
			case second:
				if err := waitMarker(job, "overlap"); err != nil {
					return err
				}
				stop()
				select {
				case err := <-stopped:
					if !errors.Is(err, context.Canceled) {
						return fmt.Errorf("first job cancellation: %v", err)
					}
				case <-job.Done():
					return job.Err()
				}
				return nil
			default:
				return pool.ErrInvalid
			}
		}
		err = live.Serve(ctx, cfg, leases.PlacementAuthority, work, func(ctx context.Context, submit live.Submit) error {
			if err := waitMarker(ctx, "idle"); err != nil {
				return err
			}
			go func() { stopped <- submit(task, req) }()
			select {
			case <-started:
			case err := <-stopped:
				return fmt.Errorf("first job never started: %v", err)
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := submit(ctx, second); err != nil {
				return err
			}
			return waitMarker(ctx, "reported")
		})
		if err != nil {
			t.Fatal(err)
		}
		retained(t, cfg, 8)
		// Restart on the same boot and use the actual fixed operation. Only
		// the collector has database access in this two-UID fixture.
		err = live.Run(ctx, cfg, leases, func(ctx context.Context, runtime *live.Runtime) error {
			receipt, err := runtime.AuditPlacement(ctx, check)
			if err != nil {
				return err
			}
			body, err := json.Marshal(receipt)
			if err != nil {
				return err
			}
			path := "/tmp/observe/audit.json"
			if err := os.WriteFile(path, body, 0600); err != nil {
				return err
			}
			if err := os.Chmod(path, 0640); err != nil {
				return err
			}
			if err := os.Mkdir("/tmp/completed", 0700); err != nil {
				return err
			}
			return waitMarker(ctx, "reconciled")
		})
		if err != nil {
			t.Fatal(err)
		}
		retained(t, cfg, 12)
	case 65532:
		runCollector(t, ctx, cfg, leases, req, second, check)
	default:
		t.Fatal("wrong fixture identity")
	}
}

type inventory map[string]pool.Placement

func (i inventory) PlacementAuthority(worker, realm string) (inventory, error) {
	for _, p := range i {
		if p.WorkerID != worker || p.Realm != realm {
			return nil, pool.ErrStale
		}
	}
	return i, nil
}

func (i inventory) Admit(ctx context.Context, id string, epoch uint64) (pool.Placement, error) {
	p, ok := i[id]
	if !ok || epoch != p.Epoch {
		return pool.Placement{}, pool.ErrStale
	}
	return p, ctx.Err()
}

func (i inventory) CheckWorkspace(ctx context.Context, p pool.Placement) error {
	if p != i[p.PlacementID] {
		return pool.ErrStale
	}
	if p.PlacementID == "audit" {
		// Simulate a provider round trip across the meter's resolution.
		select {
		case <-ctx.Done():
		case <-time.After(12 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func (i inventory) Placement(ctx context.Context, id string, epoch uint64, _ int64) (pool.Placement, error) {
	return i.Admit(ctx, id, epoch)
}

func waitMarker(ctx context.Context, name string) error {
	for {
		_, err := os.Stat("/tmp/" + name)
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type collector struct {
	*service.Service
	received chan usage.Event
	lost     atomic.Bool
}

func (c *collector) Collect(ctx context.Context, workerID string, batch []usage.Event) error {
	if err := c.Service.Collect(ctx, workerID, batch); err != nil {
		return err
	}
	for _, e := range batch {
		select {
		case c.received <- e:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.lost.CompareAndSwap(false, true) {
		return errors.New("simulate loss of first receipt after database commit")
	}
	return nil
}

func runCollector(t *testing.T, ctx context.Context, cfg live.Config, leases inventory, first, second, check live.Request) {
	t.Helper()
	p := leases[first.PlacementID]
	pass, err := io.ReadAll(io.LimitReader(os.Stdin, 128))
	if err != nil || len(pass) != 65 {
		t.Fatal("no disposable fixture password")
	}
	dsn, err := pgxpool.ParseConfig("postgresql://postgres@/postgres?host=/tmp&sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	dsn.ConnConfig.Password = strings.TrimSpace(string(pass))
	db, err := pgxpool.NewWithConfig(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := service.New(ctx, db, map[string]worker.Config{p.WorkerID: {
		Realm: p.Realm, Binary: "/bin/false", Gateway: "openshell", Endpoint: "https://worker.invalid:17670",
		ClientTLSDir: t.TempDir(), AdminSubject: "fixture", AdminRole: "admin", IdentityProvider: "mtls",
		SentinelName: "marker", SentinelID: "fixture",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for id, placement := range leases {
		if _, err := db.Exec(ctx, "INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)", id, placement); err != nil {
			t.Fatal(err)
		}
	}
	c := &collector{Service: s, received: make(chan usage.Event, 12)}
	sender := startCollector(t, c, p.WorkerID)
	meter, err := producer.Open(cfg.Lifecycle.JournalDir, p.WorkerID, cfg.Lifecycle.BootID)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	watch, stop := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() {
		result <- meter.ObserveWithReadiness(watch, sender, cfg.Lifecycle.Socket, 59244, cfg.EvidenceDir)
	}()
	defer func() {
		stop()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Error("unexpected meter stop", err)
		}
	}()
	for !producer.IntakeReady(cfg.EvidenceDir) {
		select {
		case <-ctx.Done():
			t.Fatal("authenticated runtime socket never ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
	report := func(builder string) usage.Report {
		t.Helper()
		r, err := c.Report(ctx, usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: builder,
			FromMS: p.ReservedAt.UnixMilli(), ToMS: p.ExpiresAt.UnixMilli()})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	release := func(phase string) {
		t.Helper()
		if err := os.Mkdir("/tmp/"+phase, 0700); err != nil {
			t.Fatal(err)
		}
	}
	empty := func(r usage.Report, pending int) {
		t.Helper()
		if r.Pending != pending || r.BuilderMS != 0 || r.RunningMS != 0 || r.SessionMS != 0 || r.AllocatedMS != 0 || len(r.Sessions) != 0 {
			t.Fatal("activity without completed work", r)
		}
	}
	empty(report(p.BuilderID), 0)
	release("idle")
	next := func() usage.Event {
		t.Helper()
		select {
		case e := <-c.received:
			return e
		case <-ctx.Done():
			t.Fatal("meter did not deliver the next confirmation")
			return usage.Event{}
		}
	}
	kinds := [...]string{usage.WorkloadStart, usage.SessionStart, usage.WorkloadStart, usage.SessionStart,
		usage.SessionStop, usage.WorkloadStop, usage.SessionStop, usage.WorkloadStop}
	jobs := [...]live.Request{first, first, second, second, first, first, second, second}
	var observed [8]usage.Event
	for i, job := range jobs {
		e := next()
		if e.Sequence != int64(i+1) || e.BootID != cfg.Lifecycle.BootID || e.BuilderID != p.BuilderID ||
			e.Kind != kinds[i] || e.PlacementID != job.PlacementID || e.WorkloadID != job.WorkloadID {
			t.Fatal("unexpected event", e)
		}
		observed[i] = e
		if i == 0 && next() != e {
			t.Fatal("lost receipt was not retried exactly")
		}
		if i == 3 {
			empty(report(p.BuilderID), 4)
			// Both starts have reached the collector. Keep both jobs
			// running across the millisecond boundary of the meter.
			time.Sleep(2 * time.Millisecond)
			release("overlap")
		}
	}
	// Collection precedes the HTTP receipt. Wait for its journal checkpoint
	// before canceling the observer; there must be no delivery left to retry.
	if n, err := meter.Flush(ctx, sender); err != nil || n != 0 {
		t.Fatalf("meter left undelivered observations: %d, %v", n, err)
	}
	empty(report("different-builder"), 0)
	r := report(p.BuilderID)
	if len(r.Sessions) != 2 || r.Pending != 0 || r.AllocatedMS != 0 ||
		r.RunningMS < r.SessionMS || r.SessionMS <= r.BuilderMS || r.BuilderMS <= 0 {
		t.Fatal("overlap or canceled session accounted incorrectly", r)
	}
	// A spans observations 2..5 and B spans 4..7. Their union is 2..7.
	at := func(i int) int64 { return observed[i-1].MonotonicMS }
	active := map[string]int64{}
	for _, session := range r.Sessions {
		active[session.SessionID] = session.ActiveMS
	}
	if active[first.SessionID] != at(5)-at(2) || active[second.SessionID] != at(7)-at(4) ||
		r.BuilderMS != at(7)-at(2) || r.SessionMS != (at(5)-at(2))+(at(7)-at(4)) ||
		r.RunningMS != (at(6)-at(1))+(at(8)-at(3)) {
		t.Fatal("report does not match confirmed durations", r)
	}
	t.Logf("after verified retry and cancellation: builder=%dms session=%dms running=%dms", r.BuilderMS, r.SessionMS, r.RunningMS)
	// Take a fresh measurement on the collector side. This is an isolated
	// fixture for the independent clock input, not a hosted authority.
	var elapsed unix.Timespec
	before := time.Now().UnixMilli()
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &elapsed); err != nil {
		t.Fatal(err)
	}
	after := time.Now().UnixMilli()
	sample := service.ClockSample{WorkerID: p.WorkerID, BootID: cfg.Lifecycle.BootID, MonotonicMS: elapsed.Nano() / 1e6, UTCMS: after, UncertaintyMS: after - before + 1}
	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	proof := service.ClockProof{Sample: sample, Signature: ed25519.Sign(key, append([]byte("openshell-test-clock-v1\n"), raw...))}
	archive := service.UsageArchive{DB: db, Authority: pub}
	if err := archive.Install(ctx); err != nil {
		t.Fatal(err)
	}
	closed := r.Query
	closed.ToMS = max(after, observed[len(observed)-1].UnixMS)
	witnessed, err := archive.WitnessReport(ctx, closed, []service.ClockProof{proof})
	if err != nil || witnessed.Report.BuilderMS != r.BuilderMS || witnessed.Report.SessionMS != r.SessionMS || witnessed.Report.RunningMS != r.RunningMS {
		t.Fatal("witnessed report differs from the live collector", witnessed, err)
	}
	release("reported")
	if err := waitMarker(ctx, "completed"); err != nil {
		t.Fatal(err)
	}
	var activity [4]usage.Event
	for i, kind := range []string{usage.WorkloadStart, usage.SessionStart, usage.SessionStop, usage.WorkloadStop} {
		event := next()
		if event.Sequence != int64(i+9) || event.Kind != kind || event.BuilderID != check.BuilderID ||
			event.PlacementID != check.PlacementID || event.WorkloadID != check.WorkloadID {
			t.Fatal("unexpected audit confirmation after restart", event)
		}
		activity[i] = event
	}
	if n, err := meter.Flush(ctx, sender); err != nil || n != 0 {
		t.Fatalf("audit delivery incomplete: %d, %v", n, err)
	}
	if report(p.BuilderID).BuilderMS != r.BuilderMS {
		t.Fatal("operator audit changed another Builder's time")
	}
	query := report(check.BuilderID).Query
	query.ToMS = time.Now().UnixMilli()
	verifyAuditPreview(t, ctx, archive, query, proof, check, activity)
	release("reconciled")
}

// The fixture replaces the controller's SQL handoff but computes the claim
// from the original assignment, independently of the returned receipt.
func verifyAuditPreview(t *testing.T, ctx context.Context, archive service.UsageArchive, q usage.Query, proof service.ClockProof, check live.Request, events [4]usage.Event) {
	t.Helper()
	body, err := os.ReadFile("/tmp/observe/audit.json")
	if err != nil {
		t.Fatal(err)
	}
	var result usage.AuditReceipt
	if err := json.Unmarshal(body, &result); err != nil || !result.Valid() || result.ToMS <= result.FromMS {
		t.Fatal("no measured provider operation", result, err)
	}
	claim := usage.TrustedRuntime{WorkerID: events[0].WorkerID, BootID: events[0].BootID, Assignment: &usage.TrustedAssignment{
		TenantID: check.TenantID, BuilderID: check.BuilderID, PlacementID: check.PlacementID, WorkspaceID: check.WorkspaceID,
		Epoch: check.Epoch, WorkloadID: check.WorkloadID, SessionID: check.SessionID,
	}}
	binding, err := claim.Binding()
	if err != nil {
		t.Fatal(err)
	}
	id := sha256.Sum256([]byte(check.SessionID))
	if _, err := archive.DB.Exec(ctx, `CREATE TABLE IF NOT EXISTS openshell_test.runtime_claims(
		id bytea PRIMARY KEY, binding bytea NOT NULL, completed boolean NOT NULL DEFAULT false, result jsonb)`); err != nil {
		t.Fatal(err)
	}
	// Keep every other input valid to isolate the completion gate.
	if _, err := archive.DB.Exec(ctx, `INSERT INTO openshell_test.runtime_claims(id,binding,result) VALUES($1,$2,$3)`, id[:], binding[:], result); err != nil {
		t.Fatal(err)
	}
	policy := service.AuditPolicy{Environment: "test", TenantID: q.TenantID, BuilderID: q.BuilderID,
		PayerRef: "candidate", Revision: 1, FromMS: q.FromMS, ToMS: q.ToMS, KeepDays: 90}
	proofs := []service.ClockProof{proof}
	if _, err := archive.PreviewAudit(ctx, q, proofs, policy); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("expected a conflict for a populated but unfinished claim", err)
	}
	if _, err := archive.DB.Exec(ctx, `UPDATE openshell_test.runtime_claims SET completed=true WHERE id=$1`, id[:]); err != nil {
		t.Fatal(err)
	}
	preview, err := archive.PreviewAudit(ctx, q, proofs, policy)
	active := events[2].MonotonicMS - events[1].MonotonicMS
	if err != nil || preview.Billable || !preview.Provisional || preview.PayerRef != policy.PayerRef ||
		preview.AuditMS != result.ToMS-result.FromMS || preview.Report.BuilderMS != active ||
		preview.BuilderSeconds != fmt.Sprintf("%d.%03d", active/1000, active%1000) {
		t.Fatal("controller result and witnessed usage disagree", preview, err)
	}
	t.Logf("after restart: controller check=%dms occupied session=%ss billable=%t", preview.AuditMS, preview.BuilderSeconds, preview.Billable)
}

// Keep the real sender's fixed address, peer verification and leaf pins.
// The runner maps its private service name to isolated loopback only.
func startCollector(t *testing.T, c *collector, id string) *producer.Sender {
	t.Helper()
	const host = "openshell-pool.octogee-openshell-test.svc"
	if ips, err := net.LookupHost(host); err != nil || len(ips) != 1 || ips[0] != "127.0.0.1" {
		t.Fatal("fixture requires private loopback mapping")
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, KeyUsage: x509.KeyUsageCertSign,
		BasicConstraintsValid: true, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		t.Fatal("fixture CA")
	}
	leaf := func(usage x509.ExtKeyUsage, names ...string) tls.Certificate {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(2 + int64(usage)), DNSNames: names,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
			NotBefore: ca.NotBefore, NotAfter: ca.NotAfter}
		raw, err := x509.CreateCertificate(rand.Reader, cert, ca, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: priv}
	}
	server, client := leaf(x509.ExtKeyUsageServerAuth, host), leaf(x509.ExtKeyUsageClientAuth)
	pin := func(cert tls.Certificate) string { return fmt.Sprintf("%x", sha256.Sum256(cert.Certificate[0])) }
	handler, err := service.NewHandler(c, []service.Principal{{Role: "worker", WorkerID: id, SHA256: pin(client)}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener.Close()
	srv.Listener, err = net.Listen("tcp4", "127.0.0.1:9443")
	if err != nil {
		t.Fatal(err)
	}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{server}, MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	sender, err := producer.NewSender(id, bundle, client, pin(server))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Close)
	return sender
}
