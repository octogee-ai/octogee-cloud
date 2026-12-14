package connections

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func ownsAgent(u *platformstate.PlatformUserRecord, id string) bool {
	return id != "" && (id == u.OpenClaw.AgentID || slices.Contains(u.Agents.AgentIDs, id) || u.Slug != nil && id == "octogee-"+*u.Slug+"-coach")
}

func (d Deps) subscriptionCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant, ok := middleware.BoundTenantFromContext(ctx)
	if !ok || tenant.Kind != "gateway" || !subscriptionGateway.MatchString(tenant.GatewayID) {
		problem(w, 403, "forbidden")
		return
	}
	b, ok := bodyObject(w, r)
	if !ok {
		return
	}
	if d.Store == nil || d.Secrets == nil {
		modelServiceError(w, nil)
		return
	}
	op := strings.TrimPrefix(r.URL.Path, subscriptionPath)
	if op == "capture" {
		d.captureSubscription(w, r, tenant, b)
		return
	}
	g, agent, p := str(b["gatewayId"]), str(b["agentId"]), str(b["provider"])
	valid := subscriptionGateway.MatchString(g) && subscriptionAgent.MatchString(agent) && oauthSignals[p] != ""
	credential, hasCred := b["credential"].(string)
	observed, hasObserved := b["observedAt"].(float64)
	if op == "auth-state" {
		if !valid || b["state"] != "needs_reauth" || !hasObserved {
			problem(w, 400, "path-safe gatewayId, path-safe agentId, supported provider, state:'needs_reauth', numeric observedAt required")
			return
		}
	} else {
		if !valid || (p != "openai" && p != "google") || !hasCred {
			problem(w, 400, "path-safe gatewayId, path-safe agentId, provider 'openai' or 'google', credential string required")
			return
		}
		if why := subscriptionCredentialError(p, credential); why != "" {
			problem(w, 400, "invalid credential: "+why)
			return
		}
	}
	if tenant.GatewayID != g {
		problem(w, 403, "forbidden")
		return
	}
	users, err := d.Store.Users.ListByGateway(ctx, g, platformstate.IsolatedGatewayFilter{})
	if err != nil {
		modelServiceError(w, err)
		return
	}
	out := map[string]any{"ok": true, "noop": true}
	for i := range users {
		u := &users[i]
		if !ownsAgent(u, agent) || !active(u) || !subscriptionUID.MatchString(u.UID) || tenant.OwnerUID != "" && tenant.OwnerUID != u.UID {
			continue
		}
		err = d.Store.WithSubscriptionOwner(ctx, u.UID, true, func() error {
			owner, err := d.Store.Users.Get(ctx, u.UID)
			if err != nil || !active(owner) || userGateway(owner) != g || !ownsAgent(owner, agent) {
				return err
			}
			links, err := d.Store.Users.SubscriptionSummaries(ctx, u.UID)
			if err != nil {
				return err
			}
			l := linkedProvider(links, p)
			if l["status"] != "connected" {
				return nil
			}
			if op == "auth-state" {
				updated, ok := l["updatedAt"].(int64)
				if !ok || float64(updated) >= observed {
					return nil
				}
				if err := d.Store.Users.PutSubscriptionLink(ctx, subscriptionLink(owner, p, "needs_reauth", d.Now().UnixMilli())); err != nil {
					return err
				}
			} else {
				name := subscriptionName(u.UID, p)
				v, err := d.Secrets.AddSecretVersionIfExists(ctx, name, credential)
				if err != nil || !v.OK {
					return err
				}
				out["secretName"] = name
			}
			delete(out, "noop")
			return nil
		})
		break
	}
	subscriptionResult(w, out, err)
}

var safeFlowID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

