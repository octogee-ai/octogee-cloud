package openclawcontrol

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Each socket holds opaque, short-lived continuations. No user-controlled
// session id, timestamp or post id is trusted as the transcript boundary.
const dashboardCursorPrefix = "mattermost-history:v2:"
const dashboardNativeRefreshLimit = 100

type dashboardCursor struct {
	key, sessionID, anchor, receiptAnchor string
	before                                historyPosition
	unscannedFrom                         int64
	receipts                              []string
	expires                               time.Time
}

type nativeRange struct{ oldest, newest int64 }

func mergeNativeRanges(ranges []nativeRange, add nativeRange) []nativeRange {
	ranges = append(ranges, add)
	slices.SortFunc(ranges, func(a, b nativeRange) int {
		return cmp.Or(cmp.Compare(a.oldest, b.oldest), cmp.Compare(a.newest, b.newest))
	})
	out := ranges[:1]
	for _, r := range ranges[1:] {
		last := &out[len(out)-1]
		if r.oldest == -1 || r.oldest < last.newest {
			last.newest = max(last.newest, r.newest)
		} else {
			out = append(out, r)
		}
	}
	return out
}

type nativeTranscript struct {
	sessionID string
	turns     map[string]bool
	oldest    int64
	ranges    []nativeRange
	cursors   map[string]int64
	used      time.Time
}

type dashboardHistory struct {
	mu      sync.Mutex
	order   []string
	cursors map[string]dashboardCursor
	native  map[string]*nativeTranscript
}

func (h *dashboardHistory) observe(r *dashboardHistoryRequest, sessionID string, messages []any, olderCursor string, truncated bool) (int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := h.native[r.key]
	if seen == nil || seen.sessionID != sessionID {
		if h.native == nil {
			h.native = map[string]*nativeTranscript{}
		}
		if seen == nil && len(h.native) >= 64 {
			stale := r.key
			for key, other := range h.native {
				if h.native[stale] == nil || other.used.Before(h.native[stale].used) {
					stale = key
				}
			}
			delete(h.native, stale)
		}
		seen = &nativeTranscript{sessionID: sessionID, turns: map[string]bool{}, oldest: math.MaxInt64, cursors: map[string]int64{}}
		h.native[r.key] = seen
	}
	seen.used = time.Now()
	oldest, newest := seen.add(messages)
	if olderCursor != "" && oldest != math.MaxInt64 {
		if len(seen.cursors) >= 64 {
			clear(seen.cursors)
		}
		seen.cursors[olderCursor] = oldest
	}
	span := nativeRange{oldest: oldest, newest: newest}
	if !truncated {
		span.oldest = -1
	}
	if r.nativeCursor != "" {
		if upper, ok := seen.cursors[r.nativeCursor]; ok {
			span.newest = max(span.newest, upper+1)
		}
	}
	if span.oldest != math.MaxInt64 {
		seen.ranges = mergeNativeRanges(seen.ranges, span)
	}
	if !r.first {
		oldest = seen.oldest
	}
	return oldest, oldest != math.MaxInt64
}

func (n *nativeTranscript) add(messages []any) (int64, int64) {
	oldest, newest := int64(math.MaxInt64), int64(-1)
	for _, raw := range messages {
		msg, _ := raw.(map[string]any)
		if ts := historyInt(msg["timestamp"], 0, 1<<53-1, -1); ts >= 0 {
			oldest = min(oldest, int64(ts))
			newest = max(newest, int64(ts))
		}
		meta, _ := msg["__openclaw"].(map[string]any)
		if id, _ := meta["idempotencyKey"].(string); msg["role"] == "user" && len(id) == len("channel-user:v1:")+64 && strings.HasPrefix(id, "channel-user:v1:") {
			n.turns[id] = true
		}
	}
	n.oldest = min(n.oldest, oldest)
	return oldest, newest
}

func (h *dashboardHistory) current(key, sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := h.native[key]
	return seen != nil && seen.sessionID == sessionID
}

func (h *dashboardHistory) recordedTurns(key, sessionID string, recent []any, truncated bool) (map[string]bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := h.native[key]
	if seen == nil || seen.sessionID != sessionID {
		return nil, false
	}
	if !truncated {
		_, newest := seen.add(recent)
		seen.ranges = []nativeRange{{-1, newest}}
		return maps.Clone(seen.turns), true
	}
	oldest, newest := int64(math.MaxInt64), int64(-1)
	for _, raw := range recent {
		msg, _ := raw.(map[string]any)
		if ts := historyInt(msg["timestamp"], 0, 1<<53-1, -1); ts >= 0 {
			oldest = min(oldest, int64(ts))
			newest = max(newest, int64(ts))
		}
	}
	if oldest == math.MaxInt64 {
		return nil, false
	}
	merged := mergeNativeRanges(slices.Clone(seen.ranges), nativeRange{oldest: oldest, newest: newest})
	if len(merged) != 1 {
		return nil, false
	}
	seen.add(recent)
	seen.ranges = merged
	return maps.Clone(seen.turns), true
}

