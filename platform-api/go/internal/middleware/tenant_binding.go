package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	GatewayBindingMismatchReason = "request names a gatewayId other than the bound gateway"
	RetiredVMBindingDenialReason = "retired computer bindings may only reach final-checkpoint routes"
	GatewaySleepingDenialCode    = "gateway_sleeping"
	GatewaySleepingDenialReason  = "gateway is sleeping"
	UserIdentityBrokerPath       = "/internal/user-identity/verify"
	DefaultProjectedAPITokenPath = k8sauth.DefaultProjectedAPITokenPath
	postWakeFreshReviewWindowMs  = 60_000
)

type GatewaySleepStateReader interface {
	GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
}

type verifiedSleepStateGatewayCtxKey struct{}

func withVerifiedSleepStateGateway(ctx context.Context, gatewayID string) context.Context {
	return context.WithValue(ctx, verifiedSleepStateGatewayCtxKey{}, gatewayID)
}

func hasVerifiedSleepStateGateway(ctx context.Context, gatewayID string) bool {
	if ctx == nil || gatewayID == "" {
		return false
	}
	v, _ := ctx.Value(verifiedSleepStateGatewayCtxKey{}).(string)
	return v == gatewayID
}

func IsGatewaySleepBlocked(state *platformstate.GatewaySleepState) bool {
	if state == nil {
		return false
	}
	return state.SleepState == platformstate.SleepStateSleeping ||
		state.SleepState == platformstate.SleepStateSleepingPrep
}

func requiresFreshTokenReviewForSleepState(state *platformstate.GatewaySleepState, nowMs int64) bool {
	if state == nil {
		return false
	}
	if state.SleepState == platformstate.SleepStateWaking {
		return true
	}
	return state.SleepState == platformstate.SleepStateAwake &&
		state.LastWokeAt != nil &&
		nowMs-*state.LastWokeAt <= postWakeFreshReviewWindowMs
}

var GatewayCredentialRoutes = map[string]struct{}{
	"/internal/fleet/blob/materialization/read-url":          {},
	"/internal/fleet/blob/materialization/manifest/read-url": {},
	"/internal/fleet/vm-runtime":                             {},
	"/internal/fleet/assigned-users":                         {},
	"/internal/fleet/assignment-watch":                       {},
	"/internal/fleet/configured-builder-bootstrap":           {},
	"/internal/fleet/builder-identity":                       {},
	"/internal/fleet/npm-registry-credentials":               {},
	"/internal/fleet/user-snapshot":                          {},
	"/internal/fleet/migration/target-import-permit":         {},
	"/internal/fleet/runtime-reset-ack":                      {},
	"/internal/fleet/provision-mattermost":                   {},
}

const (
	vmHomeHeader           = "x-octogee-vm-home-token"
	vmHomeAudience         = "octogee-api-vm-home"
	vmUserIdentityHeader   = "x-octogee-vm-user-identity-token"
	vmUserIdentityAudience = "octogee-api-vm-user-identity"
)

var computerHomeRoutes = map[string]struct{}{
	"/internal/fleet/computer-home/checkpoint-url": {},
	"/internal/fleet/computer-home/commit":         {},
	"/internal/fleet/computer-home/download-url":   {},
	"/internal/fleet/computer-home/prune":          {},
}

var SidecarBrokerRoutes = map[string]struct{}{
	"/internal/connectors/access-token":                {},
	"/internal/fleet/blob/project/upload-url":          {},
	"/internal/fleet/blob/workspace/upload":            {},
	"/internal/connectors/github-project-clone-access": {},
	"/internal/openclaw/activity/agent-identity":       {},
	"/internal/workspace-commit/verify-proof":          {},
	"/internal/owner-automations/authorize":            {},
	UserIdentityBrokerPath:                             {},
}

var InternalSelfAuthenticatedRoutes = map[string]struct{}{
	"/internal/mattermost/commands/control-ui": {},
	"/internal/model-keys/issue":               {},
	"/internal/model-keys/revoke":              {},
	"/internal/sleep/verify-edge-ticket":       {},
	"/internal/sleep/mattermost-webhook":       {},
}

var SelfScopedInternalBrokerRoutes = map[string]struct{}{
	"/internal/fleet/blob/workspace/upload":                  {},
	"/internal/fleet/blob/materialization/read-url":          {},
	"/internal/fleet/blob/materialization/manifest/read-url": {},
	"/internal/computer/agent-context":                       {},
	"/internal/computer/verify-approval":                     {},
	"/internal/connectors/access-token":                      {},
	"/internal/connectors/github-project-clone-access":       {},
	"/internal/byok/agent-usage-status":                      {},
	"/internal/byok/broker-inspect":                          {},
	"/internal/byok/byosub-cred":                             {},
	"/internal/byok/byosub-cred-syncback":                    {},
	"/internal/byok/api-key":                                 {},
	"/internal/byok/agent-model-token":                       {},
	"/internal/byok/byosub-flow":                             {},
	"/internal/byok/byosub-user":                             {},
	"/internal/byok/byosub-flow-read":                        {},
	"/internal/fleet/configured-builder-bootstrap":           {},
	"/internal/fleet/ephemeral-writer/claim":                 {},
	"/internal/fleet/schedule-checkpoint":                    {},
	"/internal/fleet/schedule-restore":                       {},
	"/internal/fleet/workspace-checkpoint":                   {},
	"/internal/fleet/builder-identity":                       {},
	"/internal/fleet/npm-registry-credentials":               {},
	"/internal/fleet/user-snapshot":                          {},
	"/internal/fleet/reconcile-project-coach-membership":     {},
	"/internal/fleet/workspace-access":                       {},
	"/internal/fleet/migration/target-import-permit":         {},
	"/internal/fleet/builder-runtime-state/download-url":     {},
	"/internal/fleet/builder-runtime-state/snapshot-urls":    {},
	"/internal/fleet/builder-runtime-state/prune":            {},
	"/internal/fleet/agent-anchors/report":                   {},
	"/internal/fleet/agent-anchors/read":                     {},
	"/internal/fleet/computer-home/checkpoint-url":           {},
	"/internal/fleet/computer-home/commit":                   {},
	"/internal/fleet/computer-home/download-url":             {},
	"/internal/fleet/computer-home/prune":                    {},
	"/internal/fleet/openclaw-boot/claim":                    {},
	"/internal/fleet/openclaw-boot/healthy":                  {},
	"/internal/fleet/uid-for-slug":                           {},
	"/internal/fleet/vm-runtime":                             {},
	"/internal/fleet/computer-egress":                        {},
	"/internal/openclaw-control/redeem":                      {},
	"/internal/openclaw-control/authorize":                   {},
	"/internal/openclaw-control/profile":                     {},
	"/internal/openclaw-control/tool-conversation":           {},
	"/internal/voice/conversation":                           {},
	"/internal/voice/turn":                                   {},
	"/internal/voice/bind":                                   {},
	"/internal/voice/end":                                    {},
	"/internal/voice/archive":                                {},
	"/internal/openclaw-control/mattermost/authorize":        {},
	"/internal/openclaw-control/mattermost/channels":         {},
	"/internal/workspace-git/authorize":                      {},
	"/internal/channel-agent-readiness/authorize":            {},
	"/internal/openclaw/notifications/final-reply":           {},
	"/internal/openclaw/activity/session-context":            {},
	"/internal/openclaw/activity/dispatch-context":           {},
	"/internal/openclaw/activity/conversation-access":        {},
	"/internal/openclaw/activity/run-control-access":         {},
}

