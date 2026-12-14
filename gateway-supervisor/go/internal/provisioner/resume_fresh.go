package provisioner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

var errFresh = errors.New("fresh Builder authority unavailable")

func (m *MigrationHTTPState) freshClaim(slug string) (*identity.UserClaimRecord, error) {
	if m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(slug) || m.ProcessGate == nil || m.LookupEnv == nil {
		return nil, errFresh
	}
	c, e := identity.ReadUserClaim(m.OpenClawDir, m.GatewayID)
	if e != nil || c == nil || c.BuilderSlug != slug || c.OwnerUID == "" {
		return nil, errFresh
	}
	return c, nil
}

func (m *MigrationHTTPState) heldFresh(slug string) bool {
	if m.LookupEnv == nil || m.LookupEnv("OCTOGEE_DURABLE_REBUILD_HELD") != "true" {
		return false
	}
	if _, e := m.freshClaim(slug); e != nil {
		return false
	}
	ok, e := sysconfiglease.IsSystemConfigRuntimeProjection(m.OpenClawDir, slug)
	return ok && e == nil
}

func (m *MigrationHTTPState) completeFreshBuilderProjection(uid, slug, revision string) error {
	c, e := m.freshClaim(slug)
	if e != nil || c.OwnerUID != uid || revision == "" || !m.heldFresh(slug) {
		return errFresh
	}
	if _, e = sysconfig.ReadDurableConfigProjectionOmissions(m.OpenClawDir, slug, revision); e != nil {
		return e
	}
	_, e = identity.MarkUserClaimOverlayApplied(m.OpenClawDir, m.GatewayID, time.Now().UnixMilli())
	return e
}

func (m *MigrationHTTPState) freshProjection(req surgeopenclaw.MigrationRequest, epoch int64) bool {
	c, e := m.freshClaim(req.Slug)
	if e != nil {
		return false
	}
	if ok, e := sysconfig.HasDurableConfigProjection(m.OpenClawDir, req.Slug); e != nil || !ok {
		return false
	}
	root := runtimerestore.OpenClawStateRoot(m.LookupEnv)
	marker := filepath.Join(root, ".fresh-runtime-restore", fmt.Sprintf("%x", sha256.Sum256([]byte(req.MigrationID))))
	if runtimerestore.AssertUserStorePath(root, marker) != nil {
		return false
	}
	data, e := os.ReadFile(marker)
	if e != nil {
		return false
	}
	var proof struct {
		UID, AttemptID  string
		AssignmentEpoch *int64
		Agents          []string
	}
	if json.Unmarshal(data, &proof) != nil || proof.UID != c.OwnerUID || proof.AttemptID == "" || proof.AssignmentEpoch == nil || *proof.AssignmentEpoch < 0 || epoch > 0 && *proof.AssignmentEpoch != epoch || len(proof.Agents) == 0 {
		return false
	}
	for _, id := range proof.Agents {
		if !sysconfig.AgentIDBelongsToSlug(id, req.Slug) {
			return false
		}
	}
	return true
}

func (m *MigrationHTTPState) servingFresh(ctx context.Context, req surgeopenclaw.MigrationRequest, epoch int64) error {
	c, e := m.freshClaim(req.Slug)
	if e != nil || epoch <= 0 || !m.freshProjection(req, epoch) {
		return errFresh
	}
	b := m.Lifecycle.Broker
	if b == nil || b.Base == nil {
		return errFresh
	}
	uid, e := b.Base.UIDForSlug(ctx, req.Slug)
	if e != nil || uid != c.OwnerUID {
		return errFresh
	}
	u, e := b.UserSnapshot(ctx, uid)
	if e != nil || u == nil || u.UID != uid || u.Slug != req.Slug || u.GatewayID != m.GatewayID || u.Status != "complete" || u.RuntimeMutationFenced == nil || *u.RuntimeMutationFenced || u.RestoreAuthority != nil || u.RuntimeReset != nil {
		return errFresh
	}
	rows, e := b.Base.AssignmentRoster(ctx)
	if e != nil {
		return e
	}
	found := false
	for _, r := range rows {
		if r.UID != uid {
			continue
		}
		if found || r.Epoch != epoch || r.State != "serving" || r.RestorePending {
			return errFresh
		}
		found = true
	}
	if !found {
		return errFresh
	}
	return nil
}

