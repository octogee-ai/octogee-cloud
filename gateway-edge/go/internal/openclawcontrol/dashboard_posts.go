package openclawcontrol

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var errDashboardPosts = errors.New("channel transcript unavailable")
var errDashboardBudget = errors.New("channel transcript exceeds the read budget")

const dashboardPageSize = 50
const dashboardPostLimit = 20000
const dashboardSeekLimit = 1 << 20
const dashboardByteLimit = 8 << 20
const dashboardScanTime = 3 * time.Second

type dashboardPost struct {
	ID      string                     `json:"id"`
	Channel string                     `json:"channel_id"`
	User    string                     `json:"user_id"`
	Root    string                     `json:"root_id"`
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
	Order []string                   `json:"order"`
	Posts map[string]json.RawMessage `json:"posts"`
}

func decodeDashboardPost(raw json.RawMessage, id, channel string) (dashboardPost, error) {
	var fields map[string]json.RawMessage
	var p dashboardPost
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &p) != nil || p.ID != id || p.Channel != channel || !dashboardMMID.MatchString(id) || !dashboardMMID.MatchString(p.User) || p.Root != "" && !dashboardMMID.MatchString(p.Root) || p.Props == nil {
		return p, errDashboardPosts
	}
	for _, key := range []string{"root_id", "type", "message", "create_at", "update_at", "edit_at", "delete_at"} {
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

// Load posts by ID, then every post that a receipt among them names.
func (a *dashboardAccess) receiptPosts(ctx context.Context, client *http.Client, base *url.URL, r *dashboardHistoryRequest, posts map[string]dashboardPost, ids []string, remaining int) (int, error) {
	used, err := a.lookup(ctx, client, base, r.route.channel, posts, ids, remaining)
	if err != nil {
		return 0, err
	}
	var named []string
	for _, id := range ids {
		if c, ok := r.validCommit(posts[id], a.agentMMID); ok {
			named = append(append(named, c.InputPostID, c.MainRootPostID), c.Answer.PostIDs...)
		}
	}
	more, err := a.lookup(ctx, client, base, r.route.channel, posts, named, remaining-used)
	return used + more, err
}

func (a *dashboardAccess) lookup(ctx context.Context, client *http.Client, base *url.URL, channel string, posts map[string]dashboardPost, ids []string, remaining int) (int, error) {
	missing := map[string]bool{}
	for _, id := range ids {
		if _, known := posts[id]; !known {
			missing[id] = true
		}
	}
	used := 0
	for batch := range slices.Chunk(slices.Collect(maps.Keys(missing)), 1000) {
		payload, _ := json.Marshal(batch)
		status, body, err := a.fetch(ctx, client, http.MethodPost, base.JoinPath("api/v4/posts/ids").String(), bytes.NewReader(payload), remaining-used)
		if err != nil {
			return 0, err
		}
		if status == http.StatusNotFound {
			continue
		}
		var found []json.RawMessage
		if status != http.StatusOK || json.Unmarshal(body, &found) != nil {
			return 0, errDashboardPosts
		}
		used += len(body)
		for _, raw := range found {
			var post struct{ ID string }
			if json.Unmarshal(raw, &post) != nil || !missing[post.ID] {
				return 0, errDashboardPosts
			}
			if posts[post.ID], err = decodeDashboardPost(raw, post.ID, channel); err != nil {
				return 0, err
			}
		}
	}
	return used, nil
}

func (a *dashboardAccess) fetch(ctx context.Context, client *http.Client, method, endpoint string, payload io.Reader, remaining int) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, payload)
	if err != nil {
		return 0, nil, errDashboardPosts
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, errDashboardPosts
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(remaining)+1))
	if len(body) > remaining {
		return 0, nil, errDashboardBudget
	}
	if err != nil {
		return 0, nil, errDashboardPosts
	}
	return resp.StatusCode, body, nil
}

