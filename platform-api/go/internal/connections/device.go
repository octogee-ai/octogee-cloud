package connections

import (
	"crypto/rand"
	"net/http"
	"net/url"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func (d Deps) deviceClient(w http.ResponseWriter, r *http.Request) string {
	if r.PathValue("connector") != "github" {
		problem(w, 404, "Unknown connector or device flow not supported")
		return ""
	}
	client := d.config("GITHUB_CLIENT_ID")
	if client == "" || d.Encryptor == nil {
		problem(w, 503, "GitHub connection is not configured")
		return ""
	}
	return client
}
func (d Deps) deviceStart(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	client := d.deviceClient(w, r)
	if client == "" {
		return
	}
	var out struct {
		Code     string `json:"device_code"`
		UserCode string `json:"user_code"`
		URI      string `json:"verification_uri"`
		Interval int    `json:"interval"`
		Expires  int64  `json:"expires_in"`
	}
	ctx := r.Context()
	err := d.providerPost(ctx, "https://github.com/login/device/code", url.Values{"client_id": {client}, "scope": {"repo"}}, &out)
	if err != nil || out.Code == "" || out.UserCode == "" || out.URI != "https://github.com/login/device" || out.Expires <= 0 || out.Expires > 3600 {
		problem(w, 502, "Device authorization unavailable")
		return
	}
	if out.Interval <= 0 {
		out.Interval = 5
	}
	enc, err := d.Encryptor.Encrypt(ctx, out.Code, "")
	if err != nil {
		problem(w, 503, "Cannot create connection")
		return
	}
	id, now := rand.Text(), d.Now().UnixMilli()
	err = d.Store.Users.CreateConnectFlow(ctx, map[string]any{"flowId": id, "uid": u.UID, "connectorId": "github", "kind": "device", "requestedScopes": []string{"repo"}, "encryptedDeviceCode": enc, "createdAt": now, "expireAt": now + out.Expires*1000})
	if err != nil {
		problem(w, 503, "Cannot create connection")
		return
	}
	jsonReply(w, 200, map[string]any{"flowId": id, "userCode": out.UserCode, "verificationUri": out.URI, "interval": out.Interval, "expiresIn": out.Expires})
}
func (d Deps) devicePoll(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	client := d.deviceClient(w, r)
	if client == "" {
		return
	}
	b, ok := bodyObject(w, r)
	if !ok {
		return
	}
	id := str(b["flowId"])
	if id == "" {
		problem(w, 400, "flowId required")
		return
	}
	ctx := r.Context()
	f, err := d.Store.Users.GetConnectFlow(ctx, id)
	if err != nil {
		problem(w, 503, "Cannot read connection")
		return
	}
	if !validFlow(f, "github", u.UID, "device", d.Now().UnixMilli()) || str(f["encryptedDeviceCode"]) == "" {
		problem(w, 404, "flow not found")
		return
	}
	code, err := d.Encryptor.Decrypt(ctx, str(f["encryptedDeviceCode"]), "")
	if err != nil {
		problem(w, 503, "Cannot read connection")
		return
	}
	var g grant
	form := url.Values{"client_id": {client}, "device_code": {code}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}
	if d.providerPost(ctx, connectorOAuth["github"].token, form, &g) != nil {
		problem(w, 502, "Device authorization unavailable")
		return
	}
	if g.Error == "authorization_pending" || g.Error == "slow_down" {
		jsonReply(w, 200, map[string]string{"status": "pending"})
		return
	}
	if g.Error != "" || g.Access == "" {
		err := d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "connect.device.failed"}, func(tx *platformstate.Store) error {
			_, err := consume(ctx, tx, id, "github", u.UID, "device", "failed", d.Now().UnixMilli())
			return err
		})
		if err != nil {
			problem(w, 409, "Connection changed")
			return
		}
		reason := g.Error
		switch reason {
		case "access_denied", "expired_token", "device_flow_disabled", "incorrect_device_code", "unsupported_grant_type", "incorrect_client_credentials":
		default:
			reason = "no_access_token"
		}
		jsonReply(w, 200, map[string]string{"status": "failed", "reason": reason})
		return
	}
	identity, err := d.identity(ctx, identityRequest{Action: "identity", ID: "github", Token: g.Access})
	if err != nil {
		problem(w, 502, "Cannot verify device connection")
		return
	}
	if d.persist(ctx, u.UID, "github", "device", identity.Label, g, nil, nil, id) != nil {
		problem(w, 409, "Connection changed")
		return
	}
	jsonReply(w, 200, map[string]string{"status": "connected", "accountLabel": identity.Label})
}
