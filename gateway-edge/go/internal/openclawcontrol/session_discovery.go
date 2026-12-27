package openclawcontrol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Native per-user grants decide row visibility. Refresh the channel label only
// on an existing native row. Never synthesize a missing session or infer a
// grant from a workspace directory, even when the agent owns a channel.
var dashboardMMID = regexp.MustCompile(`^[a-z0-9]{26}$`)

const dashboardLabelCooldown = 30 * time.Second

type dashboardChannelRow struct {
	row                  map[string]any
	agent, peer, channel string
}

func dashboardRoute(key string) (dashboardChannelRow, bool) {
	parts := strings.SplitN(key, ":", 6)
	if len(parts) != 5 || parts[0] != "agent" || parts[1] == "" || parts[2] != "mattermost" ||
		parts[3] != "group" && parts[3] != "channel" {
		return dashboardChannelRow{}, false
	}
	channel := parts[4]
	if !dashboardMMID.MatchString(channel) {
		return dashboardChannelRow{}, false
	}
	return dashboardChannelRow{agent: parts[1], peer: parts[3], channel: channel}, true
}

func dashboardChannelRows(frame map[string]any) []dashboardChannelRow {
	if frame["ok"] != true {
		return nil
	}
	payload, _ := frame["payload"].(map[string]any)
	sessions, _ := payload["sessions"].([]any)
	var rows []dashboardChannelRow
	for _, v := range sessions {
		row, _ := v.(map[string]any)
		key, _ := row["key"].(string)
		route, ok := dashboardRoute(key)
		if !ok {
			continue
		}
		route.row = row
		rows = append(rows, route)
		if len(rows) == 32 {
			break
		}
	}
	return rows
}

var dashboardBearer = regexp.MustCompile(`^[!-~]{16,}$`)

// Fleet renders this exact in-cluster origin. No bearer grant is requested
// until its destination has been established. Never follow redirects.
var dashboardMMOrigin = regexp.MustCompile(`^http://mattermost\.[a-z0-9-]+\.svc\.cluster\.local:8065/?$`)

func (b *HTTPBroker) dashboardClient() (*http.Client, *url.URL) {
	raw := strings.TrimSpace(b.getenv("MM_INTERNAL_URL"))
	if !dashboardMMOrigin.MatchString(raw) {
		return nil, nil
	}
	base, err := url.Parse(raw)
	if err != nil {
		return nil, nil
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if b.client != nil {
		client.Transport = b.client.Transport
	}
	return client, base
}

// Preserve the original native payload if optional enrichment is unavailable.
// Bound the work per socket even when the native page is very large.
// Report whether the lookups finished in time.
func (b *HTTPBroker) refreshDashboardRows(ctx context.Context, s Session, rows []dashboardChannelRow) bool {
	client, base := b.dashboardClient()
	if client == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	for len(rows) > 0 && ctx.Err() == nil {
		n := min(4, len(rows))
		var wg sync.WaitGroup
		for _, r := range rows[:n] {
			wg.Go(func() { b.refreshDashboardChannel(ctx, client, base, s, r) })
		}
		wg.Wait()
		rows = rows[n:]
	}
	return ctx.Err() == nil
}

func readDashboardJSON(resp *http.Response, dst any) bool {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	const capBytes = 128 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, capBytes+1))
	return err == nil && len(data) <= capBytes && json.Unmarshal(data, dst) == nil
}

type dashboardAccess struct {
	token, agentMMID, name, displayName string
}

func (b *HTTPBroker) authorizeDashboardChannel(ctx context.Context, client *http.Client, base *url.URL, s Session, r dashboardChannelRow) (*dashboardAccess, bool) {
	resp, err := b.post(ctx, "/internal/openclaw-control/mattermost/authorize", map[string]any{
		"gatewayId": s.GatewayID, "revisionId": s.RevisionID, "sessionId": s.SessionID, "channelId": r.channel, "requireActiveLedger": true,
	})
	if err != nil {
		return nil, false
	}
	var grant struct {
		Forbidden             *bool
		Token, CallerMmUserID string
		Target                struct{ WorkspaceSlug, AgentID, AgentMmUserID string }
	}
	if !readDashboardJSON(resp, &grant) || grant.Forbidden == nil || *grant.Forbidden || !dashboardBearer.MatchString(grant.Token) || len(grant.Token) > 4096 ||
		!dashboardMMID.MatchString(grant.CallerMmUserID) || !dashboardMMID.MatchString(grant.Target.AgentMmUserID) ||
		grant.Target.WorkspaceSlug != s.WorkspaceSlug || grant.Target.AgentID != r.agent {
		return nil, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("api/v4/channels", r.channel).String(), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	resp, err = client.Do(req)
	if err != nil {
		return nil, false
	}
	var ch struct {
		ID, Type, Name string
		TeamID         string  `json:"team_id"`
		DisplayName    *string `json:"display_name"`
		DeletedAt      *int64  `json:"delete_at"`
	}
	if !readDashboardJSON(resp, &ch) || ch.ID != r.channel || !dashboardMMID.MatchString(ch.TeamID) ||
		ch.DeletedAt == nil || *ch.DeletedAt != 0 || ch.DisplayName == nil || strings.TrimSpace(ch.Name) == "" ||
		len(ch.Name) > 256 || len(*ch.DisplayName) > 512 {
		return nil, false
	}
	if r.peer == "group" && ch.Type != "P" || r.peer == "channel" && ch.Type != "O" {
		return nil, false
	}
	return &dashboardAccess{token: grant.Token, agentMMID: grant.Target.AgentMmUserID, name: ch.Name, displayName: *ch.DisplayName}, true
}

func (b *HTTPBroker) refreshDashboardChannel(ctx context.Context, client *http.Client, base *url.URL, s Session, r dashboardChannelRow) {
	access, ok := b.authorizeDashboardChannel(ctx, client, base, s, r)
	if !ok {
		return
	}
	label := strings.TrimSpace(access.displayName)
	if label == "" {
		label = access.name
	}
	r.row["displayName"] = label
	r.row["subject"] = label
	r.row["groupChannel"] = access.name
}
