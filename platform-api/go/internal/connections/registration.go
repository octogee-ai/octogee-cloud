package connections

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/connectors"
)

type identityRequest struct {
	Action string            `json:"action"`
	ID     string            `json:"id"`
	Token  string            `json:"token,omitempty"`
	Fields map[string]string `json:"fields,omitempty"`
	Scopes []string          `json:"scopes"`
}
type providerIdentity struct {
	Label string `json:"accountLabel"`
	Probe any    `json:"probe,omitempty"`
}

func (d Deps) defaultIdentity(ctx context.Context, input identityRequest) (providerIdentity, error) {
	client := connectors.ProviderClient{
		HTTPClient: d.Client,
		Now:        d.Now,
		ObsidianRunner: func(rctx context.Context, args []string, authToken string, timeout time.Duration) (connectors.ObsidianCommandResult, error) {
			res, err := brokers.RunObsidianHeadlessCLI(rctx, args, authToken, timeout)
			return connectors.ObsidianCommandResult{Stdout: res.Stdout, Stderr: res.Stderr}, err
		},
	}
	res, err := client.Execute(ctx, connectors.ProviderRequest{
		Action: input.Action,
		ID:     input.ID,
		Token:  input.Token,
		Fields: input.Fields,
		Scopes: input.Scopes,
	})
	if err != nil {
		return providerIdentity{}, errors.New("provider request failed")
	}
	out := providerIdentity{Label: res.AccountLabel}
	if res.Probe != nil {
		out.Probe = res.Probe
	}
	return out, nil
}

var providerFields = map[string][][2]string{
	"docker": {{"username", "Docker Hub username"}, {"token", "Access token"}},
	"aws":    {{"accessKeyId", "Access key ID"}, {"secretAccessKey", "Secret access key"}},
	"gcp":    {{"serviceAccountJson", "Service account key (JSON)"}},
	"azure":  {{"tenantId", "Directory (tenant) ID"}, {"clientId", "Application (client) ID"}, {"clientSecret", "Client secret"}},
}

type grant struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Scope   string `json:"scope"`
	Type    string `json:"token_type"`
	Expires int64  `json:"expires_in"`
	Error   string `json:"error"`
}

var errSwitched = errors.New("Google account changed")
var errInactive = errors.New("account inactive")

