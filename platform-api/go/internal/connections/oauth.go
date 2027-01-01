package connections

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type provider struct {
	name, authorize, token string
	scopes                 []string
}

var connectorOAuth = map[string]provider{
	"github":    {"GitHub", "https://github.com/login/oauth/authorize", "https://github.com/login/oauth/access_token", []string{"repo"}},
	"google":    {"Google", "https://accounts.google.com/o/oauth2/v2/auth", "https://oauth2.googleapis.com/token", nil},
	"microsoft": {"Microsoft", "https://login.microsoftonline.com/common/oauth2/v2.0/authorize", "https://login.microsoftonline.com/common/oauth2/v2.0/token", []string{"Files.Read.All", "Mail.Read", "Mail.Send", "Calendars.Read", "Calendars.ReadWrite", "User.Read", "offline_access"}},
}

const (
	connectCSRFCookieSecure   = "__Host-octogee_connect_csrf"
	connectCSRFCookieLoopback = "octogee_connect_csrf"
	connectCSRFMaxAgeSeconds  = 600
	connectCSRFMaxValueLen    = 256
)

type connectState struct {
	UID       string `json:"uid"`
	Connector string `json:"connector"`
	ReturnURL string `json:"returnUrl"`
	Nonce     string `json:"nonce"`
	CSRFHash  string `json:"csrfHash"`
	ExpiresAt int64  `json:"expiresAt"`
}

func hashConnectCSRF(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func isPlainHTTPLoopback(r *http.Request) bool {
	if r.TLS != nil || strings.EqualFold(r.URL.Scheme, "https") {
		return false
	}
	if proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ","); strings.EqualFold(strings.TrimSpace(proto), "https") {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func connectCSRFCookieAttrs(r *http.Request) (name string, secure bool) {
	if isPlainHTTPLoopback(r) {
		return connectCSRFCookieLoopback, false
	}
	return connectCSRFCookieSecure, true
}

func setConnectCSRFCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	name, secure := connectCSRFCookieAttrs(r)
	cookie := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	}
	if maxAge < 0 {
		cookie.Expires = time.Unix(0, 0)
	}
	http.SetCookie(w, cookie)
}

