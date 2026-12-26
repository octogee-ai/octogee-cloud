package brokers

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type toolChat struct {
	d                              OpenClawRuntimeDeps
	owner                          *platformstate.PlatformUserRecord
	requester                      *platformstate.PlatformUserRecord
	requesterMMID                  string
	nonOwner                       bool
	projectSlug                    string
	slug, site, token, unread, bot string
	channels                       map[string]record
}
type chatBundle struct {
	Order []string          `json:"order"`
	Posts map[string]record `json:"posts"`
	More  *bool             `json:"has_next"`
}

var chatName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$")
var searchOperator = regexp.MustCompile(`(?i)\b(from|in|before|after):\S+`)
var searchWord = regexp.MustCompile("[a-z0-9]{3,}")

func (c *toolChat) channel(ctx context.Context, id string) record {
	if !mmPostIDRe.MatchString(id) {
		return nil
	}
	if ch, found := c.channels[id]; found {
		return ch
	}
	c.channels[id] = nil
	lane, err := c.d.lane(ctx, id)
	if err != nil || lane.slug != c.slug || lane.pid == "" && lane.channel.ChannelID == "admin" {
		return nil
	}
	// Project-scoped agents may only read channels in their own project, never {slug}-coach DM or workspace channels.
	if c.projectSlug != "" && lane.pid != c.projectSlug {
		return nil
	}
	// Non-owner turns and project-scoped turns must never access the owner's private {slug}-coach DM channel.
	if (c.nonOwner || c.projectSlug != "") && (lane.channel.ChannelID == "coach-dm" || val(lane.channel.Kind) == "coach-dm") {
		return nil
	}
	role, err := c.d.role(ctx, lane, c.owner.UID, val(c.owner.MattermostUserID))
	if err != nil || role == "" {
		return nil
	}
	if c.nonOwner {
		if c.requester == nil {
			return nil
		}
		reqRole, rerr := c.d.role(ctx, lane, c.requester.UID, c.requesterMMID)
		if rerr != nil || reqRole == "" {
			return nil
		}
	}
	var ch record
	if c.d.mmRead(ctx, c.token, "channels/"+id, &ch) != nil || ch["id"] != id || positiveTime(ch["delete_at"]) > 0 {
		return nil
	}
	name := stringValue(ch["name"])
	chType := stringValue(ch["type"])
	if (c.nonOwner || c.projectSlug != "") && (name == c.slug+"-coach" || chType == "D" || chType == "G") {
		return nil
	}
	if c.nonOwner {
		if c.d.mmMember(ctx, c.token, id, c.requesterMMID) != nil {
			return nil
		}
	}
	display := stringValue(ch["display_name"])
	if display == "" {
		display = name
	}
	c.channels[id] = record{"name": name, "display_name": display}
	return c.channels[id]
}
func historyEndpoint(channel, bot, direction, cursor string, limit int) (string, string) {
	if direction == "before" || direction == "after" || direction == "around" {
		if !mmPostIDRe.MatchString(cursor) {
			return "", "param-missing-cursor"
		}
	}
	path := "channels/" + channel + "/posts"
	switch direction {
	case "latest":
		return fmt.Sprintf("%s?per_page=%d", path, limit), ""
	case "before", "after":
		return fmt.Sprintf("%s?%s=%s&per_page=%d", path, direction, cursor, limit), ""
	case "unread":
		return fmt.Sprintf("users/%s/channels/%s/posts/unread?limit_before=0&limit_after=%d", bot, channel, limit), ""
	case "around":
		if limit < 2 {
			return "", "param-invalid-limit"
		}
		return fmt.Sprintf("%s/%s/around?limit_before=%d&limit_after=%d", path, cursor, limit/2, limit-limit/2), ""
	default:
		return "", "param-invalid-direction"
	}
}
func chatSnippet(message, query string) string {
	text := strings.Join(strings.Fields(message), " ")
	chars := []rune(text)
	if len(chars) <= 200 {
		return text
	}
	start := 0
	if query != "" {
		words := searchWord.FindAllString(strings.ToLower(searchOperator.ReplaceAllString(query, " ")), -1)
		slices.SortStableFunc(words, func(a, b string) int { return len(b) - len(a) })
		lower := strings.ToLower(text)
		for _, word := range words {
			if i := strings.Index(lower, word); i >= 0 {
				start = max(0, len([]rune(lower[:i]))-66)
				break
			}
		}
	}
	end := min(len(chars), start+200)
	text = string(chars[start:end])
	if start > 0 {
		text = "…" + text
	}
	if end < len(chars) {
		text += "…"
	}
	return text
}
func (c *toolChat) shape(ctx context.Context, posts []record, query string) []record {
	ids := []string{}
	authors := map[string]record{}
	for _, p := range posts {
		id := stringValue(p["user_id"])
		if mmPostIDRe.MatchString(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		var users []record
		if c.d.mmCall(ctx, c.token, "users/ids", ids, &users) == nil {
			for _, u := range users {
				username := stringValue(u["username"])
				if username == "" {
					username = "(unknown)"
				}
				name := stringValue(u["nickname"])
				if name == "" {
					name = strings.TrimSpace(stringValue(u["first_name"]) + " " + stringValue(u["last_name"]))
				}
				if name == "" {
					name = username
				}
				authors[stringValue(u["id"])] = record{"username": username, "display_name": name}
			}
		}
	}
	rows := []record{}
	for _, p := range posts {
		id, who := stringValue(p["id"]), stringValue(p["user_id"])
		if positiveTime(p["delete_at"]) > 0 || stringValue(p["type"]) != "" {
			continue
		}
		author := authors[who]
		if author == nil {
			author = record{"username": "(unknown)", "display_name": "(unknown)"}
		}
		var root any
		if v := stringValue(p["root_id"]); v != "" {
			root = v
		}
		rows = append(rows, record{"post_id": id, "channel": c.channels[stringValue(p["channel_id"])], "author": author, "self": who == c.bot, "created_at": time.UnixMilli(positiveTime(p["create_at"])).UTC().Format(time.RFC3339), "permalink": c.site + "/" + c.slug + "/pl/" + id, "snippet": chatSnippet(stringValue(p["message"]), query), "thread_root_id": root})
	}
	return rows
}
func (c *toolChat) execute(w http.ResponseWriter, r *http.Request, b record) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var bundle chatBundle
	var team record
	if c.d.mmRead(ctx, c.token, "teams/name/"+c.slug, &team) != nil || !mmPostIDRe.MatchString(stringValue(team["id"])) {
		server.WriteError(w, 502, "resolve-team-not-found")
		return
	}
	teamPath := "teams/" + stringValue(team["id"])
	channel, query, scope, direction, from := "", "", "all_visible", "latest", ""
	limit := int(positiveTime(b["limit"]))
	search := r.URL.Path == "/agent/chat-search"
	if search {
		query = strings.TrimSpace(stringValue(b["query"]))
		if len([]rune(query)) < 2 {
			server.WriteError(w, 400, "invalid_query")
			return
		}
		if limit < 1 {
			limit = 10
		}
		limit = min(limit, 20)
		params := record{"terms": query, "is_or_search": false, "include_deleted_channels": false, "page": 0, "per_page": 100}
		if b["scope"] == "current_channel" {
			scope = "current_channel"
			channel = stringValue(b["currentChannelId"])
			if !mmPostIDRe.MatchString(channel) {
				server.WriteError(w, 400, "scope-no-channel")
				return
			}
			ch := c.channel(ctx, channel)
			if ch == nil {
				server.WriteError(w, 403, "channel-forbidden")
				return
			}
			params["terms"] = query + " in:" + stringValue(ch["name"])
			params["per_page"] = limit
		}
		if c.d.mmCall(ctx, c.token, teamPath+"/posts/search", params, &bundle) != nil {
			server.WriteError(w, 502, "mm-error")
			return
		}
	} else {
		if limit < 1 {
			limit = 25
		}
		limit = min(limit, 50)
		channel = stringValue(b["channel"])
		if channel == "" {
			channel = stringValue(b["currentChannelId"])
		}
		if channel == "" {
			server.WriteError(w, 400, "param-missing-channel")
			return
		}
		if !mmPostIDRe.MatchString(channel) {
			var ch record
			if !chatName.MatchString(channel) || c.d.mmRead(ctx, c.token, teamPath+"/channels/name/"+channel, &ch) != nil {
				server.WriteError(w, 502, "resolve-channel-not-found")
				return
			}
			channel = stringValue(ch["id"])
		}
		if c.channel(ctx, channel) == nil {
			server.WriteError(w, 403, "channel-forbidden")
			return
		}
		if v := stringValue(b["direction"]); v != "" {
			direction = v
		}
		path, reason := historyEndpoint(channel, c.bot, direction, stringValue(b["cursor"]), limit)
		if reason != "" {
			server.WriteError(w, 400, reason)
			return
		}
		token := c.token
		if direction == "unread" {
			token = c.unread
		}
		if c.d.mmRead(ctx, token, path, &bundle) != nil {
			server.WriteError(w, 502, "mm-error")
			return
		}
		if name := strings.TrimPrefix(stringValue(b["fromUsername"]), "@"); name != "" {
			var user record
			if !chatName.MatchString(name) || c.d.mmRead(ctx, c.token, "users/username/"+name, &user) != nil || !mmPostIDRe.MatchString(stringValue(user["id"])) {
				bundle.Order = nil
			} else {
				from = stringValue(user["id"])
			}
		}
		slices.Reverse(bundle.Order)
	}
	posts := []record{}
	for _, id := range bundle.Order {
		p := bundle.Posts[id]
		ch := stringValue(p["channel_id"])
		if !mmPostIDRe.MatchString(id) || p["id"] != id || channel != "" && ch != channel || from != "" && p["user_id"] != from || c.channel(ctx, ch) == nil {
			continue
		}
		posts = append(posts, p)
		if search && len(posts) == limit {
			break
		}
	}
	messages := c.shape(ctx, posts, query)
	took := time.Since(started).Milliseconds()
	if search {
		server.WriteJSON(w, 200, record{"results": messages, "query_echo": query, "scope": scope, "total_returned": len(messages), "took_ms": took})
		return
	}
	var next, prev any
	if len(posts) > 0 {
		next = posts[0]["id"]
		prev = posts[len(posts)-1]["id"]
	}
	more := len(posts) >= limit
	if bundle.More != nil {
		more = *bundle.More
	}
	server.WriteJSON(w, 200, record{"messages": messages, "channel_echo": c.channels[channel], "direction": direction, "next_cursor": next, "prev_cursor": prev, "has_more": more, "took_ms": took})
}
