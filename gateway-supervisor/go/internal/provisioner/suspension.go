package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// Fleet verifies the completed round trip and deletion claim. The supervisor
// can only attest to the original retirement and the subsequent local eviction.
// Never replay the old unmount, remove a file, or release a transfer here.
func (m *MigrationHTTPState) confirmSharedSuspension(w http.ResponseWriter, r *http.Request, env *SignedMigrationEnvelope) {
	proof := asMap(env.Parsed["suspension"])
	uid, _ := proof["uid"].(string)
	pod, _ := proof["podUid"].(string)
	deletion, _ := proof["deletionId"].(string)
	outbound, _ := proof["retiredMigrationId"].(string)
	inbound, _ := proof["returnedMigrationId"].(string)
	l := m.Lifecycle
	if len(env.Parsed) != 3 || len(proof) != 5 || uid == "" || pod == "" || !rsyncCredentialRe.MatchString(deletion) ||
		!rsyncCredentialRe.MatchString(env.MigrationID) || env.MigrationID == deletion ||
		!strings.HasPrefix(outbound, "mig-") || len(outbound) <= 4 || !strings.HasPrefix(inbound, "mig-") || len(inbound) <= 4 ||
		!rsyncCredentialRe.MatchString(inbound) || outbound == inbound || env.MigrationID == outbound || env.MigrationID == inbound ||
		l == nil || l.Isolated || l.BuilderSlug != "" || l.GatewayClass != "shared" || !strings.HasPrefix(m.GatewayID, "shared-") ||
		l.GatewayID != m.GatewayID || m.LookupEnv == nil || pod != m.LookupEnv("POD_UID") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid Shared suspension confirmation"})
		return
	}
	slug := env.Slug
	if l.Broker == nil || l.Broker.Base == nil || l.RPC == nil || l.Runtime == nil || l.Runtime != m.Runtime ||
		l.OpenClawDir != m.OpenClawDir || l.LookupEnv == nil || m.finalCandidate == nil || !l.beginEviction(slug) {
		busyImport(w)
		return
	}
	defer l.endEviction(slug)
	l.mu.Lock()
	if l.inFlightUIDs == nil || l.inFlightUIDs[uid] {
		l.mu.Unlock()
		busyImport(w)
		return
	}
	l.inFlightUIDs[uid] = true
	l.mu.Unlock()
	defer func() { l.mu.Lock(); delete(l.inFlightUIDs, uid); l.mu.Unlock() }()
	_, exporting, err := m.getVerifiedExport(slug)
	if err != nil || exporting || !l.evictionComplete(r.Context(), slug, uid, pod, outbound) {
		busyImport(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"migrationId": env.MigrationID, "slug": slug, "unmounted": false, "suspension": proof})
}