func (a *dashboardAccess) page(ctx context.Context, client *http.Client, base *url.URL, channel string, q url.Values, remaining int) (dashboardPostPage, int, error) {
	var page dashboardPostPage
	endpoint := base.JoinPath("api/v4/channels", channel, "posts")
	endpoint.RawQuery = q.Encode()
	status, body, err := a.fetch(ctx, client, http.MethodGet, endpoint.String(), nil, remaining)
	if err != nil {
		return page, 0, err
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil || page.Order == nil || len(page.Order) > dashboardPageSize || page.Posts == nil {
		return page, 0, errDashboardPosts
	}
	return page, len(body), nil
}

type dashboardScan struct {
	messages      []dashboardMessage
	posts         map[string]dashboardPost
	listed        map[string]bool
	start         string
	receiptAnchor string
	oldest        int64
	unscannedFrom int64
	more          bool
}

func (s *dashboardScan) newerThan(timestamp int64) string {
	anchor, created := s.start, int64(math.MaxInt64)
	for id := range s.listed {
		if at := s.posts[id].Created; at > timestamp && at < created {
			anchor, created = id, at
		}
	}
	return anchor
}

// A later page may have to skip threads, so give it the receipts whose live
// human turn or answer parts it has yet to reach.
func (s *dashboardScan) openReceipts(r *dashboardHistoryRequest, agent string, timestamp int64) []string {
	var open []string
	for id, p := range s.posts {
		c, ok := r.validCommit(p, agent)
		if !ok {
			continue
		}
		if input := s.posts[c.InputPostID]; input.ID != "" && input.Created <= timestamp ||
			slices.ContainsFunc(c.Answer.PostIDs, func(pid string) bool {
				part := s.posts[pid]
				return part.ID != "" && part.Created <= timestamp
			}) {
			open = append(open, id)
		}
	}
	return open
}

// Skip posts that the native transcript already covers. Probe single posts by
// offset and keep the oldest one found after the boundary.
func (a *dashboardAccess) seek(ctx context.Context, client *http.Client, base *url.URL, channel string, boundary int64) (string, int64, error) {
	anchor, created := "", int64(0)
	covered := func(offset int) (bool, error) {
		page, _, err := a.page(ctx, client, base, channel, url.Values{"per_page": {"1"}, "page": {strconv.Itoa(offset)}, "skipFetchThreads": {"true"}}, dashboardByteLimit)
		if err != nil || len(page.Order) == 0 {
			return false, err
		}
		post, err := decodeDashboardPost(page.Posts[page.Order[0]], page.Order[0], channel)
		if err != nil || post.Created <= boundary {
			return false, err
		}
		anchor, created = post.ID, post.Created
		return true, nil
	}
	low, high := 0, dashboardPageSize
	for high < dashboardSeekLimit {
		ok, err := covered(high)
		if err != nil {
			return "", 0, err
		}
		if !ok {
			break
		}
		low, high = high, 2*high
	}
	for high-low > dashboardPageSize {
		middle := (low + high) / 2
		ok, err := covered(middle)
		if err != nil {
			return "", 0, err
		}
		if ok {
			low = middle
		} else {
			high = middle
		}
	}
	return anchor, created, nil
}

// Collect answer receipts that seek skipped so a thread-skipping scan still
// joins or withholds early answer parts below the native boundary. Pause and
// resume through receiptAnchor when skipped posts exceed one request's budget.
func (a *dashboardAccess) collectReceipts(ctx context.Context, client *http.Client, base *url.URL, r *dashboardHistoryRequest, posts map[string]dashboardPost, startAnchor string, since int64, remaining int, deadline time.Time) (int, string, bool, error) {
	before, offset, used := startAnchor, 0, 0
	listed := map[string]int64{}
	oldest := int64(math.MaxInt64)
	for {
		q := url.Values{"per_page": {strconv.Itoa(dashboardPageSize)}, "page": {strconv.Itoa(offset)}, "skipFetchThreads": {"true"}}
		if before != "" {
			q.Set("before", before)
		}
		page, n, err := a.page(ctx, client, base, r.route.channel, q, remaining-used)
		if errors.Is(err, errDashboardBudget) && len(listed) > 0 {
			break
		}
		if err != nil {
			return 0, "", false, err
		}
		used += n
		known := len(listed)
		pageIDs := map[string]bool{}
		pagePosts := make(map[string]dashboardPost, len(page.Order))
		pageOldest := int64(math.MaxInt64)
		var pageReceipts []string
		for _, id := range page.Order {
			if page.Posts[id] == nil || pageIDs[id] {
				return 0, "", false, errDashboardPosts
			}
			post, err := decodeDashboardPost(page.Posts[id], id, r.route.channel)
			if err != nil {
				return 0, "", false, err
			}
			pageIDs[id], pagePosts[id] = true, post
			pageOldest = min(pageOldest, post.Created)
			if _, ok := r.validCommit(post, a.agentMMID); ok {
				if prev, exists := posts[id]; !exists || post.Updated > prev.Updated {
					posts[id] = post
				}
				pageReceipts = append(pageReceipts, id)
			}
		}
		if len(pageReceipts) > 0 {
			more, err := a.receiptPosts(ctx, client, base, r, posts, pageReceipts, remaining-used)
			if errors.Is(err, errDashboardBudget) && len(listed) > 0 {
				break
			}
			if err != nil {
				return 0, "", false, err
			}
			used += more
		}
		for id, post := range pagePosts {
			listed[id] = post.Created
		}
		oldest = min(oldest, pageOldest)
		if len(page.Order) < dashboardPageSize || oldest < since {
			return used, "", true, nil
		}
		if len(listed) == known {
			return 0, "", false, errDashboardPosts
		}
		if len(listed) >= dashboardPostLimit || time.Now().After(deadline) {
			break
		}
		offset++
		for _, id := range slices.Backward(page.Order) {
			if pagePosts[id].Created > pageOldest {
				before, offset = id, 0
				break
			}
		}
	}
	nextAnchor, created := startAnchor, int64(math.MaxInt64)
	for id, at := range listed {
		if at > oldest && at < created {
			nextAnchor, created = id, at
		}
	}
	if nextAnchor == "" || nextAnchor == startAnchor {
		return 0, "", false, errDashboardPosts
	}
	return used, nextAnchor, false, nil
}

// Mattermost returns every live post in a listed post's thread, so an absent
// dependency was deleted. Its before parameter skips posts that share the
// anchor's create time, so anchor on the oldest strictly newer post instead.
// If whole threads exhaust the budget before the scan passes the boundary, scan
// again without them and look up the posts each answer receipt names.
func (a *dashboardAccess) readEarlier(ctx context.Context, client *http.Client, base *url.URL, r *dashboardHistoryRequest) (*dashboardScan, error) {
	deadline := time.Now().Add(dashboardScanTime)
	if parentDeadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(parentDeadline)
		reserved := parentDeadline.Add(-time.Second)
		if remaining <= 2*time.Second {
			reserved = time.Now().Add(remaining / 2)
		}
		if reserved.Before(deadline) {
			deadline = reserved
		}
	}
	start, unscannedFrom := r.anchor, r.unscannedFrom
	if start == "" {
		var err error
		if start, unscannedFrom, err = a.seek(ctx, client, base, r.route.channel, r.before.timestamp); err != nil {
			return nil, err
		}
	}
	if r.receiptAnchor != "" {
		return a.scan(ctx, client, base, r, start, unscannedFrom, true, deadline)
	}
	scan, err := a.scan(ctx, client, base, r, start, unscannedFrom, false, deadline)
	if errors.Is(err, errDashboardBudget) {
		return a.scan(ctx, client, base, r, start, unscannedFrom, true, deadline)
	}
	return scan, err
}