func (m *MigrationHTTPState) freshCommand(ctx context.Context, req surgeopenclaw.MigrationRequest, action string) (surgeopenclaw.GateState, error) {
	if m.LookupEnv == nil || req.TargetPodUID == "" || req.TargetPodUID != m.LookupEnv("POD_UID") {
		return surgeopenclaw.GateState{}, errFresh
	}
	state, err := m.processCommand(ctx, req, action)
	if err != nil {
		return state, err
	}
	if !matchesFresh(state, req) {
		return surgeopenclaw.GateState{}, errFresh
	}
	return state, nil
}

// An isolated source receives its own allocation ID separately from the
// target pod. The supervisor owns the child and its gate as one transition.
func (m *MigrationHTTPState) processCommand(ctx context.Context, req surgeopenclaw.MigrationRequest, action string) (surgeopenclaw.GateState, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var empty surgeopenclaw.GateState
	if m.ProcessGate == nil || m.LookupEnv == nil || req.TargetPodUID == "" || m.LookupEnv("POD_UID") == "" {
		return empty, errFresh
	}
	body, _ := json.Marshal(surgeopenclaw.SupervisorRequest{Action: action, MigrationID: req.MigrationID, Slug: req.Slug, TargetPodUID: req.TargetPodUID})
	socket := surgeopenclaw.SocketPath(m.OpenClawDir)
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	request, e := http.NewRequestWithContext(ctx, "POST", "http://localhost/", bytes.NewReader(body))
	if e != nil {
		return empty, e
	}
	request.Header.Set("Content-Type", "application/json")
	res, e := transport.RoundTrip(request)
	if e != nil {
		return empty, e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return empty, errFresh
	}
	data, e := io.ReadAll(io.LimitReader(res.Body, 16384))
	if e != nil {
		return empty, e
	}
	state, e := surgeopenclaw.ParseGateState(data)
	if e != nil || state.PodUID != m.LookupEnv("POD_UID") {
		return empty, errFresh
	}
	return state, nil
}

func matchesFresh(s surgeopenclaw.GateState, r surgeopenclaw.MigrationRequest) bool {
	if r.MigrationID == "" || r.TargetPodUID == "" || r.Slug == "" || s.PodUID != r.TargetPodUID {
		return false
	}
	if s.Role == "target" {
		return s.MigrationID == r.MigrationID && s.Slug == r.Slug && s.TargetPodUID == r.TargetPodUID
	}
	t := s.TerminalTarget
	return s.Role == "normal" && t != nil && t.MigrationID == r.MigrationID && t.Slug == r.Slug && t.TargetPodUID == r.TargetPodUID && t.CompletionStarted != nil && *t.CompletionStarted
}

