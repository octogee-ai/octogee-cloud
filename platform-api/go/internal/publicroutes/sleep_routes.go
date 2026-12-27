package publicroutes

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/sleepwake"
)

const (
	SleepWakeWebhookSecretEnv = "OCTOGEE_SLEEP_WAKE_WEBHOOK_SECRET"
	SleepWakeSignatureHeader  = "X-Octogee-Wake-Signature"
	SleepWakeTimestampHeader  = "X-Octogee-Wake-Timestamp"

	maxVerifyEdgeTicketBodyBytes = 4096
	maxEdgeTicketLength          = 512
	maxMattermostWebhookBytes    = 4096
	mattermostWebhookReplaySkew  = 5 * time.Minute
)

var (
	defaultEdgeTicketVerifyAllowedSAs = []string{"gateway-router"}
	mattermostWebhookIDRe             = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	mattermostWebhookAllowedEvents    = map[string]struct{}{
		"posted":         {},
		"post_edited":    {},
		"reaction_added": {},
	}
)

type SleepEdgeTicketStore interface {
	GetGatewayTicket(ctx context.Context, ticketID string) (*platformstate.GatewayTicket, error)
	GetControlTicket(ctx context.Context, ticketHash string) (*platformstate.ControlTicket, error)
}

type SleepEdgeTicketVerifyDeps struct {
	Store      SleepEdgeTicketStore
	Review     func(ctx context.Context, token string) (k8sauth.ReviewResult, error)
	Namespace  string
	AllowedSAs []string
	Logger     *servicelogger.Logger
	Now        func() time.Time
}

type verifyEdgeTicketRequest struct {
	GatewayID string `json:"gatewayId"`
	Ticket    string `json:"ticket"`
}

func sha256HexString(val string) string {
	sum := sha256.Sum256([]byte(val))
	return hex.EncodeToString(sum[:])
}

func isValidEdgeGatewayTicket(t *platformstate.GatewayTicket, gatewayID string, nowMs int64) bool {
	if t == nil || t.GatewayID != gatewayID || t.UID == "" || t.ExpiresAt <= nowMs {
		return false
	}
	if t.Grant != nil {
		if t.Grant["consumedAt"] != nil || t.Grant["redeemedAt"] != nil || t.Grant["revokedAt"] != nil {
			return false
		}
		if purpose, _ := t.Grant["purpose"].(string); purpose != "" {
			switch purpose {
			case "openclaw-ws", "voice-ws":
				return true
			default:
				return false
			}
		}
		if t.Grant["registeredAt"] != nil {
			return false
		}
	}
	return true
}

func isValidControlLaunchTicket(t *platformstate.ControlTicket, gatewayID string, nowMs int64) bool {
	return t != nil && t.GatewayID == gatewayID && t.UID != "" && t.RedeemedAt == nil && t.ExpiresAt > nowMs
}

func decodeStrictJSON(raw []byte, dst any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false
	}
	var trailing any
	return dec.Decode(&trailing) == io.EOF
}

