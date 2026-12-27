package publicroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/sleepwake"
)

const (
	mmCredsCacheTTL      = 5 * time.Minute
	mmCredsCacheMax      = 5000
	mmProxyTimeout       = 30 * time.Second
	maxCapturedBodyBytes = 256 * 1024
)

var (
	mmUnsafePathRe = regexp.MustCompile(`(?i)(?://|\\|\.\.|%2f|%2e|%5c|%00|#)`)
	mmRouteID      = `[a-z0-9]{26}`
	mmRouteUserRef = `(?:me|` + mmRouteID + `)`
	mmRouteUser    = `[a-z0-9._-]+`
	mmRouteAction  = `[A-Za-z0-9._-]+`
	mmRouteEmoji   = `[A-Za-z0-9_+-]+`

	mmPostPatchPathRe  = regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `/patch$`)
	mmPostActionPathRe = regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `/actions/` + mmRouteAction + `$`)

	allowedMMRestRoutes = []struct {
		methods map[string]bool
		pattern *regexp.Regexp
	}{
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/me$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/me/teams$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/me/teams/` + mmRouteID + `/channels$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/me/teams/` + mmRouteID + `/channels/members$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/me/preferences$`)},
		{map[string]bool{"PUT": true}, regexp.MustCompile(`^/api/v4/users/` + mmRouteUserRef + `/preferences$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/users/` + mmRouteUserRef + `/preferences/delete$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/` + mmRouteID + `$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/username/` + mmRouteUser + `$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/users/ids$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/users/status/ids$`)},
		{map[string]bool{"GET": true, "PUT": true}, regexp.MustCompile(`^/api/v4/users/` + mmRouteUserRef + `/status$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/users/` + mmRouteUserRef + `/image$`)},
		{map[string]bool{"DELETE": true}, regexp.MustCompile(`^/api/v4/users/` + mmRouteUserRef + `/posts/` + mmRouteID + `/reactions/` + mmRouteEmoji + `$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/channels/direct$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/channels/` + mmRouteID + `/posts$`)},
		{map[string]bool{"GET": true, "DELETE": true}, regexp.MustCompile(`^/api/v4/channels/` + mmRouteID + `/members/` + mmRouteUserRef + `$`)},
		{map[string]bool{"PUT": true}, regexp.MustCompile(`^/api/v4/channels/` + mmRouteID + `/members/` + mmRouteUserRef + `/notify_props$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/channels/members/me/view$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/posts$`)},
		{map[string]bool{"GET": true, "DELETE": true}, regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `$`)},
		{map[string]bool{"PUT": true}, regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `/patch$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `/thread$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `/files/info$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/posts/` + mmRouteID + `/actions/` + mmRouteAction + `$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/files$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/files/` + mmRouteID + `(?:/(?:thumbnail|preview|info))?$`)},
		{map[string]bool{"POST": true}, regexp.MustCompile(`^/api/v4/reactions$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/emoji$`)},
		{map[string]bool{"GET": true}, regexp.MustCompile(`^/api/v4/emoji/` + mmRouteID + `/image$`)},
	}

	hopByHopHeaders = map[string]bool{
		"connection":          true,
		"keep-alive":          true,
		"proxy-authenticate":  true,
		"proxy-authorization": true,
		"te":                  true,
		"trailers":            true,
		"transfer-encoding":   true,
		"upgrade":             true,
		"host":                true,
	}
)

type MattermostProxyStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error)
	GetAgentIdentity(ctx context.Context, uid string) (map[string]any, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error)
	CreateGatewayTicket(ctx context.Context, ticket platformstate.GatewayTicket) error
}

type mmCredsOrderEntry struct {
	uid string
	gen uint64
}

type cachedMMCreds struct {
	token     string
	tokenHash [sha256.Size]byte
	userID    string
	gen       uint64
	expiresAt time.Time
}

type mmTokenInvalidationOrderEntry struct {
	tokenHash [sha256.Size]byte
	gen       uint64
}

type MMCredsCache struct {
	mu                     sync.Mutex
	entries                map[string]cachedMMCreds
	byTokenHash            map[[sha256.Size]byte]string
	order                  []mmCredsOrderEntry
	seq                    uint64
	invalidationSeq        uint64
	invalidatedAt          map[string]uint64
	invalidationOrder      []mmCredsOrderEntry
	invalidationFloor      uint64
	tokenInvalidatedAt     map[[sha256.Size]byte]uint64
	tokenInvalidationOrder []mmTokenInvalidationOrderEntry
	tokenInvalidationFloor uint64
	now                    func() time.Time
}

func NewMMCredsCache(now func() time.Time) *MMCredsCache {
	if now == nil {
		now = time.Now
	}
	return &MMCredsCache{
		entries:            make(map[string]cachedMMCreds),
		byTokenHash:        make(map[[sha256.Size]byte]string),
		invalidatedAt:      make(map[string]uint64),
		tokenInvalidatedAt: make(map[[sha256.Size]byte]uint64),
		now:                now,
	}
}

func (c *MMCredsCache) deleteLocked(uid string) {
	e, ok := c.entries[uid]
	if !ok {
		return
	}
	delete(c.entries, uid)
	if e.token != "" {
		if owner, exists := c.byTokenHash[e.tokenHash]; exists && owner == uid {
			delete(c.byTokenHash, e.tokenHash)
		}
	}
}

func (c *MMCredsCache) invalidatedAfterLocked(uid string, snapshotSeq uint64) bool {
	if gen, ok := c.invalidatedAt[uid]; ok {
		return gen > snapshotSeq
	}
	return c.invalidationFloor > snapshotSeq
}

func (c *MMCredsCache) tokenInvalidatedAfterLocked(digest [sha256.Size]byte, snapshotSeq uint64) bool {
	if gen, ok := c.tokenInvalidatedAt[digest]; ok {
		return gen > snapshotSeq
	}
	return c.tokenInvalidationFloor > snapshotSeq
}

func (c *MMCredsCache) InvalidationSeq() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.invalidationSeq
}

func (c *MMCredsCache) IsInvalidatedSince(uid string, snapshotSeq uint64) bool {
	if c == nil || uid == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.invalidatedAfterLocked(uid, snapshotSeq)
}

func (c *MMCredsCache) IsTokenInvalidatedSince(token string, snapshotSeq uint64) bool {
	if c == nil || token == "" {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokenInvalidatedAfterLocked(digest, snapshotSeq)
}

func (c *MMCredsCache) Get(uid string) (string, string, bool) {
	if c == nil || uid == "" {
		return "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[uid]
	if !ok {
		return "", "", false
	}
	if !e.expiresAt.After(c.now()) {
		c.deleteLocked(uid)
		return "", "", false
	}
	return e.token, e.userID, true
}

func (c *MMCredsCache) LookupByToken(token string) (string, string, bool) {
	if c == nil || token == "" {
		return "", "", false
	}
	digest := sha256.Sum256([]byte(token))
	c.mu.Lock()
	defer c.mu.Unlock()
	uid, ok := c.byTokenHash[digest]
	if !ok {
		return "", "", false
	}
	e, exists := c.entries[uid]
	if !exists {
		delete(c.byTokenHash, digest)
		return "", "", false
	}
	if !e.expiresAt.After(c.now()) {
		c.deleteLocked(uid)
		return "", "", false
	}
	if subtle.ConstantTimeCompare([]byte(e.token), []byte(token)) != 1 {
		return "", "", false
	}
	return uid, e.userID, true
}

func (c *MMCredsCache) setLocked(uid, token string, digest [sha256.Size]byte, userID string) {
	if c.entries == nil {
		c.entries = make(map[string]cachedMMCreds)
	}
	if c.byTokenHash == nil {
		c.byTokenHash = make(map[[sha256.Size]byte]string)
	}
	now := c.now()
	if old, exists := c.entries[uid]; exists {
		if old.token != "" && (token == "" || old.tokenHash != digest) {
			if owner, ok := c.byTokenHash[old.tokenHash]; ok && owner == uid {
				delete(c.byTokenHash, old.tokenHash)
			}
		}
	} else if len(c.entries) >= mmCredsCacheMax {
		for k, v := range c.entries {
			if !v.expiresAt.After(now) {
				c.deleteLocked(k)
			}
		}
		for len(c.entries) >= mmCredsCacheMax && len(c.order) > 0 {
			item := c.order[0]
			c.order[0] = mmCredsOrderEntry{}
			c.order = c.order[1:]
			if cur, ok := c.entries[item.uid]; !ok || cur.gen != item.gen {
				continue
			}
			c.deleteLocked(item.uid)
		}
	}
	c.seq++
	gen := c.seq
	c.entries[uid] = cachedMMCreds{
		token:     token,
		tokenHash: digest,
		userID:    userID,
		gen:       gen,
		expiresAt: now.Add(mmCredsCacheTTL),
	}
	if token != "" {
		c.byTokenHash[digest] = uid
	}
	c.order = append(c.order, mmCredsOrderEntry{uid: uid, gen: gen})
	if len(c.order) > mmCredsCacheMax*2 {
		compacted := make([]mmCredsOrderEntry, 0, len(c.entries))
		for _, item := range c.order {
			if cur, ok := c.entries[item.uid]; ok && cur.gen == item.gen {
				compacted = append(compacted, item)
			}
		}
		c.order = compacted
	}
}

func (c *MMCredsCache) Set(uid, token, userID string) {
	if c == nil || uid == "" {
		return
	}
	var digest [sha256.Size]byte
	if token != "" {
		digest = sha256.Sum256([]byte(token))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(uid, token, digest, userID)
}

func (c *MMCredsCache) SetIfUnchanged(uid, token, userID string, snapshotSeq uint64) bool {
	return c.SetIfUnchangedSince(uid, token, userID, snapshotSeq, snapshotSeq)
}

func (c *MMCredsCache) SetIfUnchangedSince(uid, token, userID string, uidSnapshotSeq, tokenSnapshotSeq uint64) bool {
	if c == nil || uid == "" {
		return true
	}
	var digest [sha256.Size]byte
	if token != "" {
		digest = sha256.Sum256([]byte(token))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalidatedAfterLocked(uid, uidSnapshotSeq) {
		return false
	}
	if token != "" && c.tokenInvalidatedAfterLocked(digest, tokenSnapshotSeq) {
		return false
	}
	c.setLocked(uid, token, digest, userID)
	return true
}

func (c *MMCredsCache) recordInvalidationLocked(uid string) {
	c.invalidationSeq++
	gen := c.invalidationSeq
	if c.invalidatedAt == nil {
		c.invalidatedAt = make(map[string]uint64)
	}
	c.invalidatedAt[uid] = gen
	c.invalidationOrder = append(c.invalidationOrder, mmCredsOrderEntry{uid: uid, gen: gen})
	for len(c.invalidatedAt) > mmCredsCacheMax && len(c.invalidationOrder) > 0 {
		oldest := c.invalidationOrder[0]
		c.invalidationOrder[0] = mmCredsOrderEntry{}
		c.invalidationOrder = c.invalidationOrder[1:]
		if cur, ok := c.invalidatedAt[oldest.uid]; !ok || cur != oldest.gen {
			continue
		}
		delete(c.invalidatedAt, oldest.uid)
		if oldest.gen > c.invalidationFloor {
			c.invalidationFloor = oldest.gen
		}
	}
	if len(c.invalidationOrder) > mmCredsCacheMax*2 {
		compacted := make([]mmCredsOrderEntry, 0, len(c.invalidatedAt))
		for _, item := range c.invalidationOrder {
			if cur, ok := c.invalidatedAt[item.uid]; ok && cur == item.gen {
				compacted = append(compacted, item)
			}
		}
		c.invalidationOrder = compacted
	}
}

func (c *MMCredsCache) recordTokenInvalidationLocked(digest [sha256.Size]byte) uint64 {
	c.invalidationSeq++
	gen := c.invalidationSeq
	if c.tokenInvalidatedAt == nil {
		c.tokenInvalidatedAt = make(map[[sha256.Size]byte]uint64)
	}
	c.tokenInvalidatedAt[digest] = gen
	c.tokenInvalidationOrder = append(c.tokenInvalidationOrder, mmTokenInvalidationOrderEntry{tokenHash: digest, gen: gen})
	for len(c.tokenInvalidatedAt) > mmCredsCacheMax && len(c.tokenInvalidationOrder) > 0 {
		oldest := c.tokenInvalidationOrder[0]
		c.tokenInvalidationOrder[0] = mmTokenInvalidationOrderEntry{}
		c.tokenInvalidationOrder = c.tokenInvalidationOrder[1:]
		if cur, ok := c.tokenInvalidatedAt[oldest.tokenHash]; !ok || cur != oldest.gen {
			continue
		}
		delete(c.tokenInvalidatedAt, oldest.tokenHash)
		if oldest.gen > c.tokenInvalidationFloor {
			c.tokenInvalidationFloor = oldest.gen
		}
	}
	if len(c.tokenInvalidationOrder) > mmCredsCacheMax*2 {
		compacted := make([]mmTokenInvalidationOrderEntry, 0, len(c.tokenInvalidatedAt))
		for _, item := range c.tokenInvalidationOrder {
			if cur, ok := c.tokenInvalidatedAt[item.tokenHash]; ok && cur == item.gen {
				compacted = append(compacted, item)
			}
		}
		c.tokenInvalidationOrder = compacted
	}
	return gen
}

func (c *MMCredsCache) InvalidateToken(token string) {
	if c == nil || token == "" {
		return
	}
	digest := sha256.Sum256([]byte(token))
	c.mu.Lock()
	defer c.mu.Unlock()
	if uid, ok := c.byTokenHash[digest]; ok {
		if e, exists := c.entries[uid]; exists && subtle.ConstantTimeCompare([]byte(e.token), []byte(token)) == 1 {
			c.deleteLocked(uid)
		} else {
			delete(c.byTokenHash, digest)
		}
	}
	c.recordTokenInvalidationLocked(digest)
}

func (c *MMCredsCache) EvictStaleToken(uid, token string, snapshotSeq uint64) (uint64, bool) {
	if c == nil || uid == "" {
		return snapshotSeq, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[uid]
	if !ok || subtle.ConstantTimeCompare([]byte(e.token), []byte(token)) != 1 {
		return snapshotSeq, false
	}
	tokenHash := e.tokenHash
	hasToken := e.token != ""
	alreadyRevoked := hasToken && c.tokenInvalidatedAfterLocked(tokenHash, snapshotSeq)
	c.deleteLocked(uid)
	if !hasToken {
		return snapshotSeq, true
	}
	gen := c.recordTokenInvalidationLocked(tokenHash)
	if alreadyRevoked {
		return snapshotSeq, true
	}
	return gen, true
}

func (c *MMCredsCache) DeleteIfToken(uid, token string) bool {
	if c == nil || uid == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[uid]
	if !ok {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(e.token), []byte(token)) != 1 {
		return false
	}
	tokenHash := e.tokenHash
	hasToken := e.token != ""
	c.deleteLocked(uid)
	c.recordInvalidationLocked(uid)
	if hasToken {
		c.recordTokenInvalidationLocked(tokenHash)
	}
	return true
}

func (c *MMCredsCache) Invalidate(uid string) {
	if c == nil || uid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteLocked(uid)
	c.recordInvalidationLocked(uid)
}

func (c *MMCredsCache) Delete(uid string) {
	c.Invalidate(uid)
}

func IsAllowedMMRestRequest(method, rawURL string) bool {
	if method == "" || rawURL == "" {
		return false
	}
	rawPath, _, _ := strings.Cut(rawURL, "?")
	if !strings.HasPrefix(rawPath, "/api/v4/") || mmUnsafePathRe.MatchString(rawPath) {
		return false
	}
	u, err := url.Parse(rawPath)
	if err != nil || u.Path != rawPath {
		return false
	}
	upper := strings.ToUpper(method)
	for _, route := range allowedMMRestRoutes {
		if route.methods[upper] && route.pattern.MatchString(rawPath) {
			return true
		}
	}
	return false
}

type MattermostSleepWakeStore interface {
	RecordMattermostWebhook(context.Context, string, time.Time, [32]byte) (int64, error)
	RecordMattermostWake(context.Context, string, time.Time) (int64, error)
	FindWorkspaceChannelByMattermostID(ctx context.Context, mmChannelID string) (*platformstate.WorkspaceChannel, error)
	FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
}

type MattermostProxyDeps struct {
	WakeObservations *MattermostWakeObservations
	ActivityScope    func(context.Context, string, string, string) (map[string]any, error)
	Store            MattermostProxyStore
	SleepWakeStore   MattermostSleepWakeStore
	SleepWaker       sleepwake.Waker
	VerifyToken      middleware.TokenVerifier
	MMInternalURL    string
	APIPublicURL     string
	HTTPClient       *http.Client
	CredsCache       *MMCredsCache
	MintLimiter      *middleware.RateLimiter
	Logger           *servicelogger.Logger
	OnPostCreated    func(status int, body []byte)
}

func NewMattermostMintHandler(deps MattermostProxyDeps) http.Handler {
	mux := http.NewServeMux()
	cache := deps.CredsCache
	if cache == nil {
		cache = NewMMCredsCache(nil)
	}
	apiPublic := strings.TrimSpace(deps.APIPublicURL)
	if apiPublic == "" {
		apiPublic = strings.TrimSpace(os.Getenv("API_PUBLIC_URL"))
	}

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiPublic == "" {
			if deps.Logger != nil {
				deps.Logger.Error("[mm-proxy] API_PUBLIC_URL unset — refusing to mint with empty mmUrl")
			}
			server.WriteError(w, http.StatusServiceUnavailable, "Chat service misconfigured")
			return
		}
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		rec, err := deps.Store.GetUser(r.Context(), user.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "Credential lookup unavailable")
			return
		}
		if rec == nil || !UserAllowsInteractive(rec) {
			server.WriteError(w, http.StatusForbidden, "Account inactive")
			return
		}
		if tok, uid, hit := cache.Get(user.UID); hit {
			server.WriteJSON(w, http.StatusOK, map[string]any{
				"mmUrl":    apiPublic,
				"mmToken":  tok,
				"mmUserId": uid,
			})
			return
		}
		sec, err := deps.Store.GetUserSecret(r.Context(), user.UID, "mattermost")
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "Credential lookup unavailable")
			return
		}
		var mmUserID string
		if rec.MattermostUserID != nil {
			mmUserID = *rec.MattermostUserID
		}
		var mmToken string
		if sec != nil && sec.Kind == "builder-mattermost" {
			mmToken = sec.PersonalToken
		}
		if mmUserID == "" || mmToken == "" {
			server.WriteError(w, http.StatusBadGateway, "Chat not provisioned")
			return
		}
		cache.Set(user.UID, mmToken, mmUserID)
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"mmUrl":    apiPublic,
			"mmToken":  mmToken,
			"mmUserId": mmUserID,
		})
	})

	wrapped := http.Handler(h)
	if deps.MintLimiter != nil {
		wrapped = deps.MintLimiter.Middleware("user", wrapped)
	}
	wrapped = middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, wrapped))
	mux.Handle("POST /", wrapped)
	return mux
}

func mattermostSpeculativeWakeReason(method, reqPath string) string {
	switch strings.ToUpper(method) {
	case http.MethodPost:
		if reqPath == "/api/v4/posts" || reqPath == "/api/v4/reactions" {
			return sleepwake.ReasonMattermostPost
		}
		if mmPostActionPathRe.MatchString(reqPath) {
			return sleepwake.ReasonMattermostCallback
		}
	case http.MethodPut:
		if mmPostPatchPathRe.MatchString(reqPath) {
			return sleepwake.ReasonMattermostPost
		}
	}
	return ""
}

func extractMattermostTokenFromRequest(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if parts := strings.SplitN(auth, " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
			if tok := strings.TrimSpace(parts[1]); tok != "" {
				return tok
			}
		}
	}
	if cookie, err := r.Cookie("MMAUTHTOKEN"); err == nil {
		return strings.TrimSpace(cookie.Value)
	}
	return ""
}

func extractMattermostWakeHints(body []byte, path string) (channelID, mmUserID string, event *mattermostWakeWebhookPayload) {
	if len(body) == 0 {
		return "", "", nil
	}
	var payload struct {
		ID        string `json:"id"`
		PostID    string `json:"post_id"`
		Created   int64  `json:"create_at"`
		Edited    int64  `json:"edit_at"`
		ChannelID string `json:"channel_id"`
		UserID    string `json:"user_id"`
		Update    *struct {
			ChannelID string `json:"channel_id"`
			UserID    string `json:"user_id"`
		} `json:"update"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", nil
	}
	channelID = strings.TrimSpace(payload.ChannelID)
	mmUserID = strings.TrimSpace(payload.UserID)
	if payload.Update != nil {
		if channelID == "" {
			channelID = strings.TrimSpace(payload.Update.ChannelID)
		}
		if mmUserID == "" {
			mmUserID = strings.TrimSpace(payload.Update.UserID)
		}
	}
	// Mattermost may deliver the webhook while this HTTP response is
	// still buffered. Correlate both paths using the original event.
	postID, kind, at := payload.ID, "posted", payload.Created
	switch {
	case path == "/api/v4/reactions":
		postID, kind = payload.PostID, "reaction_added"
	case mmPostPatchPathRe.MatchString(path):
		kind, at = "post_edited", payload.Edited
	case path != "/api/v4/posts":
		return channelID, mmUserID, nil
	}
	if channelID != "" && postID != "" && at > 0 {
		event = &mattermostWakeWebhookPayload{ChannelID: channelID, PostID: postID, Event: kind, OccurredAtMs: at}
	}
	return channelID, mmUserID, event
}