var FinalHomeCheckpointRoutes = map[string]struct{}{
	"/internal/fleet/vm-runtime":                   {},
	"/internal/fleet/computer-home/checkpoint-url": {},
	"/internal/fleet/computer-home/commit":         {},
	"/internal/fleet/computer-home/prune":          {},
}

var OwnGitKeyReleaseRoutes = map[string]struct{}{
	"/internal/fleet/git-key/release":  {},
	"/internal/gitea/release-user-key": {},
}

// QuiescingSharedGatewayRoutes lists the exact non-self-scoped migration-handoff,
// flush-source, and rollback routes a quiescing source shared gateway must reach
// before cutover completes. All other tenant-bound routes require a serving assignment.
var QuiescingSharedGatewayRoutes = map[string]struct{}{
	"/internal/gitea/http-token":                {},
	"/internal/gitea/ensure-org":                {},
	"/internal/gitea/ensure-project-coach-repo": {},
	"/internal/gitea/ensure-system-config-repo": {},
	"/internal/gitea/repo-exists":               {},
	"/internal/gitea/release-user-key":          {},
	"/internal/fleet/git-key/release":           {},
	"/internal/fleet/blob/upload-url":           {},
	"/internal/fleet/blob/manifest/write-url":   {},
	"/internal/fleet/blob/manifest/read-url":    {},
	"/internal/fleet/blob/project/upload-url":   {},
	"/internal/fleet/prestop-flush":             {},
}

var CorePlatformOnlyRoutes = map[string]struct{}{
	"/internal/model-keys/issue":          {},
	"/internal/model-keys/revoke":         {},
	"/internal/fleet/npm-cache-authorize": {},
}

func NormalizeTenantPolicyPath(path string) string {
	out := strings.ToLower(path)
	for len(out) > 1 && strings.HasSuffix(out, "/") {
		out = out[:len(out)-1]
	}
	if out == "" {
		return "/"
	}
	return out
}

type TenantBindingHealth = server.TenantBindingHealth

type TenantBindingHealthState struct {
	mu    sync.RWMutex
	value TenantBindingHealth
}

func NewTenantBindingHealthState() *TenantBindingHealthState {
	return &TenantBindingHealthState{
		value: TenantBindingHealth{Status: "pending"},
	}
}

func (s *TenantBindingHealthState) Get() TenantBindingHealth {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.value
}

func (s *TenantBindingHealthState) Set(v TenantBindingHealth) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = v
}

type TenantBindingSelfCheckOptions struct {
	Reviewer  Reviewer
	TokenPath string
	InCluster *bool
	Logger    *servicelogger.Logger
}

func StartTenantBindingSelfCheck(ctx context.Context, state *TenantBindingHealthState, opts TenantBindingSelfCheckOptions) {
	inCluster := os.Getenv("KUBERNETES_SERVICE_HOST") != ""
	if opts.InCluster != nil {
		inCluster = *opts.InCluster
	}
	if !inCluster {
		state.Set(TenantBindingHealth{Status: "skipped", Reason: "not-in-kubernetes"})
		return
	}
	tokenPath := opts.TokenPath
	if tokenPath == "" {
		tokenPath = DefaultProjectedAPITokenPath
	}
	go func() {
		raw, err := os.ReadFile(tokenPath)
		if err != nil {
			reason := err.Error()
			if opts.Logger != nil {
				opts.Logger.Error("FATAL: tenant-binding self-check failed", servicelogger.Fields{"reason": reason})
			}
			state.Set(TenantBindingHealth{Status: "unhealthy", CheckedAt: time.Now().UTC().Format(time.RFC3339), Reason: reason})
			return
		}
		token := strings.TrimSpace(string(raw))
		if token == "" {
			reason := "empty projected token at " + tokenPath
			if opts.Logger != nil {
				opts.Logger.Error("FATAL: tenant-binding self-check failed", servicelogger.Fields{"reason": reason})
			}
			state.Set(TenantBindingHealth{Status: "unhealthy", CheckedAt: time.Now().UTC().Format(time.RFC3339), Reason: reason})
			return
		}
		review, err := opts.Reviewer(ctx, token)
		if err != nil || !review.Authenticated {
			reason := "projected token was not authenticated for octogee-api audience"
			if err != nil {
				reason = err.Error()
			}
			if opts.Logger != nil {
				opts.Logger.Error("FATAL: tenant-binding self-check failed", servicelogger.Fields{"reason": reason})
			}
			state.Set(TenantBindingHealth{Status: "unhealthy", CheckedAt: time.Now().UTC().Format(time.RFC3339), Reason: reason})
			return
		}
		state.Set(TenantBindingHealth{Status: "healthy", CheckedAt: time.Now().UTC().Format(time.RFC3339)})
	}()
}

type boundTenantNamespaceCtxKey struct{}

func withBoundTenantNamespace(ctx context.Context, ns string) context.Context {
	if ns == "" {
		return ctx
	}
	return context.WithValue(ctx, boundTenantNamespaceCtxKey{}, ns)
}

func boundTenantNamespaceFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	ns, _ := ctx.Value(boundTenantNamespaceCtxKey{}).(string)
	return ns
}