func (l *LifecycleService) evictionComplete(ctx context.Context, slug, uid, pod, outbound string) bool {
	// Hold both the transfer and slug locks while checking. A signed fleet
	// roster omits unhealthy mounts and cannot prove these paths are gone.
	file, err := publicationFile(l.OpenClawDir, slug, "retired.json")
	var retired retirement
	if err != nil || readReceipt(file, &retired) != nil || !retired.Valid() || retired.Epoch == nil ||
		retired.GatewayID != l.GatewayID || retired.PodUID != pod || retired.UID != uid || retired.MigrationID != outbound {
		return false
	}
	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil || len(entries) == 0 || len(entries) > 2 || entries[0].Name() != "retired.json" {
		return false
	}
	if len(entries) == 2 && (entries[1].Name() != "schedule-fence.json" || !l.retiredScheduleFence(slug, outbound)) {
		return false
	}
	// Detached agent stores and customer keys must survive suspension. The
	// separate erasure request owns their eventual removal.
	paths := []string{filepath.Join(l.CustomersDir, slug), filepath.Join(l.OpenClawDir, ".octogee-migration-activation", slug, "activation.json")}
	for _, parent := range departedUserGitStateRoots {
		paths = append(paths, filepath.Join(l.OpenClawDir, parent, slug))
	}
	for _, path := range paths {
		if runtimerestore.AssertUserStorePath(l.OpenClawDir, path) != nil {
			return false
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	raw, err := os.ReadFile(l.OpenClawConfig)
	var disk map[string]any
	if err != nil || json.Unmarshal(raw, &disk) != nil || !absentFromSharedConfig(disk, slug) {
		return false
	}
	applied, err := l.RPC.ConfigGet(ctx)
	if err != nil || applied.ConfigRevisionHash == "" || applied.AppliedConfigHash != applied.ConfigRevisionHash || !absentFromSharedConfig(asMap(applied.Config), slug) {
		return false
	}
	rows, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil {
		return false
	}
	for _, row := range rows {
		if row.UID == uid {
			return false
		}
	}
	bound, err := l.Broker.Base.UIDForSlug(ctx, slug)
	return err == nil && bound == "" && l.LookupEnv("POD_UID") == pod && !slices.Contains(l.Runtime.MountedUsers(), slug)
}

// Committed moves remove source jobs but retain their snapshot for replay.
// Fleet has verified both scheduler handoffs. Only attest to the retired
// move's receipt here, without adopting a claim or resuming any job.
func (l *LifecycleService) retiredScheduleFence(slug, outbound string) bool {
	path, err := publicationFile(l.OpenClawDir, slug, "schedule-fence.json")
	var raw json.RawMessage
	if err != nil || readBoundedReceipt(path, &raw, SchedulerMaxJSONBodyBytes) != nil {
		return false
	}
	var f scheduleFence
	if json.Unmarshal(raw, &f) != nil || f.Gateway != l.GatewayID || f.Migration != outbound || f.Enabled == nil {
		return false
	}
	// This private file is written by scheduleFence.save. Require its exact
	// encoding to exclude missing, duplicate or unrecognized fields.
	canonical, err := json.Marshal(f)
	if err != nil || !bytes.Equal(canonical, raw) {
		return false
	}
	tail, ok := strings.CutPrefix(f.Claim, outbound+":scheduler:")
	attempt, started, found := strings.Cut(tail, ":claim:")
	if !ok || !found {
		return false
	}
	for _, field := range []string{attempt, started} {
		n, err := strconv.ParseUint(field, 10, 53)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != field {
			return false
		}
	}
	if f.Releasing != nil {
		// Only close writes a terminal release with all pause intent cleared.
		return len(f.Releasing) == 0 && len(f.Enabled) == 0 && f.Paused == nil
	}
	for id, agent := range f.Enabled {
		if strings.TrimSpace(id) == "" || !sysconfig.AgentIDBelongsToSlug(agent, slug) {
			return false
		}
	}
	for id, stamp := range f.Paused {
		if f.Enabled[id] == "" || stamp <= 0 || stamp >= 1<<53 || stamp != float64(int64(stamp)) {
			return false
		}
	}
	return f.Paused != nil
}

func absentFromSharedConfig(cfg map[string]any, slug string) bool {
	agents := asMap(cfg["agents"])
	_, list := agents["list"].([]any)
	if list == (asMap(agents["entries"]) != nil) || (sharedUnmount{Slug: slug}).checkRoster(cfg, true) != nil {
		return false
	}
	section := cfg
	for _, key := range []string{"channels", "mattermost", "accounts"} {
		if section[key] == nil {
			break
		}
		section = asMap(section[key])
		if section == nil {
			return false
		}
	}
	for id := range mattermostAccounts(cfg) {
		if ownedAccount(id, slug) {
			return false
		}
	}
	bindings, ok := cfg["bindings"].([]any)
	return (cfg["bindings"] == nil || ok) && len(bindings) == len(MergeUserBindings(bindings, []string{slug}, nil))
}
