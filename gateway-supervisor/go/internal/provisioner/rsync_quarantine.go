package provisioner

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var quarantineOpIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// HandleQuarantineOrphanedAgents non-destructively moves detached prelaunch agent
// directories out of agents/ into .migration-publications/<slug>/quarantined-orphaned-agents-<opID>/
// ONLY when .octogee-prelaunch-anchors is absent (the 2c0ba4b36 deletion case), no
// portable SQLite agent store exists on disk, the isolated Builder is untouched and
// unmounted with an empty broker roster, and OpenClaw holds no live owner agents.
func (m *MigrationHTTPState) HandleQuarantineOrphanedAgents(w http.ResponseWriter, r *http.Request, gatewayID string) {
	ctx := r.Context()
	env, ok := m.verifyMigration(w, r, gatewayID, nil, 64<<10)
	if !ok {
		return
	}
	slug, _ := env.Parsed["slug"].(string)
	ownerUID, _ := env.Parsed["ownerUid"].(string)
	targetPodUID, _ := env.Parsed["targetPodUid"].(string)
	opID, _ := env.Parsed["operationId"].(string)
	dryRun := false
	if raw, present := env.Parsed["dryRun"]; present {
		b, ok := raw.(bool)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dryRun must be a boolean"})
			return
		}
		dryRun = b
	}
	if !identity.IsValidUsername(slug) || strings.TrimSpace(ownerUID) == "" || strings.TrimSpace(targetPodUID) == "" || !quarantineOpIDRe.MatchString(opID) || env.MigrationID != "mig-quarantine-"+opID {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid quarantine request fields"})
		return
	}
	if m.LookupEnv == nil || gatewayID != m.GatewayID || targetPodUID != m.LookupEnv("POD_UID") || m.Lifecycle == nil || !m.Lifecycle.Isolated || !m.Lifecycle.IsConfiguredUser(slug) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "target identity mismatch for orphaned agent quarantine"})
		return
	}
	if !m.tryLockOperation(slug, true) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "another migration operation is active"})
		return
	}
	defer m.unlockOperation(slug, true)
	if err := m.lockConfig(ctx); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "config lock unavailable"})
		return
	}
	defer m.unlockConfig()

	if !m.untouchedTarget(ctx, slug) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "target is not untouched"})
		return
	}
	root := m.OpenClawDir
	for _, markerName := range []string{"publishing", "incoming.json"} {
		markerPath, err := publicationFile(root, slug, markerName)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "publication state is not canonical"})
			return
		}
		if _, err := os.Lstat(markerPath); !errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "active migration publication marker present"})
			return
		}
	}
	if m.Lifecycle.Broker == nil || m.Lifecycle.Broker.Base == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "broker client unavailable"})
		return
	}
	rows, err := m.Lifecycle.Broker.Base.AssignmentRoster(ctx)
	if err != nil || len(rows) != 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "broker assignment roster is not empty"})
		return
	}
	bid, err := m.Lifecycle.Broker.Base.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{})
	if err != nil || bid == nil || bid.State != "claimed" || bid.GatewayID != m.GatewayID || bid.OwnerUID != ownerUID || bid.BuilderSlug != slug {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "broker builder identity mismatch"})
		return
	}
	openclawClear := false
	if m.ProcessGate != nil {
		if state, err := m.ProcessGate.Read(); err == nil && state != nil && state.PodUID == targetPodUID && state.Phase == "held" && state.Mode == "held" {
			openclawClear = true
		}
	}
	if !openclawClear {
		if m.RPC == nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "openclaw live-agent state unavailable"})
			return
		}
		cfg, err := m.RPC.ConfigGet(ctx)
		if err != nil || cfg.ConfigRevisionHash == "" || cfg.ConfigRevisionHash != cfg.AppliedConfigHash || asMap(asMap(cfg.Config)["agents"]) == nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "openclaw config state unavailable"})
			return
		}
		for _, aid := range sysconfig.AgentIDsFromConfigMap(asMap(cfg.Config)) {
			if aid != sysconfig.SafeDefaultAgentID && sysconfig.AgentIDBelongsToConfigOwner(aid, slug) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "openclaw still has live owner agents"})
				return
			}
		}
	}

	// Critical 2c0ba4b36-only guard: refuse if .octogee-prelaunch-anchors exists as anything (dir, file, or symlink).
	anchorsPath := filepath.Join(root, ".octogee-prelaunch-anchors")
	if _, err := os.Lstat(anchorsPath); !errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "prelaunch anchors directory still exists", "reason": "held-anchors-present"})
		return
	}

	agentsDir := filepath.Join(root, "agents")
	candidates := make([]string, 0)
	entries, err := os.ReadDir(agentsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "agents directory unreadable", "reason": "agents-dir"})
		return
	}
	if err == nil {
		if err := runtimerestore.AssertUserStorePath(root, agentsDir); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "agents directory is not canonical", "reason": "agents-dir"})
			return
		}
		for _, entry := range entries {
			aid := entry.Name()
			if !sysconfig.AgentIDBelongsToConfigOwner(aid, slug) {
				continue
			}
			needsHeldAnchor, reason, err := sourcetransferstage.InspectOrphanedDetachedAgent(ctx, root, slug, aid)
			if err != nil {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "orphaned agent quarantine refused", "reason": reason})
				return
			}
			if needsHeldAnchor {
				candidates = append(candidates, aid)
			}
		}
		slices.Sort(candidates)
	}

	if dryRun {
		writeJSON(w, http.StatusOK, map[string]any{"dryRun": true, "wouldQuarantine": candidates})
		return
	}
	if len(candidates) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"quarantined": []string{}})
		return
	}
	pubSlugDir := filepath.Join(root, publicationRoot, slug)
	if err := os.MkdirAll(pubSlugDir, 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to prepare quarantine parent directory"})
		return
	}
	if err := runtimerestore.AssertUserStorePath(root, pubSlugDir); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "publication directory is not canonical"})
		return
	}
	relDest := filepath.Join(publicationRoot, slug, "quarantined-orphaned-agents-"+opID)
	destDir, err := publicationFile(root, slug, "quarantined-orphaned-agents-"+opID)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "quarantine destination is not canonical"})
		return
	}
	if err := os.Mkdir(destDir, 0o700); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "quarantine directory already exists or could not be created"})
		return
	}
	moved := make([]string, 0, len(candidates))
	for _, aid := range candidates {
		src := filepath.Join(agentsDir, aid)
		dst := filepath.Join(destDir, aid)
		if err := os.Rename(src, dst); err != nil {
			for i := len(moved) - 1; i >= 0; i-- {
				_ = os.Rename(filepath.Join(destDir, moved[i]), filepath.Join(agentsDir, moved[i]))
			}
			_ = os.Remove(destDir)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to quarantine orphaned agent directory"})
			return
		}
		moved = append(moved, aid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"quarantined": moved, "quarantineDir": relDest})
}
