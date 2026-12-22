package openclawcontrol

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

var errDashboardPosts = errors.New("channel transcript unavailable")

const dashboardPageSize = 50
const dashboardPostLimit = 20000
const dashboardByteLimit = 8 << 20

type dashboardPost struct {
	ID      string                     `json:"id"`
	Channel string                     `json:"channel_id"`
	User    string                     `json:"user_id"`
	Root    string                     `json:"root_id"`
	Pending string                     `json:"pending_post_id"`
	Type    string                     `json:"type"`
	Message string                     `json:"message"`
	Created int64                      `json:"create_at"`
	Updated int64                      `json:"update_at"`
	Edited  int64                      `json:"edit_at"`
	Deleted int64                      `json:"delete_at"`
	Files   []string                   `json:"file_ids"`
	Props   map[string]json.RawMessage `json:"props"`
}

type dashboardPostPage struct {
	Order    []string                   `json:"order"`
	Posts    map[string]json.RawMessage `json:"posts"`
	Previous *string                    `json:"prev_post_id"`
}

func decodeDashboardPost(raw json.RawMessage, id, channel string) (dashboardPost, error) {
	var fields map[string]json.RawMessage
	var p dashboardPost
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &p) != nil || p.ID != id || p.Channel != channel || !dashboardMMID.MatchString(id) || !dashboardMMID.MatchString(p.User) || p.Root != "" && !dashboardMMID.MatchString(p.Root) || p.Props == nil {
		return p, errDashboardPosts
	}
	for _, key := range []string{"root_id", "type", "pending_post_id", "message", "create_at", "update_at", "edit_at", "delete_at"} {
		if fields[key] == nil || string(fields[key]) == "null" {
			return p, errDashboardPosts
		}
	}
	for _, ts := range []int64{p.Created, p.Updated, p.Edited, p.Deleted} {
		if ts < 0 || ts > 1<<53-1 {
			return p, errDashboardPosts
		}
	}
	for _, id := range p.Files {
		if !dashboardMMID.MatchString(id) {
			return p, errDashboardPosts
		}
	}
	return p, nil
}

func (a *dashboardAccess) page(ctx context.Context, client *http.Client, base *url.URL, channel, before string, remaining int) (dashboardPostPage, int, error) {
	var page dashboardPostPage
	endpoint := base.JoinPath("api/v4/channels", channel, "posts")
	q := url.Values{"per_page": {"50"}}
	if before != "" {
		q.Set("before", before)
	}
	endpoint.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return page, 0, errDashboardPosts
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := client.Do(req)
	if err != nil {
		return page, 0, errDashboardPosts
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return page, 0, errDashboardPosts
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(remaining)+1))
	if err != nil || len(body) > remaining || json.Unmarshal(body, &page) != nil || page.Order == nil || len(page.Order) > dashboardPageSize || page.Posts == nil {
		return page, 0, errDashboardPosts
	}
	if page.Previous != nil && *page.Previous != "" && !dashboardMMID.MatchString(*page.Previous) {
		return page, 0, errDashboardPosts
	}
	return page, len(body), nil
}

func (a *dashboardAccess) readEarlier(ctx context.Context, client *http.Client, base *url.URL, r *dashboardHistoryRequest) ([]dashboardMessage, error) {
	posts := map[string]dashboardPost{}
	seen := map[string]bool{}
	before := ""
	remaining := dashboardByteLimit
	nextProjection := dashboardPageSize
	for scanned := 0; scanned < dashboardPostLimit && remaining > 0; {
		page, used, err := a.page(ctx, client, base, r.route.channel, before, remaining)
		if err != nil {
			return nil, err
		}
		remaining -= used
		scanned += len(page.Order)
		pageIDs := map[string]bool{}
		for _, id := range page.Order {
			post, err := decodeDashboardPost(page.Posts[id], id, r.route.channel)
			if err != nil || pageIDs[id] {
				return nil, errDashboardPosts
			}
			pageIDs[id] = true
			if prev, ok := posts[id]; !ok || post.Updated > prev.Updated {
				posts[id] = post
			}
		}
		end := len(page.Order) < dashboardPageSize || page.Previous != nil && *page.Previous == ""
		// Doubling the projection interval bounds revisits across large histories.
		if end || scanned >= nextProjection {
			messages, complete := r.project(posts, a.agentMMID)
			if complete && (end || len(messages) > r.limit) {
				return messages, nil
			}
			if end {
				return nil, errDashboardPosts
			}
			nextProjection = min(2*scanned, dashboardPostLimit)
		}
		before = page.Order[len(page.Order)-1]
		if page.Previous != nil {
			before = *page.Previous
		}
		if seen[before] {
			return nil, errDashboardPosts
		}
		seen[before] = true
	}
	return nil, errDashboardPosts
}