func (m *MigrationHTTPState) quietFresh(slug string) error {
	path := m.LookupEnv("OPENCLAW_CONFIG_PATH")
	if path == "" {
		path = filepath.Join(m.OpenClawDir, "openclaw.json")
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	var cfg map[string]any
	if json.Unmarshal(data, &cfg) != nil || !heldConfigFor(cfg, slug) {
		return errFresh
	}
	return nil
}

func (m *MigrationHTTPState) permitFreshRestoreTarget(ctx context.Context, id, slug, pod, revision string) error {
	if !m.heldFresh(slug) {
		return errFresh
	}
	req := surgeopenclaw.MigrationRequest{MigrationID: id, Slug: slug, TargetPodUID: pod}
	state, e := m.freshCommand(ctx, req, "status")
	if e != nil {
		return e
	}
	if state.Role == "normal" && state.Mode != "permitted" {
		return errFresh
	}
	if state.Mode == "held" {
		owner := ""
		if revision != "" {
			if _, e = sysconfig.ReadDurableConfigProjectionOmissions(m.OpenClawDir, slug, revision); e != nil {
				return e
			}
			owner = slug
		}
		if e = m.quietFresh(owner); e != nil {
			return e
		}
		if _, e = m.freshCommand(ctx, req, "claim"); e != nil {
			return e
		}
		if state, e = m.freshCommand(ctx, req, "permit"); e != nil {
			return e
		}
	}
	if state.Mode != "permitted" || m.RPC == nil {
		return errFresh
	}
	if _, e = m.readyFresh(ctx, req); e != nil {
		return e
	}
	if state.Role == "target" {
		return m.quietFresh(slug)
	}
	return nil
}

func (m *MigrationHTTPState) resumeFresh(ctx context.Context, req surgeopenclaw.MigrationRequest, epoch int64, activate bool) error {
	if m.ReadinessGate == nil || m.RPC == nil {
		return errFresh
	}
	if e := m.servingFresh(ctx, req, epoch); e != nil {
		return e
	}
	state, e := m.freshCommand(ctx, req, "status")
	if e != nil {
		return e
	}
	if state.Role == "target" && !activate {
		if e = m.quietFresh(req.Slug); e != nil {
			return e
		}
	}
	if state.Mode == "held" {
		action := "permit-normal"
		if state.Role == "target" {
			if _, e = m.freshCommand(ctx, req, "claim"); e != nil {
				return e
			}
			action = "permit"
		}
		if state, e = m.freshCommand(ctx, req, action); e != nil {
			return e
		}
	}
	if state.Mode != "permitted" {
		return errFresh
	}
	cfg, e := m.readyFresh(ctx, req)
	if e != nil {
		return e
	}
	if !activate {
		return nil
	}
	released, e := m.ReadinessGate.Released()
	if e != nil {
		return e
	}
	if state.Role == "target" || !released {
		if m.Lifecycle.Gitea == nil {
			return errFresh
		}
		if _, e = m.Lifecycle.Gitea.EnsureHTTPToken(ctx, req.Slug, giteabroker.EnsureTokenOptions{ForceRefresh: true}); e != nil {
			return e
		}
		accounts := asMap(asMap(asMap(asMap(cfg.Config)["channels"])["mattermost"])["accounts"])
		for id := range accounts {
			if id == req.Slug+"-coach" || strings.HasPrefix(id, req.Slug+"-proj-") {
				if _, e = m.RPC.ChannelsStart(ctx, "mattermost", id); e != nil {
					return e
				}
			}
		}
		if e = m.servingFresh(ctx, req, epoch); e != nil {
			return e
		}
		if state, e = m.freshCommand(ctx, req, "status"); e != nil || state.Mode != "permitted" || state.Phase != "running" {
			return errFresh
		}
		if state.Role == "target" {
			if _, e = m.freshCommand(ctx, req, "release-target"); e != nil {
				return e
			}
		} else if e = m.ReadinessGate.Release(req.TargetPodUID); e != nil {
			return e
		}
	}
	c, e := m.freshClaim(req.Slug)
	if e != nil {
		return e
	}
	if e = m.Lifecycle.Broker.ReportProvisioned(ctx, c.OwnerUID, false); e != nil {
		return e
	}
	return m.resumeFreshVoice(ctx, req)
}

func (m *MigrationHTTPState) resumeFreshVoice(ctx context.Context, req surgeopenclaw.MigrationRequest) error {
	base := m.LookupEnv("GATEWAY_EDGE_INTERNAL_URL")
	if base == "" {
		base = "http://127.0.0.1:3001"
	}
	u, e := url.Parse(base)
	if e != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" && u.Hostname() != "localhost" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return errFresh
	}
	u.Path = "/internal/openclaw/voice/v1/migration"
	body, _ := json.Marshal(map[string]string{"slug": req.Slug, "operationId": req.MigrationID, "phase": "resume"})
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, e := http.NewRequestWithContext(call, "POST", u.String(), bytes.NewReader(body))
	if e != nil {
		return e
	}
	token := m.LookupEnv("OPENCLAW_GATEWAY_TOKEN")
	if token == "" {
		return errFresh
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	res, e := (&http.Transport{DisableKeepAlives: true}).RoundTrip(r)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	var reply struct{ ActiveCalls *int }
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&reply) != nil || reply.ActiveCalls == nil || *reply.ActiveCalls < 0 {
		return errFresh
	}
	return nil
}

