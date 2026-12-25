package internalroutes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func (d PlatformStateAPIDeps) syncModelCredential(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	u, err := d.Store.GetUser(r.Context(), uid)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if u == nil {
		server.WriteError(w, 404, "not_found")
		return
	}
	if u.Gateway == nil || u.Gateway.GatewayID == "" {
		server.WriteJSON(w, 200, map[string]any{"uid": uid, "triggered": false, "reason": "no_gateway"})
		return
	}
	id := u.Gateway.GatewayID
	if requested, _ := body["gatewayId"].(string); strings.TrimSpace(requested) != "" && strings.TrimSpace(requested) != id {
		server.WriteJSON(w, 409, map[string]any{"gatewayId": id, "error": "gateway_mismatch"})
		return
	}
	if !validGatewayID(id) {
		server.WriteError(w, 400, "invalid_gateway_id")
		return
	}
	payload, err := d.modelSyncPayload(r.Context(), u, body)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	out := map[string]any{"uid": uid, "triggered": true, "gatewayId": id}
	if body["wait"] == true {
		if d.postModelSync(r.Context(), uid, id, payload) != nil {
			server.WriteError(w, 502, "model_sync_failed")
			return
		}
		out["synced"] = true
		server.WriteJSON(w, 200, out)
		return
	}
	go func(ctx context.Context) {
		if err := d.postModelSync(ctx, uid, id, payload); err != nil {
			slog.Warn("model credential sync failed", "gatewayId", id)
		}
	}(context.WithoutCancel(r.Context()))
	server.WriteJSON(w, 202, out)
}

func (d PlatformStateAPIDeps) modelSyncPayload(ctx context.Context, u *platformstate.PlatformUserRecord, b map[string]any) (map[string]any, error) {
	cred, err := d.Store.GetModelCredential(ctx, u.UID)
	if err != nil {
		return nil, err
	}
	active, ok := b["byotActive"].(bool)
	if !ok {
		active = cred != nil && cred.Active && cred.Status == "active"
	}
	cfg, _ := b["systemConfig"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
		if cred != nil {
			provider := map[string]any{"provider": cred.Provider}
			if cred.Model != nil && *cred.Model != "" {
				provider["model"] = *cred.Model
			}
			if cred.BaseURL != nil && *cred.BaseURL != "" {
				provider["baseUrl"] = *cred.BaseURL
			}
			public := map[string]any{"mode": cred.Mode, "active": cred.Active}
			for k, v := range provider {
				public[k] = v
			}
			cfg["modelCredential"] = public
			if cred.Active && cred.Mode == "api_key" {
				cfg["byot"] = provider
			}
		}
		models, err := d.Store.SnapshotAgentModels(ctx, u.UID)
		if err != nil {
			return nil, err
		}
		if len(models) > 0 {
			cfg["agentModels"] = models
		}
	}
	plan, _ := b["planInputs"].(map[string]any)
	if plan == nil {
		plan = map[string]any{}
	}
	status := u.OpenClaw.Status
	if status == "" {
		status = "complete"
	}
	out := map[string]any{"byotActive": active, "systemConfig": cfg, "planInputs": plan, "provisioning": map[string]any{"openclaw": map[string]any{"status": status}}}
	if u.Slug != nil && *u.Slug != "" {
		out["username"] = *u.Slug
	}
	if policy, ok := b["resolvedPolicy"].(map[string]any); ok {
		out["resolvedPolicy"] = policy
	}
	return out, nil
}

func (d PlatformStateAPIDeps) modelSyncURL(ctx context.Context, id string) (string, error) {
	base := os.Getenv("GATEWAY_EDGE_INTERNAL_URL_TEMPLATE")
	if base != "" {
		base = strings.Replace(base, "{gatewayId}", id, 1)
	} else {
		record, err := d.Store.GetFleetRegistry(ctx, id)
		if err != nil {
			return "", err
		}
		if record != nil && record.Runtime != nil && *record.Runtime == "gce-vm" {
			value, _ := record.VM["internalIp"].(string)
			ip, err := netip.ParseAddr(value)
			if err != nil || !ip.Is4() || record.VM["status"] != "RUNNING" {
				return "", errors.New("gateway VM unavailable")
			}
			base = "http://" + ip.String() + ":3001"
		} else {
			ns := strings.TrimSpace(os.Getenv("GATEWAY_NAMESPACE"))
			if ns == "" {
				ns = strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
			}
			if ns == "" {
				ns = "octogee"
			}
			base = fmt.Sprintf("http://gateway-edge-%s.%s.svc.cluster.local:3001", id, ns)
		}
	}
	return strings.TrimRight(base, "/") + "/api/g/" + id + "/internal/model-credential-sync", nil
}

func (d PlatformStateAPIDeps) postModelSync(parent context.Context, uid, id string, body map[string]any) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	block, _ := pem.Decode([]byte(strings.TrimSpace(os.Getenv("BYOT_SYNC_INTERNAL_SIGNING_SECRET"))))
	if block == nil {
		return errors.New("missing sync signing key")
	}
	raw, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := raw.(ed25519.PrivateKey)
	if err != nil || !ok {
		return errors.New("invalid sync signing key")
	}
	if d.ReadRuntimePolicies != nil {
		policies, err := d.ReadRuntimePolicies(ctx, []string{uid})
		if err != nil {
			return err
		}
		policy, ok := policies[uid]
		if !ok || policy.Inactive || policy.ResolvedPolicy == nil {
			return errors.New("model policy unavailable")
		}
		body["resolvedPolicy"] = policy.ResolvedPolicy
	} else if body["resolvedPolicy"] == nil {
		body["resolvedPolicy"] = fleetbroker.DefaultRuntimePolicy().ResolvedPolicy
	}
	var models map[string]any
	if m, err := d.Store.GetPlatformConfig(ctx, "models"); err == nil && m != nil {
		models = m.Value
	}
	body["freeTierModelRef"], body["builderAgentDefault"] = fleetbroker.ModelDials(models)
	target, err := d.modelSyncURL(ctx, id)
	if err != nil {
		return err
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(d.millis(), 10)
	sig := ed25519.Sign(key, append([]byte("v1\n"+id+"\n"+ts+"\n"), data...))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-byot-sync-timestamp", ts)
	req.Header.Set("x-byot-sync-signature", hex.EncodeToString(sig))
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("sync failed: %d", res.StatusCode)
	}
	return nil
}

func (d PlatformStateAPIDeps) TriggerCredentialSync(ctx context.Context, uid string) error {
	user, err := d.Store.GetUser(ctx, uid)
	if err != nil || user == nil || user.Gateway == nil || !validGatewayID(user.Gateway.GatewayID) {
		return err
	}
	id := user.Gateway.GatewayID
	body, err := d.modelSyncPayload(ctx, user, nil)
	if err != nil {
		return err
	}
	go func() {
		if err := d.postModelSync(context.WithoutCancel(ctx), uid, id, body); err != nil {
			slog.Warn("model credential sync failed", "gatewayId", id)
		}
	}()
	return nil
}