func (a *dashboardAccess) scan(ctx context.Context, client *http.Client, base *url.URL, r *dashboardHistoryRequest, start string, unscannedFrom int64, skipThreads bool, deadline time.Time) (*dashboardScan, error) {
	scan := &dashboardScan{posts: map[string]dashboardPost{}, listed: map[string]bool{}, start: start, unscannedFrom: unscannedFrom}
	finishedReceipts := false
	advanced := func() bool {
		return len(scan.listed) > 0 && (scan.oldest+1 < r.before.timestamp || len(r.project(scan.posts, a.agentMMID, scan.oldest)) > 0) || finishedReceipts
	}
	before, offset := scan.start, 0
	remaining := dashboardByteLimit
	used, err := a.receiptPosts(ctx, client, base, r, scan.posts, r.receipts, remaining)
	if err != nil {
		return nil, err
	}
	remaining -= used
	if skipThreads && unscannedFrom > 0 {
		n, nextAnchor, done, err := a.collectReceipts(ctx, client, base, r, scan.posts, r.receiptAnchor, unscannedFrom, remaining, deadline)
		if err != nil {
			return nil, err
		}
		remaining -= n
		if !done {
			scan.receiptAnchor = nextAnchor
			scan.more = true
			scan.messages = []dashboardMessage{}
			return scan, nil
		}
		scan.unscannedFrom = 0
		finishedReceipts = true
	}
	nextProjection := dashboardPageSize
	for {
		q := url.Values{"per_page": {strconv.Itoa(dashboardPageSize)}, "page": {strconv.Itoa(offset)}}
		if before != "" {
			q.Set("before", before)
		}
		if skipThreads {
			q.Set("skipFetchThreads", "true")
		}
		page, used, err := a.page(ctx, client, base, r.route.channel, q, remaining)
		if errors.Is(err, errDashboardBudget) && advanced() {
			break
		}
		if err != nil {
			return nil, err
		}
		remaining -= used
		for id, raw := range page.Posts {
			post, err := decodeDashboardPost(raw, id, r.route.channel)
			if err != nil {
				return nil, err
			}
			if prev, ok := scan.posts[id]; !ok || post.Updated > prev.Updated {
				scan.posts[id] = post
			}
		}
		if skipThreads {
			used, err := a.receiptPosts(ctx, client, base, r, scan.posts, page.Order, remaining)
			if errors.Is(err, errDashboardBudget) && advanced() {
				break
			}
			if err != nil {
				return nil, err
			}
			remaining -= used
			var roots []string
			for _, id := range page.Order {
				if p := scan.posts[id]; p.Root != "" && !p.internal() {
					roots = append(roots, p.Root)
				}
			}
			used, err = a.lookup(ctx, client, base, r.route.channel, scan.posts, roots, remaining)
			if errors.Is(err, errDashboardBudget) && advanced() {
				break
			}
			if err != nil {
				return nil, err
			}
			remaining -= used
		} else {
			threads := map[string]bool{}
			for _, id := range page.Order {
				threads[scan.posts[id].Root] = true
			}
			delete(threads, "")
			maps.DeleteFunc(scan.posts, func(id string, p dashboardPost) bool {
				return page.Posts[id] == nil && (threads[p.Root] || threads[id])
			})
		}
		known := len(scan.listed)
		pageIDs := map[string]bool{}
		oldest := int64(math.MaxInt64)
		for _, id := range page.Order {
			if page.Posts[id] == nil || pageIDs[id] {
				return nil, errDashboardPosts
			}
			pageIDs[id], scan.listed[id] = true, true
			oldest = min(oldest, scan.posts[id].Created)
		}
		if len(page.Order) < dashboardPageSize {
			scan.messages = r.project(scan.posts, a.agentMMID, -1)
			return scan, nil
		}
		if len(scan.listed) == known {
			return nil, errDashboardPosts
		}
		scan.oldest = oldest
		if len(scan.listed) >= dashboardPostLimit || time.Now().After(deadline) {
			break
		}
		if len(scan.listed) >= nextProjection {
			if len(r.project(scan.posts, a.agentMMID, oldest)) > r.limit {
				break
			}
			nextProjection = 2 * len(scan.listed)
		}
		offset++
		for _, id := range slices.Backward(page.Order) {
			if scan.posts[id].Created > oldest {
				before, offset = id, 0
				break
			}
		}
	}
	scan.more = true
	if len(scan.listed) > 0 {
		scan.messages = r.project(scan.posts, a.agentMMID, scan.oldest)
	} else {
		scan.messages = []dashboardMessage{}
	}
	if !advanced() {
		return nil, errDashboardPosts
	}
	return scan, nil
}