func (h *dashboardHistory) remember(c dashboardCursor) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cursors == nil {
		h.cursors = map[string]dashboardCursor{}
	}
	if len(h.order) >= 64 {
		delete(h.cursors, h.order[0])
		h.order = h.order[1:]
	}
	c.expires = time.Now().Add(10 * time.Minute)
	id := dashboardCursorPrefix + newUUID()
	h.cursors[id] = c
	h.order = append(h.order, id)
	return id
}

type dashboardHistoryRequest struct {
	dashboardCursor
	subscription, older, first bool
	nativeCursor               string
	limit, maxBytes            int
	route                      dashboardChannelRow
	nativeTurns                map[string]bool
}

func historyInt(v any, min, max, fallback int) int {
	if v == nil {
		return fallback
	}
	n, ok := v.(float64)
	if !ok || n != math.Trunc(n) || n < float64(min) || n > float64(max) {
		return -1
	}
	return int(n)
}

func (h *dashboardHistory) prepare(method string, frame map[string]any) (*dashboardHistoryRequest, bool) {
	if method != "chat.history" && method != "chat.startup" && method != "sessions.messages.subscribe" {
		return nil, true
	}
	params, _ := frame["params"].(map[string]any)
	key, _ := params["sessionKey"].(string)
	sub := method == "sessions.messages.subscribe"
	if sub {
		if _, ok := params["initialHistory"].(map[string]any); !ok {
			return nil, true
		}
		key, _ = params["key"].(string)
	}
	token, _ := params["cursor"].(string)
	older := strings.HasPrefix(token, "mattermost-history:")
	route, ok := dashboardRoute(key)
	if !ok || len(key) > 512 {
		return nil, !older
	}
	req := &dashboardHistoryRequest{route: route, subscription: sub, older: older, first: token == "" && params["offset"] == nil && params["messageId"] == nil}
	req.key = key
	if !older {
		req.nativeCursor = token
		return req, true
	}
	h.mu.Lock()
	cursor, exists := h.cursors[token]
	h.mu.Unlock()
	if method != "chat.history" || !exists || cursor.key != key || !cursor.expires.After(time.Now()) {
		return nil, false
	}
	for k := range params {
		switch k {
		case "cursor", "sessionKey", "limit", "maxBytes", "agentId":
		case "toolResultMaxChars":
			if historyInt(params[k], 1, 500_000, -1) < 1 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	if agent, ok := params["agentId"]; ok && agent != route.agent {
		return nil, false
	}
	req.dashboardCursor = cursor
	req.limit = historyInt(params["limit"], 1, 1000, 800)
	req.maxBytes = historyInt(params["maxBytes"], 1, 1<<53-1, 8<<20)
	if req.limit < 1 || req.maxBytes < 1 {
		return nil, false
	}
	// Require a fresh successful native read under this same subject before
	// evaluating the platform grant. An edge cursor never goes to OpenClaw.
	// Read enough recent messages to find turns recorded since the last page.
	frame["params"] = map[string]any{"sessionKey": key, "limit": dashboardNativeRefreshLimit}
	return req, true
}

func nativeHistoryID(payload map[string]any) string {
	info, _ := payload["sessionInfo"].(map[string]any)
	id, _ := info["sessionId"].(string)
	if id == "" {
		id, _ = payload["sessionId"].(string)
	}
	return id
}

func (h *dashboardHistory) attach(req *dashboardHistoryRequest, payload map[string]any) {
	if req.subscription {
		initial, _ := payload["initialHistory"].(map[string]any)
		if initial["ok"] != true {
			return
		}
		payload, _ = initial["payload"].(map[string]any)
	}
	messages, ok := payload["messages"].([]any)
	if !ok || payload["kind"] != nil {
		return
	}
	if k, ok := payload["sessionKey"]; ok && k != req.key {
		return
	}
	sessionID := nativeHistoryID(payload)
	if len(sessionID) > 1024 {
		return
	}
	olderCursor, _ := payload["olderCursor"].(string)
	hasMore := payload["hasMore"] == true || olderCursor != ""
	oldest, known := h.observe(req, sessionID, messages, olderCursor, hasMore)
	if hasMore {
		return
	}
	if !known {
		if len(messages) > 0 {
			return
		}
		oldest = time.Now().UnixMilli()
	}
	c := dashboardCursor{key: req.key, sessionID: sessionID, before: historyPosition{timestamp: oldest}}
	payload["hasMore"] = true
	payload["olderCursor"] = h.remember(c)
	delete(payload, "completeSnapshot")
}

func historyFailure(id any) map[string]any {
	return map[string]any{"type": "res", "id": id, "ok": false, "error": map[string]any{"code": "UNAVAILABLE", "message": "Earlier channel history is unavailable"}}
}

func (h *dashboardHistory) restore(ctx context.Context, b *HTTPBroker, s Session, r *dashboardHistoryRequest, frame map[string]any) map[string]any {
	id := frame["id"]
	native, _ := frame["payload"].(map[string]any)
	recent, ok := native["messages"].([]any)
	if !ok || native["kind"] != nil || nativeHistoryID(native) != r.sessionID {
		return historyFailure(id)
	}
	if k, ok := native["sessionKey"]; ok && k != r.key {
		return historyFailure(id)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, base := b.dashboardClient()
	if client == nil {
		return historyFailure(id)
	}
	access, ok := b.authorizeDashboardChannel(ctx, client, base, s, r.route)
	if !ok {
		return historyFailure(id)
	}
	truncated := native["hasMore"] == true || native["olderCursor"] != nil && native["olderCursor"] != "" || len(recent) >= dashboardNativeRefreshLimit
	if r.nativeTurns, ok = h.recordedTurns(r.key, r.sessionID, recent, truncated); !ok {
		return historyFailure(id)
	}
	scan, err := access.readEarlier(ctx, client, base, r)
	if err != nil || ctx.Err() != nil {
		return historyFailure(id)
	}
	messages := scan.messages
	count := len(messages)
	from := max(0, count-r.limit)
	if err := b.labelDashboardAuthors(ctx, s, r.route.channel, messages[from:]); err != nil || ctx.Err() != nil {
		return historyFailure(id)
	}
	size := 1
	for i := count - 1; i >= from; i-- {
		raw, err := json.Marshal(messages[i])
		if err != nil {
			return historyFailure(id)
		}
		if len(raw)+2 > r.maxBytes {
			messages[i].omit()
			raw, _ = json.Marshal(messages[i])
		}
		size += len(raw) + 1
		if size > r.maxBytes && i < count-1 {
			from = i + 1
			break
		}
	}
	if !h.current(r.key, r.sessionID) {
		return historyFailure(id)
	}
	payload := map[string]any{"sessionKey": r.key, "messages": messages[from:], "hasMore": from > 0 || scan.more}
	if r.sessionID != "" {
		payload["sessionId"] = r.sessionID
	}
	if payload["hasMore"] == true {
		next := dashboardCursor{key: r.key, sessionID: r.sessionID, before: r.before}
		if from > 0 {
			next.before = messages[from].position()
		} else if len(scan.listed) > 0 && scan.oldest+1 < r.before.timestamp {
			next.before = historyPosition{timestamp: scan.oldest + 1}
		}
		next.anchor = scan.newerThan(next.before.timestamp)
		next.unscannedFrom = scan.unscannedFrom
		next.receiptAnchor = scan.receiptAnchor
		next.receipts = scan.openReceipts(r, access.agentMMID, next.before.timestamp)
		payload["olderCursor"] = h.remember(next)
	}
	return map[string]any{"id": id, "type": "res", "ok": true, "payload": payload}
}

var dashboardUsername = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Treat post display names and client-supplied metadata as untrusted. Use the
// broker's verified author, retaining no profile ID, avatar or user credentials.
func (b *HTTPBroker) labelDashboardAuthors(ctx context.Context, s Session, channel string, messages []dashboardMessage) error {
	names := map[string]string{}
	for i := len(messages) - 1; i >= 0; i-- {
		msg := &messages[i]
		if msg.Role != "user" {
			continue
		}
		name, ok := names[msg.author]
		if !ok {
			if len(names) >= 16 {
				continue
			}
			resp, err := b.post(ctx, "/internal/openclaw-control/profile", map[string]any{
				"gatewayId": s.GatewayID, "revisionId": s.RevisionID, "sessionId": s.SessionID,
				"channelId": channel, "postId": msg.Metadata.ID,
			})
			if err != nil {
				return errDashboardPosts
			}
			if resp.StatusCode == 204 {
				resp.Body.Close()
				name = "Mattermost user"
			} else {
				var profile struct {
					Author struct{ Username, MattermostUserID string }
				}
				if !readDashboardJSON(resp, &profile) || profile.Author.MattermostUserID != msg.author ||
					!dashboardUsername.MatchString(profile.Author.Username) || len(profile.Author.Username) > 128 {
					return errDashboardPosts
				}
				name = profile.Author.Username
			}
			names[msg.author] = name
		}
		msg.Metadata.SenderName = name
	}
	return nil
}
