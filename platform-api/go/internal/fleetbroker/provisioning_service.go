package fleetbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type ProvisioningService struct {
	base, tokenPath, publicURL string
	client                     *http.Client
}

func NewProvisioningService(base, tokenPath, publicURL string) *ProvisioningService {
	if strings.TrimSpace(base) == "" {
		return nil
	}
	return &ProvisioningService{base: strings.TrimSpace(base), tokenPath: strings.TrimSpace(tokenPath), publicURL: publicURL, client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type provisionChat struct {
	UserID, TeamID, AgentBotUserID string
	Channels                       struct{ General, Agent string }
}
type provisionResource struct {
	UID        string
	Generation int64
	Spec       struct {
		Slug string
		Git  struct {
			SystemConfigRepository bool
			Repositories           []string
		}
		AgentIDs []string
	}
	Status struct {
		ObservedGeneration int64
		Conditions         []struct{ Type, Status, Reason string }
		Outputs            struct{ Chat provisionChat }
		Work               struct{ State, NextAttemptAt string }
	}
}

func (s *ProvisioningService) get(ctx context.Context, uid, suffix string, out any) string {
	const unavailable = "ProvisioningServiceUnavailable"
	base, err := url.Parse(s.base)
	if err != nil || base.Host == "" || base.Scheme != "http" && base.Scheme != "https" || uid == "." || uid == ".." {
		return unavailable
	}
	raw, err := os.ReadFile(s.tokenPath)
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return unavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.Scheme+"://"+base.Host+"/v1/users/"+url.PathEscape(uid)+"/"+suffix, nil)
	if err != nil {
		return unavailable
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(raw)))
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "ProvisioningServiceTimeout"
		}
		return unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return "NotProvisioned"
	}
	if resp.StatusCode == 409 && suffix == "credentials/agent-chat-token" {
		return "CredentialsNotIssued"
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out) != nil {
		return unavailable
	}
	return ""
}

func (p *provisionResource) condition(name string) string {
	if p.Status.ObservedGeneration < p.Generation {
		return "GenerationNotObserved"
	}
	for _, c := range p.Status.Conditions {
		if c.Type != name {
			continue
		}
		if c.Status == "True" {
			return ""
		}
		if c.Reason != "" {
			return c.Reason
		}
	}
	return name + "Unknown"
}
func (s *ProvisioningService) GitReadiness(ctx context.Context, w http.ResponseWriter, u *platformstate.PlatformUserRecord, role string) {
	if s == nil {
		server.WriteError(w, 409, "provisioning_service_not_configured")
		return
	}
	s.respond(ctx, w, "git/"+role, nil, u)
}