type dashboardMessage struct {
	author    string
	Role      string              `json:"role"`
	Content   []map[string]string `json:"content"`
	Timestamp int64               `json:"timestamp"`
	Metadata  struct {
		ID             string `json:"id"`
		RunID          string `json:"runId"`
		IdempotencyKey string `json:"idempotencyKey,omitempty"`
		SenderName     string `json:"senderName,omitempty"`
		TurnBoundary   bool   `json:"turnBoundary,omitempty"`
		Truncated      bool   `json:"truncated,omitempty"`
		Reason         string `json:"reason,omitempty"`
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

type historyPosition struct {
	timestamp int64
	assistant bool
	postID    string
}

func (m dashboardMessage) position() historyPosition {
	return historyPosition{m.Timestamp, m.Role == "assistant", m.Metadata.ID}
}

func (a historyPosition) compare(b historyPosition) int {
	if a.timestamp == b.timestamp && a.assistant != b.assistant {
		if b.assistant {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(a.timestamp, b.timestamp), strings.Compare(a.postID, b.postID))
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
	}
	return m
}

// OpenClaw marks a message that does not fit its history response the same way.
func (m *dashboardMessage) omit() {
	m.Content = []map[string]string{{"type": "text", "text": "[chat.history omitted: message too large]"}}
	m.Metadata.Truncated, m.Metadata.Reason = true, "oversized"
}

func validHistoryRun(s string) bool {
	return s != "" && len(s) <= 256 && strings.TrimSpace(s) == s && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r >= 127 && r <= 159 }) < 0
}

