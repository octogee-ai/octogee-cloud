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

type dashboardChannelRow struct {
	row                  map[string]any
	agent, peer, channel string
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
		parts := strings.SplitN(key, ":", 6)
		if len(parts) != 5 || parts[0] != "agent" || parts[1] == "" || parts[2] != "mattermost" ||
			parts[3] != "group" && parts[3] != "channel" || !dashboardMMID.MatchString(parts[4]) {
			continue
		}
		rows = append(rows, dashboardChannelRow{row, parts[1], parts[3], parts[4]})
		if len(rows) == 32 {
			break
		}
	}
	return rows
}

// Preserve the original native payload if optional enrichment is unavailable.
// Bound the work per socket even when the native page is very large.
func (b *HTTPBroker) refreshDashboardRows(ctx context.Context, s Session, rows []dashboardChannelRow) {
	base, err := url.Parse(strings.TrimSpace(b.getenv("MM_INTERNAL_URL")))
	if err != nil || base.Hostname() == "" || base.Scheme != "https" && base.Scheme != "http" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if b.client != nil {
		client.Transport = b.client.Transport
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

func (b *HTTPBroker) refreshDashboardChannel(ctx context.Context, client *http.Client, base *url.URL, s Session, r dashboardChannelRow) {
	resp, err := b.post(ctx, "/internal/openclaw-control/mattermost/authorize", map[string]any{
		"gatewayId": s.GatewayID, "revisionId": s.RevisionID, "sessionId": s.SessionID, "channelId": r.channel, "requireActiveLedger": true,
	})
	if err != nil {
		return
	}
	var grant struct {
		Forbidden             *bool
		Token, CallerMmUserID string
		Target                struct{ WorkspaceSlug, AgentID, AgentMmUserID string }
	}
	if !readDashboardJSON(resp, &grant) || grant.Forbidden == nil || *grant.Forbidden || strings.TrimSpace(grant.Token) == "" ||
		!dashboardMMID.MatchString(grant.CallerMmUserID) || !dashboardMMID.MatchString(grant.Target.AgentMmUserID) ||
		grant.Target.WorkspaceSlug != s.WorkspaceSlug || grant.Target.AgentID != r.agent {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("api/v4/channels", r.channel).String(), nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	resp, err = client.Do(req)
	if err != nil {
		return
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
		return
	}
	if r.peer == "group" && ch.Type != "P" || r.peer == "channel" && ch.Type != "O" {
		return
	}
	label := strings.TrimSpace(*ch.DisplayName)
	if label == "" {
		label = ch.Name
	}
	r.row["displayName"] = label
	r.row["subject"] = label
	r.row["groupChannel"] = ch.Name
}
