package publicroutes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	defaultFreeTierModelRef     = "platform-openai/gpt-6-luna"
	defaultOpsAgentModelRef     = "platform-openrouter/openai/gpt-6-luna"
	defaultUserAgentModelRef    = "platform-openai/gpt-6.1-terra"
	defaultUserAgentFallbackRef = "platform-openrouter/z-ai/glm-5.2"
	adminDefaultPageSize        = 25
	adminMaxPageSize            = 100
	adminFleetRequestReason     = "admin fleet API request"
	brokerDailyEventLimit       = 20000
	brokerWindowMs              = int64(4 * 60 * 60 * 1000)
)

var (
	googleConnectCapabilities = []string{"calendar", "gmail", "drive", "drive-full", "tasks", "contacts"}
	googleConnectStages       = map[string]bool{"off": true, "allowlist": true, "on": true}
	sizingProfileNameRe       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	validBuildsServices       = map[string]bool{"octogee-gateway": true, "octogee-gateway-edge": true}
	validArchMonthRe          = regexp.MustCompile(`^\d{4}-\d{2}$`)
)

type CatalogModelEntry struct {
	Ref      string `json:"ref"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
}

var PlatformModelCatalog = []CatalogModelEntry{
	{Ref: "anthropic/claude-fable-5-1", Label: "Claude Fable 5.1", Provider: "anthropic"},
	{Ref: "anthropic/claude-opus-5", Label: "Claude Opus 5", Provider: "anthropic"},
	{Ref: "anthropic/claude-sonnet-5", Label: "Claude Sonnet 5", Provider: "anthropic"},
	{Ref: "anthropic/claude-opus-4-8", Label: "Claude Opus 4.8", Provider: "anthropic"},
	{Ref: "anthropic/claude-sonnet-4-6", Label: "Claude Sonnet 4.6", Provider: "anthropic"},
	{Ref: "anthropic/claude-haiku-4-5", Label: "Claude Haiku 4.5", Provider: "anthropic"},
	{Ref: "platform-openai/gpt-6-luna", Label: "GPT-6 Luna", Provider: "openai"},
	{Ref: "platform-openai/gpt-6.1-terra", Label: "GPT-6.1 Terra", Provider: "openai"},
	{Ref: "platform-openai/gpt-6.1-sol", Label: "GPT-6.1 Sol", Provider: "openai"},
	{Ref: "platform-openai/gpt-6-astra", Label: "GPT-6 Astra", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.6-sol", Label: "GPT-5.6 Sol", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.6-terra", Label: "GPT-5.6 Terra", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.6-luna", Label: "GPT-5.6 Luna", Provider: "openai"},
	{Ref: "platform-openai/gpt-5.4-mini", Label: "GPT-5.4 Mini", Provider: "openai"},
	{Ref: "platform-meta/muse-ember-1.0", Label: "Muse Ember (max)", Provider: "meta"},
	{Ref: "platform-openrouter/openai/gpt-6-luna", Label: "OpenRouter GPT-6 Luna", Provider: "openrouter"},
	{Ref: "platform-openrouter/z-ai/glm-5.2", Label: "GLM 5.2", Provider: "openrouter"},
	{Ref: "platform-openrouter/deepseek/deepseek-v4-pro", Label: "DeepSeek V4 Pro", Provider: "openrouter"},
	{Ref: "platform-openrouter/x-ai/grok-4.6", Label: "Grok 4.6", Provider: "openrouter"},
	{Ref: "platform-openrouter/google/gemini-3.8-flash", Label: "Gemini 3.8 Flash", Provider: "openrouter"},
	{Ref: "platform-vertex/gemini-3.1-flash-lite", Label: "Gemini 3.1 Flash Lite", Provider: "vertex"},
	{Ref: "platform-vertex/gemini-3.5-flash-lite", Label: "Gemini 3.5 Flash Lite", Provider: "vertex"},
	{Ref: "platform-vertex/gemini-3-flash-preview", Label: "Gemini 3 Flash Preview", Provider: "vertex"},
}

type AdminArchiveRecord struct {
	ID         string         `json:"id"`
	ArchivedAt int64          `json:"archivedAt"`
	Record     map[string]any `json:"record"`
}

type AdminGatewayBuild struct {
	Service   string `json:"service"`
	ImageTag  string `json:"imageTag"`
	Digest    string `json:"digest,omitempty"`
	SourceSHA string `json:"sourceSha,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
}

type AdminStore interface {
	VerifiedDeploymentTarget(ctx context.Context) (string, error)
	GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error)
	PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error
	GetOrchestratorConfig(ctx context.Context) (*platformstate.OrchestratorConfig, error)
	PatchOrchestratorConfig(ctx context.Context, patch map[string]any, revision string) error
	ListUsers(ctx context.Context, page platformstate.PageRequest) (platformstate.UserPage, error)
	ListAllUsers(ctx context.Context) ([]platformstate.PlatformUserRecord, error)
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	PatchUser(ctx context.Context, uid string, patch map[string]any, fence *platformstate.UserFence) error
	GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error)
	ListAllUserAccounts(ctx context.Context) ([]platformstate.UserAccountRecord, error)
	GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error)
	ListArchives(ctx context.Context, limit int) ([]AdminArchiveRecord, error)
	ListPlacementReceipts(ctx context.Context, uid string, limit int) ([]map[string]any, error)
	ListAdminAuditActions(ctx context.Context, uid string, limit int) ([]map[string]any, error)
	ListUserWorkspaces(ctx context.Context, uid string) ([]platformstate.WorkspaceRecord, error)
	ListBrokerEvents(ctx context.Context, uid string, sinceMs int64, limit int) ([]map[string]any, error)
	ReadOwnerUsageSummary(ctx context.Context, uid string, nowMs int64) (*usageledger.OwnerUsageSummary, error)
	ListGateways(ctx context.Context) ([]platformstate.GatewayRoot, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	UpsertGatewayRoot(ctx context.Context, root map[string]any) error
	PatchGatewayRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *platformstate.GatewayRootFence) error
	ListGatewayReleases(ctx context.Context, gatewayID string) ([]platformstate.GatewayRelease, error)
	AppendGatewayRelease(ctx context.Context, rel map[string]any) error
	ListGatewayAssignments(ctx context.Context) ([]platformstate.GatewayAssignment, error)
	GetGatewayAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
	PutGatewayAssignment(ctx context.Context, a platformstate.GatewayAssignment) error
	DeleteGatewayAssignment(ctx context.Context, gatewayID, uid string) error
	ListFleetRegistry(ctx context.Context) ([]platformstate.FleetRegistryRecord, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	ListOperations(ctx context.Context, kind string, statuses []string) ([]platformstate.OperationRecord, error)
	ListOperationsByGateway(ctx context.Context, gatewayID string, limit int) ([]platformstate.OperationRecord, error)
	GetOperation(ctx context.Context, id string) (*platformstate.OperationRecord, error)
	CreateOperation(ctx context.Context, op map[string]any) error
	PatchOperation(ctx context.Context, id string, patch map[string]any) error
	CreateAudit(ctx context.Context, audit map[string]any) error
}

type AdminDeps struct {
	Store                  AdminStore
	VerifyToken            middleware.TokenVerifier
	Logger                 *servicelogger.Logger
	Limiter                *middleware.RateLimiter
	ListGatewayBuilds      func(ctx context.Context, service string, limit int) ([]AdminGatewayBuild, error)
	ProvisionGatewaySecret func(ctx context.Context, gatewayID, sa string) error
	SuspendAuthUser        func(ctx context.Context, uid string) error
	RevokeConnectorGrants  func(ctx context.Context, uid string) error
	Now                    func() time.Time
	Namespace              string
}

type AdminPlatformStateAdapter struct {
	Store  *platformstate.Store
	Pool   *pgxpool.Pool
	Ledger *usageledger.PostgresUsageLedger
}

func (a *AdminPlatformStateAdapter) VerifiedDeploymentTarget(ctx context.Context) (string, error) {
	if envTarget := strings.TrimSpace(os.Getenv("DEPLOYMENT_TARGET_ID")); envTarget != "" {
		return envTarget, nil
	}
	if a.Pool == nil {
		return "", errors.New("deployment target unavailable")
	}
	var targetID string
	if err := a.Pool.QueryRow(ctx, `SELECT target_id FROM platform.platform_deployment_target`).Scan(&targetID); err != nil {
		return "", err
	}
	return targetID, nil
}

func (a *AdminPlatformStateAdapter) GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error) {
	return a.Store.Config.GetPlatformConfig(ctx, key)
}

func (a *AdminPlatformStateAdapter) PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error {
	return a.Store.Config.PutPlatformConfig(ctx, key, value, updatedBy, updatedAt)
}

func (a *AdminPlatformStateAdapter) GetOrchestratorConfig(ctx context.Context) (*platformstate.OrchestratorConfig, error) {
	return a.Store.Config.GetOrchestrator(ctx)
}

