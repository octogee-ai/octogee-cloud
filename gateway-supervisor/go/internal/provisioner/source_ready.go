package provisioner

import (
	"math"
	"net/http"
	"regexp"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

// Check with the transfer exporter so a missing project account, binding, or
// applied fingerprint also fails readiness. Never expose the private manifest.
func (m *MigrationHTTPState) sourceActivationReady(w http.ResponseWriter, r *http.Request) {
	env, ok := m.verifyMigration(w, r, r.PathValue("gatewayId"), SourceActivationReadinessJobID, 0)
	if !ok {
		return
	}
	writeJSON(w, 200, map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "exportable": sourcetransferstage.CanExportActivationManifest(m.OpenClawDir, env.Slug, m.sourceActivationConfigPath())})
}

var heldNonce = regexp.MustCompile("^[a-f0-9]{64}$")

func (m *MigrationHTTPState) heldNativeSourceReconcile(w http.ResponseWriter, r *http.Request) {
	env, ok := m.verifyMigration(w, r, r.PathValue("gatewayId"), HeldNativeSourceReconcileJobID, 0)
	if !ok {
		return
	}
	binding, _ := env.Parsed["binding"].(map[string]any)
	operation, _ := binding["operationId"].(string)
	nonce, _ := env.Parsed["nonce"].(string)
	expiry, _ := env.Parsed["expiresAt"].(float64)
	now := float64(time.Now().UnixMilli())
	if binding["gatewayId"] != m.GatewayID || binding["slug"] != env.Slug || operation == "" || env.MigrationID != "mig-"+operation || !heldNonce.MatchString(nonce) || math.Trunc(expiry) != expiry || expiry < now || expiry > now+90000 {
		writeJSON(w, 400, map[string]string{"error": "invalid_held_source_binding"})
		return
	}
	// As on the regular TS runner, a signed request cannot establish an
	// exclusive home mount, worker claim and owner-store hold. No keeper
	// is enrolled by the live provisioner. Never touch a running source.
	writeJSON(w, 409, map[string]string{"error": "held_source_maintenance_unavailable"})
}
