package fleetbroker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type recoveryObject = map[string]any
type recoveryStore interface {
	FleetBrokerStore
	recoveryRelease(context.Context, string, int) (*platformstate.GatewayRelease, error)
	recoverySchedule(context.Context, string, string) (recoveryObject, error)
}

func (p *PlatformStateFleetStore) recoveryRelease(ctx context.Context, gateway string, n int) (*platformstate.GatewayRelease, error) {
	return p.Store.Gateways.GetRelease(ctx, gateway, n)
}
func (p *PlatformStateFleetStore) recoverySchedule(ctx context.Context, uid, id string) (recoveryObject, error) {
	return p.Store.Users.RecoverySchedule(ctx, uid, id)
}

var recoveryHash = regexp.MustCompile("^[0-9a-f]{64}$")
var recoveryMigration = regexp.MustCompile("^mig-[A-Za-z0-9_-]{1,180}$")
var digestPinned = regexp.MustCompile("@sha256:[0-9a-f]{64}$")
var errPreflight = errors.New("preflight unavailable")

func artifactDigest(payload recoveryObject) string {
	artifact := recoveryObject{}
	for _, key := range []string{"imageRepository", "imageTag", "openclawSourceSha", "gatewayEdgeImage", "profileImages"} {
		if val, ok := payload[key]; ok {
			artifact[key] = val
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(artifact) != nil {
		return ""
	}
	digest := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	return hex.EncodeToString(digest[:])
}

func pinMatches(ctx context.Context, tx recoveryStore, gateway string, pin recoveryObject, requireDigest bool) (bool, error) {
	n, ok := integer(pin["release"])
	if !ok || n < 1 || !gitCommitHexRe.MatchString(stringField(pin, "openclawSourceSha")) || !recoveryHash.MatchString(stringField(pin, "payloadHash")) {
		return false, nil
	}
	r, err := tx.recoveryRelease(ctx, gateway, int(n))
	if err != nil || r == nil || r.GatewayID != gateway || r.Release != int(n) {
		return false, err
	}
	image := stringField(r.Payload, "imageTag")
	return image != "" && stringField(r.Payload, "imageRepository") != "" && (!requireDigest || digestPinned.MatchString(image)) && r.Payload["openclawSourceSha"] == pin["openclawSourceSha"] && artifactDigest(r.Payload) == pin["payloadHash"], nil
}

type preflightScope struct {
	bound                                      middleware.BoundTenant
	kind, uid, slug, source, commit, migration string
	epoch, started, now                        int64
	pin                                        recoveryObject
}

func (s preflightScope) valid(request recoveryObject) bool {
	b := s.bound
	if b.PodUID == "" || b.PodName == "" || !isSafeDocID(s.uid) || !isValidSlug(s.slug) || !validGatewayRe.MatchString(s.source) || s.source == b.GatewayID || !gitCommitHexRe.MatchString(s.commit) {
		return false
	}
	n, ok := integer(s.pin["release"])
	if !ok || n < 1 || !gitCommitHexRe.MatchString(stringField(s.pin, "openclawSourceSha")) || !recoveryHash.MatchString(stringField(s.pin, "payloadHash")) {
		return false
	}
	if s.kind == "isolatedConfigPreflight" {
		return b.OwnerUID == s.uid && numericID.MatchString(b.PodUID) && request["targetInstanceId"] == b.PodUID && b.PodName == "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID && s.epoch > 0
	}
	return b.OwnerUID == "" && recoveryMigration.MatchString(s.migration) && s.started > 0
}

func preferenceFields(agent recoveryObject, defaults bool) recoveryObject {
	values := recoveryObject{}
	fields := []string{"bootstrapMaxChars", "bootstrapTotalMaxChars", "thinkingDefault", "timeoutSeconds"}
	if !defaults {
		fields = append(fields, "name", "persona", "verboseDefault")
		identity := asObject(agent["identity"])
		safe := recoveryObject{}
		for _, key := range []string{"name", "emoji"} {
			if val, ok := identity[key].(string); ok {
				safe[key] = val
			}
		}
		if len(safe) > 0 {
			values["identity"] = safe
		}
	}
	for _, k := range fields {
		switch agent[k].(type) {
		case string, float64, json.Number, int64, int:
			values[k] = agent[k]
		}
	}
	return values
}
func portablePreferences(config recoveryObject, ids []string, defaults bool) recoveryObject {
	agents := asObject(config["agents"])
	stored := asObject(agents["entries"])
	list, _ := agents["list"].([]any)
	entries := recoveryObject{}
	for _, id := range ids {
		row := asObject(stored[id])
		if row == nil {
			for _, v := range list {
				if a := asObject(v); a["id"] == id {
					row = a
					break
				}
			}
		}
		if fields := preferenceFields(row, false); len(fields) > 0 {
			entries[id] = fields
		}
	}
	out := recoveryObject{"entries": entries}
	if defaults {
		out["defaults"] = preferenceFields(asObject(agents["defaults"]), true)
	}
	return recoveryObject{"agents": out}
}

func (s preflightScope) preferences(ctx context.Context, git *hosts.GiteaGitHost, ids []string) (recoveryObject, error) {
	if git == nil {
		return nil, errPreflight
	}
	repo := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(s.slug), Repo: hosts.SystemConfigRepoName()}
	read := func(path string) recoveryObject {
		req, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		raw, status, err := git.ProjectRequest(req, repo, "", "GET", path, nil)
		if err != nil || status != 200 {
			return nil
		}
		return asObject(raw)
	}
	sameHead := func() bool { return asObject(read("/branches/main")["commit"])["id"] == s.commit }
	if !sameHead() {
		return nil, errPreflight
	}
	row := read("/contents/openclaw.json?ref=" + s.commit)
	content, ok := row["content"].(string)
	if !ok || len(content) > 2<<20 || row["encoding"] != "base64" || row["type"] != "file" || !sameHead() {
		return nil, errPreflight
	}
	data, err := base64.StdEncoding.DecodeString(content)
	var config recoveryObject
	if err != nil || json.Unmarshal(data, &config) != nil || config == nil {
		return nil, errPreflight
	}
	return portablePreferences(config, ids, s.kind == "isolatedConfigPreflight"), nil
}
func (s preflightScope) authorize(ctx context.Context, db FleetBrokerStore) ([]string, error) {
	var ids []string
	err := db.Transaction(ctx, "fleet-broker.preflight", func(store FleetBrokerStore) error {
		ids = nil
		tx, ok := store.(recoveryStore)
		if !ok {
			return errPreflight
		}
		granted, err := s.authorized(ctx, tx)
		if err != nil || !granted {
			return err
		}
		projects, err := tx.ListWorkspaceProjects(ctx, s.slug)
		if err != nil {
			return err
		}
		creds, err := tx.ProjectAgents(ctx, s.uid)
		if err != nil {
			return err
		}
		agents, _ := snapshotAgents(projects, creds, s.uid)
		ids = []string{"octogee-" + s.slug + "-coach"}
		for _, a := range agents {
			pid := stringField(a, "projectId")
			if a["enabled"] == true && a["status"] != "error" && stringField(a, "token") != "" && validProjectRe.MatchString(pid) {
				ids = append(ids, "octogee-"+s.slug+"-proj-"+pid+"-coach")
			}
		}
		return nil
	})
	return ids, err
}
func handleConfigPreflight(w http.ResponseWriter, r *http.Request, d FleetDeps, b middleware.BoundTenant, body recoveryObject) bool {
	for _, kind := range []string{"plannedSharedConfigPreflight", "isolatedConfigPreflight", "disklessConfigPreflight"} {
		raw, set := body[kind]
		if !set {
			continue
		}
		req := asObject(raw)
		epoch, _ := integer(req["sourceAssignmentEpoch"])
		started, _ := integer(req["claimStartedAt"])
		now := time.Now
		if d.Now != nil {
			now = d.Now
		}
		s := preflightScope{bound: b, kind: kind, uid: stringField(req, "uid"), slug: stringField(req, "slug"), source: stringField(req, "fromGatewayId"), commit: stringField(req, "expectedSystemConfigCommit"), migration: stringField(req, "migrationId"), epoch: epoch, started: started, pin: asObject(req["targetRelease"]), now: now().UnixMilli()}
		if !s.valid(req) {
			server.WriteError(w, 403, "forbidden")
			return true
		}
		ctx := r.Context()
		failure := func() {
			code := map[string]string{"plannedSharedConfigPreflight": "planned_shared", "isolatedConfigPreflight": "isolated", "disklessConfigPreflight": "diskless"}[kind]
			server.WriteError(w, 409, code+"_config_preflight_unavailable")
		}
		ids, err := s.authorize(ctx, d.Store)
		if err != nil {
			failure()
			return true
		}
		if len(ids) == 0 {
			server.WriteError(w, 403, "forbidden")
			return true
		}
		desired, err := s.preferences(ctx, d.GitHost, ids)
		if err != nil {
			failure()
			return true
		}
		s.now = now().UnixMilli()
		final, err := s.authorize(ctx, d.Store)
		if err != nil {
			failure()
			return true
		}
		if !slices.Equal(ids, final) {
			server.WriteError(w, 403, "forbidden")
			return true
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, 200, recoveryObject{"desired": desired, "agentIds": ids, "configRevision": s.commit})
		return true
	}
	return false
}