// NewSleepEdgeTicketVerifyHandler serves POST /internal/sleep/verify-edge-ticket.
// It authenticates the caller with a projected Kubernetes SA JWT for audience
// "octogee-fleet-sleep" and SA allowlist (default: ["gateway-router"]), then
// performs a read-only validity check against platformstate without consuming
// the ticket.
func NewSleepEdgeTicketVerifyHandler(deps SleepEdgeTicketVerifyDeps) http.Handler {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	saList := deps.AllowedSAs
	if len(saList) == 0 {
		saList = defaultEdgeTicketVerifyAllowedSAs
	}
	allowedSAs := make(map[string]bool, len(saList))
	for _, sa := range saList {
		if trimmed := strings.TrimSpace(sa); trimmed != "" {
			allowedSAs[trimmed] = true
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			server.WriteJSON(w, http.StatusMethodNotAllowed, map[string]any{
				"valid": false,
				"error": "method_not_allowed",
			})
			return
		}

		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			server.WriteJSON(w, http.StatusUnauthorized, map[string]any{
				"valid": false,
				"error": "unauthenticated",
			})
			return
		}
		token := strings.TrimSpace(authHeader[len("Bearer "):])
		if !k8sauth.IsWellFormedServiceAccountJWT(token) {
			server.WriteJSON(w, http.StatusUnauthorized, map[string]any{
				"valid": false,
				"error": "invalid_token",
			})
			return
		}
		if deps.Review == nil {
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"valid": false,
				"error": "auth_unavailable",
			})
			return
		}
		res, err := deps.Review(r.Context(), token)
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Warn("[sleep-ticket-verify] token review failed", servicelogger.Fields{
					"error": err.Error(),
				})
			}
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"valid": false,
				"error": "auth_unavailable",
			})
			return
		}
		if !res.Authenticated {
			server.WriteJSON(w, http.StatusUnauthorized, map[string]any{
				"valid": false,
				"error": "unauthenticated",
			})
			return
		}
		if !slices.Contains(res.Audiences, sleepwake.Audience) {
			server.WriteJSON(w, http.StatusForbidden, map[string]any{
				"valid": false,
				"error": "forbidden_audience",
			})
			return
		}
		if deps.Namespace != "" && res.Namespace != deps.Namespace {
			server.WriteJSON(w, http.StatusForbidden, map[string]any{
				"valid": false,
				"error": "forbidden_caller",
			})
			return
		}
		if !allowedSAs[res.SAName] {
			server.WriteJSON(w, http.StatusForbidden, map[string]any{
				"valid": false,
				"error": "forbidden_caller",
			})
			return
		}

		raw, err := io.ReadAll(io.LimitReader(r.Body, maxVerifyEdgeTicketBodyBytes+1))
		if err != nil {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"valid": false,
				"error": "invalid_request",
			})
			return
		}
		if len(raw) > maxVerifyEdgeTicketBodyBytes {
			server.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
				"valid": false,
				"error": "payload_too_large",
			})
			return
		}

		var req verifyEdgeTicketRequest
		if !decodeStrictJSON(raw, &req) {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"valid": false,
				"error": "invalid_request",
			})
			return
		}
		req.GatewayID = strings.TrimSpace(req.GatewayID)
		req.Ticket = strings.TrimSpace(req.Ticket)
		if !validGatewayIDRe.MatchString(req.GatewayID) || req.Ticket == "" || len(req.Ticket) > maxEdgeTicketLength {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"valid": false,
				"error": "invalid_request",
			})
			return
		}
		if deps.Store == nil {
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"valid": false,
				"error": "ticket_store_unavailable",
			})
			return
		}

		nowMs := nowFn().UnixMilli()

		gwTicket, err := deps.Store.GetGatewayTicket(r.Context(), req.Ticket)
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Warn("[sleep-ticket-verify] gateway ticket lookup failed", servicelogger.Fields{
					"gatewayId": req.GatewayID,
					"error":     err.Error(),
				})
			}
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"valid": false,
				"error": "ticket_store_unavailable",
			})
			return
		}
		if isValidEdgeGatewayTicket(gwTicket, req.GatewayID, nowMs) {
			server.WriteJSON(w, http.StatusOK, map[string]any{"valid": true})
			return
		}

		ctrlTicket, err := deps.Store.GetControlTicket(r.Context(), sha256HexString(req.Ticket))
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Warn("[sleep-ticket-verify] control ticket lookup failed", servicelogger.Fields{
					"gatewayId": req.GatewayID,
					"error":     err.Error(),
				})
			}
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"valid": false,
				"error": "ticket_store_unavailable",
			})
			return
		}
		if isValidControlLaunchTicket(ctrlTicket, req.GatewayID, nowMs) {
			server.WriteJSON(w, http.StatusOK, map[string]any{"valid": true})
			return
		}

		server.WriteJSON(w, http.StatusUnauthorized, map[string]any{"valid": false})
	})
}

// MattermostWakeObservations coordinates concurrent REST and webhook
// deliveries on one API replica. PostgreSQL remains the durable authority.
type MattermostWakeObservations struct {
	mu      sync.Mutex
	pending map[[32]byte]*wakeObservation
}

type wakeObservation struct {
	at, expires     time.Time
	active          int
	failed, durable bool
}

// Finish reports the local cutoff submitted to storage, or zero if no
// receipt was saved. Database timestamps can be on a different clock.
type finishWakeObservation func(saved time.Time, failed bool)