func resolveMattermostGatewayForWake(
	ctx context.Context,
	store MattermostSleepWakeStore,
	credsCache *MMCredsCache,
	channelID, mmUserID, mmToken string,
) (string, error) {
	if store == nil {
		return "", errors.New("Mattermost wake store unavailable")
	}
	// A lookup error is retryable. Only a completed lookup without a
	// mapping permits falling back to the authenticated posting user.
	if channelID != "" {
		ch, err := store.FindWorkspaceChannelByMattermostID(ctx, channelID)
		if err != nil {
			return "", err
		}
		if ch != nil && ch.Scope.WorkspaceSlug != "" {
			ws, err := store.GetWorkspace(ctx, ch.Scope.WorkspaceSlug)
			if err != nil {
				return "", err
			}
			if ws != nil && ws.OwnerUID != "" {
				owner, err := store.GetUser(ctx, ws.OwnerUID)
				if err != nil {
					return "", err
				}
				if owner != nil && owner.Gateway != nil && owner.Gateway.GatewayID != "" {
					return owner.Gateway.GatewayID, nil
				}
			}
		}
	}
	if mmUserID != "" {
		user, err := store.FindUserByMattermostUserID(ctx, mmUserID)
		if err != nil {
			return "", err
		}
		if user != nil && user.Gateway != nil && user.Gateway.GatewayID != "" {
			return user.Gateway.GatewayID, nil
		}
	}
	if mmToken != "" && credsCache != nil {
		if uid, _, ok := credsCache.LookupByToken(mmToken); ok && uid != "" {
			user, err := store.GetUser(ctx, uid)
			if err != nil {
				return "", err
			}
			if user != nil && user.Gateway != nil {
				return user.Gateway.GatewayID, nil
			}
		}
	}
	return "", nil
}

