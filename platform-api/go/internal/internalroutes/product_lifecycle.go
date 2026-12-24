package internalroutes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/svgraster"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func (d PlatformStateAPIDeps) millis() int64 {
	if d.Now != nil {
		return d.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}
func agentObject(value any) map[string]any {
	out := map[string]any{}
	if v, ok := value.(map[string]any); ok {
		maps.Copy(out, v)
	}
	return out
}
func agentNumber(value any) int64 {
	switch n := value.(type) {
	case json.Number:
		v, _ := n.Int64()
		return v
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}
func projectAgentName(slug, pid string) string { return hosts.ProjectAgentUsername(slug, pid) }
func (d PlatformStateAPIDeps) updateAgent(ctx context.Context, p *platformstate.WorkspaceProject, a map[string]any) error {
	now := d.millis()
	a["updatedAt"] = now
	return d.Store.PatchWorkspaceProject(ctx, p.WorkspaceSlug, p.ProjectSlug, map[string]any{"agent": a, "updatedAt": now}, p.Revision)
}
func registerProductLifecycle(mux *http.ServeMux, d PlatformStateAPIDeps) {
	mux.HandleFunc("POST /workspaces/{slug}/projects/provision", func(w http.ResponseWriter, r *http.Request) {
		if d.ProjectCreator == nil {
			server.WriteError(w, 503, "project_creator_unavailable")
			return
		}
		d.ProjectCreator.ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/retry-provisioning", func(w http.ResponseWriter, r *http.Request) {
		if d.ProjectRetrier == nil {
			server.WriteError(w, 503, "project_retrier_unavailable")
			return
		}
		d.ProjectRetrier.ServeHTTP(w, r)
	})
	for _, action := range []string{"sync", "handoff"} {
		mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/agent/"+action, func(w http.ResponseWriter, r *http.Request) {
			b, err := server.ReadJSONMap(r)
			if err != nil {
				server.WriteError(w, 400, "invalid_request")
				return
			}
			p := projectForRequest(w, r, d)
			if p == nil {
				return
			}
			if actor, exists := b["actorUid"]; exists && actor != p.OwnerUID {
				server.WriteError(w, 403, "owner_required")
				return
			}
			if p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived" {
				server.WriteError(w, 409, "project_archived")
				return
			}
			result := map[string]any{"ok": true, "workspaceSlug": p.WorkspaceSlug, "projectSlug": p.ProjectSlug}
			if action == "handoff" {
				handoff := map[string]any{}
				for key, maxLen := range map[string]int{"name": 80, "emoji": 32, "persona": 2000, "message": 12000} {
					v := strings.TrimSpace(bodyString(b, key))
					if v == "" || utf8.RuneCountInString(v) > maxLen {
						server.WriteError(w, 400, "invalid_handoff_input")
						return
					}
					handoff[key] = v
				}
				if err := d.queueHandoff(r.Context(), p, handoff); err != nil {
					server.WriteError(w, 409, "handoff_not_available")
					return
				}
				result["handoff"] = handoff
			} else if !d.syncAgent(w, r, p, b, result) {
				return
			}
			deliver := b["deliver"] == true
			if deliver {
				if err := d.DeliverProjectAgent(r.Context(), p.OwnerUID, p.WorkspaceSlug, p.ProjectSlug); err != nil {
					server.WriteError(w, 502, "delivery_failed")
					return
				}
			}
			result["delivered"] = deliver
			server.WriteJSON(w, 200, result)
		})
	}
}

func isSVGBytes(buf []byte) bool {
	headLen := min(len(buf), 1024)
	head := strings.TrimPrefix(string(buf[:headLen]), "\ufeff")
	head = strings.ToLower(strings.TrimLeft(head, " \t\r\n\v\f"))
	return strings.HasPrefix(head, "<?xml") || strings.HasPrefix(head, "<svg") ||
		strings.HasPrefix(head, "<!doctype svg") || strings.Contains(head, "<svg ")
}