func (c *MattermostWakeObservations) reserve(key [32]byte, at, received time.Time) (time.Time, finishWakeObservation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = make(map[[32]byte]*wakeObservation)
	}
	entry := c.pending[key]
	if entry != nil && entry.active == 0 && received.After(entry.expires) {
		delete(c.pending, key)
		entry = nil
	}
	if entry == nil {
		if len(c.pending) >= 1024 {
			for k, v := range c.pending {
				if v.active == 0 && received.After(v.expires) {
					delete(c.pending, k)
				}
			}
		}
		if len(c.pending) >= 1024 {
			return at, func(time.Time, bool) {}
		}
		entry = &wakeObservation{at: at}
		c.pending[key] = entry
	}
	if at.Before(entry.at) {
		entry.at = at
		entry.durable = false
	}
	entry.active++
	entry.expires = received.Add(2 * mattermostWebhookReplaySkew)
	return entry.at, func(saved time.Time, failed bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		entry.active--
		// A later pin cannot cover an earlier observation that arrived
		// while this caller was looking up the gateway or saving its hint.
		if !saved.IsZero() && !saved.After(entry.at) {
			entry.durable = true
		}
		entry.failed = entry.failed || failed
		// Unknown channels have no persistence obligation. They must not
		// displace overlapping requests or retain a slot on completion.
		if entry.active == 0 && (entry.durable || !entry.failed) {
			delete(c.pending, key)
		}
	}
}

// Another delivery may have observed the same mutation earlier but
// finished reading the response body while this caller was in lookup.
func (c *MattermostWakeObservations) earliest(key [32]byte, at time.Time) time.Time {
	if c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if entry := c.pending[key]; entry != nil && entry.at.Before(at) {
			return entry.at
		}
	}
	return at
}

type SleepMattermostWebhookDeps struct {
	WakeObservations *MattermostWakeObservations
	Store            interface {
		MattermostSleepWakeStore
		PreserveMattermostReceipt(context.Context, string, time.Time, [32]byte) error
	}
	SleepWaker sleepwake.Waker
	Secret     string
	Logger     *servicelogger.Logger
	Now        func() time.Time
}

type mattermostWakeWebhookPayload struct {
	ChannelID    string `json:"channelId"`
	PostID       string `json:"postId"`
	Event        string `json:"event"`
	OccurredAtMs int64  `json:"occurredAtMs"`
}

// VerifyMattermostWakeWebhook verifies the metadata-only sleep-wake webhook
// headers emitted by octogee-mattermost:
//   - X-Octogee-Wake-Timestamp: Unix milliseconds within ±5m of now
//   - X-Octogee-Wake-Signature: sha256=<hex(HMAC-SHA256(secret, timestamp + "." + rawBody))>
func VerifyMattermostWakeWebhook(rawBody []byte, timestamp, signature, secret string, now time.Time) bool {
	secret = strings.TrimSpace(secret)
	timestamp = strings.TrimSpace(timestamp)
	signature = strings.TrimSpace(signature)
	if secret == "" || timestamp == "" || signature == "" {
		return false
	}
	if !commandDigitsRe.MatchString(timestamp) {
		return false
	}
	tsMs, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || tsMs <= 0 {
		return false
	}
	delta := now.UTC().UnixMilli() - tsMs
	if delta < 0 {
		delta = -delta
	}
	if delta > mattermostWebhookReplaySkew.Milliseconds() {
		return false
	}
	hexSig, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(hexSig) != sha256.Size*2 {
		return false
	}
	providedMAC, err := hex.DecodeString(hexSig)
	if err != nil || len(providedMAC) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	expectedMAC := mac.Sum(nil)
	return hmac.Equal(providedMAC, expectedMAC)
}

func (event mattermostWakeWebhookPayload) fingerprint() [32]byte {
	canonical, _ := json.Marshal(event)
	return sha256.Sum256(canonical)
}

