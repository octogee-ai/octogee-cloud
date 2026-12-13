package connections

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

// Keep the provider ids and model defaults in sync with shared/types/model-credentials.ts.
var oauthProviders = []string{"openai", "anthropic", "google"}
var oauthSignals = map[string]string{"openai": "openai-codex", "anthropic": "claude-cli", "google": "google-plan"}
var oauthModels = map[string]string{"openai": "openai/gpt-5.6-luna", "anthropic": "claude-cli/claude-opus-5", "google": "google/gemini-4-hydrogen"}
var subscriptionGateway = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$")
var subscriptionAgent = regexp.MustCompile("^[a-z0-9-]{1,64}$")
var subscriptionUID = regexp.MustCompile("^[A-Za-z0-9_-]+$")

func subscriptionName(uid, provider string) string { return "byosub-" + uid + "-" + provider }
func userGateway(u *platformstate.PlatformUserRecord) string {
	if u == nil || u.Slug == nil || *u.Slug == "" || u.Gateway == nil {
		return ""
	}
	return u.Gateway.GatewayID
}
func subscriptionRoster(u *platformstate.PlatformUserRecord) []string {
	if u.Slug == nil {
		return nil
	}
	prefix := "octogee-" + *u.Slug + "-"
	agents := []string{prefix + "coach"}
	for _, id := range u.Agents.AgentIDs {
		if subscriptionAgent.MatchString(id) && strings.HasPrefix(id, prefix) && !slices.Contains(agents, id) {
			agents = append(agents, id)
		}
	}
	return agents
}

func (d Deps) subscriptionRuntime(ctx context.Context, u *platformstate.PlatformUserRecord) (string, error) {
	id := userGateway(u)
	if !subscriptionGateway.MatchString(id) {
		return "unavailable", nil
	}
	g, err := d.Store.Gateways.GetRoot(ctx, id)
	if err != nil || g == nil || g.DesiredStatus == "retired" {
		return "unavailable", err
	}
	if g.GatewayClass == "shared" {
		switch u.ActivationLease["status"] {
		case "requested", "provisioning", "activating", "returning":
			return "activating", nil
		}
		return "shared", nil
	}
	if g.GatewayClass != "isolated" || g.OwnerUID != nil && *g.OwnerUID != u.UID {
		return "unavailable", nil
	}
	if g.DesiredStatus == "paused" {
		return "paused", nil
	}
	return "ready", nil
}

func runtimeRequired(w http.ResponseWriter) {
	jsonReply(w, 409, map[string]any{"code": "subscription-runtime-required", "error": "A private isolated runtime is required before connecting a personal subscription"})
}

func (d Deps) subscriptionConnection(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	providers := map[string]any{}
	view := map[string]any{"providers": providers, "connected": false}
	if id := userGateway(u); id != "" {
		runtime, err := d.subscriptionRuntime(r.Context(), u)
		if err != nil {
			modelServiceError(w, err)
			return
		}
		view["gatewayId"], view["runtime"] = id, runtime
		links, err := d.Store.Users.SubscriptionSummaries(r.Context(), u.UID)
		if err != nil {
			modelServiceError(w, err)
			return
		}
		for _, link := range links {
			p, status := str(link["provider"]), str(link["status"])
			if oauthSignals[p] == "" || (status != "connected" && status != "needs_reauth") {
				continue
			}
			connected := status == "connected"
			providers[p] = map[string]any{"connected": connected, "status": status, "provider": p, "modelCredentialProvider": oauthSignals[p]}
			if connected {
				view["connected"] = true
			}
		}
	}
	jsonReply(w, 200, view)
}

func linkedProvider(links []map[string]any, p string) map[string]any {
	for _, l := range links {
		if l["provider"] == p {
			return l
		}
	}
	return nil
}
func remainingProvider(links []map[string]any, remove string) string {
	for _, p := range oauthProviders {
		if p != remove && linkedProvider(links, p)["status"] == "connected" {
			return p
		}
	}
	return ""
}

func oauthCredential(uid, p string, now int64) platformstate.ModelCredentialRecord {
	return platformstate.ModelCredentialRecord{UID: uid, Active: true, Provider: oauthSignals[p], Mode: "oauth", Status: "active", ReasonCode: "ok", SecretName: subscriptionName(uid, p), AddedAt: now}
}
func subscriptionLink(u *platformstate.PlatformUserRecord, p, status string, now int64) platformstate.SubscriptionLink {
	return platformstate.SubscriptionLink{UID: u.UID, Provider: p, ModelCredentialProvider: oauthSignals[p], Status: status, GatewayID: userGateway(u), UpdatedAt: now}
}

func (d Deps) storedSubscription(ctx context.Context, uid, p string) (map[string]any, error) {
	links, err := d.Store.Users.SubscriptionSummaries(ctx, uid)
	if err != nil {
		return nil, err
	}
	cred, err := d.Store.Secrets.GetModelCredential(ctx, uid)
	if err != nil {
		return nil, err
	}
	name := subscriptionName(uid, p)
	exists, err := d.Secrets.SecretExists(ctx, name)
	if err != nil {
		return nil, err
	}
	link := linkedProvider(links, p)
	linked := cred != nil && cred.Mode == "oauth" && cred.SecretName == name || link != nil && link["status"] != "disconnected"
	return map[string]any{"provider": p, "linked": linked, "stored": exists, "checkedAt": d.Now().UnixMilli()}, nil
}