func (r *dashboardHistoryRequest) recordedNatively(id string) bool {
	if len(r.nativeTurns) == 0 {
		return false
	}
	account := strings.TrimPrefix(r.route.agent, "octogee-")
	if strings.Contains(account, "-proj-") {
		account = strings.TrimSuffix(account, "-coach")
	}
	raw, _ := json.Marshal([]string{"mattermost", strings.ToLower(account), "channel:" + r.route.channel, id})
	return r.nativeTurns[fmt.Sprintf("channel-user:v1:%x", sha256.Sum256(raw))]
}

func (r *dashboardHistoryRequest) project(posts map[string]dashboardPost, agent string, after int64) []dashboardMessage {
	messages, consumed := r.answers(posts, agent)
	for id, p := range posts {
		if p.Deleted != 0 || p.Type != "" || consumed[id] {
			continue
		}
		if p.Root != "" {
			root, ok := posts[p.Root]
			if !ok || root.Root != "" || root.Deleted != 0 || root.Type != "" || root.User == agent && root.internal() {
				continue
			}
		}
		if p.User != agent {
			if !r.recordedNatively(p.ID) {
				messages = append(messages, p.message("user", p.text(""), p.ID))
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
	messages = slices.DeleteFunc(messages, func(m dashboardMessage) bool {
		return m.Timestamp <= after || m.position().compare(r.before) >= 0
	})
	slices.SortFunc(messages, func(a, b dashboardMessage) int { return a.position().compare(b.position()) })
	return messages
}

func (p dashboardPost) internal() bool {
	var props map[string]any
	if raw, ok := p.Props["octogee"]; ok && json.Unmarshal(raw, &props) != nil {
		return true
	}
	return p.Message == "Answer committed" || props["projectionKind"] == "activity" || props["itemId"] != nil || props["kind"] != nil || props["toolCallId"] != nil
}