func (d PlatformStateAPIDeps) syncAgent(w http.ResponseWriter, r *http.Request, p *platformstate.WorkspaceProject, b, result map[string]any) bool {
	agent := agentObject(p.Agent)
	_, hadIdentity := agent["identity"]
	identity := agentObject(agent["identity"])
	updated := false
	identityUpdated := false
	for key, maxLen := range map[string]int{"name": 80, "emoji": 32, "persona": 2000, "voice": 80} {
		if raw, exists := b[key]; exists {
			s, valid := raw.(string)
			s = strings.TrimSpace(s)
			if !valid || s == "" && key != "persona" || utf8.RuneCountInString(s) > maxLen {
				server.WriteError(w, 400, "invalid_agent_sync_input")
				return false
			}
			if key == "voice" {
				agent[key] = s
			} else {
				identity[key] = s
				identityUpdated = true
			}
			updated = true
		}
	}
	var avatar []byte
	if b["avatarBase64"] != nil {
		var err error
		avatar, err = base64.StdEncoding.DecodeString(bodyString(b, "avatarBase64"))
		if err != nil || len(avatar) == 0 || len(avatar) > 5<<20 {
			server.WriteError(w, 400, "invalid_avatar")
			return false
		}
		if isSVGBytes(avatar) {
			rendered, rErr := svgraster.Render(avatar, 256)
			if rErr != nil {
				server.WriteError(w, 400, "invalid_avatar")
				return false
			}
			var pngBuf bytes.Buffer
			if encErr := png.Encode(&pngBuf, rendered); encErr != nil {
				server.WriteError(w, 500, "avatar_encode_failed")
				return false
			}
			avatar = pngBuf.Bytes()
		}
		updated = true
	}
	ctx := r.Context()
	provision := b["provision"] == true || (!updated && b["deliver"] != true)
	if provision {
		if err := d.refuseAgentSetup(ctx, p); writeOwnerRefusal(w, err) {
			return false
		} else if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return false
		}
	}
	if updated {
		if identityUpdated || hadIdentity {
			if _, ok := identity["emoji"].(string); !ok {
				identity["emoji"] = ""
			}
			if _, ok := identity["persona"].(string); !ok {
				identity["persona"] = ""
			}
			if strings.TrimSpace(bodyString(identity, "name")) == "" {
				if reqName := strings.TrimSpace(bodyString(agent, "requestedName")); reqName != "" {
					identity["name"] = reqName
				}
			}
			agent["identity"] = identity
		}
		if err := d.updateAgent(ctx, p, agent); writeOwnerRefusal(w, err) {
			return false
		} else if err != nil {
			server.WriteError(w, 409, "project_patch_conflict")
			return false
		}
		secret, err := d.Store.GetUserSecret(ctx, p.OwnerUID, platformstate.ProjectAgentSecretPrefix+p.ProjectSlug)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return false
		}
		if secret != nil && secret.MattermostUserID != nil && strings.TrimSpace(*secret.MattermostUserID) != "" && secret.Kind == "project-agent-mattermost" {
			if d.ChatHost == nil {
				server.WriteError(w, 503, "mattermost_unavailable")
				return false
			}
			mmID := strings.TrimSpace(*secret.MattermostUserID)
			if b["name"] != nil && chatFailed(w, d.ChatHost.RenameBot(ctx, mmID, bodyString(identity, "name"))) {
				return false
			}
			if avatar != nil && chatFailed(w, d.ChatHost.UploadAvatar(ctx, mmID, avatar)) {
				return false
			}
		}
	}
	if provision {
		if err := d.ProvisionProjectAgent(ctx, p.OwnerUID, p.WorkspaceSlug, p.ProjectSlug); writeOwnerRefusal(w, err) {
			return false
		} else if err != nil {
			server.WriteError(w, 502, "project_agent_failed")
			return false
		}
		result["provision"] = map[string]any{"success": true, "provisioned": true, "status": "provisioning"}
	}
	result["identityUpdated"], result["provisioned"] = updated, provision
	return true
}

// Setups before December 13, 2026 gave their tokens the older name.
const (
	projectAgentToken      = "Octogee project agent"
	olderProjectAgentToken = "Octogee project agent (OpenClaw)"
)

var (
	errProjectAgent   = errors.New("project agent not available")
	errProjectChanged = errors.New("project changed during the agent setup")
)

