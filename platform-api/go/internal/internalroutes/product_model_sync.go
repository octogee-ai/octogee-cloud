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
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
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

var validSyncNamespaceRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

func allowedSyncNamespace(ns, controlNS, gatewayNS string) bool {
	ns = strings.TrimSpace(ns)
	if !validSyncNamespaceRe.MatchString(ns) {
		return false
	}
	return ns == controlNS || (gatewayNS != "" && ns == gatewayNS)
}

func recordedGatewayNamespace(record *platformstate.FleetRegistryRecord, controlNS, gatewayNS string) string {
	if record == nil {
		return ""
	}
	if record.Helm != nil {
		if ns, ok := record.Helm["namespace"].(string); ok {
			ns = strings.TrimSpace(ns)
			if allowedSyncNamespace(ns, controlNS, gatewayNS) {
				return ns
			}
		}
	}
	if record.Heartbeat != nil {
		if raw, ok := record.Heartbeat["internalUrl"].(string); ok {
			if parsed, err := url.Parse(strings.TrimSpace(raw)); err == nil {
				parts := strings.Split(strings.ToLower(parsed.Hostname()), ".")
				if len(parts) == 5 && parts[2] == "svc" && parts[3] == "cluster" && parts[4] == "local" && allowedSyncNamespace(parts[1], controlNS, gatewayNS) {
					return parts[1]
				}
			}
		}
	}
	return ""
}

func modelSyncEndpoint(base, id string) string {
	return strings.TrimRight(base, "/") + "/api/g/" + id + "/internal/model-credential-sync"
}

func clusterModelSyncEndpoint(id, ns string) string {
	return modelSyncEndpoint(fmt.Sprintf("http://gateway-edge-%s.%s.svc.cluster.local:3001", id, ns), id)
}

func (d PlatformStateAPIDeps) modelSyncTargets(ctx context.Context, id string) ([]string, error) {
	base := os.Getenv("GATEWAY_EDGE_INTERNAL_URL_TEMPLATE")
	if base != "" {
		base = strings.Replace(base, "{gatewayId}", id, 1)
		return []string{modelSyncEndpoint(base, id)}, nil
	}
	record, err := d.Store.GetFleetRegistry(ctx, id)
	if err != nil {
		return nil, err
	}
	if record != nil && record.Runtime != nil && *record.Runtime == "gce-vm" {
		value, _ := record.VM["internalIp"].(string)
		ip, err := netip.ParseAddr(value)
		if err != nil || !ip.Is4() || record.VM["status"] != "RUNNING" {
			return nil, errors.New("gateway VM unavailable")
		}
		return []string{modelSyncEndpoint("http://"+ip.String()+":3001", id)}, nil
	}
	controlNS := strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
	if controlNS == "" {
		controlNS = "octogee"
	}
	gatewayNS := strings.TrimSpace(os.Getenv("GATEWAY_NAMESPACE"))
	if gatewayNS == "" || gatewayNS == controlNS {
		return []string{clusterModelSyncEndpoint(id, controlNS)}, nil
	}
	if recorded := recordedGatewayNamespace(record, controlNS, gatewayNS); recorded == controlNS {
		return []string{
			clusterModelSyncEndpoint(id, controlNS),
			clusterModelSyncEndpoint(id, gatewayNS),
		}, nil
	}
	return []string{
		clusterModelSyncEndpoint(id, gatewayNS),
		clusterModelSyncEndpoint(id, controlNS),
	}, nil
}

func (d PlatformStateAPIDeps) modelSyncURL(ctx context.Context, id string) (string, error) {
	targets, err := d.modelSyncTargets(ctx, id)
	if err != nil {
		return "", err
	}
	return targets[0], nil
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
	targets, err := d.modelSyncTargets(ctx, id)
	if err != nil {
		return err
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(d.millis(), 10)
	sig := hex.EncodeToString(ed25519.Sign(key, append([]byte("v1\n"+id+"\n"+ts+"\n"), data...)))
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return deliverModelSync(ctx, &client, targets, ts, sig, data)
}

func isSyncDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func deliverModelSync(ctx context.Context, client *http.Client, targets []string, ts, sig string, data []byte) error {
	var lastErr error
	for i, target := range targets {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
		if reqErr != nil {
			return reqErr
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-byot-sync-timestamp", ts)
		req.Header.Set("x-byot-sync-signature", sig)
		res, doErr := client.Do(req)
		if doErr != nil {
			lastErr = doErr
			if i+1 < len(targets) && ctx.Err() == nil && isSyncDNSNotFound(doErr) {
				continue
			}
			return lastErr
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		res.Body.Close()
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("sync failed: %d", res.StatusCode)
		}
		return nil
	}
	return lastErr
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