func (s *ProvisioningService) respond(ctx context.Context, w http.ResponseWriter, path string, store FleetBrokerStore, u *platformstate.PlatformUserRecord) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var p provisionResource
	pending := func(reason string, refused bool) {
		if refused && path == "/provisioning-readiness" {
			server.WriteJSON(w, 422, map[string]any{"error": "provisioning_refused", "reason": reason})
			return
		}
		seconds := 1
		if at, err := time.Parse(time.RFC3339, p.Status.Work.NextAttemptAt); err == nil {
			seconds = min(300, max(1, int(math.Ceil(time.Until(at).Seconds()))))
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		server.WriteJSON(w, 503, map[string]any{"error": "provisioning_pending", "reason": reason})
	}
	if reason := s.get(ctx, u.UID, "provisioning", &p); reason != "" {
		pending(reason, false)
		return
	}
	if p.Status.ObservedGeneration < p.Generation {
		var next provisionResource
		if reason := s.get(ctx, u.UID, fmt.Sprintf("provisioning?waitForGeneration=%d&timeoutSeconds=15", p.Generation), &next); reason != "" {
			pending(reason, false)
			return
		}
		p = next
	}
	if p.UID != u.UID || p.Generation < 1 || p.Spec.Slug == "" {
		pending("ProvisioningServiceUnavailable", false)
		return
	}
	// The service may have waited for a generation while the controller
	// committed the mirror. Read the assigned user once under the same
	// deadline before comparing its identity with the service response.
	if path == "/provisioning-readiness" || path == "/set-mattermost-fields" {
		current, err := store.GetUser(ctx, u.UID)
		if err != nil || ctx.Err() != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if current == nil || current.UID != u.UID || current.Gateway == nil || u.Gateway == nil || current.Gateway.GatewayID != u.Gateway.GatewayID {
			server.WriteError(w, 403, "forbidden")
			return
		}
		u = current
	}
	if p.Spec.Slug != str(u.Slug) {
		pending("SlugMismatch", true)
		return
	}
	if lc := u.AccountLifecycle; lc != nil && (lc.Status == "deletion_scheduled" || lc.Status == "erasing") {
		pending("UserBeingErased", true)
		return
	}
	parked := p.Status.Work.State == "parked" && p.Status.ObservedGeneration >= p.Generation
	if role, git := strings.CutPrefix(path, "git/"); git {
		if role == "system-config" && !p.Spec.Git.SystemConfigRepository || role != "" && role != "system-config" && !slices.Contains(p.Spec.Git.Repositories, role) {
			pending("RepositoryNotInSpec", false)
			return
		}
		if why := p.condition("GitReady"); why != "" {
			pending(why, parked)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if why := p.condition("ChatReady"); why != "" {
		pending(why, parked)
		return
	}
	c := p.Status.Outputs.Chat
	if c.UserID == "" || c.TeamID == "" || c.Channels.General == "" {
		pending("ChatReadyUnknown", parked)
		return
	}
	agent, err := store.GetUserSecret(ctx, u.UID, platformstate.DefaultAgentMattermostSecretID)
	if err != nil {
		writeProvisioningResult(w, err)
		return
	}
	if u.MattermostUserID != nil && *u.MattermostUserID != c.UserID || c.AgentBotUserID != "" && agent != nil && agent.MattermostUserID != nil && *agent.MattermostUserID != c.AgentBotUserID {
		pending("ChatAccountMismatch", true)
		return
	}
	if path == "/provision-mattermost" {
		token := ""
		if agent != nil {
			token = agent.PersonalToken
		}
		if token == "" {
			var cred struct {
				Name, Value string
				Version     *int
			}
			if why := s.get(ctx, u.UID, "credentials/agent-chat-token", &cred); why != "" {
				pending(why, false)
				return
			}
			if cred.Name != "agent-chat-token" || cred.Value == "" || cred.Version == nil {
				pending("CredentialsNotIssued", false)
				return
			}
			token = cred.Value
		}
		mm := map[string]any{"mattermost.userId": c.UserID, "mattermost.username": p.Spec.Slug, "mattermost.teamId": c.TeamID, "mattermost.generalChannelId": c.Channels.General, "mattermost.proxyUrl": s.publicURL, "_coachPersonalToken": token}
		if c.Channels.Agent != "" {
			mm["mattermost.channelId"], mm["mattermost.dmChannelId"], mm["mattermost.channelName"] = c.Channels.Agent, c.Channels.Agent, p.Spec.Slug+"-coach"
		}
		if c.AgentBotUserID != "" {
			mm["mattermost.coachUserId"] = c.AgentBotUserID
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, 200, map[string]any{"mmUpdate": mm})
		return
	}
	reason, err := p.mirror(ctx, store, u)
	if err != nil {
		writeProvisioningResult(w, err)
		return
	}
	if reason != "" {
		pending(reason, reason != "WaitingForMirror")
		return
	}
	if path == "/provisioning-readiness" {
		if why := p.condition("GitReady"); why != "" {
			pending(why, parked)
			return
		}
	}
	w.WriteHeader(204)
}

func (p *provisionResource) mirror(ctx context.Context, store FleetBrokerStore, u *platformstate.PlatformUserRecord) (string, error) {
	const waiting = "WaitingForMirror"
	c, slug := p.Status.Outputs.Chat, p.Spec.Slug
	secret, err := store.GetUserSecret(ctx, u.UID, platformstate.UserMattermostSecretID)
	if err != nil {
		return "", err
	}
	member, identity, err := store.MirrorIdentity(ctx, u.UID, slug)
	if err != nil {
		return "", err
	}
	if secret != nil && secret.MattermostUserID != nil && *secret.MattermostUserID != c.UserID || identity != "" && c.AgentBotUserID != "" && identity != c.AgentBotUserID {
		return "ChatAccountMismatch", nil
	}
	if !member || c.AgentBotUserID != "" && identity == "" || str(u.MattermostUserID) != c.UserID || str(u.WorkspaceID) != slug || u.OpenClaw.ProvisionedAt == nil {
		return waiting, nil
	}
	for _, id := range p.Spec.AgentIDs {
		if !slices.Contains(u.Agents.AgentIDs, id) {
			return waiting, nil
		}
	}
	ws, err := store.GetWorkspace(ctx, slug)
	if err != nil {
		return "", err
	}
	if ws == nil || ws.OwnerUID != u.UID || str(ws.MattermostTeamID) != c.TeamID {
		return waiting, nil
	}
	for key, want := range map[string]string{"general": c.Channels.General, "coach-dm": c.Channels.Agent} {
		if want == "" {
			continue
		}
		ch, err := store.GetWorkspaceChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, key)
		if err != nil {
			return "", err
		}
		if ch == nil || str(ch.MattermostChannelID) != want {
			return waiting, nil
		}
	}
	return "", nil
}
