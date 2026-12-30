package chatproxy

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"strings"
	"sync"

	coreturncap "github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/turncap"
)

var channelDoc = regexp.MustCompile("^workspaces/[a-z0-9][a-z0-9-]{0,62}/(projects/[a-z0-9][a-z0-9-]{0,62}/)?channels/[a-z0-9][a-z0-9-]{0,127}$")
var mmRoute = regexp.MustCompile("^agent:(octogee-[a-z0-9-]+-coach):mattermost:(direct|group|channel):([a-z0-9]{26})(:thread:([a-z0-9]{26}))?$")

type activityBinding struct {
	identity                string
	coach, mention, doc     string
	slug, ownerUID, ownerMM string
	created                 int64
	mm                      activityMM
}
type activityCache struct {
	mu             sync.Mutex
	entries        map[string]*activityBinding
	finalizedRuns  map[string]struct{}
	finalizedOrder []string
}
type activityWriter struct {
	ctx                                   context.Context
	broker                                *HTTPRuntimeBroker
	envelope, ref                         fields
	detail                                *activityDetail
	base, channel, main, root, key, lease string
	senderMM                              string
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

const maxFinalizedRunEntries = 4096

func (c *activityCache) markFinalized(conversationID, runID string) {
	if conversationID == "" || runID == "" {
		return
	}
	key := conversationID + "\x00" + runID
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalizedRuns == nil {
		c.finalizedRuns = make(map[string]struct{})
	}
	if _, exists := c.finalizedRuns[key]; exists {
		return
	}
	for len(c.finalizedRuns) >= maxFinalizedRunEntries && len(c.finalizedOrder) > 0 {
		oldest := c.finalizedOrder[0]
		c.finalizedOrder[0] = ""
		c.finalizedOrder = c.finalizedOrder[1:]
		delete(c.finalizedRuns, oldest)
	}
	if len(c.finalizedOrder) == 0 && cap(c.finalizedOrder) > maxFinalizedRunEntries {
		c.finalizedOrder = nil
	}
	c.finalizedRuns[key] = struct{}{}
	c.finalizedOrder = append(c.finalizedOrder, key)
}
func (c *activityCache) isFinalized(conversationID, runID string) bool {
	if conversationID == "" || runID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.finalizedRuns[conversationID+"\x00"+runID]
	return ok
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
	ownerUID, ownerMM := field(identity, "uid"), field(identity, "ownerMmUserId")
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
	w.activityBinding = c.store(run, &activityBinding{
		identity: id,
		coach:    coach,
		mention:  "@" + slug,
		doc:      doc,
		slug:     slug,
		ownerUID: ownerUID,
		ownerMM:  ownerMM,
		created:  num(ch, "create_at"),
		mm:       mm,
	})
	if w.identity != id {
		return denied
	}
	return nil
}

func (w *activityWriter) recordAttestedTurn(reg *turncap.Registry) {
	if reg == nil || w.activityBinding == nil || w.slug == "" || w.channel == "" {
		return
	}
	agentID := field(w.ref, "agentId")
	turnID := field(w.ref, "turnId")
	runID := field(w.ref, "runId")
	if agentID == "" || turnID == "" {
		return
	}
	origin := field(w.ref, "origin")
	senderMM := strings.TrimSpace(w.senderMM)
	if origin == "subagent" {
		// Subagents link to their validated parentRunId only when sender attribution matches
		// the registered root run (never binding a collaborator reply to an owner parent run).
		if parentRunID := field(w.ref, "parentRunId"); parentRunID != "" && nativeID.MatchString(senderMM) {
			if reg.RegisterSubagentRun(agentID, turnID, runID, parentRunID, senderMM) {
				reg.TouchTurnForRun(agentID, turnID, runID)
			}
		}
		return
	}
	if origin == "scheduled" {
		if w.ownerUID == "" {
			return
		}
		// Never grant owner attribution to a claimed scheduled turn when the verified
		// post author does not match the workspace owner (or ownerMmUserId is unknown).
		if senderMM != "" && (w.ownerMM == "" || senderMM != w.ownerMM) {
			return
		}
		_ = reg.RecordTurn(turncap.TurnRecord{
			WorkspaceID:           w.slug,
			AgentID:               agentID,
			ActorUID:              w.ownerUID,
			ActorMattermostUserID: w.ownerMM,
			IsOwner:               true,
			ChannelID:             w.channel,
			TurnID:                turnID,
			RunID:                 runID,
			TaintClass:            coreturncap.TaintScheduled,
		})
		return
	}
	if !nativeID.MatchString(senderMM) {
		return
	}
	// Conventional activity has already committed its receipt. Retain its
	// restricted external fallback on lookup failure. Native starts must
	// instead retry the lookup before claiming their receipt.
	rec, err := w.humanTurn(senderMM)
	// Only transient lookup failures on verified human inputs can later
	// reconcile with a native grant. Denials and true misses stay external.
	var brokerErr *BrokerError
	if err != nil && origin == "human" && (!errors.As(err, &brokerErr) || brokerErr.Status >= 500) {
		rec.FailedLookupSessionKey = field(w.ref, "sessionKey")
		rec.FailedLookupInputPostID = field(w.ref, "inputPostId")
		if rec.FailedLookupInputPostID == "" {
			rec.FailedLookupInputPostID = w.main
		}
	}
	_ = reg.RecordTurn(rec)
}

func (w *activityWriter) humanTurn(senderMM string) (turncap.TurnRecord, error) {
	rec := turncap.TurnRecord{
		WorkspaceID: w.slug, AgentID: field(w.ref, "agentId"), ActorMattermostUserID: senderMM,
		ChannelID: w.channel, TurnID: w.main, RunID: field(w.ref, "runId"),
	}
	var lookupErr error
	if w.ownerMM != "" && senderMM == w.ownerMM && w.ownerUID != "" {
		rec.ActorUID = w.ownerUID
	} else if w.broker != nil {
		uid, ok, err := w.broker.ResolveOctogeeUIDByMMUser(w.ctx, senderMM)
		lookupErr = err
		if err == nil && ok {
			rec.ActorUID = uid
		}
	}
	switch {
	case rec.ActorUID == "":
		rec.ActorUID = "mm:" + senderMM
		rec.TaintClass = coreturncap.TaintUntrustedExternal
	case rec.ActorUID == w.ownerUID:
		rec.IsOwner = true
		rec.TaintClass = coreturncap.TaintTrustedOwner
	default:
		rec.TaintClass = coreturncap.TaintCollaborator
	}
	return rec, lookupErr
}

func (w *activityWriter) touchAttestedTurn(reg *turncap.Registry) {
	if reg == nil {
		return
	}
	agentID := field(w.ref, "agentId")
	turnID := field(w.ref, "turnId")
	if agentID == "" || turnID == "" {
		return
	}
	// Subagent runs only renew their parent turn if they were sender-verified and
	// registered under parentRunId during started (recordAttestedTurn).
	reg.TouchTurnForRun(agentID, turnID, field(w.ref, "runId"))
}

func (w *activityWriter) removeAttestedTurn(reg *turncap.Registry) {
	if reg == nil || field(w.ref, "origin") == "subagent" {
		return
	}
	agentID := field(w.ref, "agentId")
	turnID := field(w.ref, "turnId")
	if agentID == "" || turnID == "" {
		return
	}
	reg.RemoveTurnForRun(agentID, turnID, field(w.ref, "runId"))
}
