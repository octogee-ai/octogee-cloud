package provisioner

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFreshResumeRequiresBoundPhaseAndEpoch(t *testing.T) {
	pub, key := testEd25519Pair(t)
	m := &MigrationHTTPState{PublicKey: pub, GatewayID: "gw-test", LookupEnv: func(string) string { return "pod" }}
	path := "/resume-fresh-target/gw-test"
	for _, c := range []struct {
		phase, epoch, scope string
		want                int
	}{
		{"activate", "2", "", 401}, {"activate", "0", "resume-fresh-target/", 400}, {"ensure-process", "1.2", "resume-fresh-target/", 400},
		{"unknown", "1", "resume-fresh-target/", 400}, {"check-support", "0", "resume-fresh-target/", 409}, {"activate", "1", "resume-fresh-target/", 500},
	} {
		raw := "{\"slug\":\"alice\",\"migrationId\":\"mig-1\",\"assignmentEpoch\":" + c.epoch + ",\"phase\":\"" + c.phase + "\"}"
		req := httptest.NewRequest("POST", path, strings.NewReader(raw))
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(c.scope+"mig-1", m.GatewayID), RawBody: raw}, time.Now().UnixMilli()))
		rec := httptest.NewRecorder()
		m.HandleResumeFresh(rec, req, m.GatewayID)
		if rec.Code != c.want {
			t.Errorf("%+v got %d", c, rec.Code)
		}
	}
}

func TestFreshCommandUsesSupervisorAndRejectsStaleReservation(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "gate-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	sock, e := net.Listen("unix", surgeopenclaw.SocketPath(dir))
	if e != nil {
		t.Fatal(e)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var action surgeopenclaw.SupervisorRequest
		if json.NewDecoder(r.Body).Decode(&action) != nil || action.Action != "status" {
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(surgeopenclaw.GateState{Version: 1, Role: "target", Mode: "held", Phase: "held", PodUID: "pod", TargetPodUID: "pod", MigrationID: "mig", Slug: "alice"})
	})}
	go server.Serve(sock)
	defer server.Close()
	m := &MigrationHTTPState{OpenClawDir: dir, ProcessGate: surgeopenclaw.NewGate(dir, nil), LookupEnv: func(string) string { return "pod" }}
	req := surgeopenclaw.MigrationRequest{MigrationID: "mig", Slug: "alice", TargetPodUID: "pod"}
	if _, e = m.freshCommand(context.Background(), req, "status"); e != nil {
		t.Fatal(e)
	}
	req.MigrationID = "other"
	if _, e = m.freshCommand(context.Background(), req, "status"); e == nil {
		t.Fatal("accepted stale migration")
	}
}

func TestFreshRestoreHeldEffects(t *testing.T) {
	account := map[string]any{"enabled": false}
	agents := map[string]any{sysconfig.SafeDefaultAgentID: map[string]any{}, "octogee-alice-coach": map[string]any{}}
	cfg := map[string]any{"cron": map[string]any{"enabled": false}, "agents": map[string]any{"ownership": "explicit", "entries": agents}, "channels": map[string]any{"mattermost": map[string]any{"enabled": false, "accounts": map[string]any{"alice": account}}}}
	if !heldConfigFor(cfg, "alice") || heldConfig(cfg) || heldConfigFor(cfg, "bob") {
		t.Fatal("incorrect held restore scope")
	}
	account["enabled"] = true
	if heldConfigFor(cfg, "alice") {
		t.Fatal("active channels before publish")
	}
}