// failAgentSetup records the failure even if the caller has gone away. Products
// offer to repeat only a setup that failed. A move refuses to take an agent with
// a token off its list, so one that ran before the setup then runs on.
func (d PlatformStateAPIDeps) failAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, setup any) {
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	failed := map[string]any{"status": "error", "lastError": "project_agent_failed", "updatedAt": d.millis()}
	err := d.Store.RecordAgentSetup(bounded, p, setup, failed, nil)
	if errors.Is(err, platformstate.ErrUserMoving) && p.Agent["activationId"] != nil {
		before := map[string]any{"status": p.Agent["status"], "lastError": p.Agent["lastError"], "activationId": p.Agent["activationId"], "updatedAt": d.millis()}
		err = d.Store.RecordAgentSetup(bounded, p, setup, before, nil)
	}
	if err != nil && !errors.Is(err, errProjectChanged) {
		slog.ErrorContext(ctx, "failed agent setup was not recorded", "workspaceSlug", p.WorkspaceSlug, "projectSlug", p.ProjectSlug, "error", err)
	}
}

// refuseAgentSetup returns an error while a move holds the owner or if the
// account is not active.
func (d PlatformStateAPIDeps) refuseAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject) error {
	err := d.Store.RefuseSetup(ctx, p.OwnerUID)
	if err != nil {
		d.failUnclaimedSetup(ctx, p)
	}
	return err
}

// failUnclaimedSetup records a first setup that never started as failed.
func (d PlatformStateAPIDeps) failUnclaimedSetup(ctx context.Context, p *platformstate.WorkspaceProject) {
	if p.Agent["status"] == "provisioning" && p.Agent["activationId"] == nil {
		d.failAgentSetup(ctx, p, p.Agent["setupId"])
	}
}

func (d PlatformStateAPIDeps) ProvisionProjectAgent(ctx context.Context, uid, slug, pid string) error {
	p, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	if err != nil || p == nil || p.OwnerUID != uid || p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived" {
		return errProjectAgent
	}
	if err := d.refuseAgentSetup(ctx, p); err != nil {
		return err
	}
	agent := agentObject(p.Agent)
	previous, setup := agent["setupId"], randomPlatformID("setup-")
	agent["setupId"] = setup
	claim := map[string]any{"status": "provisioning", "lastError": nil, "activationId": nil, "setupId": setup, "updatedAt": d.millis()}
	if err := d.Store.RecordAgentSetup(ctx, p, previous, claim, nil); err != nil {
		// The claim can be stored although its answer was lost.
		d.failAgentSetup(ctx, p, setup)
		d.failUnclaimedSetup(ctx, p)
		return d.unlessOvertaken(ctx, p, err, previous, setup)
	}
	if err := d.prepareAgentChat(ctx, p, agent); err != nil {
		d.failAgentSetup(ctx, p, setup)
		return d.unlessOvertaken(ctx, p, err, setup)
	}
	return nil
}

// unlessOvertaken returns err, or the result so far of another setup that has
// claimed the project since the known ones. One that still runs has not failed.
func (d PlatformStateAPIDeps) unlessOvertaken(ctx context.Context, p *platformstate.WorkspaceProject, err error, known ...any) error {
	if errors.Is(err, platformstate.ErrAccountInactive) || errors.Is(err, platformstate.ErrUserMoving) {
		return err
	}
	current, readErr := d.Store.GetWorkspaceProject(ctx, p.WorkspaceSlug, p.ProjectSlug)
	if readErr != nil || current == nil || current.OwnerUID != p.OwnerUID || slices.Contains(known, current.Agent["setupId"]) || current.Agent["status"] == "error" {
		return err
	}
	return nil
}