func (d Deps) removeSubscription(ctx context.Context, u *platformstate.PlatformUserRecord, p string, revoke bool) error {
	now := d.Now().UnixMilli()
	uid := u.UID
	sync := false
	err := d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "byosub.disconnect"}, func(tx *platformstate.Store) error {
		links, err := tx.Users.SubscriptionSummaries(ctx, uid)
		if err != nil {
			return err
		}
		selection, err := tx.Secrets.GetModelCredential(ctx, uid)
		if err != nil {
			return err
		}
		remaining := remainingProvider(links, p)
		l := subscriptionLink(u, p, "disconnected", now)
		if revoke {
			l.Reason = "revoked"
			if err := tx.Users.DeleteSubscriptionFlows(ctx, uid, p); err != nil {
				return err
			}
		}
		if err := tx.Users.PutSubscriptionLink(ctx, l); err != nil {
			return err
		}
		if err := tx.Users.RetargetSubscriptionModels(ctx, uid, oauthModels[p], oauthModels[remaining], now); err != nil {
			return err
		}
		// Revoking an inactive subscription leaves any independently selected API key intact.
		sync = selection == nil || selection.Mode == "oauth"
		if !sync || revoke && (selection == nil || selection.Provider != oauthSignals[p]) {
			return nil
		}
		if remaining == "" {
			return tx.Secrets.DeleteModelCredential(ctx, uid)
		}
		return tx.Secrets.PutModelCredential(ctx, oauthCredential(uid, remaining, now))
	})
	if err != nil {
		return err
	}
	if revoke {
		_, err = d.Secrets.DeleteSecret(ctx, subscriptionName(uid, p))
	}
	// The gateway owns the generated runtime profiles. Reconcile there after the
	// transaction, even if the external secret deletion has to be retried.
	if sync {
		d.syncModels(ctx, u)
	}
	return err
}

func (d Deps) subscriptionChange(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	b, ok := bodyObject(w, r)
	if !ok {
		return
	}
	ctx, uid, op := r.Context(), u.UID, strings.TrimPrefix(r.URL.Path, subscriptionPath)
	p := str(b["provider"])
	if op == "token" {
		if b["provider"] == nil {
			p = "anthropic"
		}
		if p != "anthropic" {
			jsonReply(w, 400, map[string]any{"error": fmt.Sprint("Unsupported subscription provider: ", b["provider"]), "supported": []string{"anthropic"}})
			return
		}
		if _, ok := b["token"].(string); !ok {
			problem(w, 400, "token required")
			return
		}
		if reason := claudeTokenError(str(b["token"])); reason != "" {
			problem(w, 400, "invalid token: "+reason)
			return
		}
		if userGateway(u) == "" {
			problem(w, 400, "No provisioned workspace/gateway for this user")
			return
		}
	} else if oauthSignals[p] == "" {
		problem(w, 400, "supported provider required")
		return
	}
	if d.Secrets == nil || !subscriptionUID.MatchString(uid) {
		modelServiceError(w, nil)
		return
	}
	out := map[string]any{"ok": true}
	err := d.Store.WithSubscriptionOwner(ctx, uid, false, func() error {
		current, err := d.Store.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if !active(current) {
			return errSubscriptionOwner
		}
		switch op {
		case "token":
			state, err := d.subscriptionRuntime(ctx, current)
			if err != nil {
				return err
			}
			if state != "ready" {
				return errSubscriptionRuntime
			}
			name := subscriptionName(uid, p)
			_, err = d.Secrets.WriteSecret(ctx, secretstore.SecretWrite{Name: name, Value: strings.TrimSpace(str(b["token"])), Labels: map[string]string{"byosub": "true", "provider": p}})
			if err != nil {
				return err
			}
			out["secretName"] = name
			return d.activateSubscription(ctx, current, p, nil, "")
		case "disconnect", "revoke":
			if err = d.removeSubscription(ctx, current, p, op == "revoke"); err != nil {
				return err
			}
			if op == "disconnect" {
				return nil
			}
		}
		out, err = d.storedSubscription(ctx, uid, p)
		return err
	})
	subscriptionResult(w, out, err)
}

var errSubscriptionOwner = errors.New("BYOS credential owner is not active")
var errSubscriptionRuntime = errors.New("private runtime required")
var errSubscriptionRemoved = errors.New("Sign-in has been removed. Start a new sign-in.")

func subscriptionResult(w http.ResponseWriter, out map[string]any, err error) {
	switch {
	case err == nil:
		jsonReply(w, 200, out)
	case errors.Is(err, errSubscriptionRuntime):
		runtimeRequired(w)
	case errors.Is(err, errSubscriptionOwner):
		problem(w, 403, "Account is not active")
	case errors.Is(err, errSubscriptionRemoved):
		problem(w, 409, err.Error())
	default:
		modelServiceError(w, err)
	}
}