// The direct wake is an optimization. Apply the same cycle check as the
// durable write so an old webhook or queued proxy hint cannot bypass it.
func wakeGatewayIfSleeping(
	ctx context.Context,
	waker sleepwake.Waker,
	getSleepState func(context.Context, string) (*platformstate.GatewaySleepState, error),
	gatewayID, reason string,
	occurredAtMs int64,
	logger *servicelogger.Logger,
) bool {
	if waker == nil || gatewayID == "" || reason == "" {
		return false
	}
	if getSleepState != nil {
		state, err := getSleepState(ctx, gatewayID)
		if err != nil {
			if occurredAtMs > 0 {
				return false
			}
			if logger != nil {
				logger.Warn("[sleepwake] sleep state lookup failed; firing best-effort async wake", servicelogger.Fields{
					"gatewayId": gatewayID,
					"reason":    reason,
					"error":     err.Error(),
				})
			}
		} else if state == nil || state.SleepState == platformstate.SleepStateAwake ||
			(occurredAtMs > 0 && state.ReplayFromMs != nil && occurredAtMs < *state.ReplayFromMs) {
			return false
		}
	}
	if occurredAtMs > 0 {
		waker.WakeAsyncForEvent(gatewayID, reason, occurredAtMs)
	} else {
		waker.WakeAsync(gatewayID, reason)
	}
	return true
}

