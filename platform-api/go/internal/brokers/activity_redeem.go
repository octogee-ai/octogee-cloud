package brokers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var errRedeem = errors.New("invalid ticket")
var errServing = errors.New("gateway unavailable")

func (d OpenClawRuntimeDeps) redeem(w http.ResponseWriter, ctx context.Context, id string, bound middleware.BoundTenant, purpose string, now func() time.Time) {
	gw := bound.GatewayID
	valid := func(t *platformstate.GatewayTicket) bool {
		return t != nil && t.UID != "" && t.ExpiresAt > now().UnixMilli() && t.Grant["purpose"] == purpose
	}
	t, err := d.Store.GetGatewayTicket(ctx, id)
	if err != nil || !valid(t) {
		server.WriteError(w, 401, "unauthorized")
		return
	}
	if t.GatewayID != gw {
		server.WriteError(w, 403, "forbidden")
		return
	}
	result := record{"uid": t.UID, "gatewayId": gw}
	payload, _ := t.Grant["payload"].(map[string]any)
	owner := t.UID
	var scope record
	var selected *conversation
	voice := purpose == "voice-ws"
	if _, scoped := payload["channelId"]; scoped || voice {
		c, e := d.conversation(ctx, t.UID, strField(payload, "channelId"), strField(payload, "threadRootPostId"))
		if e != nil {
			if e == errBinding || e == errMissing {
				server.WriteError(w, 403, "forbidden")
			} else {
				server.WriteError(w, 502, "expected-agent-unresolved")
			}
			return
		}
		scope = c.scope
		owner = strField(scope, "ownerUid")
		if scope["gatewayId"] != gw || scope["channelId"] != payload["channelId"] || scope["threadRootPostId"] != payload["threadRootPostId"] || scope["ownerUid"] != payload["ownerUid"] || scope["sessionKey"] != payload["sessionKey"] {
			server.WriteError(w, 403, "forbidden")
			return
		}
		result["expectedAgentId"] = c.agent
		if voice {
			if payload["workspaceSlug"] != c.lane.slug || scope["threadRootPostId"] == nil {
				server.WriteError(w, 403, "forbidden")
				return
			}
			selected = c
			result["voiceConversation"] = record{"workspaceSlug": c.lane.slug, "ownerUid": owner, "channelId": scope["channelId"], "threadRootPostId": scope["threadRootPostId"], "sessionKey": scope["sessionKey"]}
		} else {
			if payload["expectedAgentId"] != c.agent {
				server.WriteError(w, 403, "forbidden")
				return
			}
			result["activityConversation"] = scope
		}
	} else if len(payload) > 0 {
		server.WriteError(w, 403, "forbidden")
		return
	}
	consume := func(tx *platformstate.Store) error {
		store := d.Store
		if tx != nil {
			store = &RuntimeStore{DB: tx}
		}
		current, e := store.GetGatewayTicket(ctx, id)
		if e != nil {
			return e
		}
		if !valid(current) || current.Revision != t.Revision || current.UID != t.UID || current.GatewayID != gw {
			return errRedeem
		}
		mirror, e := store.GetUser(ctx, owner)
		if e != nil {
			return e
		}
		if !userAllowsInteractive(mirror) || mirror.Gateway == nil || mirror.Gateway.GatewayID != gw || val(mirror.Slug) == "" || !sharedAssignmentAllowsBroker(ctx, store, bound, mirror) {
			return errBinding
		}
		if scope == nil {
			result["expectedAgentId"] = "octogee-" + *mirror.Slug + "-coach"
		}
		if voice {
			if tx == nil {
				return errBinding
			}
			local := d
			local.DB = tx
			local.Store = store
			lane, e := local.lane(ctx, strField(scope, "channelId"))
			if e != nil || !lane.usable() || lane.slug != selected.lane.slug || lane.pid != selected.lane.pid || lane.workspace.OwnerUID != owner {
				return errBinding
			}
			live := *selected
			live.lane = lane
			if e = local.authorizeVoice(ctx, &live, t.UID); e != nil {
				return e
			}
		}
		root, e := store.GetGatewayRoot(ctx, gw)
		if e != nil || root == nil {
			return errServing
		}
		url := "ws://" + gw + ":18789"
		if tx != nil {
			if root.LiveRelease == nil {
				return errServing
			}
			runtime, e := tx.FleetRegistry.Get(ctx, gw)
			if e != nil || runtime == nil || runtime.Lifecycle == "retired" || runtime.Lifecycle == "failed" || runtime.RetiredAt != nil {
				return errServing
			}
			url = strField(runtime.Heartbeat, "internalUrl")
		} else if d.ResolveGatewayURL != nil {
			url, e = d.ResolveGatewayURL(ctx, gw, root)
		}
		if e != nil || url == "" {
			return errServing
		}
		result["gatewayUrl"] = url
		if voice {
			var b [32]byte
			if _, e := rand.Read(b[:]); e != nil {
				return e
			}
			raw := base64.RawURLEncoding.EncodeToString(b[:])
			sum := sha256.Sum256([]byte(raw))
			created := now()
			expires := created.Add(30 * time.Minute).UnixMilli()
			grant := record{"purpose": "voice.turn.post", "agentId": result["expectedAgentId"], "createdAt": created.UnixMilli(), "revokedAt": nil, "sessionId": nil, "callerMmUserId": nil, "turns": record{}}
			for k, v := range result["voiceConversation"].(record) {
				grant[k] = v
			}
			if e := store.CreateGatewayTicket(ctx, platformstate.GatewayTicket{TicketID: hex.EncodeToString(sum[:]), UID: t.UID, GatewayID: gw, ExpiresAt: expires, Grant: grant}); e != nil {
				return e
			}
			result["voiceGrant"] = raw
			result["voiceGrantExpiresAt"] = expires
		}
		if e := store.DeleteGatewayTicket(ctx, id, current.Revision); e != nil {
			return errRedeem
		}
		return nil
	}
	if d.DB == nil {
		err = consume(nil)
	} else {
		err = d.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "openclaw-runtime-broker.ws-redeem"}, consume)
	}
	switch {
	case err == nil:
		server.WriteJSON(w, 200, result)
	case errors.Is(err, errRedeem):
		server.WriteError(w, 401, "unauthorized")
	case errors.Is(err, errBinding):
		server.WriteError(w, 403, "forbidden")
	case errors.Is(err, errServing):
		server.WriteError(w, 502, "gateway-url-unresolved")
	default:
		server.WriteError(w, 502, "expected-agent-unresolved")
	}
}
