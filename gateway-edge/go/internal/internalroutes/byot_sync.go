package internalroutes

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/modelconfig"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

const (
	ByotSyncTimestampHeader = "x-byot-sync-timestamp"
	ByotSyncSignatureHeader = "x-byot-sync-signature"
	byotSyncMaxSkewMs       = 5 * 60 * 1000
)

var (
	digitsOnlyRe = regexp.MustCompile(`^\d+$`)
	sigHex128Re  = regexp.MustCompile(`^[a-fA-F0-9]{128}$`)
)

func CanonicalJSON(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case []any:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = CanonicalJSON(item)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			kb, _ := json.Marshal(k)
			parts = append(parts, string(kb)+":"+CanonicalJSON(val[k]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return "null"
		}
		return string(b)
	}
}

func IsValidByotSyncSignature(body any, gatewayID, pubKeyPEM, ts, sigHex string, nowMs int64) bool {
	pub, ok := auth.ParseEd25519PublicKeyPEM(pubKeyPEM)
	if !ok || !auth.IsValidGatewayID(gatewayID) || ts == "" || sigHex == "" {
		return false
	}
	if !digitsOnlyRe.MatchString(ts) || !sigHex128Re.MatchString(sigHex) {
		return false
	}
	tsMs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	diff := nowMs - tsMs
	if diff < 0 {
		diff = -diff
	}
	if diff > byotSyncMaxSkewMs {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	payload := fmt.Sprintf("v1\n%s\n%s\n%s", gatewayID, ts, CanonicalJSON(body))
	return ed25519.Verify(pub, []byte(payload), sig)
}

func SignByotSyncRequest(body any, gatewayID, privKeyPEM string, nowMs int64) (string, string, error) {
	priv, err := auth.ParseEd25519PrivateKeyPEM(privKeyPEM)
	if err != nil {
		return "", "", err
	}
	ts := strconv.FormatInt(nowMs, 10)
	payload := fmt.Sprintf("v1\n%s\n%s\n%s", gatewayID, ts, CanonicalJSON(body))
	sig := hex.EncodeToString(ed25519.Sign(priv, []byte(payload)))
	return ts, sig, nil
}

func RequireByotSyncAuth(getenv func(string) string, logger *logging.Logger, nowFn func() time.Time, next func(http.ResponseWriter, *http.Request, map[string]any, []byte)) http.HandlerFunc {
	if getenv == nil {
		getenv = os.Getenv
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		pubKey := strings.TrimSpace(getenv("BYOT_SYNC_INTERNAL_PUBLIC_KEY"))
		gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
		if _, ok := auth.ParseEd25519PublicKeyPEM(pubKey); !ok || gwID == "" {
			if logger != nil {
				logger.Error("model credential sync public key or gateway identity is not configured", nil)
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Internal auth unavailable"})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid body"})
			return
		}
		var body any
		if len(strings.TrimSpace(string(raw))) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(raw)))
			dec.UseNumber()
			if err := dec.Decode(&body); err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid internal auth"})
				return
			}
		} else {
			body = map[string]any{}
		}
		ts := r.Header.Get(ByotSyncTimestampHeader)
		sig := r.Header.Get(ByotSyncSignatureHeader)
		if !IsValidByotSyncSignature(body, gwID, pubKey, ts, sig, nowFn().UnixMilli()) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid internal auth"})
			return
		}
		bodyMap, _ := body.(map[string]any)
		next(w, r, bodyMap, raw)
	}
}

type ByotSyncDeps struct {
	Getenv      func(string) string
	Logger      *logging.Logger
	Now         func() time.Time
	SyncHandler func(ctx context.Context, payload map[string]any) error
	CallRPC     openclawrpc.LocalRPCCaller
}

func NewByotSyncHandler(deps ByotSyncDeps) http.Handler {
	getenv := deps.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	limiter := auth.NewRateLimiter(1200, time.Minute)
	syncFn := deps.SyncHandler
	if syncFn == nil {
		callRPC := deps.CallRPC
		if callRPC == nil {
			callRPC = func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
				return openclawrpc.InvokeLocalOpenClaw(ctx, strings.TrimSpace(getenv("GATEWAY_ID")), getenv, nil, 30*time.Second, method, params)
			}
		}
		syncFn = func(ctx context.Context, payload map[string]any) error {
			openclawDir := strings.TrimSpace(getenv("OPENCLAW_DIR"))
			if openclawDir == "" {
				openclawDir = "/home/node/.openclaw"
			}
			username, _ := payload["username"].(string)
			prov, _ := payload["provisioning"].(map[string]any)
			state, _ := prov["openclaw"].(map[string]any)
			if state["status"] != "complete" {
				return nil
			}
			sys, _ := payload["systemConfig"].(map[string]any)
			def, _ := payload["builderAgentDefault"].(map[string]any)
			house, _ := payload["freeTierModelRef"].(string)
			in := modelconfig.Input{Slug: username, Isolated: auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")), Policy: payload["resolvedPolicy"], House: house, BuilderDefault: def, System: sys, Active: payload["byotActive"] == true}
			if in.Isolated {
				if err := reconcileGatewayProfiles(ctx, getenv, username, in.SubscriptionProvider()); err != nil {
					return err
				}
			}
			if err := modelconfig.Apply(ctx, openclawDir, in, callRPC); err != nil {
				return err
			}
			if _, err := callRPC(ctx, "secrets.reload", map[string]any{}); err != nil {
				return err
			}
			receipt, err := callRPC(ctx, "models.authRefresh", map[string]any{"agentId": "octogee-" + username + "-coach"})
			if err != nil {
				return err
			}
			var result struct {
				Refreshed bool `json:"refreshed"`
			}
			if json.Unmarshal(receipt, &result) != nil || !result.Refreshed {
				return errors.New("model refresh did not complete")
			}
			return nil
		}
	}

	authed := RequireByotSyncAuth(getenv, deps.Logger, deps.Now, func(w http.ResponseWriter, r *http.Request, body map[string]any, _ []byte) {
		if body == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "username, planInputs and provisioning.openclaw.status required"})
			return
		}
		username, _ := body["username"].(string)
		planInputs, _ := body["planInputs"].(map[string]any)
		prov, _ := body["provisioning"].(map[string]any)
		oc, _ := prov["openclaw"].(map[string]any)
		status, _ := oc["status"].(string)
		if strings.TrimSpace(username) == "" || planInputs == nil || oc == nil || status == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "username, planInputs and provisioning.openclaw.status required"})
			return
		}
		if err := syncFn(r.Context(), body); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "model credential sync failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/model-credential-sync" && r.URL.Path != "/byot-sync") {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
			return
		}
		if !limiter.Allow(auth.ClientAddressKey(r, 0)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests, please try again later."})
			return
		}
		authed(w, r)
	})
}