func connectMAC(key, body string) string {
	h := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(h, body)
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
func (d Deps) readState(id, raw string) (connectState, bool) {
	key := d.config("CONNECT_STATE_SECRET")
	body, sig, ok := strings.Cut(raw, ".")
	var s connectState
	if !ok || key == "" || len(raw) > 8192 || !hmac.Equal([]byte(sig), []byte(connectMAC(key, body))) {
		return s, false
	}
	b, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(b, &s) != nil {
		return s, false
	}
	return s, s.UID != "" && s.Nonce != "" && s.CSRFHash != "" && s.Connector == id && s.ExpiresAt > d.Now().Unix()
}
func (d Deps) callbackURL(id string) string {
	if override := d.config(strings.ToUpper(id) + "_OAUTH_REDIRECT_URI"); override != "" {
		return override
	}
	base := d.config("API_PUBLIC_URL")
	if base == "" {
		base = "https://api.octogee.com"
	}
	return strings.TrimRight(base, "/") + "/api/connect/" + id + "/callback"
}
func (d Deps) returnURL(raw string) *url.URL {
	base, err := url.Parse(d.config("APP_URL"))
	if err != nil || base.Host == "" {
		base = &url.URL{Scheme: "https", Host: "octogee.com"}
	}
	destination := &url.URL{Scheme: base.Scheme, Host: base.Host, Path: "/dashboard"}
	target, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || target.User != nil || target.Opaque != "" || !strings.HasPrefix(target.Path, "/") || strings.HasPrefix(target.Path, "//") || strings.Contains(target.Path, "\\") {
		return destination
	}
	if target.IsAbs() || target.Host != "" {
		if target.Scheme != base.Scheme || !strings.EqualFold(target.Host, base.Host) {
			return destination
		}
	}
	destination.Path = target.Path
	destination.RawQuery = target.Query().Encode()
	destination.Fragment = target.Fragment
	return destination
}

func (d Deps) authURL(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	id := r.PathValue("connector")
	p, ok := connectorOAuth[id]
	if !ok {
		problem(w, 404, "Unknown connector")
		return
	}
	query := r.URL.Query()
	scopes := p.scopes
	excluded := []string{}
	params := url.Values{"response_type": {"code"}, "redirect_uri": {d.callbackURL(id)}}
	var verifier any
	if id == "google" {
		caps, err := d.googleAvailability(r.Context(), u.UID)
		if err != nil {
			problem(w, 503, "connect_config_invalid")
			return
		}
		requested := query.Get("capability")
		if requested == "" {
			problem(w, 400, "capability required")
			return
		}
		for _, k := range strings.Split(requested, ",") {
			c, ok := caps[k]
			if !ok {
				problem(w, 400, "Unknown capability: "+requested)
				return
			}
			if !c.Available {
				excluded = append(excluded, k)
				continue
			}
			if k == "drive-full" && !slices.Contains(scopes, googleBase+"drive.file") {
				scopes = append(scopes, googleBase+"drive.file")
			}
			if scope := googleBase + googleScopes[k]; !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
		}
		if len(scopes) == 0 {
			jsonReply(w, 403, map[string]any{"error": "pending_verification", "excluded": excluded})
			return
		}
		scopes = append(scopes, googleBase+"userinfo.email")
		row, err := integration(r.Context(), d.Store, u.UID, id)
		if err != nil {
			problem(w, 503, "Cannot read connection")
			return
		}
		if label := str(row["accountLabel"]); label != "" {
			params.Set("login_hint", label)
		}
		params.Set("access_type", "offline")
		params.Set("include_granted_scopes", "true")
		var buf [32]byte
		rand.Read(buf[:])
		verifier = base64.RawURLEncoding.EncodeToString(buf[:])
		digest := sha256.Sum256([]byte(str(verifier)))
		params.Set("code_challenge", base64.RawURLEncoding.EncodeToString(digest[:]))
		params.Set("code_challenge_method", "S256")
	}
	if id != "github" {
		params.Set("prompt", "consent")
	}
	key := d.config("CONNECT_STATE_SECRET")
	client := d.config(strings.ToUpper(id) + "_CLIENT_ID")
	if client == "" || d.config(strings.ToUpper(id)+"_CLIENT_SECRET") == "" || key == "" {
		problem(w, 503, p.name+" connection is not configured")
		return
	}
	var csrfBuf [32]byte
	if _, err := rand.Read(csrfBuf[:]); err != nil {
		problem(w, 503, "Cannot create connection")
		return
	}
	csrfNonce := base64.RawURLEncoding.EncodeToString(csrfBuf[:])
	now := d.Now()
	state := connectState{
		UID:       u.UID,
		Connector: id,
		ReturnURL: d.returnURL(query.Get("returnUrl")).String(),
		Nonce:     rand.Text(),
		CSRFHash:  hashConnectCSRF(csrfNonce),
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
	}
	b, _ := json.Marshal(state)
	payload := base64.RawURLEncoding.EncodeToString(b)
	if len(payload) > 8000 {
		problem(w, 400, "Invalid return URL")
		return
	}
	params.Set("client_id", client)
	params.Set("state", payload+"."+connectMAC(key, payload))
	params.Set("scope", strings.Join(scopes, " "))
	err := d.Store.Users.CreateConnectFlow(r.Context(), map[string]any{"flowId": state.Nonce, "uid": u.UID, "connectorId": id, "kind": "oauth-web", "requestedScopes": scopes, "codeVerifier": verifier, "createdAt": now.UnixMilli(), "expireAt": state.ExpiresAt * 1000})
	if err != nil {
		problem(w, 503, "Cannot create connection")
		return
	}
	setConnectCSRFCookie(w, r, csrfNonce, connectCSRFMaxAgeSeconds)
	w.Header().Set("Pragma", "no-cache")
	jsonReply(w, 200, map[string]any{"url": p.authorize + "?" + params.Encode(), "excluded": excluded})
}
func (d Deps) providerPost(ctx context.Context, endpoint string, params url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(params.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := d.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("provider rejected exchange")
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
func (d Deps) callback() http.Handler {
	ip := middleware.NewRateLimiter(1200, time.Minute, nil, nil, d.Now)
	users := middleware.NewRateLimiter(60, time.Minute, nil, nil, d.Now)
	return ip.Middleware("ip", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("connector")
		p, ok := connectorOAuth[id]
		if !ok {
			problem(w, 404, "Unknown connector")
			return
		}
		ctx := r.Context()
		q := r.URL.Query()
		s, valid := d.readState(id, q.Get("state"))
		redirect := func(dest, k, v string) {
			u := d.returnURL(dest)
			values := u.Query()
			values.Set(k, v)
			u.RawQuery = values.Encode()
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, u.String(), http.StatusFound)
		}
		if !valid {
			redirect("", "connect_error", "invalid_state")
			return
		}
		cookieName, _ := connectCSRFCookieAttrs(r)
		csrfCookie, err := r.Cookie(cookieName)
		if err != nil || csrfCookie.Value == "" || len(csrfCookie.Value) > connectCSRFMaxValueLen || !hmac.Equal([]byte(hashConnectCSRF(csrfCookie.Value)), []byte(s.CSRFHash)) {
			problem(w, http.StatusForbidden, "invalid_csrf")
			return
		}
		if ok, _, _, _ := users.Allow(s.UID); !ok {
			problem(w, 429, "Too many connector callbacks")
			return
		}
		clearCSRFCookie := func() {
			setConnectCSRFCookie(w, r, "", -1)
		}
		var flow map[string]any
		err = d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "connect.oauth.consume"}, func(tx *platformstate.Store) error {
			owner, err := tx.Users.Get(ctx, s.UID)
			if err != nil {
				return err
			}
			if !active(owner) {
				return errInactive
			}
			flow, err = consume(ctx, tx, s.Nonce, id, s.UID, "oauth-web", "", d.Now().UnixMilli())
			return err
		})
		if err != nil {
			clearCSRFCookie()
			redirect("", "connect_error", "invalid_state")
			return
		}
		finish := func(outcome, reason string) {
			_ = d.Store.Users.PatchConnectFlow(ctx, s.Nonce, map[string]any{"outcome": outcome})
			clearCSRFCookie()
			if reason != "" {
				redirect(s.ReturnURL, "connect_error", reason)
			} else {
				redirect(s.ReturnURL, id+"_connected", "true")
			}
		}
		if q.Get("error") != "" {
			finish("cancelled", "cancelled")
			return
		}
		if q.Get("code") == "" {
			finish("failed", "invalid")
			return
		}
		params := url.Values{"client_id": {d.config(strings.ToUpper(id) + "_CLIENT_ID")}, "client_secret": {d.config(strings.ToUpper(id) + "_CLIENT_SECRET")}, "grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {d.callbackURL(id)}}
		if params.Get("client_id") == "" || params.Get("client_secret") == "" {
			finish("failed", id+"_failed")
			return
		}
		if verifier := str(flow["codeVerifier"]); verifier != "" {
			params.Set("code_verifier", verifier)
		}
		var g grant
		if d.providerPost(ctx, p.token, params, &g) != nil || g.Access == "" || g.Error != "" {
			finish("failed", id+"_failed")
			return
		}
		identity, err := d.identity(ctx, identityRequest{Action: "identity", ID: id, Token: g.Access})
		if err != nil {
			finish("failed", id+"_failed")
			return
		}
		scopes := strings.Fields(strings.ReplaceAll(g.Scope, ",", " "))
		if len(scopes) == 0 {
			scopes = stringList(flow["requestedScopes"])
		}
		err = d.persist(ctx, s.UID, id, "oauth-web", identity.Label, g, nil, scopes, "")
		switch {
		case errors.Is(err, errSwitched):
			finish("failed", "google_account_mismatch")
		case errors.Is(err, errInactive):
			if id == "google" {
				token := g.Refresh
				if token == "" {
					token = g.Access
				}
				_ = d.providerPost(ctx, "https://oauth2.googleapis.com/revoke", url.Values{"token": {token}}, nil)
			}
			finish("failed", "account_inactive")
		case err != nil:
			finish("failed", id+"_failed")
		default:
			finish("connected", "")
		}
	}))
}