func (d PlatformStateAPIDeps) prepareAgentChat(ctx context.Context, p *platformstate.WorkspaceProject, agent map[string]any) (err error) {
	uid, slug, pid := p.OwnerUID, p.WorkspaceSlug, p.ProjectSlug
	name := projectAgentName(slug, pid)
	if err := d.Store.AddAgents(ctx, uid, []string{"octogee-" + name}); err != nil {
		return err
	}
	ws, err := d.Store.GetWorkspace(ctx, slug)
	if err != nil || ws == nil || ws.MattermostTeamID == nil || ws.OwnerUID != uid || d.ChatHost == nil {
		return errProjectAgent
	}
	channels, err := d.Store.ListWorkspaceChannels(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug, ProjectSlug: &pid})
	if err != nil || len(channels) == 0 {
		return errProjectAgent
	}
	label := bodyString(agentObject(agent["identity"]), "name")
	if label == "" {
		label = pid
	}
	bot, err := d.ChatHost.EnsureBot(ctx, hosts.ChannelBotSpec{Username: name, DisplayName: label, Description: hosts.ProjectAgentDescription})
	id := bodyString(bot, "id", "user_id")
	if err != nil || !mmID.MatchString(id) {
		return errProjectAgent
	}
	defer func() {
		if err == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if e := d.removeClosedOwnersBot(cleanup, uid, slug, name, id); e != nil {
			slog.ErrorContext(ctx, "chat account of a closed owner's project agent remains", "chatUserId", id, "error", e)
		}
	}()
	proven, proofErr := d.provenAgentBot(ctx, uid, slug, name, id)
	key := platformstate.ProjectAgentSecretPrefix + pid
	stored, err := d.Store.GetUserSecret(ctx, uid, key)
	if err != nil {
		return err
	}
	works := false
	if stored != nil && stored.MattermostUserID != nil && *stored.MattermostUserID == id && stored.PersonalToken != "" {
		if works, err = d.ChatHost.TokenWorks(ctx, id, stored.PersonalToken); err != nil {
			return err
		}
	}
	if proofErr != nil {
		if !works {
			return proofErr
		}
		slog.WarnContext(ctx, "chat account of a working project agent could not be checked, so no token was revoked", "chatUserId", id, "error", proofErr)
	}
	// Another workspace could use an unproven account. It joins no channel and
	// gets no token, unless this project already has one that works.
	if !proven && !works {
		slog.ErrorContext(ctx, "agent setup refused a chat account that is not proven to belong to the project", "workspaceSlug", slug, "projectSlug", pid, "chatUserId", id)
		return errProjectAgent
	}
	if _, _, err := d.ChatHost.Join(ctx, true, *ws.MattermostTeamID, id); err != nil {
		return err
	}
	for _, channel := range channels {
		if channel.MattermostChannelID != nil {
			if _, _, err := d.ChatHost.Join(ctx, false, *channel.MattermostChannelID, id); err != nil {
				return err
			}
		}
	}
	// Every setup claims the project before it issues a token, and only the last
	// one can record its outcome. If this one can, the list, which is older, has
	// no token of a newer setup.
	var left []string
	if proven {
		// With a working token the list only serves the cleanup, so a slow answer
		// must leave time to record the outcome.
		listing, cancel := ctx, context.CancelFunc(func() {})
		if works {
			listing, cancel = context.WithTimeout(ctx, 3*time.Second)
		}
		left, err = d.ChatHost.TokenIDs(listing, id, projectAgentToken, olderProjectAgentToken)
		cancel()
		if err != nil && !works {
			return errProjectAgent
		} else if err != nil {
			slog.WarnContext(ctx, "chat tokens of a project agent could not be listed, so none was revoked", "chatUserId", id, "error", err)
		}
	}
	now := d.millis()
	// A refused repeat can have recorded this setup as failed while it ran.
	outcome := map[string]any{"status": "provisioning", "lastError": nil, "activationId": randomPlatformID("activation-"), "updatedAt": now}
	inUse, token := "", ""
	var secret *platformstate.UserSecret
	if works {
		token = stored.PersonalToken
		// The id belongs to the stored token only if both have the same date.
		if known := agentObject(agent["chatToken"]); stored.CreatedAt != nil && agentNumber(known["createdAt"]) == *stored.CreatedAt {
			inUse = bodyString(known, "id")
		}
	} else {
		issued, err := d.ChatHost.IssueToken(ctx, id, projectAgentToken)
		if err != nil {
			return errProjectAgent
		}
		inUse, token = issued.ID, issued.Token
		outcome["chatToken"] = map[string]any{"id": issued.ID, "createdAt": now}
		secret = &platformstate.UserSecret{SecretID: key, Kind: "project-agent-mattermost", ProjectID: &pid, MattermostUserID: &id, PersonalToken: issued.Token, CreatedAt: &now}
	}
	err = d.Store.RecordAgentSetup(ctx, p, agent["setupId"], outcome, secret)
	if errors.Is(err, platformstate.ErrAccountInactive) || errors.Is(err, platformstate.ErrUserMoving) || errors.Is(err, errProjectChanged) {
		left = nil
		if secret != nil {
			left, inUse = []string{inUse}, ""
		}
	} else if err != nil {
		return err
	} else if inUse == "" {
		if len(left) > 1 {
			slog.WarnContext(ctx, "project agent has several chat tokens and the one in use is unknown, so none was revoked", "chatUserId", id, "tokens", len(left))
		}
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err == nil {
		// Another writer can have stored a token that is on the list.
		if now, e := d.Store.GetUserSecret(cleanup, uid, key); e != nil || now == nil || now.PersonalToken != token {
			slog.WarnContext(ctx, "stored chat token of a project agent changed or could not be read, so none was revoked", "chatUserId", id, "error", e)
			return nil
		}
	}
	for _, unused := range left {
		if unused == inUse {
			continue
		}
		if e := d.ChatHost.RevokeToken(cleanup, unused); e != nil {
			slog.ErrorContext(ctx, "unused chat token of a project agent was not revoked", "chatUserId", id, "tokenId", unused, "error", e)
		}
	}
	return err
}