type TenantBindingMiddlewareOptions struct {
	Reviewer         Reviewer
	Store            TenantStateReader
	SleepState       GatewaySleepStateReader
	Namespace        string
	GatewayNamespace string
	Metrics          *server.Metrics
	Logger           *servicelogger.Logger
	Now              func() time.Time
}

func boundTenantForReview(tenant BoundTenant, review ExtendedReviewResult) BoundTenant {
	if tenant.Kind != "gateway" || review.PodName == "" || review.PodUID == "" {
		return tenant
	}
	tenant.SAName = review.SAName
	if review.ComputeInstance != nil {
		tenant.PodName = GatewayVmPodName(tenant.GatewayID, review.ComputeInstance.InstanceID)
	} else {
		tenant.PodName = review.PodName
	}
	tenant.PodUID = review.PodUID
	return tenant
}

func NewTenantBindingMiddleware(opts TenantBindingMiddlewareOptions, next http.Handler) http.Handler {
	namespace := strings.TrimSpace(opts.Namespace)
	gatewayNamespace := strings.TrimSpace(opts.GatewayNamespace)
	if namespace == "" {
		namespace = strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
		if namespace == "" {
			namespace = "octogee"
		}
	}
	if gatewayNamespace == "" {
		gatewayNamespace = strings.TrimSpace(os.Getenv("GATEWAY_NAMESPACE"))
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepReader := opts.SleepState
	if sleepReader == nil && opts.Store != nil {
		sleepReader, _ = opts.Store.(GatewaySleepStateReader)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get(k8sauth.K8sSATokenHeader))
		if token == "" {
			opts.Metrics.ObserveTenantBindingAttempt("missing", "none")
			next.ServeHTTP(w, r)
			return
		}
		if !k8sauth.IsWellFormedServiceAccountJWT(token) {
			opts.Metrics.ObserveTenantBindingAttempt("malformed", "none")
			if opts.Logger != nil {
				opts.Logger.WarnContext(r.Context(), "[tenant-binding] service account token malformed", servicelogger.Fields{"route": r.URL.Path})
			}
			next.ServeHTTP(w, r)
			return
		}
		if opts.Reviewer == nil {
			opts.Metrics.ObserveTenantBindingAttempt("reviewer_error", "none")
			next.ServeHTTP(w, r)
			return
		}
		review, err := opts.Reviewer(r.Context(), token)
		if err != nil {
			opts.Metrics.ObserveTenantBindingAttempt("reviewer_error", "none")
			if opts.Logger != nil {
				opts.Logger.WarnContext(r.Context(), "[tenant-binding] TokenReview failed", servicelogger.Fields{"route": r.URL.Path, "error": err.Error()})
			}
			next.ServeHTTP(w, r)
			return
		}
		if !review.Authenticated {
			opts.Metrics.ObserveTenantBindingAttempt("invalid", "none")
			if opts.Logger != nil {
				opts.Logger.Warn("[tenant-binding] service account token rejected", servicelogger.Fields{"category": review.rejection})
			}
			next.ServeHTTP(w, r)
			return
		}
		if !slices.Contains(review.Audiences, k8sauth.TenantBindingAudience) {
			opts.Metrics.ObserveTenantBindingAttempt("audience_mismatch", "none")
			next.ServeHTTP(w, r)
			return
		}
		mapped, err := MapReviewToTenantWithGatewayNamespace(r.Context(), opts.Store, review, namespace, gatewayNamespace)
		if err != nil {
			opts.Metrics.ObserveTenantBindingAttempt("reviewer_error", "none")
			if opts.Logger != nil {
				opts.Logger.WarnContext(r.Context(), "[tenant-binding] tenant lookup failed", servicelogger.Fields{"route": r.URL.Path, "error": err.Error()})
			}
			next.ServeHTTP(w, r)
			return
		}
		needFresh := mapped.Attached && mapped.Retiring
		var sleepVerifiedGateway string
		if mapped.Attached && mapped.Tenant.Kind == "gateway" && sleepReader != nil {
			sleepState, serr := sleepReader.GetGatewaySleepState(r.Context(), mapped.Tenant.GatewayID)
			if serr != nil {
				opts.Metrics.ObserveTenantBindingAttempt("sleep_state_error", "gateway")
				if opts.Logger != nil {
					opts.Logger.WarnContext(r.Context(), "[tenant-binding] gateway sleep state lookup failed", servicelogger.Fields{
						"route":     r.URL.Path,
						"gatewayId": mapped.Tenant.GatewayID,
						"error":     serr.Error(),
					})
				}
				server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "gateway sleep state unavailable",
					"code":  GatewaySleepingDenialCode,
				})
				return
			}
			if IsGatewaySleepBlocked(sleepState) {
				opts.Metrics.ObserveTenantBindingAttempt(GatewaySleepingDenialCode, "gateway")
				if opts.Logger != nil {
					opts.Logger.WarnContext(r.Context(), "[tenant-binding] rejected request from sleeping gateway", servicelogger.Fields{
						"route":      r.URL.Path,
						"gatewayId":  mapped.Tenant.GatewayID,
						"sleepState": sleepState.SleepState,
					})
				}
				server.WriteJSON(w, http.StatusForbidden, map[string]any{
					"error": GatewaySleepingDenialReason,
					"code":  GatewaySleepingDenialCode,
				})
				return
			}
			if requiresFreshTokenReviewForSleepState(sleepState, nowFn().UnixMilli()) {
				needFresh = true
			}
			sleepVerifiedGateway = mapped.Tenant.GatewayID
		}
		if needFresh {
			fresh, err := opts.Reviewer(r.Context(), token, ReviewOptions{Fresh: true})
			if err != nil {
				opts.Metrics.ObserveTenantBindingAttempt("reviewer_error", "none")
				next.ServeHTTP(w, r)
				return
			}
			if !fresh.Authenticated || fresh.SAName != review.SAName || fresh.PodUID != review.PodUID {
				opts.Metrics.ObserveTenantBindingAttempt("invalid", "none")
				next.ServeHTTP(w, r)
				return
			}
		}
		opts.Metrics.ObserveTenantBindingAttempt(string(mapped.Result), mapped.Tenant.Kind)
		origReq := r
		if mapped.Attached {
			bound := boundTenantForReview(mapped.Tenant, review)
			ctx := WithBoundTenant(r.Context(), bound)
			if review.Namespace != "" {
				ctx = withBoundTenantNamespace(ctx, review.Namespace)
			}
			if sleepVerifiedGateway != "" {
				ctx = withVerifiedSleepStateGateway(ctx, sleepVerifiedGateway)
			}
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
		if origReq != r && r.Pattern != "" {
			origReq.Pattern = r.Pattern
		}
	})
}

