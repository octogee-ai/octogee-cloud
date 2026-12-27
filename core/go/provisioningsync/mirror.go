package provisioningsync

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	LastTransitionTime string `json:"lastTransitionTime"`
}
type gitRepo struct {
	CloneURL string `json:"cloneUrl"`
	SSHURL   string `json:"sshUrl"`
}
type gitOutputs struct {
	Owner        string             `json:"owner"`
	Repositories map[string]gitRepo `json:"repositories"`
}
type chat struct {
	UserID, TeamID, AgentBotUserID string
	Channels                       struct{ General, Agent string }
}
type resource struct {
	UID, ResourceVersion, SourceRevision string
	Generation                           int64
	Spec                                 object
	Status                               struct {
		ObservedGeneration int64
		Conditions         []condition
		Outputs            struct {
			Chat chat
			Git  gitOutputs
		}
	}
}

func (p *resource) condition(field string) *condition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == field {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}
func (p *resource) ready(field string) bool {
	c := p.condition(field)
	return c != nil && c.Status == "True"
}
func (p *resource) gitWorkspace(slug string, startedAt *int64, now int64) (string, int64, error) {
	c := p.condition("GitReady")
	if c == nil || c.Status != "True" {
		return "", 0, nil
	}
	g := p.Status.Outputs.Git
	if g.Owner != "" && g.Owner != slug {
		return "", 0, errSlug
	}
	repoURL := strings.TrimSpace(g.Repositories["workspace"].CloneURL)
	if repoURL == "" || len(repoURL) > 2048 {
		return "", 0, nil
	}
	at := now
	if c.LastTransitionTime != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, c.LastTransitionTime); err == nil && parsed.UnixMilli() > 0 {
			at = parsed.UnixMilli()
		}
	}
	if startedAt != nil && *startedAt > 0 && at < *startedAt {
		at = *startedAt
	}
	return repoURL, at, nil
}
func gitMirrorPatch(u *platformstate.PlatformUserRecord, repoURL string, gitCreatedAt int64) object {
	if repoURL == "" {
		return nil
	}
	prov := object{}
	if u.Provisioning.GitRepoURL == "" {
		prov["gitRepoUrl"] = repoURL
	}
	if u.Provisioning.GitCreatedAt == nil {
		at := gitCreatedAt
		if u.Provisioning.StartedAt != nil && *u.Provisioning.StartedAt > 0 && at < *u.Provisioning.StartedAt {
			at = *u.Provisioning.StartedAt
		}
		prov["gitCreatedAt"] = at
	}
	if len(prov) == 0 {
		return nil
	}
	return prov
}
func str(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
func active(u *platformstate.PlatformUserRecord) bool {
	return u != nil && u.Admitted && platformstate.ValidUsername(str(u.Slug)) && (u.AccountLifecycle == nil || u.AccountLifecycle.Status != "deletion_scheduled" && u.AccountLifecycle.Status != "erasing")
}
func desired(a *platformstate.UserAccountRecord, existing string, prior *resource) object {
	slug := a.Name
	agent := object{"enabled": true}
	include := existing != ""
	if prior != nil && prior.Status.Outputs.Chat.AgentBotUserID == existing {
		chat, _ := prior.Spec["chat"].(object)
		v, _ := chat["defaultAgent"].(object)
		include = include && v["existingBotUserId"] != nil
	}
	if include {
		agent["existingBotUserId"] = existing
	}
	return object{"slug": slug, "displayName": object{"first": slug, "last": ""}, "email": a.Email, "avatarUrl": nil, "chat": object{"teamDisplayName": slug + "'s Workspace", "defaultAgent": agent}, "git": object{"repositories": []any{"workspace", "project-coaches"}, "systemConfigRepository": true}, "agentIds": []any{"octogee-" + slug + "-coach"}}
}
func (s *Sync) reconcile(ctx context.Context, uid string, seen *resource) error {
	if userPath(uid) == "" {
		return errResponse
	}
	u, err := s.store.Users.Get(ctx, uid)
	if err != nil || !active(u) {
		return err
	}
	a, err := s.store.UserAccounts.Get(ctx, uid)
	if err != nil {
		return err
	}
	if a == nil {
		return errors.New("account not available")
	}
	if a.Name != str(u.Slug) || seen != nil && (seen.UID != uid || seen.Spec["slug"] != a.Name) {
		return errSlug
	}
	identity, err := s.store.Workspaces.GetAgentIdentity(ctx, uid)
	if err != nil {
		return err
	}
	bot, _ := identity["mattermostUserId"].(string)
	if seen != nil && seen.ready("ChatReady") {
		if _, err := held(ctx, s.store, u, seen.Status.Outputs.Chat); err != nil {
			return err
		}
	}
	spec := desired(a, bot, seen)
	if seen == nil || !reflect.DeepEqual(seen.Spec, spec) {
		updated := new(resource)
		err := s.request(ctx, "PUT", userPath(uid), nil, object{"spec": spec, "sourceRevision": u.Revision}, "", updated)
		if err != nil {
			return err
		}
		if updated.UID != uid || !reflect.DeepEqual(updated.Spec, spec) {
			return errResponse
		}
		seen = updated
	}
	return s.mirror(ctx, u, seen)
}
func held(ctx context.Context, db *platformstate.Store, u *platformstate.PlatformUserRecord, c chat) (map[string]string, error) {
	holders, err := db.Secrets.ProvisioningIdentities(ctx, u.UID)
	if err != nil {
		return nil, err
	}
	_, agent, err := db.Workspaces.MirrorIdentity(ctx, u.UID, str(u.Slug))
	if err != nil {
		return nil, err
	}
	for _, id := range []string{str(u.MattermostUserID), holders[platformstate.UserMattermostSecretID]} {
		if id != "" && id != c.UserID {
			return nil, errConflict
		}
	}
	if c.AgentBotUserID != "" {
		for _, id := range []string{agent, holders[platformstate.DefaultAgentMattermostSecretID]} {
			if id != "" && id != c.AgentBotUserID {
				return nil, errConflict
			}
		}
	}
	return holders, nil
}
func (s *Sync) mirror(ctx context.Context, u *platformstate.PlatformUserRecord, p *resource) error {
	if p.Generation < 1 || p.Status.ObservedGeneration < p.Generation {
		return nil
	}
	c := p.Status.Outputs.Chat
	chatOK := p.ready("ChatReady") && p.ready("CredentialsIssued") && c.UserID != "" && c.TeamID != "" && c.AgentBotUserID != "" && c.Channels.General != ""
	now := time.Now().UnixMilli()
	repoURL, gitAt, err := p.gitWorkspace(str(u.Slug), u.Provisioning.StartedAt, now)
	if err != nil {
		return err
	}
	if !chatOK && repoURL == "" {
		return nil
	}
	uid, slug := u.UID, str(u.Slug)
	fresh := map[string]platformstate.UserSecret{}
	if chatOK {
		heldIDs, err := held(ctx, s.store, u, c)
		if err != nil {
			return err
		}
		for _, target := range []struct{ key, name, id string }{
			{platformstate.UserMattermostSecretID, "user-chat-token", c.UserID},
			{platformstate.DefaultAgentMattermostSecretID, "agent-chat-token", c.AgentBotUserID},
		} {
			if _, present := heldIDs[target.key]; present {
				continue
			}
			var credential struct {
				Name, Value string
				Version     int
			}
			path := strings.TrimSuffix(userPath(uid), "provisioning") + "credentials/" + target.name
			if err := s.request(ctx, "GET", path, nil, nil, "", &credential); err != nil {
				return err
			}
			if credential.Name != target.name || credential.Version < 1 || credential.Value == "" {
				return errResponse
			}
			fresh[target.key] = platformstate.UserSecret{SecretID: target.key, Kind: platformstate.SecretKindOf(target.key), PersonalToken: credential.Value, MattermostUserID: &target.id, CreatedAt: &now}
		}
	}
	return s.store.Transaction(ctx, platformstate.TransactionOptions{Label: "provisioning.mirror"}, func(tx *platformstate.Store) error {
		current, err := tx.Users.Get(ctx, uid)
		if err != nil || !active(current) {
			return err
		}
		if str(current.Slug) != slug || str(current.WorkspaceID) != "" && str(current.WorkspaceID) != slug {
			return errSlug
		}
		gitPatch := gitMirrorPatch(current, repoURL, gitAt)
		if !chatOK {
			if gitPatch == nil {
				return nil
			}
			return tx.Users.Patch(ctx, uid, object{"provisioning": gitPatch}, &platformstate.UserFence{Revision: current.Revision})
		}
		currentIDs, err := held(ctx, tx, current, c)
		if err != nil {
			return err
		}
		if err := s.project(ctx, tx, current, c, gitPatch); err != nil {
			return err
		}
		for _, key := range []string{platformstate.UserMattermostSecretID, platformstate.DefaultAgentMattermostSecretID} {
			if _, exists := currentIDs[key]; exists {
				continue
			}
			rec, ok := fresh[key]
			if !ok {
				return errConflict
			}
			if err := tx.Secrets.Put(ctx, uid, rec); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Sync) project(ctx context.Context, db *platformstate.Store, u *platformstate.PlatformUserRecord, c chat, gitPatch object) error {
	uid, slug := u.UID, str(u.Slug)
	agent := "octogee-" + slug + "-coach"
	now := time.Now().UnixMilli()
	ws, err := db.Workspaces.Get(ctx, slug)
	if err != nil {
		return err
	}
	// A reserved workspace has an owner but an empty team ID until its first mirror.
	if ws != nil {
		team := str(ws.MattermostTeamID)
		if ws.OwnerUID != uid || team != "" && team != c.TeamID {
			return errConflict
		}
	}
	member, identity, err := db.Workspaces.MirrorIdentity(ctx, uid, slug)
	if err != nil {
		return err
	}
	scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}
	existing := map[string]*platformstate.WorkspaceChannel{}
	channels := map[string]string{"general": c.Channels.General, "coach-dm": c.Channels.Agent}
	for key, id := range channels {
		if id == "" {
			delete(channels, key)
			continue
		}
		ch, err := db.Workspaces.GetChannel(ctx, scope, key)
		if err != nil {
			return err
		}
		existing[key] = ch
	}
	needChatUser := u.Role == nil || str(u.MattermostUserID) != c.UserID || str(u.WorkspaceID) != slug || u.OpenClaw.ProvisionedAt == nil || !slices.Contains(u.Agents.AgentIDs, agent)
	if needChatUser || gitPatch != nil {
		patch := object{}
		if needChatUser {
			patch["workspaceId"] = slug
			patch["mattermostUserId"] = c.UserID
			if u.Role == nil {
				patch["role"] = "user"
			}
			if u.OpenClaw.ProvisionedAt == nil {
				patch["openclaw"] = object{"version": "v1", "customerDir": filepath.Join(s.home, "customers", slug), "provisionedAt": now}
			}
		}
		if gitPatch != nil {
			patch["provisioning"] = gitPatch
		}
		if err := db.Users.Patch(ctx, uid, patch, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			return err
		}
		if needChatUser {
			if err := db.Users.AddAgents(ctx, uid, []string{agent}); err != nil {
				return err
			}
			if !slices.Contains(u.Agents.ActivatedAgents, "coach") {
				if err := db.Users.SetActivatedAgents(ctx, uid, append(u.Agents.ActivatedAgents, "coach")); err != nil {
					return err
				}
			}
		}
	}
	if ws == nil || str(ws.MattermostTeamID) != c.TeamID {
		fields := object{"mattermostTeamId": c.TeamID, "giteaOrgName": slug, "giteaRepoName": "workspace", "updatedAt": now}
		if ws == nil {
			fields["slug"] = slug
			fields["id"] = slug
			fields["createdAt"] = now
			fields["ownerUid"] = uid
			fields["ownerActive"] = nil
			err = db.Workspaces.Put(ctx, fields)
		} else {
			err = db.Workspaces.Patch(ctx, slug, fields, ws.Revision)
		}
		if err != nil {
			return err
		}
	}
	for key, id := range channels {
		ch := existing[key]
		if ch == nil {
			if err := db.Workspaces.PutChannel(ctx, scope, object{"channelId": key, "kind": key, "mattermostChannelId": id, "archivedAt": nil, "createdBy": nil, "createdAt": now}); err != nil {
				return err
			}
		} else if str(ch.MattermostChannelID) != id {
			if err := db.Workspaces.PatchChannel(ctx, scope, key, object{"mattermostChannelId": id}, ch.Revision); err != nil {
				return err
			}
		}
	}
	if !member {
		if err := db.Workspaces.PutMember(ctx, object{"workspaceSlug": slug, "uid": uid, "role": "owner", "joinedAt": now, "mattermostUserId": c.UserID}); err != nil {
			return err
		}
	}
	if identity == "" {
		return db.Workspaces.PutAgentIdentity(ctx, uid, c.AgentBotUserID, now)
	}
	return nil
}