func NewMattermostRestProxyHandler(deps MattermostProxyDeps) http.Handler {
	mmInternal := strings.TrimRight(strings.TrimSpace(deps.MMInternalURL), "/")
	if mmInternal == "" {
		mmInternal = strings.TrimRight(strings.TrimSpace(os.Getenv("MM_INTERNAL_URL")), "/")
	}
	client := deps.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: mmProxyTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	sleepStore := deps.SleepWakeStore
	if sleepStore == nil && deps.Store != nil {
		sleepStore, _ = deps.Store.(MattermostSleepWakeStore)
	}
	// The signed webhook is independently retryable. Limit speculative proxy
	// work, including time spent waiting for a connection to platform state.
	wakeSlots := make(chan struct{}, 64)
	wakeQueue := make(chan struct{}, 256)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqPath := r.URL.Path
		if strings.HasPrefix(reqPath, "/api/mm/") {
			reqPath = "/api/v4/" + strings.TrimPrefix(reqPath, "/api/mm/")
		}
		reqURL := reqPath
		if r.URL.RawQuery != "" {
			reqURL += "?" + r.URL.RawQuery
		}
		if !IsAllowedMMRestRequest(r.Method, reqURL) {
			if deps.Logger != nil {
				deps.Logger.Warn("[mm-proxy] blocked disallowed Mattermost REST route", servicelogger.Fields{
					"method": r.Method,
					"path":   reqPath,
				})
			}
			server.WriteError(w, http.StatusForbidden, "Forbidden Mattermost API route")
			return
		}
		if mmInternal == "" {
			server.WriteError(w, http.StatusBadGateway, "Chat service misconfigured")
			return
		}
		target, err := url.Parse(mmInternal + reqURL)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Chat service misconfigured")
			return
		}

		var reqBody io.Reader
		if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
			reqBody = r.Body
		}
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), reqBody)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost upstream unavailable")
			return
		}
		for k, vals := range r.Header {
			if hopByHopHeaders[strings.ToLower(k)] {
				continue
			}
			for _, v := range vals {
				upReq.Header.Add(k, v)
			}
		}
		wantsPostObserver := deps.OnPostCreated != nil && r.Method == http.MethodPost && reqPath == "/api/v4/posts"
		wakeReason := mattermostSpeculativeWakeReason(r.Method, reqPath)
		wantsWake := sleepStore != nil && wakeReason != ""
		capture := wantsPostObserver || wantsWake
		if capture {
			upReq.Header.Del("Accept-Encoding")
		}
		var mmToken string
		if wantsWake {
			mmToken = extractMattermostTokenFromRequest(r)
		}

		upResp, err := client.Do(upReq)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost upstream unavailable")
			return
		}
		defer upResp.Body.Close()
		// Capture acceptance before streaming the response or waiting for a writer.
		observedAt := time.Now()

		for k, vals := range upResp.Header {
			// The API owns CORS for proxied requests. Mattermost may also
			// allow its direct clients, but browsers reject duplicate grants.
			name := strings.ToLower(k)
			if hopByHopHeaders[name] || strings.HasPrefix(name, "access-control-allow-") {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(upResp.StatusCode)
		if !capture {
			_, _ = io.Copy(w, upResp.Body)
			return
		}
		var capBuf bytes.Buffer
		overflow := false
		buf := make([]byte, 32*1024)
		for {
			n, rerr := upResp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				if !overflow {
					if capBuf.Len()+n > maxCapturedBodyBytes {
						overflow = true
						capBuf.Reset()
					} else {
						capBuf.Write(buf[:n])
					}
				}
			}
			if rerr != nil {
				break
			}
		}
		captured := capBuf.Bytes()
		if wantsPostObserver && !overflow {
			deps.OnPostCreated(upResp.StatusCode, captured)
		}
		if wantsWake && upResp.StatusCode >= http.StatusOK && upResp.StatusCode < http.StatusMultipleChoices {
			if overflow {
				captured = nil
			}
			channelID, mmUserID, event := extractMattermostWakeHints(captured, reqPath)
			// Use the server timestamp for identity only. Even a value
			// inside the HTTP round trip can be behind the replay boundary
			// because the clocks differ. Receipt of headers bounds acceptance
			// from above. An earlier durable webhook receipt always wins.
			select {
			case wakeQueue <- struct{}{}:
			default:
				if deps.Logger != nil {
					deps.Logger.Warn("[mm-proxy] speculative wake backlog full", servicelogger.Fields{"path": reqPath})
				}
				return
			}
			var finish finishWakeObservation
			if event != nil && deps.WakeObservations != nil {
				observedAt, finish = deps.WakeObservations.reserve(event.fingerprint(), observedAt, observedAt)
			}
			go func() {
				defer func() { <-wakeQueue }()
				wakeSlots <- struct{}{}
				defer func() { <-wakeSlots }()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				gwID, lookupErr := resolveMattermostGatewayForWake(ctx, sleepStore, deps.CredsCache, channelID, mmUserID, mmToken)
				if gwID == "" {
					if finish != nil {
						finish(time.Time{}, lookupErr != nil)
					}
					if lookupErr != nil && deps.Logger != nil {
						deps.Logger.Warn("[mm-proxy] wake gateway lookup failed")
					}
					return
				}
				var occurredAtMs int64
				var err error
				if event != nil {
					key := event.fingerprint()
					observedAt = deps.WakeObservations.earliest(key, observedAt)
					occurredAtMs, err = sleepStore.RecordMattermostWebhook(ctx, gwID, observedAt, key)
					if finish != nil {
						var saved time.Time
						if err == nil || occurredAtMs > 0 {
							saved = observedAt
						}
						finish(saved, err != nil)
					}
				} else {
					occurredAtMs, err = sleepStore.RecordMattermostWake(ctx, gwID, observedAt)
				}
				if err != nil {
					if deps.Logger != nil {
						deps.Logger.Warn("[mm-proxy] wake persistence failed", servicelogger.Fields{"gatewayId": gwID, "error": err.Error()})
					}
					if occurredAtMs <= 0 {
						return
					}
				}
				wakeGatewayIfSleeping(ctx, deps.SleepWaker, sleepStore.GetGatewaySleepState, gwID, wakeReason, occurredAtMs, deps.Logger)
			}()
		}
	})
}