type ProductTenantRoutes struct {
	PlatformActorRoutes    map[string][]string
	UserTargetedRoutes     []string
	PlatformOnlyRoutes     []string
	TenantBoundAPIRoutes   []string
	SelfScopedBrokerRoutes []string
}

type TenantDenial struct {
	Method  string
	Path    string
	Reason  string
	Cause   string
	Tenant  BoundTenant
	AgentID string
}

type TenantAccessRecord struct {
	ResponseCompleted bool
	Method            string
	Path              string
	Decision          string
	Status            int
	Reason            string
	Tenant            BoundTenant
	PodName           string
	AgentID           string
}

type TenantEnforcementStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
	HasRunningInboundMigration(ctx context.Context, uid, gatewayID string) (bool, error)
	ReadHeldBuilderGitAccess(ctx context.Context, bound BoundTenant, slug, operation string) (string, error)
	RecordAccessDenial(ctx context.Context, at int64, gatewayID string, uid *string, reason string, detail map[string]any) error
}

type FlowGatewayReader func(ctx context.Context, flowID string) (string, error)

type TenantEnforcementOptions struct {
	Store           TenantEnforcementStore
	SleepState      GatewaySleepStateReader
	ReadFlowGateway FlowGatewayReader
	ProductRoutes   ProductTenantRoutes
	EnforceWhen     func(r *http.Request) bool
	OnDenied        func(ctx context.Context, denial TenantDenial)
	OnAccess        func(record TenantAccessRecord)
	Logger          *servicelogger.Logger
}

func matchesPolicyRoute(path, entry string) bool {
	np := NormalizeTenantPolicyPath(path)
	ne := NormalizeTenantPolicyPath(entry)
	return np == ne || strings.HasPrefix(np, ne+"/")
}

func platformBindingAuthorized(bound BoundTenant, path string, pr ProductTenantRoutes) bool {
	for _, entry := range pr.PlatformActorRoutes[bound.Actor] {
		if matchesPolicyRoute(path, entry) {
			return true
		}
	}
	switch bound.Actor {
	case "artifact-worker":
		return path == "/internal/chat-artifacts" || strings.HasPrefix(path, "/internal/chat-artifacts/")
	case "npm-cache-proxy":
		return path == "/internal/fleet/npm-cache-authorize"
	case "product-api":
		return matchesPolicyRoute(path, "/internal/platform")
	case "glm-controller":
		return path == "/internal/model-keys/issue" || path == "/internal/model-keys/revoke"
	default:
		return false
	}
}

func routeIsPlatformOnly(path string, pr ProductTenantRoutes) bool {
	norm := NormalizeTenantPolicyPath(path)
	if _, ok := CorePlatformOnlyRoutes[norm]; ok {
		return true
	}
	if matchesPolicyRoute(path, "/internal/chat-artifacts") || matchesPolicyRoute(path, "/internal/platform") {
		return true
	}
	for _, entry := range pr.PlatformOnlyRoutes {
		if matchesPolicyRoute(path, entry) {
			return true
		}
	}
	return false
}

func isSelfScopedInternalBrokerRoute(path string, pr ProductTenantRoutes) bool {
	norm := NormalizeTenantPolicyPath(path)
	if _, ok := SelfScopedInternalBrokerRoutes[norm]; ok {
		return true
	}
	for _, entry := range pr.SelfScopedBrokerRoutes {
		if matchesPolicyRoute(norm, entry) {
			return true
		}
	}
	return norm == "/internal/agent-imports" || strings.HasPrefix(norm, "/internal/agent-imports/")
}

// These handlers read opaque bytes. Their tenant fields live in the URL
// or are checked by the upload handler. Never buffer or decode their files.
func binaryTenantUpload(r *http.Request) bool {
	path := NormalizeTenantPolicyPath(r.URL.Path)
	if r.Method == http.MethodPost && path == "/internal/fleet/blob/workspace/upload" {
		return true
	}
	if r.Method != http.MethodPut {
		return false
	}
	for _, prefix := range []string{"/internal/agent-imports/archives/", "/internal/agent-imports/blobs/", "/internal/agent-imports/exports/snapshots/"} {
		if id, ok := strings.CutPrefix(path, prefix); ok && id != "" && !strings.Contains(id, "/") {
			return true
		}
	}
	return false
}

// Inspect the same bytes as the JSON handler, regardless of the supplied
// media type. Do not treat a failed read or partial decode as an empty map.
func tenantBody(r *http.Request) (map[string]any, error) {
	if r.Body == nil || r.Body == http.NoBody || binaryTenantUpload(r) {
		return nil, nil
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if len(raw) == 0 {
		return nil, nil
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, errors.New("invalid request object")
	}
	return body, nil
}

func TenantAccessLogger(logger *servicelogger.Logger) func(TenantAccessRecord) {
	return func(a TenantAccessRecord) {
		tenant := map[string]any{"kind": "unbound"}
		switch a.Tenant.Kind {
		case "gateway":
			tenant["kind"] = "gateway"
			tenant["gatewayId"] = a.Tenant.GatewayID
			if a.Tenant.OwnerUID != "" {
				tenant["ownerUid"] = a.Tenant.OwnerUID
			}
		case "platform":
			tenant["kind"] = "platform"
			tenant["actor"] = a.Tenant.Actor
		}
		fields := servicelogger.Fields{"category": "data-access", "tenant": tenant, "method": a.Method, "path": a.Path, "decision": a.Decision, "status": a.Status, "responseCompleted": a.ResponseCompleted}
		if a.AgentID != "" {
			fields["agentId"] = a.AgentID
		}
		if a.PodName != "" {
			fields["podName"] = a.PodName
		}
		if a.Reason != "" {
			fields["reason"] = a.Reason
		}
		logger.Info("[data-access] "+a.Method+" "+a.Path+" "+a.Decision, fields)
	}
}

func addNonEmptyString(dst []string, v any) []string {
	if s, ok := v.(string); ok {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return append(dst, trimmed)
		}
	}
	return dst
}

func requestedGatewayIDs(r *http.Request, body map[string]any) []string {
	var out []string
	out = addNonEmptyString(out, body["gatewayId"])
	out = addNonEmptyString(out, r.PathValue("gatewayId"))
	out = addNonEmptyString(out, r.URL.Query().Get("gatewayId"))
	return out
}