type dashboardMessage struct {
	author    string
	Role      string              `json:"role"`
	Content   []map[string]string `json:"content"`
	Timestamp int64               `json:"timestamp"`
	Metadata  struct {
		ID             string `json:"id"`
		Seq            int    `json:"seq"`
		RunID          string `json:"runId"`
		IdempotencyKey string `json:"idempotencyKey,omitempty"`
		SenderName     string `json:"senderName,omitempty"`
		TurnBoundary   bool   `json:"turnBoundary,omitempty"`
	} `json:"__openclaw"`
}

func (p dashboardPost) text(kind string) string {
	text := p.Message
	if len(p.Files) == 0 {
		return text
	}
	if text != "" {
		text += "\n\n"
	}
	if kind != "" {
		kind += " "
	}
	if len(p.Files) == 1 {
		return text + "[" + kind + "attachment]"
	}
	return fmt.Sprintf("%s[%d %sattachments]", text, len(p.Files), kind)
}

func (p dashboardPost) message(role, text, run string) dashboardMessage {
	m := dashboardMessage{Role: role, Timestamp: p.Created, Content: []map[string]string{{"type": "text", "text": text}}}
	m.Metadata.ID = p.ID
	m.Metadata.RunID = run
	if role == "user" {
		m.author = p.User
		m.Metadata.SenderName = "Mattermost user"
		m.Metadata.TurnBoundary = true
		m.Metadata.IdempotencyKey = p.ID + ":user"
		if run != p.ID {
			m.Metadata.IdempotencyKey = run
		}
	}
	return m
}

func (p dashboardPost) userRunID() string {
	var source struct{ ID, UserID string }
	if json.Unmarshal(p.Props["octogeeControlSubmission"], &source) == nil && source.UserID == p.User && validHistoryRun(source.ID) {
		return source.ID
	}
	if validHistoryRun(p.Pending) {
		return p.Pending
	}
	return p.ID
}

func validHistoryRun(s string) bool {
	return s != "" && len(s) <= 256 && strings.TrimSpace(s) == s && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r >= 127 && r <= 159 }) < 0
}

func (r *dashboardHistoryRequest) isSeam(id string) bool {
	if r.seam == "" {
		return false
	}
	account := strings.TrimPrefix(r.route.agent, "octogee-")
	if strings.Contains(account, "-proj-") {
		account = strings.TrimSuffix(account, "-coach")
	}
	raw, _ := json.Marshal([]string{"mattermost", strings.ToLower(account), "channel:" + r.route.channel, id})
	return fmt.Sprintf("channel-user:v1:%x", sha256.Sum256(raw)) == r.seam
}

func (r *dashboardHistoryRequest) project(posts map[string]dashboardPost, agent string) ([]dashboardMessage, bool) {
	messages, consumed, complete := r.answers(posts, agent)
	if !complete {
		return nil, false
	}
	for id, p := range posts {
		if p.Deleted != 0 || p.Type != "" || consumed[id] {
			continue
		}
		if p.Root != "" {
			root, ok := posts[p.Root]
			if !ok {
				return nil, false
			}
			if root.Root != "" || root.Deleted != 0 || root.Type != "" || root.User == agent && root.internal() {
				continue
			}
		}
		if p.User != agent {
			if !r.isSeam(p.ID) {
				messages = append(messages, p.message("user", p.text(""), p.userRunID()))
			}
			continue
		}
		if p.internal() || strings.TrimSpace(p.text("")) == "" {
			continue
		}
		run := p.ID
		var props struct{ RunID string }
		if json.Unmarshal(p.Props["octogee"], &props) == nil && validHistoryRun(props.RunID) {
			run = props.RunID
		}
		messages = append(messages, p.message("assistant", p.text(""), run))
	}
	slices.SortFunc(messages, func(a, b dashboardMessage) int {
		if a.Timestamp < b.Timestamp {
			return -1
		}
		if a.Timestamp > b.Timestamp {
			return 1
		}
		if a.Role != b.Role {
			return strings.Compare(b.Role, a.Role)
		}
		return strings.Compare(a.Metadata.ID, b.Metadata.ID)
	})
	for i := range messages {
		messages[i].Metadata.Seq = i + 1
		if messages[i].Metadata.ID == r.postID {
			return messages[:i], true
		}
	}
	if r.postID != "" {
		return nil, false
	}
	for i, m := range messages {
		if m.Timestamp >= r.before {
			return messages[:i], true
		}
	}
	return messages, true
}

func (p dashboardPost) internal() bool {
	var props map[string]any
	if raw, ok := p.Props["octogee"]; ok && json.Unmarshal(raw, &props) != nil {
		return true
	}
	return p.Message == "Answer committed" || props["projectionKind"] == "activity" || props["itemId"] != nil || props["kind"] != nil || props["toolCallId"] != nil
}
