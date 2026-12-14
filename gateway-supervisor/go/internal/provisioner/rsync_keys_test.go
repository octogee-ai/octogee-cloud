package provisioner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

// The updated project list becomes visible before channel verification and
// the final mount publication finish. A return can legitimately start here.
func TestBuilderKeysAfterResume(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "return-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(root, "fixture")
	if err := os.WriteFile(fixture, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	var epoch atomic.Int64
	var reads atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/uid-for-slug":
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","archivedProjectIds":["harbor"]}}`)
		case "/internal/fleet/assignment-roster":
			reads.Add(1)
			fmt.Fprintf(w, `{"assignments":[{"uid":"u1","epoch":%d,"state":"serving"}]}`, epoch.Load())
		default:
			t.Error("unexpected broker read")
			w.WriteHeader(404)
		}
	}))
	defer broker.Close()
	env := map[string]string{"POD_UID": "pod-src", "OCTOGEE_API_URL": broker.URL, "FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture}
	lookup := func(k string) string { return env[k] }
	pub, key := testEd25519Pair(t)
	m := &MigrationHTTPState{GatewayID: "src", PublicKey: pub, OpenClawDir: root, Runtime: NewRuntimeTracker(), LookupEnv: lookup}
	m.Lifecycle = NewLifecycleService("src", "isolated", root, true, "alice", NewProvisionerBroker("src", "src", lookup, broker.Client()), nil, m.Runtime, lookup, nil)
	alive := transferSupervisor(t, m, true)
	_, cert, err := migrationCertificate()
	if err != nil {
		t.Fatal(err)
	}
	const op = "push-rsync-state"
	for _, tc := range []struct {
		kind, mode string
		want       int
	}{
		{"idle", "keys", 200}, {"finishing", "keys", 200}, {"timeout", "keys", 409}, {"reassigned", "keys", 409}, {"replaced", "keys", 409}, {"cancel", "keys", 409}, {"pre", "pre", 409},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			writeClaim := func(at int64) {
				_, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "src", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: at, OverlayAppliedAt: &at})
				if err != nil {
					t.Fatal(err)
				}
			}
			writeClaim(1700000000000)
			epoch.Store(1)
			reads.Store(0)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			waited := false
			if tc.kind != "idle" {
				m.Runtime.BeginProvisioning()
				defer m.Runtime.FinishProvisioning()
			}
			m.Log = func(msg string) {
				if msg != "[native-sync] waiting for source provisioning" {
					return
				}
				if waited {
					t.Fatal("wait repeated")
				}
				waited = true
				switch tc.kind {
				case "replaced":
					if err := os.Remove(identity.UserClaimPath(root)); err != nil {
						t.Fatal(err)
					}
					writeClaim(1700000000001)
				case "reassigned":
					epoch.Store(2)
				case "timeout":
					// Request cancellation must interrupt the bounded poll.
					time.AfterFunc(10*time.Millisecond, cancel)
					return
				case "cancel":
					cancel()
					return
				}
				m.Runtime.FinishProvisioning()
			}
			body := map[string]any{"migrationId": "mig-test", "slug": "alice", "mode": tc.mode, "rpcPhase": op, "transferUser": "migration", "transferKey": "fixture", "targetHost": "127.0.0.1", "targetPort": 12345, "targetCertificatePem": cert}
			raw, path, sig := signedTransferRequest(t, key, m.GatewayID, op, body)
			req := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(raw))
			req.Header.Set(SignatureHeader, sig)
			w := httptest.NewRecorder()
			m.HandlePushRsyncState(w, req, m.GatewayID)
			if w.Code != tc.want || !alive.Load() || waited != (tc.kind != "idle" && tc.mode == "keys") || tc.want == 200 && reads.Load() < 2 || tc.kind == "finishing" && reads.Load() != 3 {
				t.Fatalf("status=%d reads=%d waited=%v", w.Code, reads.Load(), waited)
			}
		})
	}
}
