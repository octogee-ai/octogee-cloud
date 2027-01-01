//go:build darwin || linux

package openshellproducer

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

// Exercise the production wire format and SQL projection. This fixture has
// its own database so the service package can run concurrently.
func TestRestartedMeterToController(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_METER_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_METER_TEST_POSTGRES_DSN to a separate disposable database")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, "CREATE SCHEMA openshell_test"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.Exec(ctx, "DROP SCHEMA openshell_test CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	svc, err := service.New(ctx, db, map[string]worker.Config{"node": {
		Realm: "test-alpha", Binary: "/bin/false", Gateway: "openshell", Endpoint: "https://worker.invalid:17670",
		ClientTLSDir: t.TempDir(), AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls",
		SentinelName: "inventory-marker", SentinelID: "marker",
	}})
	if err != nil {
		t.Fatal(err)
	}
	ca, server, client, pin := testCredentials(t)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid fixture root")
	}
	handler, err := service.NewHandler(svc, []service.Principal{{Role: "worker", WorkerID: "node", SHA256: fmt.Sprintf("%x", sha256.Sum256(client.Leaf.Raw))}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{server}, MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	srv.StartTLS()
	defer srv.Close()
	sender, err := NewSender("node", ca, client, pin)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	testDial(sender, srv.Listener.Addr().String())

	// Historical confirmed fixture. Two overlapping sessions run for 2 s
	// apiece and overlap for 750 ms. Replays must leave every total unchanged.
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	p := pool.Placement{PlacementID: "lease", Epoch: 3, TenantID: "owner", BuilderID: "builder", WorkerID: "node", Phase: "fenced", WorkspaceID: "workspace",
		ReservedAt: at.Add(-time.Second), ConfirmedAt: at, ExpiresAt: at.Add(time.Minute), FencedAt: at.Add(5 * time.Second)}
	if _, err := db.Exec(ctx, "INSERT INTO openshell_test.placements(id,body) VALUES($1,$2)", p.PlacementID, p); err != nil {
		t.Fatal(err)
	}
	var batch []usage.Event
	for i, ms := range []int64{0, 1250, 2000, 3250} {
		e := observation(int64(i + 1))
		e.UnixMS, e.MonotonicMS = at.UnixMilli()+ms, ms
		e.Kind, e.WorkloadID, e.SessionID = usage.SessionStart, "work", []string{"first", "second"}[i%2]
		e.AttemptID = e.SessionID
		if i >= 2 {
			e.Kind = usage.SessionStop
		}
		batch = append(batch, e)
	}
	q := usage.Query{Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, FromMS: at.UnixMilli(), ToMS: at.UnixMilli() + 5000}
	var first usage.Report
	for delivery := range 2 {
		dir := privateDir(t)
		j, err := Open(dir, "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		if err = j.Append(batch); err != nil {
			t.Fatal(err)
		}
		if err = j.Close(); err != nil {
			t.Fatal(err)
		}
		j, err = Open(dir, "node", "boot")
		if err != nil {
			t.Fatal(err)
		}
		n, err := j.Flush(ctx, sender)
		if closeErr := j.Close(); err != nil || n != 4 || closeErr != nil {
			t.Fatal(n, err, closeErr)
		}
		r, err := svc.Report(ctx, q)
		if err != nil || r.SessionMS != 4000 || r.BuilderMS != 3250 || len(r.Sessions) != 2 || r.Pending != 0 || r.RunningMS != 0 || r.AllocatedMS != 0 {
			t.Fatal(r, err)
		}
		if delivery == 0 {
			first = r
		} else if !reflect.DeepEqual(first, r) {
			t.Fatal("replay changed report", first, r)
		}
	}
	q.BuilderID = "other"
	if r, err := svc.Report(ctx, q); err != nil || r.BuilderMS != 0 || len(r.Sessions) != 0 {
		t.Fatal(r, err)
	}
}