func (a *AdminPlatformStateAdapter) PatchOrchestratorConfig(ctx context.Context, patch map[string]any, revision string) error {
	return a.Store.Config.PatchOrchestrator(ctx, patch, revision)
}

func (a *AdminPlatformStateAdapter) ListUsers(ctx context.Context, page platformstate.PageRequest) (platformstate.UserPage, error) {
	return a.Store.Users.List(ctx, page)
}

func (a *AdminPlatformStateAdapter) ListAllUsers(ctx context.Context) ([]platformstate.PlatformUserRecord, error) {
	return a.Store.Users.ListAll(ctx)
}

func (a *AdminPlatformStateAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.Get(ctx, uid)
}

func (a *AdminPlatformStateAdapter) PatchUser(ctx context.Context, uid string, patch map[string]any, fence *platformstate.UserFence) error {
	return a.Store.Users.Patch(ctx, uid, patch, fence)
}

func (a *AdminPlatformStateAdapter) GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	return a.Store.UserAccounts.Get(ctx, uid)
}

func (a *AdminPlatformStateAdapter) ListAllUserAccounts(ctx context.Context) ([]platformstate.UserAccountRecord, error) {
	return a.Store.UserAccounts.ListAll(ctx)
}

func (a *AdminPlatformStateAdapter) GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error) {
	return a.Store.Secrets.GetModelCredential(ctx, uid)
}