// The browser interpolates this ID into the gateway WebSocket path.
var mmGatewayID = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,62}$")

func mmIdentityField(agent map[string]any, key string) any {
	if value, ok := agent[key].(string); ok && value != "" {
		return value
	}
	return nil
}

func NewMattermostTokenHandler(deps MattermostProxyDeps) http.Handler {
	mux := http.NewServeMux()
	apiPublic := strings.TrimSpace(deps.APIPublicURL)
	if apiPublic == "" {
		apiPublic = strings.TrimSpace(os.Getenv("API_PUBLIC_URL"))
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx := r.Context()
		rec, err := deps.Store.GetUser(ctx, user.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "lookup_failed")
			return
		}
		if !UserAllowsInteractive(rec) {
			server.WriteError(w, http.StatusForbidden, "Account inactive")
			return
		}
		account, err := deps.Store.GetUserAccount(ctx, user.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "lookup_failed")
			return
		}
		// Match getWorkspaceMmContext for accounts whose slug mirror is pending.
		var slug string
		if account != nil {
			slug = sessionValue(rec.Slug)
			if slug == "" {
				slug = account.Name
			}
			if slug == "" {
				slug = sessionValue(rec.WorkspaceID)
			}
		}
		mmUserID := sessionValue(rec.MattermostUserID)
		var dmChannelID string
		if slug != "" {
			ch, err := deps.Store.GetWorkspaceChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm")
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "lookup_failed")
				return
			}
			if ch != nil {
				dmChannelID = sessionValue(ch.MattermostChannelID)
			}
		}
		if mmUserID == "" || dmChannelID == "" {
			server.WriteJSON(w, http.StatusAccepted, map[string]any{
				"status":  "provisioning",
				"message": "Chat is being set up. Please try again in a few seconds.",
			})
			return
		}
		sec, err := deps.Store.GetUserSecret(ctx, user.UID, platformstate.UserMattermostSecretID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "lookup_failed")
			return
		}
		if sec == nil || sec.Kind != "builder-mattermost" || sec.PersonalToken == "" {
			server.WriteJSON(w, http.StatusAccepted, map[string]any{
				"status":  "provisioning",
				"message": "Chat credentials are being set up.",
			})
			return
		}
		agent, err := deps.Store.GetAgentIdentity(ctx, user.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "lookup_failed")
			return
		}
		var gwID string
		if rec.Gateway != nil && mmGatewayID.MatchString(rec.Gateway.GatewayID) {
			gwID = rec.Gateway.GatewayID
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"mmUserId":      mmUserID,
			"dmChannelId":   dmChannelID,
			"proxyUrl":      apiPublic,
			"gatewayId":     gwID,
			"coachMmUserId": mmIdentityField(agent, "mattermostUserId"),
			"coachName":     mmIdentityField(agent, "name"),
		})
	})
	mux.Handle("GET /token", middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, h)))
	return mux
}

