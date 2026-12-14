package internalroutes

import (
	"context"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"strings"
)

func (d PlatformStateAPIDeps) DeliverProjectAgent(ctx context.Context, uid, slug, pid string) error {
	p, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	if err != nil {
		return err
	}
	if p == nil || p.OwnerUID != uid || p.Agent["status"] != "ready" || p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived" {
		return nil
	}
	a := agentObject(p.Agent)
	kind := "handoff"
	if agentObject(a[kind])["status"] != "pending" {
		kind = "kickoff"
	}
	if agentObject(a[kind])["status"] != "pending" {
		return nil
	}
	if d.Intents == nil || d.ChatHost == nil || agentNumber(a["deliveryLeaseUntil"]) > d.millis() {
		return errProjectAgent
	}
	lease := randomPlatformID("delivery-")
	a["deliveryLeaseId"], a["deliveryLeaseUntil"] = lease, d.millis()+120000
	if err := d.updateAgent(ctx, p, a); err != nil {
		return err
	}
	id, postErr := d.postOnboarding(ctx, p, kind, lease)
	current, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	if err != nil || current == nil || current.OwnerUID != uid || current.Agent["deliveryLeaseId"] != lease {
		return errProjectAgent
	}
	a = agentObject(current.Agent)
	delete(a, "deliveryLeaseId")
	delete(a, "deliveryLeaseUntil")
	if postErr != nil {
		a["lastError"] = "delivery_failed"
	} else {
		state := agentObject(a[kind])
		state["status"], state["postId"] = "sent", id
		a[kind], a["lastError"] = state, nil
	}
	if err := d.updateAgent(ctx, current, a); err != nil {
		return err
	}
	return postErr
}

func (d PlatformStateAPIDeps) postOnboarding(ctx context.Context, p *platformstate.WorkspaceProject, kind, lease string) (string, error) {
	slug, pid, uid := p.WorkspaceSlug, p.ProjectSlug, p.OwnerUID
	intent, err := d.Intents.OpenIntent(ctx, slug, pid, kind, d.millis()-5000)
	if err != nil || intent == nil {
		return "", errProjectAgent
	}
	channel, err := d.Store.GetWorkspaceChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug, ProjectSlug: &pid}, "general")
	if err != nil || channel == nil || channel.MattermostChannelID == nil {
		return "", errProjectAgent
	}
	ch := *channel.MattermostChannelID
	coach, err := d.Store.GetUserSecret(ctx, uid, platformstate.DefaultAgentMattermostSecretID)
	if err != nil || coach == nil || coach.Kind != "coach-mattermost" || coach.PersonalToken == "" {
		return "", errProjectAgent
	}
	identity, err := d.Store.GetAgentIdentity(ctx, uid)
	coachID := bodyString(identity, "mattermostUserId")
	if err != nil || coachID == "" {
		return "", errProjectAgent
	}
	if _, err := d.ChatHost.EnsureChannelMember(ctx, ch, coachID); err != nil {
		return "", err
	}
	receipt := slug + "/" + pid + "/" + kind
	if intent.PostAttempted {
		id, err := d.findDelivery(ctx, ch, receipt, intent)
		if err != nil || id != "" {
			return id, err
		}
	}
	msg, err := d.onboardingMessage(ctx, p, kind)
	if err != nil {
		return "", err
	}
	current, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	if err != nil || current == nil || current.OwnerUID != uid || current.Agent["status"] != "ready" || current.Agent["deliveryLeaseId"] != lease || agentNumber(current.Agent["deliveryLeaseUntil"]) <= d.millis() {
		return "", errProjectAgent
	}
	if err := d.Intents.MarkPostAttempted(ctx, slug, pid, kind); err != nil {
		return "", err
	}
	post, err := d.ChatHost.PostMessage(ctx, map[string]any{"channel_id": ch, "message": msg, "props": map[string]string{"octogee_project_delivery": receipt}}, coach.PersonalToken)
	id := bodyString(post, "id")
	if err != nil || id == "" {
		return "", errProjectAgent
	}
	return id, nil
}

func (d PlatformStateAPIDeps) findDelivery(ctx context.Context, ch, receipt string, intent *projects.DeliveryIntent) (string, error) {
	before := ""
	if intent.RecoveryBefore != nil {
		before = *intent.RecoveryBefore
	}
	for page := 0; page < 3; page++ {
		history, err := d.ChatHost.ChannelPosts(ctx, ch, before, 100)
		if err != nil {
			return "", err
		}
		order, ok := history["order"].([]any)
		posts, valid := history["posts"].(map[string]any)
		if !ok || !valid {
			return "", errProjectAgent
		}
		finished := len(order) < 100
		for _, value := range order {
			id, _ := value.(string)
			post, exists := posts[id].(map[string]any)
			if !exists || id == "" {
				return "", errProjectAgent
			}
			if agentObject(post["props"])["octogee_project_delivery"] == receipt {
				return id, nil
			}
			if agentNumber(post["create_at"]) < intent.StartedAt {
				finished = true
			}
		}
		if finished {
			return "", nil
		}
		next, _ := order[len(order)-1].(string)
		if next == "" || next == before {
			return "", errProjectAgent
		}
		before = next
	}
	if err := d.Intents.SetRecoveryCursor(ctx, *intent, before); err != nil {
		return "", err
	}
	return "", errProjectAgent
}

func (d PlatformStateAPIDeps) onboardingMessage(ctx context.Context, p *platformstate.WorkspaceProject, kind string) (string, error) {
	slug, pid := p.WorkspaceSlug, p.ProjectSlug
	mention := "@" + projectAgentName(slug, pid)
	where := "project checkout"
	if p.RepoSource["provider"] == "github" {
		where = "private agent workspace"
	}
	if kind == "handoff" {
		handoff, err := d.Intents.ReadHandoff(ctx, slug, pid)
		if err != nil || handoff == nil || int64(handoff.Generation) != agentNumber(agentObject(p.Agent["handoff"])["generation"]) {
			return "", errProjectAgent
		}
		sec, err := d.Store.GetUserSecret(ctx, p.OwnerUID, platformstate.ProjectAgentSecretPrefix+pid)
		if err != nil || sec == nil || sec.MattermostUserID == nil {
			return "", errProjectAgent
		}
		name := bodyString(handoff.Identity, "name")
		if err := d.ChatHost.RenameBot(ctx, *sec.MattermostUserID, name); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s\n\nYou are %s %s. %s\nBefore starting, save this handoff in BRIEF.md, update IDENTITY.md and SOUL.md with your assigned identity, and record relevant user context in USER.md in your %s. Preserve existing project instructions. Create a fitting avatar and set your chat identity with octogee_chat_set_identity.", mention, handoff.Message, name, handoff.Identity["emoji"], handoff.Identity["persona"], where), nil
	}
	if p.Name == nil {
		return "", errProjectAgent
	}
	hint := "Choose your own fitting name."
	if n := bodyString(p.Agent, "requestedName"); n != "" {
		hint = "Your name is " + n + "."
	}
	task := "Greet the user, ask what they would like to create, and wait for their direction."
	if p.Tagline != nil && strings.TrimSpace(*p.Tagline) != "" {
		task = "The user's starting idea is " + *p.Tagline + "\nIntroduce yourself and start with this idea."
	}
	return fmt.Sprintf("%s You are the new agent for “%s”. %s Choose a fitting personality, emoji, and avatar, and set your chat identity with octogee_chat_set_identity. Keep your chosen identity files in your %s.\n%s", mention, *p.Name, hint, where, task), nil
}