// NewSleepMattermostWebhookHandler serves POST /internal/sleep/mattermost-webhook.
// Fails closed with 503 when OCTOGEE_SLEEP_WAKE_WEBHOOK_SECRET is unset.
func NewSleepMattermostWebhookHandler(deps SleepMattermostWebhookDeps) http.Handler {
	secret := strings.TrimSpace(deps.Secret)
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	observations := deps.WakeObservations
	if observations == nil {
		observations = &MattermostWakeObservations{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			server.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if secret == "" {
			server.WriteError(w, http.StatusServiceUnavailable, "sleep_wake_webhook_disabled")
			return
		}

		rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxMattermostWebhookBytes+1))
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if len(rawBody) > maxMattermostWebhookBytes {
			server.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large")
			return
		}

		received := nowFn()
		if !VerifyMattermostWakeWebhook(
			rawBody,
			r.Header.Get(SleepWakeTimestampHeader),
			r.Header.Get(SleepWakeSignatureHeader),
			secret,
			received,
		) {
			if deps.Logger != nil {
				deps.Logger.Warn("[sleep-mm-webhook] rejected webhook with invalid signature or timestamp")
			}
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		var payload mattermostWakeWebhookPayload
		if !decodeStrictJSON(rawBody, &payload) {
			server.WriteError(w, http.StatusBadRequest, "invalid_payload")
			return
		}
		if !mattermostWebhookIDRe.MatchString(payload.ChannelID) ||
			!mattermostWebhookIDRe.MatchString(payload.PostID) ||
			payload.OccurredAtMs <= 0 {
			server.WriteError(w, http.StatusBadRequest, "invalid_payload")
			return
		}
		if _, ok := mattermostWebhookAllowedEvents[payload.Event]; !ok {
			server.WriteError(w, http.StatusBadRequest, "invalid_payload")
			return
		}

		// Producers must sign each delivery attempt at send time, preserving
		// occurredAtMs. After a complete storage outage, a second replica
		// cannot distinguish an unchanged signature from a slow producer.
		// Both timestamps are signed by the producer. Translate only the age
		// of the event so clock skew cannot make a fresh post look stale.
		signedAt, _ := strconv.ParseInt(strings.TrimSpace(r.Header.Get(SleepWakeTimestampHeader)), 10, 64)
		age := max(time.Duration(0), time.UnixMilli(signedAt).Sub(time.UnixMilli(payload.OccurredAtMs)))
		// Retries can be re-signed or re-encoded. Fingerprint the validated
		// fields so an old delivery cannot move forward into the next cycle.
		key := payload.fingerprint()
		observed, finish := observations.reserve(key, received.Add(-age), received)
		// Publish the cutoff before a slow channel lookup lets another
		// replica handle a retry or a delayed REST response. Only the hash
		// and timing are stored until the gateway is known.
		var saved time.Time
		if deps.Store != nil && deps.Store.PreserveMattermostReceipt(r.Context(), "", observed, key) == nil {
			saved = observed
		}
		gwID, lookupErr := resolveMattermostGatewayForWake(r.Context(), deps.Store, nil, payload.ChannelID, "", "")
		if lookupErr != nil {
			finish(saved, true)
			w.Header().Set("Retry-After", "1")
			server.WriteError(w, http.StatusServiceUnavailable, "wake_lookup_failed")
			return
		}
		if gwID == "" {
			finish(saved, false)
			server.WriteJSON(w, http.StatusAccepted, map[string]any{
				"accepted": true,
				"woke":     false,
			})
			return
		}

		observed = observations.earliest(key, observed)
		occurredAtMs, err := deps.Store.RecordMattermostWebhook(r.Context(), gwID, observed, key)
		durable := err == nil || occurredAtMs > 0
		if !durable {
			// A cancelled request or transient pool failure can precede the
			// fingerprint insert. Make one bounded receipt-only attempt before
			// returning 503 so even a retry on another replica has the cutoff.
			save, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
			durable = deps.Store.PreserveMattermostReceipt(save, gwID, observed, key) == nil
			cancel()
		}
		if durable {
			saved = observed
		}
		finish(saved, !durable)
		woke := occurredAtMs > 0 && wakeGatewayIfSleeping(r.Context(), deps.SleepWaker, deps.Store.GetGatewaySleepState, gwID, sleepwake.ReasonMattermostPost, occurredAtMs, deps.Logger)
		if err != nil {
			w.Header().Set("Retry-After", "1")
			server.WriteError(w, http.StatusServiceUnavailable, "wake_persistence_failed")
			return
		}

		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"accepted":  true,
			"gatewayId": gwID,
			"woke":      woke,
		})
	})
}