func requestedUIDs(r *http.Request, body map[string]any) []string {
	var out []string
	out = addNonEmptyString(out, body["uid"])
	out = addNonEmptyString(out, body["ownerUid"])
	out = addNonEmptyString(out, body["actorUid"])
	out = addNonEmptyString(out, r.PathValue("uid"))
	if arr, ok := body["targetUserIds"].([]any); ok {
		for _, item := range arr {
			out = addNonEmptyString(out, item)
		}
	}
	return out
}

func requestedSlugs(r *http.Request, body map[string]any) []string {
	var out []string
	out = addNonEmptyString(out, body["slug"])
	out = addNonEmptyString(out, body["workspaceSlug"])
	out = addNonEmptyString(out, body["org"])
	out = addNonEmptyString(out, r.PathValue("slug"))
	out = addNonEmptyString(out, r.URL.Query().Get("slug"))
	out = addNonEmptyString(out, r.URL.Query().Get("org"))
	return out
}

func allowsQuiescingSharedAssignment(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	_, ok := QuiescingSharedGatewayRoutes[NormalizeTenantPolicyPath(r.URL.Path)]
	return ok
}

func sharedGatewayAssignmentAllowed(ctx context.Context, store TenantEnforcementStore, bound BoundTenant, uid string, r *http.Request) (bool, error) {
	if bound.OwnerUID != "" {
		return true, nil
	}
	if store == nil {
		return false, nil
	}
	assignment, err := store.GetAssignment(ctx, bound.GatewayID, uid)
	if err != nil {
		return false, err
	}
	if assignment == nil {
		return false, nil
	}
	if assignment.State == "serving" {
		return true, nil
	}
	if assignment.State == "quiescing" && allowsQuiescingSharedAssignment(r) {
		return true, nil
	}
	return false, nil
}

func uidBelongsToGateway(ctx context.Context, store TenantEnforcementStore, uid string, bound BoundTenant, r *http.Request) (bool, error) {
	u, err := store.GetUser(ctx, uid)
	if err != nil {
		return false, err
	}
	if u != nil && u.Gateway != nil && u.Gateway.GatewayID == bound.GatewayID {
		return sharedGatewayAssignmentAllowed(ctx, store, bound, uid, r)
	}
	root, err := store.GetGatewayRoot(ctx, bound.GatewayID)
	if err != nil {
		return false, err
	}
	if root == nil || root.DesiredStatus == "retired" || root.Allocation == nil || root.OwnerUID == nil {
		return false, nil
	}
	return root.Allocation.Kind == "disposable-builder" &&
		root.Allocation.ClaimedByUID == uid &&
		*root.OwnerUID == uid, nil
}

var gatewayPodSuffix = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

func podBelongsToGateway(root *platformstate.GatewayRoot, gatewayID, podName, podUID string) bool {
	if suffix, ok := strings.CutPrefix(podName, "octogee-gateway-"+gatewayID+"-"); ok && gatewayPodSuffix.MatchString(suffix) {
		return true
	}
	if root != nil && root.EphemeralWriter != nil && root.EphemeralWriter["exclusion"] == nil {
		wPodName, _ := root.EphemeralWriter["podName"].(string)
		wPodUID, _ := root.EphemeralWriter["podUid"].(string)
		if wPodName != "" && wPodName == podName && podUID != "" && wPodUID != "" && wPodUID == podUID {
			return true
		}
	}
	return false
}

func ConfiguredBootstrapAllowed(root *platformstate.GatewayRoot, gatewayID, podName, slug string, podUID ...string) bool {
	uid := ""
	if len(podUID) > 0 {
		uid = podUID[0]
	}
	return root != nil && root.GatewayID == gatewayID &&
		podBelongsToGateway(root, gatewayID, podName, uid) &&
		root.DesiredStatus == "running" &&
		root.RetireAfter == nil &&
		root.RetirementClaim == nil &&
		root.GatewayClass == "isolated" &&
		root.BuilderSlug != nil && *root.BuilderSlug == slug
}

func ConfiguredCredentialBootstrapAllowed(root *platformstate.GatewayRoot, gatewayID, podName, slug, uid string, podUID ...string) bool {
	return ConfiguredBootstrapAllowed(root, gatewayID, podName, slug, podUID...) &&
		root.OwnerUID != nil && *root.OwnerUID == uid
}