func sameFlow(a, b map[string]any) bool {
	if a == nil || b == nil {
		return false
	}
	for _, k := range []string{"uid", "flowId", "gatewayId", "agentId", "provider", "modelCredentialProvider"} {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

func (d Deps) captureSubscription(w http.ResponseWriter, r *http.Request, tenant middleware.BoundTenant, b map[string]any) {
	ctx, id := r.Context(), str(b["flowId"])
	credential, ok := b["credential"].(string)
	if !ok || !safeFlowID.MatchString(id) {
		problem(w, 400, "flowId and credential required")
		return
	}
	binding, err := d.Store.Users.GetSubscriptionFlow(ctx, id)
	if err != nil {
		modelServiceError(w, err)
		return
	}
	if binding == nil {
		problem(w, 400, "unknown flow")
		return
	}
	uid, p := str(binding["uid"]), str(binding["provider"])
	if binding["gatewayId"] != tenant.GatewayID || tenant.OwnerUID != "" && tenant.OwnerUID != uid || !subscriptionUID.MatchString(uid) {
		problem(w, 403, "forbidden")
		return
	}
	if signal := str(binding["modelCredentialProvider"]); oauthSignals[p] == "" || signal != "" && oauthSignals[p] != signal {
		problem(w, 400, "Unsupported provider: "+p)
		return
	}
	name := subscriptionName(uid, p)
	out := map[string]any{"ok": true, "secretName": name}
	var invalid string
	err = d.Store.WithSubscriptionOwner(ctx, uid, true, func() error {
		flow, err := d.Store.Users.GetSubscriptionFlow(ctx, id)
		if err != nil {
			return err
		}
		if !sameFlow(binding, flow) {
			return errSubscriptionRemoved
		}
		u, err := d.Store.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if !active(u) || userGateway(u) != tenant.GatewayID || !ownsAgent(u, str(flow["agentId"])) {
			return errSubscriptionOwner
		}
		runtime, err := d.subscriptionRuntime(ctx, u)
		if err != nil {
			return err
		}
		if runtime != "ready" && runtime != "paused" {
			return errSubscriptionRuntime
		}
		if flow["consumedAt"] != nil {
			out["alreadyConsumed"] = true
			return d.activateSubscription(ctx, u, p, flow, "")
		}
		if invalid = subscriptionCredentialError(p, credential); invalid != "" {
			return nil
		}
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		claim := hex.EncodeToString(nonce[:])
		if err := d.Store.Users.ClaimSubscriptionFlow(ctx, id, str(flow["revision"]), claim, d.Now().UnixMilli()); err != nil {
			return err
		}
		if _, err := d.Secrets.WriteSecret(ctx, secretstore.SecretWrite{Name: name, Value: credential, Labels: map[string]string{"byosub": "true", "provider": p}}); err != nil {
			return err
		}
		return d.activateSubscription(ctx, u, p, flow, claim)
	})
	if invalid != "" {
		problem(w, 400, "invalid credential: "+invalid)
		return
	}
	subscriptionResult(w, out, err)
}

// Recheck owner and claim after the external write. Model selection is
// recoverable independently: a consumed replay fills only unpicked agents.
func (d Deps) activateSubscription(ctx context.Context, u *platformstate.PlatformUserRecord, p string, flow map[string]any, claim string) error {
	id, now := str(flow["flowId"]), d.Now().UnixMilli()
	replay := flow["consumedAt"] != nil
	var agents []string
	err := d.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "byosub.capture.commit"}, func(tx *platformstate.Store) error {
		owner, err := tx.Users.Get(ctx, u.UID)
		if err != nil {
			return err
		}
		if !active(owner) || userGateway(owner) != userGateway(u) {
			return errSubscriptionOwner
		}
		agents = subscriptionRoster(owner)
		if flow != nil {
			current, err := tx.Users.GetSubscriptionFlow(ctx, id)
			if err != nil {
				return err
			}
			if !sameFlow(flow, current) || !ownsAgent(owner, str(current["agentId"])) || replay != (current["consumedAt"] != nil) || !replay && current["captureClaimId"] != claim {
				return errSubscriptionRemoved
			}
			if agent := str(flow["agentId"]); agent != agents[0] {
				agents = []string{agent}
			}
		}
		l := subscriptionLink(owner, p, "connected", now)
		l.FlowID = id
		if err := tx.Secrets.PutModelCredential(ctx, oauthCredential(u.UID, p, now)); err != nil {
			return err
		}
		if err := tx.Users.PutSubscriptionLink(ctx, l); err != nil {
			return err
		}
		if claim != "" {
			return tx.Users.ConsumeSubscriptionFlow(ctx, id, claim, now)
		}
		return nil
	})
	if err != nil {
		if claim != "" {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = d.Secrets.DeleteSecret(cleanup, subscriptionName(u.UID, p))
		}
		return err
	}
	if !replay || flow["modelPinnedAt"] == nil {
		err = d.Store.Users.PinSubscriptionModel(ctx, u.UID, agents, oauthModels[p], replay, now)
		if err == nil && id != "" {
			err = d.Store.Users.MarkSubscriptionPinned(ctx, id, now)
		}
	}
	d.syncModels(ctx, u)
	return err
}
