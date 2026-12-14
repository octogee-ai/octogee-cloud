package publicroutes

import (
	"bytes"
	"context"
	"encoding/json"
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

type cachedMMCreds struct {
	token     string
	userID    string
	expiresAt time.Time
}

type MMCredsCache struct {
	mu      sync.Mutex
	entries map[string]cachedMMCreds
	order   []string
	now     func() time.Time
}

func NewMMCredsCache(now func() time.Time) *MMCredsCache {
	if now == nil {
		now = time.Now
	}
	return &MMCredsCache{
		entries: make(map[string]cachedMMCreds),
		now:     now,
	}
}

func (c *MMCredsCache) Get(uid string) (string, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[uid]
	if !ok {
		return "", "", false
	}
	if !e.expiresAt.After(c.now()) {
		delete(c.entries, uid)
		return "", "", false
	}
	return e.token, e.userID, true
}

func (c *MMCredsCache) Set(uid, token, userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, exists := c.entries[uid]; !exists && len(c.entries) >= mmCredsCacheMax {
		for k, v := range c.entries {
			if !v.expiresAt.After(now) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= mmCredsCacheMax && len(c.order) > 0 {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
	}
	if _, exists := c.entries[uid]; !exists {
		c.order = append(c.order, uid)
	}
	c.entries[uid] = cachedMMCreds{
		token:     token,
		userID:    userID,
		expiresAt: now.Add(mmCredsCacheTTL),
	}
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

type MattermostProxyDeps struct {
	ActivityScope func(context.Context, string, string, string) (map[string]any, error)
	Store         MattermostProxyStore
	VerifyToken   middleware.TokenVerifier
	MMInternalURL string
	APIPublicURL  string
	HTTPClient    *http.Client
	CredsCache    *MMCredsCache
	MintLimiter   *middleware.RateLimiter
	Logger        *servicelogger.Logger
	OnPostCreated func(status int, body []byte)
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
		capture := deps.OnPostCreated != nil && r.Method == http.MethodPost && reqPath == "/api/v4/posts"
		if capture {
			upReq.Header.Del("Accept-Encoding")
		}

		upResp, err := client.Do(upReq)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost upstream unavailable")
			return
		}
		defer upResp.Body.Close()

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
		if !overflow {
			deps.OnPostCreated(upResp.StatusCode, capBuf.Bytes())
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