func slugAllowedForRequest(ctx context.Context, store TenantEnforcementStore, slug string, bound BoundTenant, r *http.Request) (bool, error) {
	routeAllowsInbound := r.URL.Path == "/internal/gitea" || strings.HasPrefix(r.URL.Path, "/internal/gitea/")
	_, isOwnRelease := OwnGitKeyReleaseRoutes[r.URL.Path]
	if routeAllowsInbound && !isOwnRelease && store != nil {
		gitAccess, err := store.ReadHeldBuilderGitAccess(ctx, bound, slug, r.Method+" "+r.URL.Path)
		if err != nil {
			return false, err
		}
		if gitAccess != "" && gitAccess != "ordinary" {
			return gitAccess == "restore", nil
		}
	}
	assigned, err := store.ListUsersByGateway(ctx, bound.GatewayID)
	if err != nil {
		return false, err
	}
	for _, u := range assigned {
		if u.Slug != nil && *u.Slug == slug {
			ok, err := sharedGatewayAssignmentAllowed(ctx, store, bound, u.UID, r)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
	}
	if bound.PodName != "" && isOwnRelease {
		return true, nil
	}
	if !routeAllowsInbound {
		return false, nil
	}
	user, err := store.FindUserBySlug(ctx, slug)
	if err != nil {
		return false, err
	}
	if user != nil {
		migrating, err := store.HasRunningInboundMigration(ctx, user.UID, bound.GatewayID)
		if err != nil {
			return false, err
		}
		if migrating {
			return true, nil
		}
	}
	root, err := store.GetGatewayRoot(ctx, bound.GatewayID)
	if err != nil {
		return false, err
	}
	return ConfiguredBootstrapAllowed(root, bound.GatewayID, bound.PodName, slug, bound.PodUID), nil
}

func TenantDenialCause(reason string) string {
	switch reason {
	case GatewayBindingMismatchReason,
		"request names a user not assigned to the bound gateway",
		"request names a workspace slug not assigned to the bound gateway",
		RetiredVMBindingDenialReason:
		return "placement"
	default:
		return "policy"
	}
}

func ShouldEnforceTenantBinding(r *http.Request, tenantBoundAPIRoutes []string) bool {
	path := NormalizeTenantPolicyPath(r.URL.Path)
	if _, selfAuth := InternalSelfAuthenticatedRoutes[path]; selfAuth {
		_, hasBound := BoundTenantFromContext(r.Context())
		return hasBound || strings.TrimSpace(r.Header.Get(k8sauth.K8sSATokenHeader)) != ""
	}
	if path == "/internal" || strings.HasPrefix(path, "/internal/") {
		return true
	}
	return slices.Contains(tenantBoundAPIRoutes, path)
}

// NewTenantRouter applies the same policy to local and delegated routes.
func NewTenantRouter(policy TenantEnforcementOptions, upstream InternalUpstreamProxyOptions, local http.Handler) (http.Handler, error) {
	routes, err := NewInternalUpstreamProxyMiddleware(upstream, local)
	if err != nil {
		return nil, err
	}
	return NewTenantEnforcementMiddleware(policy, routes), nil
}

func isRoutineNoContentAccessPath(path string) bool {
	switch path {
	case "/internal/chat-artifacts/claim",
		"/internal/fleet/schedule-checkpoint",
		"/internal/fleet/system-config-status",
		"/internal/fleet/vm-runtime":
		return true
	default:
		return false
	}
}

func NewTenantEnforcementMiddleware(opts TenantEnforcementOptions, next http.Handler) http.Handler {
	sleepReader := opts.SleepState
	if sleepReader == nil && opts.Store != nil {
		sleepReader, _ = opts.Store.(GatewaySleepStateReader)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, hasBound := BoundTenantFromContext(r.Context())
		enforce := ShouldEnforceTenantBinding(r, opts.ProductRoutes.TenantBoundAPIRoutes)
		if opts.EnforceWhen != nil {
			enforce = opts.EnforceWhen(r)
		}
		if !enforce {
			next.ServeHTTP(w, r)
			return
		}
		record := TenantAccessRecord{Method: r.Method, Path: server.RedactRequestPath(r.URL.Path), Tenant: bound, PodName: bound.PodName, Decision: "pending"}
		accessPath := NormalizeTenantPolicyPath(r.URL.Path)
		if opts.OnAccess != nil && accessPath != "/internal/fleet/assignment-roster" {
			var status func() int
			w, status = server.TrackStatus(w)
			defer func() {
				record.Status = status()
				record.ResponseCompleted = record.ResponseCompleted && r.Context().Err() == nil
				if record.Decision == "admitted" && record.ResponseCompleted && record.Status == http.StatusNoContent && isRoutineNoContentAccessPath(accessPath) {
					return
				}
				opts.OnAccess(record)
			}()
		}
		admit := func() {
			record.Decision = "admitted"
			next.ServeHTTP(w, r)
			record.ResponseCompleted = true
		}

		body, err := tenantBody(r)
		if err != nil {
			status := http.StatusBadRequest
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			record.Decision = "denied"
			record.Reason = "invalid_request_body"
			server.WriteError(w, status, record.Reason)
			record.ResponseCompleted = true
			return
		}
		agentID, _ := body["agentId"].(string)
		record.AgentID = agentID
		deny := func(reason string) {
			record.Decision = "denied"
			record.Reason = reason
			denial := TenantDenial{
				Method:  r.Method,
				Path:    r.URL.Path,
				Reason:  reason,
				Cause:   TenantDenialCause(reason),
				Tenant:  bound,
				AgentID: agentID,
			}
			if opts.OnDenied != nil {
				opts.OnDenied(r.Context(), denial)
			} else if opts.Store != nil && bound.Kind == "gateway" {
				var uidPtr *string
				if bound.OwnerUID != "" {
					uidPtr = &bound.OwnerUID
				}
				_ = opts.Store.RecordAccessDenial(r.Context(), time.Now().UnixMilli(), bound.GatewayID, uidPtr, reason, map[string]any{
					"method": r.Method,
					"path":   r.URL.Path,
					"cause":  denial.Cause,
				})
			}
			server.WriteJSON(w, http.StatusForbidden, map[string]any{
				"error": "forbidden: " + reason,
				"code":  "tenant-enforcement",
			})
			record.ResponseCompleted = true
		}
		if !hasBound {
			deny("request carries no gateway tenant binding")
			return
		}
		if bound.Kind == "platform" {
			if platformBindingAuthorized(bound, r.URL.Path, opts.ProductRoutes) {
				admit()
				return
			}
			deny("platform actor " + bound.Actor + " is not admitted on this route")
			return
		}
		if bound.Kind != "gateway" {
			deny("request carries no gateway tenant binding")
			return
		}

		if sleepReader != nil && !hasVerifiedSleepStateGateway(r.Context(), bound.GatewayID) {
			sleepState, serr := sleepReader.GetGatewaySleepState(r.Context(), bound.GatewayID)
			if serr != nil {
				record.Decision = "denied"
				record.Reason = "sleep_state_unavailable"
				server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": "gateway sleep state unavailable",
					"code":  GatewaySleepingDenialCode,
				})
				record.ResponseCompleted = true
				return
			}
			if IsGatewaySleepBlocked(sleepState) {
				record.Decision = "denied"
				record.Reason = GatewaySleepingDenialCode
				denial := TenantDenial{
					Method:  r.Method,
					Path:    r.URL.Path,
					Reason:  GatewaySleepingDenialCode,
					Cause:   "policy",
					Tenant:  bound,
					AgentID: agentID,
				}
				if opts.OnDenied != nil {
					opts.OnDenied(r.Context(), denial)
				} else if opts.Store != nil {
					var uidPtr *string
					if bound.OwnerUID != "" {
						uidPtr = &bound.OwnerUID
					}
					_ = opts.Store.RecordAccessDenial(r.Context(), time.Now().UnixMilli(), bound.GatewayID, uidPtr, GatewaySleepingDenialCode, map[string]any{
						"method":     r.Method,
						"path":       r.URL.Path,
						"cause":      denial.Cause,
						"sleepState": sleepState.SleepState,
					})
				}
				server.WriteJSON(w, http.StatusForbidden, map[string]any{
					"error": GatewaySleepingDenialReason,
					"code":  GatewaySleepingDenialCode,
				})
				record.ResponseCompleted = true
				return
			}
		}

		gwIDs := requestedGatewayIDs(r, body)
		for _, id := range gwIDs {
			if id != bound.GatewayID {
				deny(GatewayBindingMismatchReason)
				return
			}
		}
		if routeIsPlatformOnly(r.URL.Path, opts.ProductRoutes) {
			deny("route is platform-only")
			return
		}
		if bound.FinalHomeCheckpoint {
			if _, ok := FinalHomeCheckpointRoutes[NormalizeTenantPolicyPath(r.URL.Path)]; !ok {
				deny(RetiredVMBindingDenialReason)
				return
			}
			admit()
			return
		}
		if isSelfScopedInternalBrokerRoute(r.URL.Path, opts.ProductRoutes) {
			admit()
			return
		}

		uids := requestedUIDs(r, body)
		normPath := NormalizeTenantPolicyPath(r.URL.Path)
		if slices.Contains(opts.ProductRoutes.UserTargetedRoutes, normPath) && len(uids) == 0 {
			deny("request names a user not assigned to the bound gateway")
			return
		}
		for _, uid := range uids {
			ok, err := uidBelongsToGateway(r.Context(), opts.Store, uid, bound, r)
			if err != nil {
				deny("authorization check failed: " + err.Error())
				return
			}
			if !ok {
				deny("request names a user not assigned to the bound gateway")
				return
			}
		}
		slugs := requestedSlugs(r, body)
		for _, slug := range slugs {
			ok, err := slugAllowedForRequest(r.Context(), opts.Store, slug, bound, r)
			if err != nil {
				deny("authorization check failed: " + err.Error())
				return
			}
			if !ok {
				deny("request names a workspace slug not assigned to the bound gateway")
				return
			}
		}
		flowID, _ := body["flowId"].(string)
		flowID = strings.TrimSpace(flowID)
		if flowID != "" {
			if opts.ReadFlowGateway == nil {
				deny("request names a flow owned by another gateway")
				return
			}
			fg, err := opts.ReadFlowGateway(r.Context(), flowID)
			if err != nil {
				deny("authorization check failed: " + err.Error())
				return
			}
			if fg != bound.GatewayID {
				deny("request names a flow owned by another gateway")
				return
			}
		}
		if len(uids) == 0 && len(slugs) == 0 && len(gwIDs) == 0 && flowID == "" {
			deny("route is not admitted for gateway tenants and the request names no owned user, slug, gateway, or flow")
			return
		}
		admit()
	})
}