var ticketMMID = regexp.MustCompile("^[a-z0-9]{26}$")

func NewOpenClawTicketHandler(deps MattermostProxyDeps) http.Handler {
	mux := http.NewServeMux()
	apiPublic := strings.TrimSpace(deps.APIPublicURL)
	if apiPublic == "" {
		apiPublic = strings.TrimSpace(os.Getenv("API_PUBLIC_URL"))
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil && r.ContentLength != 0 {
			server.WriteError(w, 400, "invalid_activity_channel")
			return
		}
		payload := map[string]any{}
		gwID := ""
		if len(body) > 0 {
			id, _ := body["channelId"].(string)
			root, hasRoot := body["threadRootPostId"].(string)
			_, provided := body["threadRootPostId"]
			if !ticketMMID.MatchString(id) || provided && (!hasRoot || !ticketMMID.MatchString(root)) || len(body) > 2 || len(body) == 2 && !provided {
				server.WriteError(w, 400, "invalid_activity_channel")
				return
			}
			if deps.ActivityScope == nil {
				server.WriteError(w, 503, "activity_unavailable")
				return
			}
			payload, err = deps.ActivityScope(r.Context(), user.UID, id, root)
			if err != nil {
				server.WriteError(w, 503, "activity_unavailable")
				return
			}
			gwID, _ = payload["gatewayId"].(string)
			if gwID == "" {
				server.WriteError(w, 403, "activity_channel_forbidden")
				return
			}
			delete(payload, "gatewayId")
		} else {
			rec, err := deps.Store.GetUser(r.Context(), user.UID)
			if err != nil {
				server.WriteError(w, 500, "lookup_failed")
				return
			}
			if rec != nil && rec.Gateway != nil && validGatewayIDRe.MatchString(rec.Gateway.GatewayID) {
				gwID = rec.Gateway.GatewayID
			}
		}
		ticketID := server.NewTicketID()
		expiresAt := time.Now().Add(30 * time.Second).UnixMilli()
		if err := deps.Store.CreateGatewayTicket(r.Context(), platformstate.GatewayTicket{
			TicketID:  ticketID,
			UID:       user.UID,
			GatewayID: gwID,
			ExpiresAt: expiresAt,
			Grant: map[string]any{
				"purpose": "openclaw-ws",
				"payload": payload,
			},
		}); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "ticket_create_failed")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		result := map[string]any{"wsTicket": ticketID, "proxyUrl": apiPublic, "gatewayId": gwID}
		if key, ok := payload["sessionKey"]; ok {
			result["sessionKey"] = key
		}
		server.WriteJSON(w, 200, result)
	})
	perUser := middleware.NewRateLimiter(60, time.Minute, map[string]any{"error": "Too many requests, please try again later."}, nil)
	mux.Handle("POST /ticket", middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, perUser.Middleware("user", h))))
	return mux
}

var _ = json.Marshal