func (d Deps) encodeGrant(ctx context.Context, uid, id string, g grant, fields map[string]string) (platformstate.UserSecret, error) {
	s := platformstate.UserSecret{SecretID: id, Kind: "connector", Detail: map[string]any{"provider": id, "updatedAt": d.Now().UnixMilli()}}
	if d.Encryptor == nil {
		return s, errors.New("connector storage unavailable")
	}
	aadWrite := connectors.ConnectorTokenAADWriteEnabled(d.Getenv)
	if len(fields) > 0 {
		encrypted := map[string]string{}
		for k, v := range fields {
			aad, err := connectors.ConnectorFieldAAD(uid, id, k)
			if err != nil {
				return s, err
			}
			writeCtx := ""
			if aadWrite {
				writeCtx = aad
			}
			x, err := d.Encryptor.Encrypt(ctx, v, writeCtx)
			if err != nil {
				return s, err
			}
			encrypted[k] = x
		}
		s.Detail["fields"] = encrypted
		return s, nil
	}
	if g.Access == "" {
		return s, errors.New("missing grant")
	}
	accessAAD, err := connectors.ConnectorAccessTokenAAD(uid, id)
	if err != nil {
		return s, err
	}
	writeAccessCtx := ""
	if aadWrite {
		writeAccessCtx = accessAAD
	}
	access, err := d.Encryptor.Encrypt(ctx, g.Access, writeAccessCtx)
	if err != nil {
		return s, err
	}
	s.EncryptedAccessToken = &access
	if g.Refresh != "" {
		refreshAAD, err := connectors.ConnectorRefreshTokenAAD(uid, id)
		if err != nil {
			return s, err
		}
		writeRefreshCtx := ""
		if aadWrite {
			writeRefreshCtx = refreshAAD
		}
		refresh, err := d.Encryptor.Encrypt(ctx, g.Refresh, writeRefreshCtx)
		if err != nil {
			return s, err
		}
		s.EncryptedRefreshToken = &refresh
	}
	var expires any
	if g.Expires > 0 && g.Expires < 1<<40 {
		expires = d.Now().UnixMilli() + g.Expires*1000
	}
	if g.Type == "" {
		g.Type = "bearer"
	}
	s.Detail["tokens"] = map[string]any{"expiresAt": expires, "tokenType": g.Type}
	return s, nil
}
func grantLedger(scopes []string, now int64) []map[string]any {
	entries := []map[string]any{}
	for _, key := range []string{"calendar", "gmail", "drive", "tasks", "contacts"} {
		for _, scope := range scopes {
			if scope == googleBase+googleScopes[key] {
				entries = append(entries, map[string]any{"capability": key, "state": "granted", "scopes": []string{scope}, "catalogVersion": 1, "consentedAt": now})
				break
			}
		}
	}
	return entries
}
func (d Deps) persist(ctx context.Context, uid, id, method, label string, g grant, fields map[string]string, scopes []string, device string) error {
	secret, err := d.encodeGrant(ctx, uid, id, g, fields)
	if err != nil {
		return err
	}
	if scopes == nil {
		scopes = []string{}
	}
	return d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "connect.store"}, func(tx *platformstate.Store) error {
		owner, err := tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if !active(owner) {
			return errInactive
		}
		prior, err := integration(ctx, tx, uid, id)
		if err != nil {
			return err
		}
		now := d.Now().UnixMilli()
		var connected any = now
		detail := map[string]any{}
		if id == "google" {
			old := strings.TrimSpace(str(prior["accountLabel"]))
			if old != "" && !strings.EqualFold(old, strings.TrimSpace(label)) {
				return errSwitched
			}
			if old == label && prior["status"] == "connected" && prior["connectedAt"] != nil {
				connected = prior["connectedAt"]
			}
			if oldDetail, ok := prior["detail"].(map[string]any); ok {
				detail = oldDetail
			}
			detail["capabilityCatalogVersion"] = 1
			detail["capabilityGrants"] = grantLedger(scopes, now)
		}
		next := secret
		if method == "oauth-web" && next.EncryptedRefreshToken == nil && prior["accountLabel"] == label {
			previous, err := tx.Secrets.Get(ctx, uid, id)
			if err != nil {
				return err
			}
			if previous != nil {
				next.EncryptedRefreshToken = previous.EncryptedRefreshToken
			}
		}
		if device != "" {
			if _, err := consume(ctx, tx, device, id, uid, "device", "connected", now); err != nil {
				return err
			}
		}
		if err := tx.Secrets.Put(ctx, uid, next); err != nil {
			return err
		}
		return tx.Users.PutConnector(ctx, map[string]any{"uid": uid, "connectorId": id, "status": "connected", "accountLabel": label, "scopes": scopes, "captureMethod": method, "error": nil, "detail": detail, "connectedAt": connected, "verifiedAt": nil, "updatedAt": now})
	})
}
func (d Deps) register(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	id := r.PathValue("connector")
	b, ok := bodyObject(w, r)
	if !ok {
		return
	}
	input := identityRequest{ID: id, Action: "identity"}
	method := "pat"
	if strings.HasSuffix(r.URL.Path, "/fields") {
		method = "fields"
		input.Action = "fields"
		if providerFields[id] == nil {
			problem(w, 404, "Unknown connector or fields capture not supported")
			return
		}
		values, _ := b["fields"].(map[string]any)
		input.Fields = map[string]string{}
		for _, field := range providerFields[id] {
			v := strings.TrimSpace(str(values[field[0]]))
			if v == "" {
				problem(w, 400, field[1]+" is required")
				return
			}
			input.Fields[field[0]] = v
		}
	} else {
		switch id {
		case "github", "vercel", "netlify", "cloudflare", "npm", "gemini":
		default:
			problem(w, 404, "Unknown connector or PAT capture not supported")
			return
		}
		input.Token = strings.TrimSpace(str(b["token"]))
		if input.Token == "" {
			problem(w, 400, "token required")
			return
		}
	}
	result, err := d.identity(r.Context(), input)
	if err != nil {
		if method == "fields" {
			problem(w, 400, "The provider rejected these credentials")
		} else {
			problem(w, 400, "Token was rejected by the provider")
		}
		return
	}
	if err := d.persist(r.Context(), u.UID, id, method, result.Label, grant{Access: input.Token}, input.Fields, nil, ""); err != nil {
		problem(w, 503, "Unable to store integration")
		return
	}
	jsonReply(w, 200, map[string]any{"ok": true, "accountLabel": result.Label})
}

