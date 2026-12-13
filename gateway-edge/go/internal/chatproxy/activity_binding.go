package chatproxy

import (
	"context"
	"maps"
	"regexp"
	"strings"
	"sync"
)

var channelDoc = regexp.MustCompile("^workspaces/[a-z0-9][a-z0-9-]{0,62}/(projects/[a-z0-9][a-z0-9-]{0,62}/)?channels/[a-z0-9][a-z0-9-]{0,127}$")
var mmRoute = regexp.MustCompile("^agent:(octogee-[a-z0-9-]+-coach):mattermost:(direct|group|channel):([a-z0-9]{26})(:thread:([a-z0-9]{26}))?$")

type activityBinding struct {
	identity            string
	coach, mention, doc string
	created             int64
	mm                  activityMM
}
type activityCache struct {
	mu      sync.Mutex
	entries map[string]*activityBinding
}
type activityWriter struct {
	ctx                                   context.Context
	broker                                *HTTPRuntimeBroker
	envelope, ref                         fields
	detail                                *activityDetail
	base, channel, main, root, key, lease string
	*activityBinding
}

func activityIdentity(r fields) string {
	id := maps.Clone(r)
	delete(id, "ordinal")
	delete(id, "semanticVersion")
	delete(id, "itemId")
	return string(canonical(id))
}
func (c *activityCache) get(run string) *activityBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[run]
}
func (c *activityCache) store(run string, b *activityBinding) *activityBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*activityBinding)
	}
	if current := c.entries[run]; current != nil {
		return current
	}
	if len(c.entries) >= 1024 {
		for k := range c.entries {
			delete(c.entries, k)
			break
		}
	}
	c.entries[run] = b
	return b
}
func (c *activityCache) release(run string, b *activityBinding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[run] == b {
		delete(c.entries, run)
	}
}
func activityRoute(r fields) (agent, peer string, err error) {
	agent = field(r, "agentId")
	if !agentPattern.MatchString(agent) || !nativeID.MatchString(field(r, "mainChannelId")) || !nativeID.MatchString(field(r, "mainRootPostId")) || r["turnId"] != r["mainRootPostId"] || has(r, "inputPostId") && !nativeID.MatchString(field(r, "inputPostId")) {
		return "", "", denied
	}
	if (r["origin"] == "retry") != has(r, "retryOfRunId") || (r["origin"] == "subagent") != has(r, "parentRunId") || r["parentRunId"] == r["runId"] || r["retryOfRunId"] == r["runId"] {
		return "", "", denied
	}
	session := field(r, "sessionKey")
	prefix := "agent:" + agent + ":"
	if !strings.HasPrefix(session, prefix) {
		return "", "", denied
	}
	if r["origin"] == "subagent" {
		if !strings.HasPrefix(session, prefix+"subagent:") || !has(r, "inputPostId") {
			return "", "", denied
		}
		if !has(r, "requesterSessionKey") {
			return agent, "", nil
		}
		m := mmRoute.FindStringSubmatch(field(r, "requesterSessionKey"))
		if m == nil || m[2] != "direct" || m[5] != r["mainRootPostId"] {
			return "", "", denied
		}
		return m[1], m[3], nil
	}
	if has(r, "requesterSessionKey") {
		return "", "", denied
	}
	if r["origin"] == "scheduled" && !strings.HasPrefix(session, prefix+"mattermost:") {
		return agent, "", nil
	}
	m := mmRoute.FindStringSubmatch(session)
	if m == nil || r["origin"] == "scheduled" || m[5] != "" && m[5] != r["mainRootPostId"] {
		return "", "", denied
	}
	if m[2] == "direct" {
		return agent, m[3], nil
	}
	if m[3] != r["mainChannelId"] {
		return "", "", denied
	}
	return agent, "", nil
}
func (w *activityWriter) bind(c *activityCache) error {
	r := w.ref
	w.channel, w.main, w.key = field(r, "mainChannelId"), field(r, "mainRootPostId"), field(w.envelope, "eventKey")
	run := field(r, "runId")
	id := activityIdentity(r)
	if cached := c.get(run); cached != nil {
		if cached.identity != id {
			return denied
		}
		w.activityBinding = cached
		return nil
	}
	agent, peer, err := activityRoute(r)
	if err != nil {
		return err
	}
	identity, err := w.broker.activityRecord(w.ctx, "agent-identity", fields{"agentId": agent}, "identity")
	if err != nil {
		return err
	}
	coach, token, slug := field(identity, "coachMmUserId"), field(identity, "coachToken"), field(identity, "workspaceSlug")
	if identity["agentId"] != agent || !nativeID.MatchString(coach) || token == "" || slug == "" || !strings.HasPrefix(agent, "octogee-"+slug+"-") {
		return denied
	}
	path := "conversation-target"
	request := fields{"agentId": agent, "conversationId": w.channel}
	if peer != "" {
		path = "direct-conversation-target"
		request["ownerUserId"] = peer
	}
	target, err := w.broker.activityRecord(w.ctx, path, request, "target")
	if err != nil {
		return err
	}
	doc := field(target, "channelDocPath")
	if target["primaryChannelId"] != w.channel || !channelDoc.MatchString(doc) || !strings.HasPrefix(doc, "workspaces/"+slug+"/") {
		return denied
	}
	mm := activityMM{w.base, token}
	var ch fields
	if err := mm.get(w.ctx, "channels/"+w.channel, &ch); err != nil {
		return err
	}
	if ch["id"] != w.channel || ch["type"] != target["expectedChannelType"] || num(ch, "create_at") < 0 || num(ch, "delete_at") > 0 {
		return denied
	}
	if peer != "" {
		ids, _ := target["expectedMemberIds"].([]any)
		if ch["type"] != "D" || !pair(ids, peer, coach) {
			return denied
		}
		if ok, err := mm.verifyDirect(w.ctx, w.channel, peer, coach); err != nil {
			return err
		} else if !ok {
			return denied
		}
	} else if ch["type"] != "P" || has(target, "expectedMemberIds") || !required(target, "expectedChannelTeamId expectedChannelName") || ch["team_id"] != target["expectedChannelTeamId"] || ch["name"] != target["expectedChannelName"] {
		return denied
	}
	w.activityBinding = c.store(run, &activityBinding{id, coach, "@" + slug, doc, num(ch, "create_at"), mm})
	if w.identity != id {
		return denied
	}
	return nil
}
