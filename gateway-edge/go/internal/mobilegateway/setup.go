package mobilegateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

type HTTPToken struct {
	Hash       string   `json:"hash"`
	Scopes     []string `json:"scopes"`
	IssuedAtMs int64    `json:"issuedAtMs"`
}

type Binding struct {
	ID                  string      `json:"id"`
	UID                 string      `json:"uid"`
	GatewayID           string      `json:"gatewayId"`
	WorkspaceSlug       string      `json:"workspaceSlug"`
	State               string      `json:"state"`
	SetupExpiresAt      int64       `json:"setupExpiresAt"`
	BootstrapHash       string      `json:"bootstrapHash,omitempty"`
	DeviceID            string      `json:"deviceId,omitempty"`
	PublicKey           string      `json:"publicKey,omitempty"`
	NodeTokenIssuedAtMs int64       `json:"nodeTokenIssuedAtMs,omitempty"`
	HTTPTokens          []HTTPToken `json:"httpTokens"`
	ResolvedSessionKey  string      `json:"resolvedSessionKey,omitempty"`
}

type Broker interface {
	Call(ctx context.Context, operation, id string, fields map[string]any) (*Binding, error)
}

type HTTPBroker struct {
	gatewayID string
	getenv    func(string) string
}

func NewHTTPBroker(gatewayID string, getenv func(string) string) *HTTPBroker {
	return &HTTPBroker{gatewayID: gatewayID, getenv: getenv}
}

func (b *HTTPBroker) Call(ctx context.Context, operation, id string, fields map[string]any) (*Binding, error) {
	base := strings.TrimSpace(b.getenv("OPENCLAW_CONTROL_BROKER_URL"))
	if base == "" {
		base = strings.TrimSpace(b.getenv("OCTOGEE_API_URL"))
	}
	if base == "" {
		return nil, errors.New("OPENCLAW_CONTROL_BROKER_URL or OCTOGEE_API_URL is required")
	}
	body := map[string]any{"gatewayId": b.gatewayID, "revisionId": b.getenv("GATEWAY_REVISION_ID"), "id": id}
	for k, v := range fields {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	hdr := http.Header{"Content-Type": {"application/json"}}
	resp, err := auth.InternalFetch(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/internal/mobile-devices/"+operation, hdr, raw, auth.InternalFetchOptions{Getenv: b.getenv, Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mobile-broker-%d", resp.StatusCode)
	}
	var out Binding
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.ID != id || out.GatewayID != b.gatewayID || out.UID == "" || out.HTTPTokens == nil {
		return nil, errors.New("Invalid mobile broker response")
	}
	return &out, nil
}

type RPC func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)

type Options struct {
	GatewayID string
	Getenv    func(string) string
	Broker    Broker
	RPC       RPC
	Now       func() time.Time
	Log       func(message string, fields map[string]any)
}

func Enabled(getenv func(string) string) bool {
	return auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) && openclawrpc.IsPerUserControlIdentity(getenv)
}

func Origin(getenv func(string) string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(getenv("API_PUBLIC_URL")))
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("Mobile gateway requires an HTTPS API_PUBLIC_URL origin")
	}
	return "https://" + strings.ToLower(u.Host), nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func NewSetupHandler(opts Options) http.Handler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, ok := auth.UIDFromContext(r.Context())
		if !ok || uid == "" {
			auth.WriteJSONError(w, http.StatusUnauthorized, "Authentication required")
			return
		}
		mount, isSetup := strings.CutSuffix(r.URL.EscapedPath(), "/setup")
		id, rest, routed := Route(mount, opts.GatewayID)
		if r.Method != http.MethodPost || !isSetup || !routed || rest != "/" || !Enabled(opts.Getenv) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "mobile-unavailable"})
			return
		}
		setup, status, err := issueSetup(r.Context(), opts, uid, id)
		if err != nil {
			message := err.Error()
			if status >= 500 {
				opts.Log("Mobile setup failed", map[string]any{"enrollmentId": id, "error": message})
				message = "mobile-setup-failed"
			}
			writeJSON(w, status, map[string]string{"error": message})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, setup)
	})
}

func issueSetup(ctx context.Context, opts Options, uid, id string) (map[string]any, int, error) {
	binding, err := opts.Broker.Call(ctx, "inspect", id, nil)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if uid != binding.UID || binding.State != "pending" || binding.BootstrapHash != "" {
		return nil, http.StatusForbidden, errors.New("mobile-setup-forbidden")
	}
	origin, err := Origin(opts.Getenv)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	publicURL := "wss" + strings.TrimPrefix(origin, "https") + "/g/" + opts.GatewayID + "/openclaw/mobile/" + binding.ID
	raw, err := opts.RPC(ctx, "device.pair.setupCode", map[string]any{"publicUrl": publicURL, "includeQr": true})
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	native, bootstrapToken, expiresAt, err := nativeSetup(raw, publicURL, opts.Now())
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	issued, err := opts.Broker.Call(ctx, "issued", binding.ID, map[string]any{"bootstrapHash": Digest(bootstrapToken), "setupExpiresAt": expiresAt})
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return map[string]any{
		"id":        binding.ID,
		"gatewayId": opts.GatewayID,
		"setupCode": native["setupCode"],
		"qrDataUrl": native["qrDataUrl"],
		"expiresAt": issued.SetupExpiresAt,
	}, http.StatusOK, nil
}

func nativeSetup(raw json.RawMessage, publicURL string, now time.Time) (map[string]any, string, int64, error) {
	var native map[string]any
	_ = json.Unmarshal(raw, &native)
	code, isString := native["setupCode"].(string)
	qr, _ := native["qrDataUrl"].(string)
	if _, isNumber := native["expiresAtMs"].(float64); !isString || !strings.HasPrefix(qr, "data:image/png;base64,") || !isNumber {
		return nil, "", 0, errors.New("Native pairing QR unavailable")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(code, "="))
	var payload map[string]any
	if err != nil || json.Unmarshal(decoded, &payload) != nil {
		return nil, "", 0, errors.New("Native pairing payload rejected")
	}
	bootstrapToken, _ := payload["bootstrapToken"].(string)
	if payload["url"] != publicURL || len(utf16.Encode([]rune(bootstrapToken))) < 16 {
		return nil, "", 0, errors.New("Native pairing payload rejected")
	}
	expiresAt, isInteger := integer(native["expiresAtMs"])
	if native["access"] != "full" || native["accessDowngraded"] == true || !isInteger || expiresAt <= now.UnixMilli() || payload["expiresAtMs"] != native["expiresAtMs"] {
		return nil, "", 0, errors.New("Native pairing setup is incomplete or expired")
	}
	return native, bootstrapToken, expiresAt, nil
}