func (d Deps) readFields(ctx context.Context, uid, id string) (map[string]string, error) {
	s, err := d.Store.Secrets.Get(ctx, uid, id)
	if err != nil || s == nil {
		return nil, err
	}
	if d.Encryptor == nil {
		return nil, errors.New("connector storage unavailable")
	}
	fields, _ := s.Detail["fields"].(map[string]any)
	out := map[string]string{}
	for k, v := range fields {
		if str(v) == "" {
			continue
		}
		aad, err := connectors.ConnectorFieldAAD(uid, id, k)
		if err != nil {
			return nil, err
		}
		plain, err := connectors.DecryptConnectorSecret(ctx, d.Encryptor, str(v), aad)
		if err != nil {
			return nil, err
		}
		out[k] = plain
	}
	return out, nil
}

func (d Deps) disconnect(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	b, ok := bodyObject(w, r)
	if !ok {
		return
	}
	id := str(b["connector"])
	if !connectors.Implemented(id) {
		problem(w, 400, "Unknown connector: "+id)
		return
	}
	ctx := r.Context()
	if id == "google" {
		_ = d.Reader.RevokeForDeletion(ctx, u.UID)
	}
	if id == "obsidian" {
		if fields, err := d.readFields(ctx, u.UID, id); err == nil && len(fields) > 0 {
			_, _ = d.identity(ctx, identityRequest{Action: "revoke", ID: id, Fields: fields})
		}
	}
	err := d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "connect.disconnect"}, func(tx *platformstate.Store) error {
		if err := tx.Users.PutConnector(ctx, map[string]any{"uid": u.UID, "connectorId": id, "status": "disconnected", "accountLabel": nil, "scopes": []string{}, "captureMethod": nil, "error": nil, "detail": map[string]any{}, "connectedAt": nil, "verifiedAt": nil, "updatedAt": d.Now().UnixMilli()}); err != nil {
			return err
		}
		return tx.Secrets.Delete(ctx, u.UID, id)
	})
	if err != nil {
		problem(w, 503, "Cannot disconnect")
		return
	}
	if d.ProductEvents != nil {
		_ = d.ProductEvents(ctx, "connector.disconnected", map[string]any{"uid": u.UID, "connectorId": id})
	}
	jsonReply(w, 200, map[string]any{"ok": true})
}
func (d Deps) verify(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	id := r.PathValue("connector")
	if !connectors.Implemented(id) {
		problem(w, 404, "Unknown connector")
		return
	}
	ctx := r.Context()
	row, err := integration(ctx, d.Store, u.UID, id)
	if err != nil {
		problem(w, 503, "Cannot read integration")
		return
	}
	if row == nil || row["status"] == "disconnected" {
		reject(w, 422, "not_connected")
		return
	}
	req := identityRequest{ID: id, Action: "verify", Scopes: stringList(row["scopes"])}
	reason := ""
	if providerFields[id] != nil || id == "obsidian" {
		req.Action = "stored"
		req.Fields, err = d.readFields(ctx, u.UID, id)
		if err == nil && len(req.Fields) == 0 {
			reject(w, 422, "not_connected")
			return
		}
	} else {
		req.Token, reason, err = d.Reader.ReadFreshToken(ctx, u.UID, id)
	}
	if err != nil {
		problem(w, 503, "Provider unavailable")
		return
	}
	if reason != "" && reason != "reauth_required" {
		tokenFailure(w, reason)
		return
	}
	var result providerIdentity
	if reason == "" {
		result, err = d.identity(ctx, req)
		if err != nil {
			reason = "verify_failed"
		}
	}
	err = d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "connect.verify"}, func(tx *platformstate.Store) error {
		live, err := integration(ctx, tx, u.UID, id)
		if err != nil {
			return err
		}
		if live == nil || live["updatedAt"] != row["updatedAt"] || live["status"] == "disconnected" {
			return errors.New("connection changed")
		}
		live["updatedAt"] = d.Now().UnixMilli()
		live["status"], live["error"] = "error", reason
		if reason == "" {
			live["status"], live["error"], live["verifiedAt"] = "connected", nil, live["updatedAt"]
		}
		return tx.Users.PutConnector(ctx, live)
	})
	if err != nil {
		problem(w, 409, "Connection changed")
		return
	}
	if reason == "reauth_required" {
		tokenFailure(w, reason)
		return
	}
	if reason != "" {
		reject(w, 502, "provider_rejected")
		return
	}
	v := map[string]any{"ok": true, "accountLabel": result.Label}
	if result.Probe != nil {
		v["probe"] = result.Probe
	}
	jsonReply(w, 200, v)
}