// provenAgentBot reports whether an agent setup created the chat account id and
// no other workspace could own its name.
func (d PlatformStateAPIDeps) provenAgentBot(ctx context.Context, uid, slug, name, id string) (bool, error) {
	_, ours, err := d.ChatHost.ProjectAgent(ctx, id, slug)
	if err != nil || !ours {
		return false, err
	}
	own, err := d.Store.OwnAgentNames(ctx, uid, slug, []string{name})
	return len(own) > 0, err
}

// removeClosedOwnersBot removes the chat account that a setup made after the
// closing of its owner had already looked for one. A suspended or moving owner
// keeps it, because they can repeat the setup.
func (d PlatformStateAPIDeps) removeClosedOwnersBot(ctx context.Context, uid, slug, name, id string) error {
	owner, err := d.Store.GetUser(ctx, uid)
	if err != nil {
		return err
	}
	if owner != nil && (owner.AccountLifecycle == nil || owner.AccountLifecycle.Status != "deletion_scheduled" && owner.AccountLifecycle.Status != "erasing") {
		return nil
	}
	if proven, err := d.provenAgentBot(ctx, uid, slug, name, id); err != nil {
		return err
	} else if !proven {
		return errors.New("not proven to belong to the owner")
	}
	return d.ChatHost.Erase(ctx, hosts.ChannelEraseSpec{UserIDs: []string{id}})
}

func (d PlatformStateAPIDeps) queueHandoff(ctx context.Context, p *platformstate.WorkspaceProject, input map[string]any) error {
	if d.Intents == nil || p.Agent == nil || p.ProvisioningState == nil || *p.ProvisioningState != "active" {
		return errProjectAgent
	}
	slug, pid := p.WorkspaceSlug, p.ProjectSlug
	a := agentObject(p.Agent)
	if agentNumber(a["deliveryLeaseUntil"]) > d.millis() {
		return errProjectAgent
	}
	previous, err := d.Intents.ReadHandoff(ctx, slug, pid)
	if err != nil {
		return err
	}
	generation := int(agentNumber(agentObject(a["handoff"])["generation"]))
	identity := map[string]any{"name": input["name"], "emoji": input["emoji"], "persona": input["persona"]}
	if n := bodyString(a, "requestedName"); n != "" {
		identity["name"] = n
	}
	msg := bodyString(input, "message")
	if previous != nil && previous.Generation == generation && previous.Message == msg && reflect.DeepEqual(previous.Identity, identity) {
		return nil
	}
	for _, kind := range []string{"kickoff", "handoff"} {
		intent, err := d.Intents.ReadIntent(ctx, slug, pid, kind)
		if err != nil || intent != nil && intent.PostAttempted || agentObject(a[kind])["status"] == "sent" {
			return errProjectAgent
		}
	}
	generation++
	delete(a, "kickoff")
	a["identity"] = identity
	a["handoff"] = map[string]any{"status": "pending", "generation": generation}
	if err := d.updateAgent(ctx, p, a); err != nil {
		return err
	}
	return d.Intents.WriteHandoff(ctx, projects.ProjectHandoff{WorkspaceSlug: slug, ProjectSlug: pid, Generation: generation, Message: msg, Identity: identity})
}