type GatewayCredentialAuthOptions struct {
	Reviewer         Reviewer
	Store            TenantStateReader
	MapIdentity      func(ctx context.Context, review ExtendedReviewResult) (*BoundTenant, error)
	TokenHeader      string
	Audience         string
	Namespace        string
	GatewayNamespace string
	Logger           *servicelogger.Logger
}

// NewBrokerRouteAuth verifies the second credential after tenant binding.
// Routes with a dedicated VM-only proof (computer-home and user-identity/verify)
// use reviewers.Sidecar, which rejects GCE metadata JWTs when
// OCTOGEE_REJECT_GCE_SIDECAR_BROKER is enabled. Other SidecarBrokerRoutes have
// no VM-only proof yet and use reviewers.SidecarCompat so Builder VMs keep working.
func NewBrokerRouteAuth(reviewers GatewayIdentityReviewers, opts GatewayCredentialAuthOptions, next http.Handler) http.Handler {
	protect := func(reviewer Reviewer, header, audience string) http.Handler {
		o := opts
		o.Reviewer, o.TokenHeader, o.Audience = reviewer, header, audience
		return NewGatewayCredentialAuthMiddleware(o, next)
	}
	sidecarCompatReviewer := reviewers.SidecarCompat
	if sidecarCompatReviewer == nil {
		sidecarCompatReviewer = reviewers.Sidecar
	}
	gateway := protect(reviewers.Gateway, k8sauth.GatewayCredentialTokenHeader, k8sauth.GatewayCredentialTokenAudience)
	sidecar := protect(reviewers.Sidecar, k8sauth.SidecarBrokerTokenHeader, k8sauth.SidecarBrokerTokenAudience)
	sidecarCompat := protect(sidecarCompatReviewer, k8sauth.SidecarBrokerTokenHeader, k8sauth.SidecarBrokerTokenAudience)
	home := protect(reviewers.VMHome, vmHomeHeader, vmHomeAudience)
	userIdentity := protect(reviewers.VMUserIdentity, vmUserIdentityHeader, vmUserIdentityAudience)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := NormalizeTenantPolicyPath(r.URL.Path)
		_, isHome := computerHomeRoutes[path]
		homeProof, userProof := r.Header.Values(vmHomeHeader), r.Header.Values(vmUserIdentityHeader)
		if len(homeProof)+len(userProof) > 0 {
			if r.Method != http.MethodPost || len(homeProof)+len(userProof) != 1 ||
				len(r.Header.Values(k8sauth.SidecarBrokerTokenHeader)) != 0 ||
				len(r.Header.Values(k8sauth.GatewayCredentialTokenHeader)) != 0 {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			switch {
			case isHome && len(homeProof) == 1:
				home.ServeHTTP(w, r)
			case path == UserIdentityBrokerPath && len(userProof) == 1:
				userIdentity.ServeHTTP(w, r)
			default:
				server.WriteError(w, http.StatusForbidden, "forbidden")
			}
			return
		}
		if _, ok := GatewayCredentialRoutes[path]; ok {
			gateway.ServeHTTP(w, r)
			return
		}
		if isHome || path == UserIdentityBrokerPath {
			sidecar.ServeHTTP(w, r)
			return
		}
		if _, ok := SidecarBrokerRoutes[path]; ok {
			sidecarCompat.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func exactPodMatch(bound BoundTenant, review ExtendedReviewResult) bool {
	if bound.PodName == "" || bound.PodUID == "" || bound.SAName == "" || review.SAName != bound.SAName {
		return false
	}
	if review.ComputeInstance != nil {
		return review.ComputeInstance.InstanceID == bound.PodUID
	}
	return review.PodName == bound.PodName && review.PodUID == bound.PodUID
}

func NewGatewayCredentialAuthMiddleware(opts GatewayCredentialAuthOptions, next http.Handler) http.Handler {
	namespace := strings.TrimSpace(opts.Namespace)
	gatewayNamespace := strings.TrimSpace(opts.GatewayNamespace)
	if namespace == "" {
		namespace = strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
		if namespace == "" {
			namespace = "octogee"
		}
	}
	if gatewayNamespace == "" {
		gatewayNamespace = strings.TrimSpace(os.Getenv("GATEWAY_NAMESPACE"))
	}
	tokenHeader := opts.TokenHeader
	if tokenHeader == "" {
		tokenHeader = k8sauth.GatewayCredentialTokenHeader
	}
	audience := opts.Audience
	if audience == "" {
		audience = k8sauth.GatewayCredentialTokenAudience
	}
	mapIdentity := opts.MapIdentity
	if mapIdentity == nil {
		mapIdentity = func(ctx context.Context, review ExtendedReviewResult) (*BoundTenant, error) {
			mapped, err := MapReviewToTenantWithGatewayNamespace(ctx, opts.Store, review, namespace, gatewayNamespace)
			if err != nil || !mapped.Attached {
				return nil, err
			}
			t := mapped.Tenant
			return &t, nil
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, ok := BoundTenantFromContext(r.Context())
		token := strings.TrimSpace(r.Header.Get(tokenHeader))
		if !ok || bound.Kind != "gateway" || !k8sauth.IsWellFormedServiceAccountJWT(token) || opts.Reviewer == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		review, err := opts.Reviewer(r.Context(), token)
		if err != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("[gateway-credential-auth] credential TokenReview failed")
			}
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		allowedNS := review.Namespace == namespace || (gatewayNamespace != "" && review.Namespace == gatewayNamespace)
		if boundNS := boundTenantNamespaceFromContext(r.Context()); boundNS != "" && review.Namespace != boundNS {
			allowedNS = false
		}
		if !review.Authenticated || !slices.Contains(review.Audiences, audience) || !allowedNS || !exactPodMatch(bound, review) {
			if opts.Logger != nil {
				reason := review.rejection
				if review.Authenticated {
					reason = "identity-mismatch"
				}
				opts.Logger.Warn("[gateway-credential-auth] credential rejected", servicelogger.Fields{"category": reason})
			}
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		credTenant, err := mapIdentity(r.Context(), review)
		if err != nil || credTenant == nil || credTenant.Kind != "gateway" || credTenant.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type PlatformStateTenantAdapter struct {
	RestoreGit func(context.Context, BoundTenant, string, string) bool
	Store      *platformstate.Store
}

func (a *PlatformStateTenantAdapter) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return a.Store.Gateways.GetRoot(ctx, gatewayID)
}

func (a *PlatformStateTenantAdapter) FindGatewayRootByServiceAccountName(ctx context.Context, saName string) (*platformstate.GatewayRoot, error) {
	return a.Store.Gateways.FindRootByServiceAccountName(ctx, saName)
}

func (a *PlatformStateTenantAdapter) GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error) {
	return a.Store.FleetRegistry.Get(ctx, gatewayID)
}

func (a *PlatformStateTenantAdapter) GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	if a == nil || a.Store == nil || a.Store.SleepState == nil {
		return nil, nil
	}
	return a.Store.SleepState.Get(ctx, gatewayID)
}

func (a *PlatformStateTenantAdapter) FindVMRuntimeByInstanceID(ctx context.Context, instanceID string) (string, map[string]any, error) {
	// A builder's computer record can outlive its VM assignment. Only the
	// current indexed fleet record is authoritative for this instance ID.
	row, err := a.Store.FleetRegistry.FindByVMInstanceID(ctx, instanceID)
	if err != nil {
		return "", nil, err
	}
	gw, home := vmTenantRuntime(row, instanceID)
	return gw, home, nil
}

func vmTenantRuntime(row *platformstate.FleetRegistryRecord, instanceID string) (string, map[string]any) {
	if row == nil || row.Runtime == nil || *row.Runtime != "gce-vm" || instanceID == "" || row.VM["instanceId"] != instanceID {
		return "", nil
	}
	return row.GatewayID, row.VMHome
}

func (a *PlatformStateTenantAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.Get(ctx, uid)
}

func (a *PlatformStateTenantAdapter) FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.FindBySlug(ctx, slug)
}

func (a *PlatformStateTenantAdapter) ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error) {
	return a.Store.Users.ListByGateway(ctx, gatewayID, platformstate.IsolatedGatewayFilter{})
}

func (a *PlatformStateTenantAdapter) GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return a.Store.Gateways.GetAssignment(ctx, gatewayID, uid)
}