func (m *MigrationHTTPState) HandleResumeFresh(w http.ResponseWriter, r *http.Request, id string) {
	env, ok := m.verifyMigration(w, r, id, func(mig, gw string) string { return GatewayScopedJobID("resume-fresh-target/"+mig, gw) }, 0)
	if !ok {
		return
	}
	phase, _ := env.Parsed["phase"].(string)
	epoch, ok := jsonNumberFloat(env.Parsed["assignmentEpoch"])
	if !ok || epoch < 0 || epoch > 9007199254740991 || epoch != float64(int64(epoch)) || phase != "check-support" && (epoch == 0 || phase != "activate" && phase != "ensure-process") {
		writeJSON(w, 400, map[string]any{"error": "invalid fresh Builder resume phase"})
		return
	}
	req := surgeopenclaw.MigrationRequest{MigrationID: env.MigrationID, Slug: env.Slug, TargetPodUID: m.LookupEnv("POD_UID")}
	result := map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "assignmentEpoch": int64(epoch), "phase": phase}
	if phase == "check-support" {
		if !m.heldFresh(req.Slug) && !m.freshProjection(req, 0) {
			writeJSON(w, 409, map[string]any{"error": "Gateway does not hold this fresh Builder"})
			return
		}
		result["supported"] = true
	} else {
		m.freshMu.Lock()
		defer m.freshMu.Unlock()
		if e := m.resumeFresh(r.Context(), req, int64(epoch), phase == "activate"); e != nil {
			writeJSON(w, 500, map[string]any{"error": "fresh Builder resume failed"})
			return
		}
		result["resumed"] = true
	}
	writeJSON(w, 200, result)
}

func (m *MigrationHTTPState) readyFresh(ctx context.Context, req surgeopenclaw.MigrationRequest) (ConfigGetResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		state, err := m.freshCommand(ctx, req, "status")
		if err != nil || state.Mode != "permitted" {
			return ConfigGetResult{}, errFresh
		}
		if state.Phase == "running" {
			if cfg, e := m.RPC.ConfigGet(ctx); e == nil {
				return cfg, nil
			}
		}
		select {
		case <-ctx.Done():
			return ConfigGetResult{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (m *MigrationHTTPState) verifyFresh(ctx context.Context, env *SignedMigrationEnvelope, report map[string]any) error {
	req := surgeopenclaw.MigrationRequest{MigrationID: env.MigrationID, Slug: env.Slug, TargetPodUID: m.LookupEnv("POD_UID")}
	if !m.freshProjection(req, 0) || m.ReadinessGate == nil {
		return errFresh
	}
	state, e := m.freshCommand(ctx, req, "status")
	if e != nil || state.Mode != "permitted" || state.Phase != "running" {
		return errFresh
	}
	released, e := m.ReadinessGate.Released()
	if e != nil || released != (state.Role == "normal") {
		return errFresh
	}
	report["prelaunchState"] = "serving"
	report["role"] = state.Role
	report["mode"] = state.Mode
	report["phase"] = state.Phase
	report["handoffReleased"] = released
	if state.TerminalTarget != nil {
		report["terminalTarget"] = state.TerminalTarget
	}
	return nil
}