func (a *AdminPlatformStateAdapter) ListArchives(ctx context.Context, limit int) ([]AdminArchiveRecord, error) {
	if a.Pool == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := a.Pool.Query(ctx, `SELECT id, archived_at, record FROM platform.anonymous_operational_archives ORDER BY archived_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminArchiveRecord
	for rows.Next() {
		var item AdminArchiveRecord
		var raw []byte
		if scanErr := rows.Scan(&item.ID, &item.ArchivedAt, &raw); scanErr != nil {
			return nil, scanErr
		}
		_ = json.Unmarshal(raw, &item.Record)
		if item.Record == nil {
			item.Record = map[string]any{}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (a *AdminPlatformStateAdapter) ListPlacementReceipts(ctx context.Context, uid string, limit int) ([]map[string]any, error) {
	if a.Pool == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := a.Pool.Query(ctx, `SELECT lease_id, generation, kind, at, payload FROM platform.placement_receipts WHERE uid = $1 ORDER BY at DESC LIMIT $2`, uid, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var leaseID, kind string
		var gen int64
		var at int64
		var raw []byte
		if scanErr := rows.Scan(&leaseID, &gen, &kind, &at, &raw); scanErr != nil {
			return nil, scanErr
		}
		rec := map[string]any{}
		_ = json.Unmarshal(raw, &rec)
		rec["id"] = fmt.Sprintf("%s-%d-%s", leaseID, gen, kind)
		rec["leaseId"] = leaseID
		rec["generation"] = gen
		rec["kind"] = kind
		rec["at"] = at
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (a *AdminPlatformStateAdapter) ListAdminAuditActions(ctx context.Context, uid string, limit int) ([]map[string]any, error) {
	if a.Pool == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := a.Pool.Query(ctx, `SELECT id, actor, what, created_at, target, pre_action_status, mutation FROM platform.operation_audits WHERE target->>'uid' = $1 ORDER BY created_at DESC LIMIT $2`, uid, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, actor, what string
		var createdAt int64
		var rawTarget, rawPre, rawMut []byte
		if scanErr := rows.Scan(&id, &actor, &what, &createdAt, &rawTarget, &rawPre, &rawMut); scanErr != nil {
			return nil, scanErr
		}
		var pre, mut map[string]any
		_ = json.Unmarshal(rawPre, &pre)
		_ = json.Unmarshal(rawMut, &mut)
		out = append(out, map[string]any{
			"id":         id,
			"at":         time.UnixMilli(createdAt).UTC().Format(time.RFC3339),
			"adminUid":   actor,
			"adminEmail": nil,
			"action":     what,
			"before":     pre,
			"after":      mut,
		})
	}
	return out, rows.Err()
}

func (a *AdminPlatformStateAdapter) ListUserWorkspaces(ctx context.Context, uid string) ([]platformstate.WorkspaceRecord, error) {
	return a.Store.Workspaces.ListByOwner(ctx, uid)
}

func (a *AdminPlatformStateAdapter) ListBrokerEvents(ctx context.Context, uid string, sinceMs int64, limit int) ([]map[string]any, error) {
	if a.Pool == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = brokerDailyEventLimit
	}
	rows, err := a.Pool.Query(ctx, `SELECT created_at, event FROM platform.model_broker_usage_events WHERE owner_key = $1 AND created_at >= $2 ORDER BY created_at DESC LIMIT $3`, uid, sinceMs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var createdAt int64
		var raw []byte
		if scanErr := rows.Scan(&createdAt, &raw); scanErr != nil {
			return nil, scanErr
		}
		ev := map[string]any{}
		_ = json.Unmarshal(raw, &ev)
		ev["createdAt"] = createdAt
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (a *AdminPlatformStateAdapter) ReadOwnerUsageSummary(ctx context.Context, uid string, nowMs int64) (*usageledger.OwnerUsageSummary, error) {
	if a.Ledger == nil {
		return nil, nil
	}
	summary, err := a.Ledger.ReadOwnerUsageSummary(ctx, uid, nowMs)
	if err != nil {
		return nil, err
	}
	return &summary, nil
}

func (a *AdminPlatformStateAdapter) ListGateways(ctx context.Context) ([]platformstate.GatewayRoot, error) {
	return a.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
}

func (a *AdminPlatformStateAdapter) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return a.Store.Gateways.GetRoot(ctx, gatewayID)
}

func (a *AdminPlatformStateAdapter) UpsertGatewayRoot(ctx context.Context, root map[string]any) error {
	return a.Store.Gateways.CreateRoot(ctx, root)
}

func (a *AdminPlatformStateAdapter) PatchGatewayRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	return a.Store.Gateways.PatchRoot(ctx, gatewayID, patch, fence)
}

func (a *AdminPlatformStateAdapter) ListGatewayReleases(ctx context.Context, gatewayID string) ([]platformstate.GatewayRelease, error) {
	return a.Store.Gateways.ListReleases(ctx, gatewayID, true, 0)
}

func (a *AdminPlatformStateAdapter) AppendGatewayRelease(ctx context.Context, rel map[string]any) error {
	gwID, _ := rel["gatewayId"].(string)
	num, _ := rel["release"].(int)
	createdAt, _ := rel["createdAt"].(int64)
	createdBy, _ := rel["createdBy"].(string)
	payload, _ := rel["payload"].(map[string]any)
	return a.Store.Gateways.ReplaceRelease(ctx, platformstate.GatewayRelease{
		GatewayID: gwID,
		Release:   num,
		CreatedAt: createdAt,
		CreatedBy: createdBy,
		Payload:   payload,
	})
}

func (a *AdminPlatformStateAdapter) ListGatewayAssignments(ctx context.Context) ([]platformstate.GatewayAssignment, error) {
	return a.Store.Gateways.ListAllAssignments(ctx)
}

func (a *AdminPlatformStateAdapter) GetGatewayAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return a.Store.Gateways.GetAssignment(ctx, gatewayID, uid)
}

func (a *AdminPlatformStateAdapter) PutGatewayAssignment(ctx context.Context, asg platformstate.GatewayAssignment) error {
	return a.Store.Gateways.PutAssignment(ctx, asg)
}

func (a *AdminPlatformStateAdapter) DeleteGatewayAssignment(ctx context.Context, gatewayID, uid string) error {
	return a.Store.Gateways.DeleteAssignment(ctx, gatewayID, uid, nil)
}

func (a *AdminPlatformStateAdapter) ListFleetRegistry(ctx context.Context) ([]platformstate.FleetRegistryRecord, error) {
	return a.Store.FleetRegistry.List(ctx, "")
}

func (a *AdminPlatformStateAdapter) GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error) {
	return a.Store.FleetRegistry.Get(ctx, gatewayID)
}

func (a *AdminPlatformStateAdapter) ListOperations(ctx context.Context, kind string, statuses []string) ([]platformstate.OperationRecord, error) {
	if kind != "" {
		return a.Store.Journal.ListOperationsByKind(ctx, kind, statuses...)
	}
	return a.Store.Journal.ListOperationsByStatus(ctx, statuses)
}

func (a *AdminPlatformStateAdapter) ListOperationsByGateway(ctx context.Context, gatewayID string, limit int) ([]platformstate.OperationRecord, error) {
	return a.Store.Journal.ListOperationsByGateway(ctx, gatewayID, limit)
}

func (a *AdminPlatformStateAdapter) GetOperation(ctx context.Context, id string) (*platformstate.OperationRecord, error) {
	return a.Store.Journal.GetOperation(ctx, id)
}

func (a *AdminPlatformStateAdapter) CreateOperation(ctx context.Context, op map[string]any) error {
	return a.Store.Journal.CreateOperation(ctx, op)
}

func (a *AdminPlatformStateAdapter) PatchOperation(ctx context.Context, id string, patch map[string]any) error {
	return a.Store.Journal.PatchOperation(ctx, id, patch, nil)
}

func (a *AdminPlatformStateAdapter) CreateAudit(ctx context.Context, audit map[string]any) error {
	return a.Store.Journal.CreateAudit(ctx, audit)
}

func isCatalogModelRef(ref string) bool {
	if ref == "" {
		return false
	}
	for _, entry := range PlatformModelCatalog {
		if entry.Ref == ref {
			return true
		}
	}
	return false
}

func isOpsModelRef(ref string) bool {
	for _, entry := range PlatformModelCatalog {
		if entry.Ref == ref && entry.Provider == "openrouter" {
			return true
		}
	}
	return false
}

func opsCatalog() []CatalogModelEntry {
	var out []CatalogModelEntry
	for _, entry := range PlatformModelCatalog {
		if entry.Provider == "openrouter" {
			out = append(out, entry)
		}
	}
	return out
}

func requireAdminMiddleware(verify middleware.TokenVerifier, limiter *middleware.RateLimiter, next http.Handler) http.Handler {
	adminCheck := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		if !user.IsAdmin {
			server.WriteError(w, http.StatusForbidden, "Admin access required")
			return
		}
		next.ServeHTTP(w, r)
	})
	h := http.Handler(adminCheck)
	if limiter != nil {
		h = limiter.Middleware("admin", h)
	}
	return middleware.RequireAuthenticatedUser(verify, h)
}

func isAdminDryRun(r *http.Request) bool {
	raw := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("dryRun")))
	return raw == "true" || raw == "1"
}

func respondDryRun(w http.ResponseWriter, what string, mutation map[string]any) {
	server.WriteJSON(w, http.StatusOK, map[string]any{
		"dryRun": true,
		"plans": []map[string]any{
			{
				"what":     what,
				"forced":   false,
				"mutation": mutation,
			},
		},
	})
}

func newAdminOpID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func stringOrDefault(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}

func numberFromMap(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v
		}
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return 0
}

func adminISOFromMillis(ms *int64) any {
	if ms == nil {
		return nil
	}
	return time.UnixMilli(*ms).UTC().Format(time.RFC3339)
}

func NewAdminHandler(deps AdminDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("GET /identity", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		user, _ := middleware.AuthUserFromContext(r.Context())
		if !user.IsAdmin || user.UID == "" {
			server.WriteError(w, http.StatusForbidden, "Admin access required")
			return
		}
		targetID, err := deps.Store.VerifiedDeploymentTarget(r.Context())
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Error("Admin identity deployment verification failed", servicelogger.Fields{"error": err.Error()})
			}
			server.WriteError(w, http.StatusServiceUnavailable, "Admin deployment verification unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":                user.UID,
			"role":               "admin",
			"deploymentTargetId": targetID,
		})
	})

	mux.HandleFunc("GET /platform-config", func(w http.ResponseWriter, r *http.Request) {
		entry, err := deps.Store.GetPlatformConfig(r.Context(), "models")
		if err != nil {
			var malformed *platformstate.MalformedRecordError
			if errors.As(err, &malformed) {
				server.WriteError(w, http.StatusConflict, "platform_config_invalid")
				return
			}
			server.WriteError(w, http.StatusInternalServerError, "platform_config_read_failed")
			return
		}
		val := map[string]any{}
		if entry != nil && entry.Value != nil {
			val = entry.Value
		}
		freeTier := defaultFreeTierModelRef
		if raw, ok := val["freeTierModelRef"].(string); ok && isCatalogModelRef(raw) {
			freeTier = raw
		}
		opsAgent := defaultOpsAgentModelRef
		if raw, ok := val["opsAgentModelRef"].(string); ok && isOpsModelRef(raw) {
			opsAgent = raw
		}
		builder := defaultUserAgentModelRef
		if raw, ok := val["builderAgentModelRef"].(string); ok && isCatalogModelRef(raw) {
			builder = raw
		}
		var fallback any = defaultUserAgentFallbackRef
		if fbRaw, exists := val["builderAgentFallbackModelRef"]; exists {
			if fbRaw == nil {
				fallback = nil
			} else if s, ok := fbRaw.(string); ok && isCatalogModelRef(s) {
				fallback = s
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"freeTierModelRef":                    freeTier,
			"defaultFreeTierModelRef":             defaultFreeTierModelRef,
			"opsAgentModelRef":                    opsAgent,
			"defaultOpsAgentModelRef":             defaultOpsAgentModelRef,
			"builderAgentModelRef":                builder,
			"defaultBuilderAgentModelRef":         defaultUserAgentModelRef,
			"builderAgentFallbackModelRef":        fallback,
			"defaultBuilderAgentFallbackModelRef": defaultUserAgentFallbackRef,
			"catalog":                             PlatformModelCatalog,
			"opsCatalog":                          opsCatalog(),
		})
	})

	mux.HandleFunc("PUT /platform-config", func(w http.ResponseWriter, r *http.Request) {
		user, _ := middleware.AuthUserFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_model_ref")
			return
		}
		freeTier, _ := body["freeTierModelRef"].(string)
		opsAgent, _ := body["opsAgentModelRef"].(string)
		builder, _ := body["builderAgentModelRef"].(string)
		if !isCatalogModelRef(freeTier) || !isOpsModelRef(opsAgent) || !isCatalogModelRef(builder) {
			server.WriteError(w, http.StatusBadRequest, "invalid_model_ref")
			return
		}
		var fallback any
		if fbRaw, exists := body["builderAgentFallbackModelRef"]; exists && fbRaw != nil {
			s, ok := fbRaw.(string)
			if !ok || !isCatalogModelRef(s) {
				server.WriteError(w, http.StatusBadRequest, "invalid_model_ref")
				return
			}
			fallback = s
		}
		stored := map[string]any{
			"freeTierModelRef":             freeTier,
			"opsAgentModelRef":             opsAgent,
			"builderAgentModelRef":         builder,
			"builderAgentFallbackModelRef": fallback,
		}
		if err := deps.Store.PutPlatformConfig(r.Context(), "models", stored, user.UID, nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "platform_config_write_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":                           true,
			"freeTierModelRef":             freeTier,
			"opsAgentModelRef":             opsAgent,
			"builderAgentModelRef":         builder,
			"builderAgentFallbackModelRef": fallback,
		})
	})

	mux.HandleFunc("GET /platform-connect-config", func(w http.ResponseWriter, r *http.Request) {
		entry, err := deps.Store.GetPlatformConfig(r.Context(), "connect")
		if err != nil {
			var malformed *platformstate.MalformedRecordError
			if errors.As(err, &malformed) {
				server.WriteError(w, http.StatusConflict, "connect_config_invalid")
				return
			}
			server.WriteError(w, http.StatusInternalServerError, "platform_config_read_failed")
			return
		}
		cfg := defaultConnectConfig()
		if entry != nil && entry.Value != nil {
			cfg = entry.Value
		}
		server.WriteJSON(w, http.StatusOK, cfg)
	})

	mux.HandleFunc("PUT /platform-connect-config", func(w http.ResponseWriter, r *http.Request) {
		user, _ := middleware.AuthUserFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
			return
		}
		stagesRaw, ok := body["googleStages"].(map[string]any)
		if !ok || len(stagesRaw) != len(googleConnectCapabilities) {
			server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
			return
		}
		stages := make(map[string]string, len(googleConnectCapabilities))
		for _, capKey := range googleConnectCapabilities {
			st, ok := stagesRaw[capKey].(string)
			if !ok || !googleConnectStages[st] {
				server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
				return
			}
			stages[capKey] = st
		}
		var uids []string
		if rawUIDs, hasUIDs := body["googleAllowlistUids"]; hasUIDs {
			arr, ok := rawUIDs.([]any)
			if !ok {
				server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
				return
			}
			for _, item := range arr {
				s, ok := item.(string)
				if !ok {
					server.WriteError(w, http.StatusBadRequest, "invalid_connect_config")
					return
				}
				s = strings.TrimSpace(s)
				if s != "" {
					uids = append(uids, s)
				}
			}
		} else {
			existing, err := deps.Store.GetPlatformConfig(r.Context(), "connect")
			if err == nil && existing != nil && existing.Value != nil {
				if arr, ok := existing.Value["googleAllowlistUids"].([]any); ok {
					for _, item := range arr {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							uids = append(uids, strings.TrimSpace(s))
						}
					}
				}
			}
		}
		if uids == nil {
			uids = []string{}
		}
		stored := map[string]any{
			"googleStages":        stages,
			"googleAllowlistUids": uids,
		}
		if err := deps.Store.PutPlatformConfig(r.Context(), "connect", stored, user.UID, nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "platform_config_write_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":                  true,
			"googleStages":        stages,
			"googleAllowlistUids": uids,
		})
	})

	mux.HandleFunc("GET /user-archives", func(w http.ResponseWriter, r *http.Request) {
		archives, err := deps.Store.ListArchives(r.Context(), 500)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load user archives")
			return
		}
		projected := make([]map[string]any, 0, len(archives))
		var totalCost, totalTokens float64
		var totalReqs int64
		for _, a := range archives {
			totals, _ := a.Record["totals"].(map[string]any)
			cost := math.Max(0, numberFromMap(totals, "costUsd"))
			toks := math.Max(0, numberFromMap(totals, "totalTokens"))
			reqs := int64(math.Max(0, numberFromMap(totals, "requestCount")))
			totalCost += cost
			totalTokens += toks
			totalReqs += reqs
			acctMonth, _ := a.Record["accountCreatedMonth"].(string)
			if !validArchMonthRe.MatchString(acctMonth) {
				acctMonth = ""
			}
			projected = append(projected, map[string]any{
				"id":                  a.ID,
				"schemaVersion":       1,
				"archivedAt":          a.ArchivedAt,
				"accountCreatedMonth": nilIfEmpty(acctMonth),
				"totals": map[string]any{
					"costUsd":      cost,
					"totalTokens":  toks,
					"requestCount": reqs,
				},
			})
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"archives": projected,
			"summary": map[string]any{
				"archiveCount": len(projected),
				"totalCostUsd": totalCost,
				"totalTokens":  totalTokens,
				"requestCount": totalReqs,
			},
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /users", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		pageSize := adminDefaultPageSize
		if raw := q.Get("pageSize"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				pageSize = min(adminMaxPageSize, n)
			}
		}
		throttle := q.Get("throttle")
		if throttle == "" {
			throttle = "all"
		}
		if throttle != "all" && throttle != "throttled" && throttle != "ok" {
			server.WriteError(w, http.StatusBadRequest, "Unknown throttle filter")
			return
		}
		search := strings.ToLower(strings.TrimSpace(q.Get("search")))
		byot := q.Get("byot")
		if byot == "" {
			byot = "all"
		}
		cursor := q.Get("cursor")
		sortField := q.Get("sort")

		users, err := deps.Store.ListAllUsers(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to list users")
			return
		}
		accounts, _ := deps.Store.ListAllUserAccounts(r.Context())
		accByUID := make(map[string]platformstate.UserAccountRecord, len(accounts))
		for _, a := range accounts {
			accByUID[a.UID] = a
		}
		nowMs := nowFn().UnixMilli()
		summaries := make([]map[string]any, 0, len(users))
		for _, u := range users {
			acc := accByUID[u.UID]
			cred, _ := deps.Store.GetModelCredential(r.Context(), u.UID)
			byotActive := cred != nil && cred.Active
			var costUsd float64
			var totalTokens, requestCount int64
			if sum, serr := deps.Store.ReadOwnerUsageSummary(r.Context(), u.UID, nowMs); serr == nil && sum != nil {
				costUsd = sum.Lifetime.CostUsd
				totalTokens = sum.Lifetime.TotalTokens
				requestCount = sum.Lifetime.RequestCount
			}
			item := buildAdminUserSummary(u, acc, byotActive, totalTokens, requestCount, costUsd)
			if !matchesAdminUserFilter(item, search, byot) {
				continue
			}
			summaries = append(summaries, item)
		}
		sortAdminUserSummaries(summaries, sortField)
		start := 0
		if cursor != "" {
			found := false
			for i, item := range summaries {
				if item["uid"] == cursor {
					start = i + 1
					found = true
					break
				}
			}
			if !found {
				server.WriteError(w, http.StatusBadRequest, "Unknown user cursor")
				return
			}
		}
		end := min(len(summaries), start+pageSize)
		pageItems := summaries[start:end]
		hasMore := end < len(summaries)
		var nextCursor any
		if hasMore && len(pageItems) > 0 {
			nextCursor = pageItems[len(pageItems)-1]["uid"]
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"items":       pageItems,
			"nextCursor":  nextCursor,
			"hasMore":     hasMore,
			"total":       len(users),
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /users/stats", func(w http.ResponseWriter, r *http.Request) {
		users, err := deps.Store.ListAllUsers(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load user stats")
			return
		}
		nowMs := nowFn().UnixMilli()
		incomplete := 0
		totalCost := 0.0
		for _, u := range users {
			if userProvisioningStatus(u) != "complete" {
				incomplete++
			}
			if sum, serr := deps.Store.ReadOwnerUsageSummary(r.Context(), u.UID, nowMs); serr == nil && sum != nil {
				totalCost += sum.Lifetime.CostUsd
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"totalUsers":             len(users),
			"incompleteProvisioning": incomplete,
			"totalCostUsd":           math.Round(totalCost*100) / 100,
			"needsAttention":         0,
			"generatedAt":            nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /users/{uid}", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to read user")
			return
		}
		if u == nil {
			server.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		accPtr, _ := deps.Store.GetUserAccount(r.Context(), uid)
		var acc platformstate.UserAccountRecord
		if accPtr != nil {
			acc = *accPtr
		}
		cred, _ := deps.Store.GetModelCredential(r.Context(), uid)
		byotActive := cred != nil && cred.Active
		nowMs := nowFn().UnixMilli()
		var costUsd float64
		var totalTokens, requestCount int64
		if sum, serr := deps.Store.ReadOwnerUsageSummary(r.Context(), uid, nowMs); serr == nil && sum != nil {
			costUsd = sum.Lifetime.CostUsd
			totalTokens = sum.Lifetime.TotalTokens
			requestCount = sum.Lifetime.RequestCount
		}
		summary := buildAdminUserSummary(*u, acc, byotActive, totalTokens, requestCount, costUsd)
		workspaces, _ := deps.Store.ListUserWorkspaces(r.Context(), uid)
		wsOut := make([]map[string]any, 0, len(workspaces))
		for _, ws := range workspaces {
			wsOut = append(wsOut, map[string]any{"id": ws.Slug, "slug": ws.Slug, "ownerUid": ws.OwnerUID})
		}
		var gatewayID any
		var gatewayProfile any
		if u.Gateway != nil {
			gatewayID = u.Gateway.GatewayID
			gatewayProfile = u.Gateway.GatewayProfile
		}
		managedBy := "cowboy"
		if u.OpenClaw.ManagedBy != "" {
			managedBy = u.OpenClaw.ManagedBy
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"summary": summary,
			"accountLifecycle": map[string]any{
				"status": userLifecycleStatus(*u),
			},
			"usage": map[string]any{
				"brokerTotalTokens":        totalTokens,
				"requestCount":             requestCount,
				"costUsd":                  costUsd,
				"lastActive":               summary["lastActive"],
				"selfReportedTokens":       0,
				"selfReportedInteractions": 0,
			},
			"modelCredential": formatAdminModelCredential(cred),
			"byot":            map[string]any{"active": byotActive},
			"provisioning": map[string]any{
				"status":          userProvisioningStatus(*u),
				"slug":            stringOrDefault(u.Slug, ""),
				"activatedAgents": nonNilSlice(u.Agents.ActivatedAgents),
				"provisionedAt":   adminISOFromMillis(u.OpenClaw.ProvisionedAt),
			},
			"placement": map[string]any{
				"managedBy":      managedBy,
				"gatewayId":      gatewayID,
				"gatewayProfile": gatewayProfile,
			},
			"computer": nil,
			"mattermost": map[string]any{
				"connected": u.MattermostUserID != nil && *u.MattermostUserID != "",
				"userId":    u.MattermostUserID,
				"channelId": nil,
				"username":  u.Slug,
			},
			"workspaces": wsOut,
			"usageLogs":  []any{},
			"modelCosts": map[string]any{},
			"createdAt":  summary["createdAt"],
		})
	})

	mux.HandleFunc("GET /users/{uid}/usage", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to read user")
			return
		}
		if u == nil {
			server.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		days := 30
		if raw := r.URL.Query().Get("days"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				days = max(1, min(365, n))
			}
		}
		sinceMs := nowFn().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
		events, _ := deps.Store.ListBrokerEvents(r.Context(), uid, sinceMs, brokerDailyEventLimit)
		totalToks, totalCost, totalCalls, byModel, byDay := summarizeAdminEvents(events)
		wsOut := []map[string]any{}
		diag := map[string]any{"kind": "no-slug", "message": "User has no workspace slug."}
		if u.Slug != nil && *u.Slug != "" {
			wsOut = append(wsOut, map[string]any{
				"workspaceId": *u.Slug,
				"displayName": *u.Slug,
				"summary": map[string]any{
					"totalTokens":       totalToks,
					"totalCostUsd":      totalCost,
					"totalInteractions": totalCalls,
					"lastUpdated":       nil,
					"modelCosts":        byModel,
				},
				"sessions": byDay,
				"models":   []any{},
			})
			if len(events) == 0 {
				diag = map[string]any{"kind": "no-data", "message": "Workspace exists but no sessions logged yet."}
			} else {
				diag = map[string]any{"kind": "ok", "message": nil}
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":         uid,
			"workspaces":  wsOut,
			"diagnostic":  diag,
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /users/{uid}/broker-diagnostics", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		days := 14
		if raw := r.URL.Query().Get("days"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				days = max(1, min(30, n))
			}
		}
		nowMs := nowFn().UnixMilli()
		sinceMs := nowMs - int64(days)*24*60*60*1000
		events, _ := deps.Store.ListBrokerEvents(r.Context(), uid, sinceMs, brokerDailyEventLimit)
		recent := make([]map[string]any, 0, min(25, len(events)))
		for i := 0; i < len(events) && i < 25; i++ {
			ev := events[i]
			recent = append(recent, map[string]any{
				"at":       numberFromMap(ev, "createdAt"),
				"model":    ev["model"],
				"costUsd":  numberFromMap(ev, "costUsd"),
				"degraded": ev["degraded"] == true,
			})
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"windows":       []any{},
			"days":          []any{},
			"decomposition": map[string]float64{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0},
			"recentCalls":   recent,
		})
	})

	mux.HandleFunc("GET /users/{uid}/placements", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load user placements")
			return
		}
		if u == nil {
			server.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		limit := 50
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = min(200, n)
			}
		}
		items, err := deps.Store.ListPlacementReceipts(r.Context(), uid, limit)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load placements")
			return
		}
		if items == nil {
			items = []map[string]any{}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"items":          items,
			"hasMore":        false,
			"lease":          u.ActivationLease,
			"retryAvailable": false,
			"generatedAt":    nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /users/{uid}/audit", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		limit := 50
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = min(200, n)
			}
		}
		items, err := deps.Store.ListAdminAuditActions(r.Context(), uid, limit)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load user audit")
			return
		}
		if items == nil {
			items = []map[string]any{}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"items":       items,
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("POST /users/{uid}/delete", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		actor, _ := middleware.AuthUserFromContext(r.Context())
		body, _ := server.ReadJSONMap(r)
		eraseNow := false
		if v, exists := body["eraseNow"]; exists {
			b, ok := v.(bool)
			if !ok {
				server.WriteError(w, http.StatusBadRequest, "eraseNow must be a boolean")
				return
			}
			eraseNow = b
		}
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load user")
			return
		}
		if u == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "User not found", "uid": uid})
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "schedule user deletion", map[string]any{
				"kind": "schedule-user-deletion", "uid": uid, "eraseNow": eraseNow,
			})
			return
		}
		nowMs := nowFn().UnixMilli()
		deletionID := newAdminOpID("del")
		status := "scheduled"
		if eraseNow {
			status = "erasing"
		}
		lifecycle := map[string]any{
			"status":      status,
			"deletionId":  deletionID,
			"requestedAt": nowMs,
			"requestedBy": actor.UID,
		}
		if err := deps.Store.PatchUser(r.Context(), uid, map[string]any{"accountLifecycle": lifecycle}, nil); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to schedule deletion")
			return
		}
		if deps.SuspendAuthUser != nil {
			_ = deps.SuspendAuthUser(r.Context(), uid)
		}
		if deps.RevokeConnectorGrants != nil {
			_ = deps.RevokeConnectorGrants(r.Context(), uid)
		}
		_ = recordAdminAudit(r.Context(), deps.Store, actor.UID, "schedule user deletion", map[string]any{"uid": uid}, map[string]any{"kind": "schedule-user-deletion", "uid": uid, "eraseNow": eraseNow}, nowMs)
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"uid":        uid,
			"deletionId": deletionID,
			"status":     status,
		})
	})

	mux.HandleFunc("GET /gateways", func(w http.ResponseWriter, r *http.Request) {
		includeRetired := r.URL.Query().Get("all") == "true"
		roots, err := deps.Store.ListGateways(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to list gateways")
			return
		}
		regs, _ := deps.Store.ListFleetRegistry(r.Context())
		regByID := make(map[string]platformstate.FleetRegistryRecord, len(regs))
		for _, reg := range regs {
			regByID[reg.GatewayID] = reg
		}
		out := make([]map[string]any, 0, len(roots))
		for _, root := range roots {
			if root.DesiredStatus == "retired" && !includeRetired {
				continue
			}
			var regPtr *platformstate.FleetRegistryRecord
			if reg, ok := regByID[root.GatewayID]; ok {
				regPtr = &reg
			}
			out = append(out, projectAdminGatewaySummary(root, regPtr))
		}
		sort.Slice(out, func(i, j int) bool {
			gi, _ := out[i]["gatewayId"].(string)
			gj, _ := out[j]["gatewayId"].(string)
			return gi < gj
		})
		ns := deps.Namespace
		if ns == "" {
			ns = "octogee"
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"gateways":           out,
			"isolatedRuntimes":   []any{},
			"disposableCapacity": map[string]any{"operatorParkedUsers": 0},
			"stats": map[string]any{
				"total": len(out),
			},
			"namespace":   ns,
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /gateways/{id}/details", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load gateway")
			return
		}
		if root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		reg, _ := deps.Store.GetFleetRegistry(r.Context(), id)
		ops, _ := deps.Store.ListOperationsByGateway(r.Context(), id, 20)
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"mountedUsers":     []any{},
			"recentOperations": ops,
			"control":          projectAdminGatewaySummary(*root, reg),
			"generatedAt":      nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("POST /gateways", func(w http.ResponseWriter, r *http.Request) {
		actor, _ := middleware.AuthUserFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		gatewayID, _ := body["gatewayId"].(string)
		if !validGatewayIDRe.MatchString(gatewayID) {
			server.WriteError(w, http.StatusBadRequest, "gatewayId is required")
			return
		}
		if existing, _ := deps.Store.GetGatewayRoot(r.Context(), gatewayID); existing != nil {
			server.WriteError(w, http.StatusConflict, "gateway already exists")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "add gateway", map[string]any{"kind": "add-gateway", "gatewayId": gatewayID})
			return
		}
		sa := strings.TrimSpace(os.Getenv("GATEWAY_SERVICE_ACCOUNT"))
		if deps.ProvisionGatewaySecret != nil && sa != "" {
			if err := deps.ProvisionGatewaySecret(r.Context(), gatewayID, sa); err != nil {
				server.WriteError(w, http.StatusInternalServerError, "failed to provision gateway auth secret")
				return
			}
		}
		nowMs := nowFn().UnixMilli()
		gwClass, _ := body["gatewayClass"].(string)
		if gwClass == "" {
			gwClass = "isolated"
		}
		imgProfile, _ := body["imageProfile"].(string)
		if imgProfile == "" {
			imgProfile = gwClass
		}
		imageTag, _ := body["imageTag"].(string)
		if imageTag == "" {
			imageTag = "latest"
		}
		rootMap := map[string]any{
			"gatewayId":      gatewayID,
			"gatewayClass":   gwClass,
			"imageProfile":   imgProfile,
			"desiredStatus":  "running",
			"latestRelease":  1,
			"desiredRelease": 1,
			"createdAt":      nowMs,
			"updatedAt":      nowMs,
			"updatedBy":      actor.UID,
		}
		if err := deps.Store.UpsertGatewayRoot(r.Context(), rootMap); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to create gateway")
			return
		}
		_ = deps.Store.AppendGatewayRelease(r.Context(), map[string]any{
			"gatewayId": gatewayID,
			"release":   1,
			"createdAt": nowMs,
			"createdBy": actor.UID,
			"origin":    "operator",
			"payload":   map[string]any{"imageTag": imageTag},
		})
		opID := newAdminOpID("op")
		_ = deps.Store.CreateOperation(r.Context(), map[string]any{
			"id":        opID,
			"kind":      "add-gateway",
			"status":    "pending",
			"createdBy": actor.UID,
			"createdAt": nowMs,
			"gatewayId": gatewayID,
			"input":     map[string]any{"gatewayId": gatewayID, "imageTag": imageTag},
			"steps":     []any{},
		})
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"gatewayId":   gatewayID,
			"release":     1,
			"imageTag":    imageTag,
			"operationId": opID,
		})
	})

	mux.HandleFunc("PATCH /gateways/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		actor, _ := middleware.AuthUserFromContext(r.Context())
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load gateway")
			return
		}
		if root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		patch := map[string]any{}
		var updatedKeys []string
		for _, k := range []string{"desiredStatus", "desiredRelease", "profile", "sizingKey", "config"} {
			if v, exists := body[k]; exists {
				patch[k] = v
				updatedKeys = append(updatedKeys, k)
			}
		}
		if len(patch) == 0 {
			server.WriteError(w, http.StatusBadRequest, "no valid patch fields")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "update gateway desired configuration", map[string]any{"kind": "patch-gateway", "gatewayId": id, "patch": patch})
			return
		}
		nowMs := nowFn().UnixMilli()
		patch["updatedAt"] = nowMs
		patch["updatedBy"] = actor.UID
		if err := deps.Store.PatchGatewayRoot(r.Context(), id, patch, nil); err != nil {
			server.WriteError(w, http.StatusConflict, "failed to patch gateway")
			return
		}
		opID := newAdminOpID("audit")
		_ = recordAdminAudit(r.Context(), deps.Store, actor.UID, "update gateway desired configuration", map[string]any{"gatewayId": id}, map[string]any{"kind": "patch-gateway", "gatewayId": id, "patch": patch}, nowMs)
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"gatewayId":   id,
			"updated":     updatedKeys,
			"operationId": opID,
		})
	})

	mux.HandleFunc("DELETE /gateways/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		actor, _ := middleware.AuthUserFromContext(r.Context())
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load gateway")
			return
		}
		if root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		retainData := r.URL.Query().Get("retainData") == "true"
		retainSA := r.URL.Query().Get("retainServiceAccount") == "true"
		if isAdminDryRun(r) {
			respondDryRun(w, "retire gateway", map[string]any{"kind": "retire-gateway", "gatewayId": id})
			return
		}
		nowMs := nowFn().UnixMilli()
		opID := newAdminOpID("op")
		_ = deps.Store.PatchGatewayRoot(r.Context(), id, map[string]any{
			"desiredStatus": "retired",
			"updatedAt":     nowMs,
			"updatedBy":     actor.UID,
		}, nil)
		_ = deps.Store.CreateOperation(r.Context(), map[string]any{
			"id":        opID,
			"kind":      "retire-gateway",
			"status":    "pending",
			"createdBy": actor.UID,
			"createdAt": nowMs,
			"gatewayId": id,
			"input": map[string]any{
				"gatewayId":            id,
				"retainData":           retainData,
				"retainServiceAccount": retainSA,
			},
			"steps": []any{},
		})
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"gatewayId":            id,
			"operationId":          opID,
			"retainData":           retainData,
			"retainServiceAccount": retainSA,
		})
	})

	mux.HandleFunc("POST /gateways/{id}/restart", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		actor, _ := middleware.AuthUserFromContext(r.Context())
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load gateway")
			return
		}
		if root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		if root.DesiredStatus == "retired" {
			server.WriteJSON(w, http.StatusConflict, map[string]any{"error": "cannot restart a retired gateway", "gatewayId": id})
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "restart gateway", map[string]any{"kind": "restart-gateway", "gatewayId": id})
			return
		}
		nowMs := nowFn().UnixMilli()
		opID := newAdminOpID("op")
		_ = deps.Store.CreateOperation(r.Context(), map[string]any{
			"id":        opID,
			"kind":      "restart-gateway",
			"status":    "pending",
			"createdBy": actor.UID,
			"createdAt": nowMs,
			"gatewayId": id,
			"input":     map[string]any{"gatewayId": id},
			"steps":     []any{},
		})
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"gatewayId":   id,
			"operationId": opID,
		})
	})

	mux.HandleFunc("POST /gateways/{id}/deploy", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		actor, _ := middleware.AuthUserFromContext(r.Context())
		body, _ := server.ReadJSONMap(r)
		sourceSHA, _ := body["sourceSha"].(string)
		if strings.TrimSpace(sourceSHA) == "" {
			server.WriteError(w, http.StatusBadRequest, "sourceSha is required")
			return
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil || root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "deploy build to gateway", map[string]any{"kind": "deploy-gateway-build", "gatewayId": id, "sourceSha": sourceSHA})
			return
		}
		nextRel := root.LatestRelease + 1
		nowMs := nowFn().UnixMilli()
		opID := newAdminOpID("op")
		_ = deps.Store.AppendGatewayRelease(r.Context(), map[string]any{
			"gatewayId": id,
			"release":   nextRel,
			"createdAt": nowMs,
			"createdBy": actor.UID,
			"origin":    "operator",
			"payload":   map[string]any{"sourceSha": sourceSHA},
		})
		_ = deps.Store.PatchGatewayRoot(r.Context(), id, map[string]any{
			"latestRelease":  nextRel,
			"desiredRelease": nextRel,
			"updatedAt":      nowMs,
			"updatedBy":      actor.UID,
		}, nil)
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"gatewayId":   id,
			"sourceSha":   sourceSHA,
			"release":     nextRel,
			"operationId": opID,
		})
	})

	mux.HandleFunc("GET /gateways/{id}/releases", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load gateway")
			return
		}
		if root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		releases, err := deps.Store.ListGatewayReleases(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load gateway releases")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"gatewayId":      id,
			"latestRelease":  root.LatestRelease,
			"desiredRelease": root.DesiredRelease,
			"liveRelease":    root.LiveRelease,
			"releases":       releases,
		})
	})

	mux.HandleFunc("POST /gateways/{id}/releases/{n}/rollback", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		nStr := r.PathValue("n")
		targetRel, err := strconv.Atoi(nStr)
		if err != nil || targetRel < 1 {
			server.WriteError(w, http.StatusBadRequest, "invalid release number")
			return
		}
		actor, _ := middleware.AuthUserFromContext(r.Context())
		root, err := deps.Store.GetGatewayRoot(r.Context(), id)
		if err != nil || root == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "Gateway not found", "gatewayId": id})
			return
		}
		releases, _ := deps.Store.ListGatewayReleases(r.Context(), id)
		var found *platformstate.GatewayRelease
		for i := range releases {
			if releases[i].Release == targetRel {
				found = &releases[i]
				break
			}
		}
		if found == nil {
			server.WriteError(w, http.StatusNotFound, "release not found")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "roll back gateway release", map[string]any{"kind": "rollback-gateway-release", "gatewayId": id, "sourceRelease": targetRel})
			return
		}
		nextRel := root.LatestRelease + 1
		nowMs := nowFn().UnixMilli()
		opID := newAdminOpID("op")
		_ = deps.Store.AppendGatewayRelease(r.Context(), map[string]any{
			"gatewayId": id,
			"release":   nextRel,
			"createdAt": nowMs,
			"createdBy": actor.UID,
			"origin":    "operator",
			"payload":   found.Payload,
		})
		_ = deps.Store.PatchGatewayRoot(r.Context(), id, map[string]any{
			"latestRelease":  nextRel,
			"desiredRelease": nextRel,
			"updatedAt":      nowMs,
			"updatedBy":      actor.UID,
		}, nil)
		server.WriteJSON(w, http.StatusAccepted, map[string]any{
			"gatewayId":      id,
			"release":        nextRel,
			"operationId":    opID,
			"rolledBackFrom": targetRel,
		})
	})

	mux.HandleFunc("GET /placement", func(w http.ResponseWriter, r *http.Request) {
		cfg, _ := deps.Store.GetOrchestratorConfig(r.Context())
		roots, _ := deps.Store.ListGateways(r.Context())
		sharedGateways := []string{}
		for _, root := range roots {
			if ResolveGatewayClass(&root) == "shared" && root.DesiredStatus != "retired" {
				sharedGateways = append(sharedGateways, root.GatewayID)
			}
		}
		var defaultGW any
		var auto any
		var idleMs int64 = 15 * 60 * 1000
		if cfg != nil {
			defaultGW = cfg.DefaultGatewayID
			auto = cfg.SharedGatewayAutoscaling
			if cfg.DisposableGatewayIdleMs != nil {
				idleMs = *cfg.DisposableGatewayIdleMs
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"defaultGatewayId":         defaultGW,
			"sharedGatewayIds":         sharedGateways,
			"sharedGatewayAutoscaling": auto,
			"disposableGatewayIdleMs":  idleMs,
		})
	})

	mux.HandleFunc("GET /placement-automation", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := deps.Store.GetOrchestratorConfig(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load placement automation")
			return
		}
		owner := "platform"
		var yieldedAt any
		if cfg != nil {
			if cfg.PlacementAutomationOwner != "" {
				owner = cfg.PlacementAutomationOwner
			}
			yieldedAt = cfg.PlacementAutomationYieldedAt
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"owner":     owner,
			"yieldedAt": yieldedAt,
		})
	})

	mux.HandleFunc("POST /placement-automation/owner", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		owner, _ := body["owner"].(string)
		if owner != "platform" && owner != "product" {
			server.WriteError(w, http.StatusBadRequest, "owner must be platform or product")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "set placement automation owner", map[string]any{"kind": "set-placement-automation-owner", "owner": owner})
			return
		}
		nowMs := nowFn().UnixMilli()
		patch := map[string]any{"placementAutomationOwner": owner}
		if owner == "product" {
			patch["placementAutomationYieldedAt"] = nowMs
		}
		if err := deps.Store.PatchOrchestratorConfig(r.Context(), patch, ""); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to update placement automation owner")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"owner": owner, "updatedAt": nowMs})
	})

	mux.HandleFunc("GET /user-distribution", func(w http.ResponseWriter, r *http.Request) {
		users, err := deps.Store.ListAllUsers(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to list users")
			return
		}
		roots, _ := deps.Store.ListGateways(r.Context())
		assigned := 0
		unassigned := 0
		total := 0
		assignedByGW := map[string]int{}
		for _, u := range users {
			if u.Slug == nil || *u.Slug == "" {
				continue
			}
			total++
			if u.Gateway != nil && u.Gateway.GatewayID != "" {
				assigned++
				assignedByGW[u.Gateway.GatewayID]++
			} else {
				unassigned++
			}
		}
		perGW := make([]map[string]any, 0, len(roots))
		for _, root := range roots {
			if root.DesiredStatus == "retired" {
				continue
			}
			perGW = append(perGW, map[string]any{
				"gatewayId":     root.GatewayID,
				"status":        root.DesiredStatus,
				"assignedCount": assignedByGW[root.GatewayID],
				"mountedCount":  assignedByGW[root.GatewayID],
			})
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"stats": map[string]any{
				"totalUsers":         total,
				"assigned":           assigned,
				"unassigned":         unassigned,
				"mounted":            assigned,
				"assignedNotMounted": 0,
			},
			"perGateway":        perGW,
			"pendingPlacements": []any{},
			"generatedAt":       nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /fleet/state", func(w http.ResponseWriter, r *http.Request) {
		roots, err := deps.Store.ListGateways(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load fleet state")
			return
		}
		users, _ := deps.Store.ListAllUsers(r.Context())
		ops, _ := deps.Store.ListOperations(r.Context(), "", nil)
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"gateways":    roots,
			"users":       users,
			"operations":  ops,
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /sizing-profiles", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := deps.Store.GetOrchestratorConfig(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load sizing profiles")
			return
		}
		profiles := map[string]any{}
		if cfg != nil && cfg.SizingProfiles != nil {
			profiles = cfg.SizingProfiles
		}
		names := make([]string, 0, len(profiles))
		for k := range profiles {
			names = append(names, k)
		}
		slices.Sort(names)
		list := make([]map[string]any, 0, len(names))
		for _, k := range names {
			list = append(list, map[string]any{"name": k, "profile": profiles[k]})
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"sizingProfiles": list})
	})

	mux.HandleFunc("GET /sizing-profiles/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		cfg, err := deps.Store.GetOrchestratorConfig(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load sizing profile")
			return
		}
		if cfg == nil || cfg.SizingProfiles == nil || cfg.SizingProfiles[name] == nil {
			server.WriteJSON(w, http.StatusNotFound, map[string]any{
				"code":  "sizing-profile-unknown",
				"error": "unknown sizing profile " + name,
			})
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"name": name, "profile": cfg.SizingProfiles[name]})
	})

	mux.HandleFunc("PUT /sizing-profiles/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !sizingProfileNameRe.MatchString(name) {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"code":  "sizing-profile-name-invalid",
				"error": "invalid sizing profile name",
			})
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"code":  "sizing-profile-invalid",
				"error": "invalid sizing profile body",
			})
			return
		}
		isolation, _ := body["isolation"].(string)
		if isolation != "shared" && isolation != "isolated" {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"code":  "sizing-profile-invalid",
				"error": "isolation must be shared or isolated",
			})
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "set sizing profile", map[string]any{"kind": "set-sizing-profile", "sizingProfile": name, "profile": body})
			return
		}
		cfg, _ := deps.Store.GetOrchestratorConfig(r.Context())
		profiles := map[string]any{}
		if cfg != nil && cfg.SizingProfiles != nil {
			for k, v := range cfg.SizingProfiles {
				profiles[k] = v
			}
		}
		profiles[name] = body
		if err := deps.Store.PatchOrchestratorConfig(r.Context(), map[string]any{"sizingProfiles": profiles}, ""); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to save sizing profile")
			return
		}
		opID := newAdminOpID("audit")
		server.WriteJSON(w, http.StatusOK, map[string]any{"name": name, "profile": body, "operationId": opID})
	})

	mux.HandleFunc("GET /operations", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		var statuses []string
		if raw := r.URL.Query().Get("status"); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if p := strings.TrimSpace(part); p != "" {
					statuses = append(statuses, p)
				}
			}
		}
		ops, err := deps.Store.ListOperations(r.Context(), kind, statuses)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to list operations")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"operations": ops})
	})

	mux.HandleFunc("GET /operations/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		op, err := deps.Store.GetOperation(r.Context(), id)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to read operation")
			return
		}
		if op == nil {
			server.WriteError(w, http.StatusNotFound, "operation not found")
			return
		}
		server.WriteJSON(w, http.StatusOK, op)
	})

	mux.HandleFunc("POST /rollouts", func(w http.ResponseWriter, r *http.Request) {
		actor, _ := middleware.AuthUserFromContext(r.Context())
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "missing required fields")
			return
		}
		gwID, _ := body["gatewayId"].(string)
		imageTag, _ := body["imageTag"].(string)
		relFloat := numberFromMap(body, "targetRelease")
		targetRel := int(relFloat)
		if gwID == "" || imageTag == "" || targetRel < 1 || float64(targetRel) != relFloat {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"error":    "missing required fields",
				"required": []string{"gatewayId", "targetRelease", "imageTag"},
			})
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "roll out gateway image", map[string]any{
				"kind": "rollout", "gatewayId": gwID, "targetRelease": targetRel, "imageTag": imageTag,
			})
			return
		}
		nowMs := nowFn().UnixMilli()
		opID := newAdminOpID("op")
		_ = deps.Store.CreateOperation(r.Context(), map[string]any{
			"id":        opID,
			"kind":      "rollout",
			"status":    "pending",
			"createdBy": actor.UID,
			"createdAt": nowMs,
			"gatewayId": gwID,
			"input":     map[string]any{"gatewayId": gwID, "targetRelease": targetRel, "imageTag": imageTag},
			"steps":     []any{},
		})
		server.WriteJSON(w, http.StatusAccepted, map[string]any{"operationId": opID})
	})

	mux.HandleFunc("GET /builds", func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Query().Get("service")
		if service == "" {
			service = "octogee-gateway"
		}
		if !validBuildsServices[service] {
			server.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "service must be one of the canonical Octogee gateway-pod images",
				"allowed": []string{"octogee-gateway", "octogee-gateway-edge"},
				"got":     service,
			})
			return
		}
		limit := 30
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				limit = max(1, min(100, n))
			}
		}
		var builds []AdminGatewayBuild
		if deps.ListGatewayBuilds != nil {
			var err error
			builds, err = deps.ListGatewayBuilds(r.Context(), service, limit)
			if err != nil {
				server.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "service": service})
				return
			}
		}
		if builds == nil {
			builds = []AdminGatewayBuild{}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"service":     service,
			"builds":      builds,
			"generatedAt": nowFn().UTC().Format(time.RFC3339),
		})
	})

	mux.HandleFunc("GET /release-status", func(w http.ResponseWriter, r *http.Request) {
		roots, err := deps.Store.ListGateways(r.Context())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load release status")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"summary": map[string]any{"totalGateways": len(roots)},
			"total":   len(roots),
		})
	})

	mux.HandleFunc("GET /users/{uid}/retained-release", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "failed to load user")
			return
		}
		if u == nil {
			server.WriteError(w, http.StatusNotFound, "Unknown user")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"user": map[string]any{
				"uid":             u.UID,
				"slug":            u.Slug,
				"gateway":         u.Gateway,
				"activationLease": u.ActivationLease,
			},
			"gateways": []any{},
			"runtimes": []any{},
		})
	})

	mux.HandleFunc("POST /users/{uid}/assign", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		body, _ := server.ReadJSONMap(r)
		gatewayID, _ := body["gatewayId"].(string)
		if gatewayID == "" {
			server.WriteError(w, http.StatusBadRequest, "gatewayId is required")
			return
		}
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || u == nil {
			server.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "assign user to gateway", map[string]any{"kind": "assign-user", "uid": uid, "gatewayId": gatewayID})
			return
		}
		nowMs := nowFn().UnixMilli()
		slug := stringOrDefault(u.Slug, uid)
		_ = deps.Store.PutGatewayAssignment(r.Context(), platformstate.GatewayAssignment{
			GatewayID: gatewayID,
			UID:       uid,
			Slug:      slug,
			Source:    "admin",
			State:     "pending-mount",
			Epoch:     1,
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		})
		_ = deps.Store.PatchUser(r.Context(), uid, map[string]any{
			"gateway": map[string]any{"gatewayId": gatewayID, "assignedAt": nowMs},
		}, nil)
		server.WriteJSON(w, http.StatusAccepted, map[string]any{"uid": uid, "gatewayId": gatewayID})
	})

	mux.HandleFunc("POST /users/{uid}/unassign", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || u == nil {
			server.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "unassign user from gateway", map[string]any{"kind": "unassign-user", "uid": uid})
			return
		}
		if u.Gateway != nil && u.Gateway.GatewayID != "" {
			_ = deps.Store.DeleteGatewayAssignment(r.Context(), u.Gateway.GatewayID, uid)
		}
		_ = deps.Store.PatchUser(r.Context(), uid, map[string]any{"gateway": nil}, nil)
		server.WriteJSON(w, http.StatusOK, map[string]any{"uid": uid, "unassigned": true})
	})

	mux.HandleFunc("POST /users/{uid}/move", func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		actor, _ := middleware.AuthUserFromContext(r.Context())
		body, _ := server.ReadJSONMap(r)
		targetGatewayID, _ := body["targetGatewayId"].(string)
		if targetGatewayID == "" {
			targetGatewayID, _ = body["gatewayId"].(string)
		}
		if targetGatewayID == "" {
			server.WriteError(w, http.StatusBadRequest, "targetGatewayId is required")
			return
		}
		u, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || u == nil {
			server.WriteError(w, http.StatusNotFound, "User not found")
			return
		}
		if isAdminDryRun(r) {
			respondDryRun(w, "move user between gateways", map[string]any{"kind": "migrate-user", "uid": uid, "targetGatewayId": targetGatewayID})
			return
		}
		nowMs := nowFn().UnixMilli()
		opID := newAdminOpID("op")
		_ = deps.Store.CreateOperation(r.Context(), map[string]any{
			"id":        opID,
			"kind":      "migrate-user",
			"status":    "pending",
			"createdBy": actor.UID,
			"createdAt": nowMs,
			"gatewayId": targetGatewayID,
			"input":     map[string]any{"uid": uid, "targetGatewayId": targetGatewayID},
			"steps":     []any{},
		})
		server.WriteJSON(w, http.StatusAccepted, map[string]any{"uid": uid, "targetGatewayId": targetGatewayID, "operationId": opID})
	})

	return requireAdminMiddleware(deps.VerifyToken, deps.Limiter, mux)
}

func defaultConnectConfig() map[string]any {
	stages := make(map[string]string, len(googleConnectCapabilities))
	for _, c := range googleConnectCapabilities {
		stages[c] = "off"
	}
	return map[string]any{
		"googleStages":        stages,
		"googleAllowlistUids": []string{},
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func userProvisioningStatus(u platformstate.PlatformUserRecord) string {
	if u.OpenClaw.Status != "" {
		return u.OpenClaw.Status
	}
	if u.Provisioning.Status != "" {
		return u.Provisioning.Status
	}
	return "unknown"
}

func userLifecycleStatus(u platformstate.PlatformUserRecord) string {
	if u.AccountLifecycle != nil && u.AccountLifecycle.Status != "" {
		return u.AccountLifecycle.Status
	}
	return "active"
}

func buildAdminUserSummary(u platformstate.PlatformUserRecord, acc platformstate.UserAccountRecord, byotActive bool, totalTokens, requestCount int64, costUsd float64) map[string]any {
	displayName := acc.Name
	if displayName == "" {
		displayName = stringOrDefault(u.Slug, "")
	}
	if displayName == "" && acc.Email != "" {
		displayName, _, _ = strings.Cut(acc.Email, "@")
	}
	if displayName == "" {
		displayName = "(unknown)"
	}
	return map[string]any{
		"uid":                    u.UID,
		"displayName":            displayName,
		"email":                  acc.Email,
		"username":               stringOrDefault(u.Slug, ""),
		"byotActive":             byotActive,
		"spend":                  map[string]any{"throttle": map[string]any{"degraded": false, "blocked": false}, "needsAttention": false},
		"brokerTotalTokens":      totalTokens,
		"requestCount":           requestCount,
		"costUsd":                costUsd,
		"lastActive":             nil,
		"mattermostConnected":    u.MattermostUserID != nil && *u.MattermostUserID != "",
		"mattermostUsername":     u.Slug,
		"agentCount":             len(u.Agents.AgentIDs),
		"createdAt":              adminISOFromMillis(u.CreatedAt),
		"provisioningStatus":     userProvisioningStatus(u),
		"accountLifecycleStatus": userLifecycleStatus(u),
	}
}

func matchesAdminUserFilter(item map[string]any, search, byot string) bool {
	if search != "" {
		dn, _ := item["displayName"].(string)
		em, _ := item["email"].(string)
		un, _ := item["username"].(string)
		if !strings.Contains(strings.ToLower(dn), search) &&
			!strings.Contains(strings.ToLower(em), search) &&
			!strings.Contains(strings.ToLower(un), search) {
			return false
		}
	}
	if byot == "on" && item["byotActive"] != true {
		return false
	}
	if byot == "off" && item["byotActive"] == true {
		return false
	}
	return true
}

func sortAdminUserSummaries(items []map[string]any, sortField string) {
	sort.Slice(items, func(i, j int) bool {
		key := "createdAt"
		if sortField == "lastActive" {
			key = "lastActive"
		}
		ai, _ := items[i][key].(string)
		aj, _ := items[j][key].(string)
		if ai != aj {
			if ai == "" {
				return false
			}
			if aj == "" {
				return true
			}
			return ai > aj
		}
		ui, _ := items[i]["uid"].(string)
		uj, _ := items[j]["uid"].(string)
		return ui > uj
	})
}

func formatAdminModelCredential(cred *platformstate.ModelCredentialRecord) any {
	if cred == nil {
		return nil
	}
	return map[string]any{
		"active":      cred.Active,
		"provider":    cred.Provider,
		"mode":        cred.Mode,
		"status":      cred.Status,
		"reasonCode":  cred.ReasonCode,
		"fingerprint": cred.Fingerprint,
		"model":       cred.Model,
		"baseUrl":     cred.BaseURL,
		"lastUsedAt":  adminISOFromMillis(cred.LastUsedAt),
	}
}

func summarizeAdminEvents(events []map[string]any) (int64, float64, int64, map[string]float64, []map[string]any) {
	var totalToks, totalCalls int64
	var totalCost float64
	byModel := map[string]float64{}
	dayMap := map[string]map[string]any{}
	for _, ev := range events {
		toks := int64(numberFromMap(ev, "totalTokens"))
		cost := numberFromMap(ev, "costUsd")
		ms := int64(numberFromMap(ev, "createdAt"))
		totalToks += toks
		totalCost += cost
		totalCalls++
		if m, ok := ev["model"].(string); ok && m != "" {
			key := strings.ReplaceAll(m, "/", "_")
			byModel[key] += cost
		}
		if ms > 0 {
			date := time.UnixMilli(ms).UTC().Format("2006-01-02")
			d, exists := dayMap[date]
			if !exists {
				d = map[string]any{
					"date":         date,
					"tokensUsed":   int64(0),
					"costUsd":      float64(0),
					"interactions": int64(0),
					"roles":        map[string]any{},
				}
				dayMap[date] = d
			}
			d["tokensUsed"] = d["tokensUsed"].(int64) + toks
			d["costUsd"] = d["costUsd"].(float64) + cost
			d["interactions"] = d["interactions"].(int64) + 1
		}
	}
	days := make([]map[string]any, 0, len(dayMap))
	for _, v := range dayMap {
		days = append(days, v)
	}
	sort.Slice(days, func(i, j int) bool {
		return days[i]["date"].(string) > days[j]["date"].(string)
	})
	return totalToks, totalCost, totalCalls, byModel, days
}

func projectAdminGatewaySummary(root platformstate.GatewayRoot, reg *platformstate.FleetRegistryRecord) map[string]any {
	gwClass := ResolveGatewayClass(&root)
	imgProfile := root.ImageProfile
	if imgProfile == "" {
		imgProfile = gwClass
	}
	var podCount *int
	var runtimeName string
	if reg != nil {
		if reg.Runtime != nil {
			runtimeName = *reg.Runtime
		}
	}
	return map[string]any{
		"gatewayId":      root.GatewayID,
		"gatewayClass":   gwClass,
		"imageProfile":   imgProfile,
		"profile":        root.Profile,
		"desiredStatus":  root.DesiredStatus,
		"ownerUid":       root.OwnerUID,
		"builderSlug":    root.BuilderSlug,
		"latestRelease":  root.LatestRelease,
		"desiredRelease": root.DesiredRelease,
		"liveRelease":    root.LiveRelease,
		"runtime":        runtimeName,
		"podCount":       podCount,
	}
}

func recordAdminAudit(ctx context.Context, store AdminStore, actor, what string, target, mutation map[string]any, nowMs int64) error {
	return store.CreateAudit(ctx, map[string]any{
		"id":              newAdminOpID("audit"),
		"actor":           actor,
		"what":            what,
		"why":             adminFleetRequestReason,
		"target":          target,
		"preActionStatus": map[string]any{},
		"mutation":        mutation,
		"outcome":         "completed",
		"createdAt":       nowMs,
	})
}