func (a *PlatformStateTenantAdapter) HasRunningInboundMigration(ctx context.Context, uid, gatewayID string) (bool, error) {
	ops, err := a.Store.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"running"})
	if err != nil {
		return false, err
	}
	for _, op := range ops {
		toGw, _ := op.Input["toGatewayId"].(string)
		if toGw == gatewayID {
			return true, nil
		}
	}
	return false, nil
}

func HeldGitActionAllowed(action string) bool {
	switch action {
	case "GET /internal/gitea/user-pubkeys", "GET /internal/gitea/repo-exists", "POST /internal/gitea/ensure-user", "POST /internal/gitea/ensure-project-coach-repo", "POST /internal/gitea/http-token":
		return true
	}
	return false
}

func (a *PlatformStateTenantAdapter) ReadHeldBuilderGitAccess(ctx context.Context, bound BoundTenant, slug, action string) (string, error) {
	rt, err := a.GetFleetRegistry(ctx, bound.GatewayID)
	if err != nil {
		return "denied", err
	}
	if rt == nil {
		return "ordinary", nil
	}
	candidate, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
	if candidate["phase"] != "preparing" {
		return "ordinary", nil
	}
	if !HeldGitActionAllowed(action) || a.RestoreGit == nil {
		return "denied", nil
	}
	user, err := a.Store.Users.FindBySlug(ctx, slug)
	if err != nil || user == nil {
		return "denied", err
	}
	if !a.RestoreGit(ctx, bound, user.UID, slug) {
		return "denied", nil
	}
	return "restore", nil
}

func (a *PlatformStateTenantAdapter) RecordAccessDenial(ctx context.Context, at int64, gatewayID string, uid *string, reason string, detail map[string]any) error {
	_, err := a.Store.Access.RecordAccessDenial(ctx, at, gatewayID, uid, reason, detail)
	return err
}

func SubscriptionRoutes() []string {
	const prefix = "/api/model-credentials/subscription/"
	return []string{prefix + "auth-state", prefix + "capture", prefix + "sync-back"}
}
