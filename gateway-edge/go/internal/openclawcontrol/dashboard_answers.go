package openclawcontrol

import (
	"encoding/json"
	"slices"
	"strings"
)

type dashboardRun struct {
	AgentID, SessionKey, TurnID, RunID, ConversationID, MainChannelID, MainRootPostID, InputPostID, ProjectionKind string
	SchemaVersion                                                                                                  int
}
type dashboardCommit struct {
	dashboardRun
	ItemID, Kind, Status     string
	SemanticVersion, Ordinal int
	Answer                   struct {
		TerminalOutcome, DeliveryOutcome string
		PostIDs                          []string
		Parts                            []struct {
			Index                              *int
			PostID, RootPostID, ThreadID, Kind string
		}
	}
}

func (r *dashboardHistoryRequest) validCommit(p dashboardPost, agent string) (dashboardCommit, bool) {
	var c dashboardCommit
	if p.User != agent || p.Type != "" || p.Deleted != 0 || p.Edited != 0 || p.Message != "Answer committed" || len(p.Files) != 0 || json.Unmarshal(p.Props["octogee"], &c) != nil {
		return c, false
	}
	if c.ItemID != "octogee:answer-commit" || c.Kind != "agent.answer-commit" || c.SemanticVersion != 1 || c.Ordinal < 1 ||
		c.ProjectionKind != "run" || c.SchemaVersion != 3 || c.MainChannelID != r.route.channel || c.ConversationID != r.route.channel ||
		c.AgentID != r.route.agent || c.SessionKey != r.key || !validHistoryRun(c.RunID) || !dashboardMMID.MatchString(c.InputPostID) ||
		!dashboardMMID.MatchString(c.MainRootPostID) || p.Root != c.MainRootPostID || c.TurnID != p.Root {
		return c, false
	}
	a := c.Answer
	if !slices.Contains([]string{"completed", "failed", "stopped"}, c.Status) || a.TerminalOutcome != c.Status || a.DeliveryOutcome != "delivered" || len(a.PostIDs) == 0 || len(a.PostIDs) != len(a.Parts) {
		return c, false
	}
	seen := map[string]bool{}
	for i, part := range a.Parts {
		if part.Index == nil || *part.Index != i || !dashboardMMID.MatchString(part.PostID) || part.PostID != a.PostIDs[i] || seen[part.PostID] ||
			part.RootPostID != "" && part.RootPostID != p.Root || part.ThreadID != "" && part.ThreadID != p.Root ||
			!slices.Contains([]string{"text", "media", "voice", "poll", "card", "preview", "unknown"}, part.Kind) {
			return c, false
		}
		seen[part.PostID] = true
	}
	return c, true
}

// Join immutable answer receipts only to matching human turns and physical
// agent posts. Collapse a retried answer to its latest successful delivery.
// Withhold every part of an answer that no longer matches its receipt.
func (r *dashboardHistoryRequest) answers(posts map[string]dashboardPost, agent string) ([]dashboardMessage, map[string]bool) {
	commits := map[string]dashboardCommit{}
	runs := map[string]int{}
	owners := map[string]int{}
	for id, p := range posts {
		c, valid := r.validCommit(p, agent)
		if !valid {
			continue
		}
		commits[id] = c
		runs[c.RunID]++
		for _, part := range c.Answer.PostIDs {
			owners[part]++
		}
	}
	consumed := map[string]bool{}
	latest := map[string]dashboardMessage{}
	for id, c := range commits {
		for _, pid := range c.Answer.PostIDs {
			if posts[pid].User == agent {
				consumed[pid] = true
			}
		}
		p := posts[id]
		root, input := posts[p.Root], posts[c.InputPostID]
		if root.ID == "" || input.ID == "" || runs[c.RunID] != 1 || root.Root != "" || root.Type != "" || root.Deleted != 0 || root.User == agent && root.internal() || input.User == agent || input.Deleted != 0 || input.Type != "" ||
			input.Created > p.Created || input.ID != root.ID && input.Root != root.ID {
			continue
		}
		var fragments []string
		var when int64
		for _, entry := range c.Answer.Parts {
			part := posts[entry.PostID]
			if owners[part.ID] != 1 || part.User != agent || part.Root != p.Root || part.Type != "" || part.Deleted != 0 || part.Created < input.Created || part.Created > p.Created ||
				part.Edited > p.Created || part.internal() {
				break
			}
			if raw, ok := part.Props["octogee"]; ok {
				var binding dashboardRun
				if json.Unmarshal(raw, &binding) != nil || binding != c.dashboardRun {
					break
				}
			}
			text := part.text(entry.Kind)
			if strings.TrimSpace(text) == "" {
				if entry.Kind == "text" {
					break
				}
				text = "[" + entry.Kind + "]"
			}
			when = max(when, part.Created)
			fragments = append(fragments, text)
		}
		if len(fragments) != len(c.Answer.Parts) {
			continue
		}
		previous, ok := latest[input.ID]
		prev := posts[previous.Metadata.ID]
		if !ok || p.Created > prev.Created || p.Created == prev.Created && id > prev.ID {
			m := p.message("assistant", strings.Join(fragments, "\n\n"), c.RunID)
			m.Timestamp = when
			latest[input.ID] = m
		}
	}
	out := make([]dashboardMessage, 0, len(latest))
	for _, m := range latest {
		out = append(out, m)
	}
	return out, consumed
}
