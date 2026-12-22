package fleetbroker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	validGatewayRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	validProjectRe = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	mattermostIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)
)

type FleetBrokerStore interface {
	GetVMRuntime(context.Context, string) (map[string]any, error)
	GetAudit(ctx context.Context, id string) (map[string]any, error)
	ListGatewayOperations(ctx context.Context, gw string) ([]platformstate.OperationRecord, error)

	AddAgents(ctx context.Context, uid string, ids []string) error
	SetRuntimeReset(ctx context.Context, uid string, marker, expected map[string]any) error
	MirrorIdentity(ctx context.Context, uid, slug string) (bool, string, error)
	SnapshotChannels(ctx context.Context, slug string) ([]platformstate.WorkspaceChannel, error)
	SnapshotModels(ctx context.Context, uid string) (map[string]any, error)
	ModelDefaults(ctx context.Context) (map[string]any, error)
	ProjectAgents(ctx context.Context, uid string) ([]platformstate.UserSecret, error)

	Transaction(ctx context.Context, label string, fn func(FleetBrokerStore) error) error
	ReadTransaction(ctx context.Context, label string, fn func(FleetBrokerStore) error) error
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetManyUsers(ctx context.Context, uids []string) (map[string]platformstate.PlatformUserRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error)
	PatchUser(ctx context.Context, uid string, patch map[string]any, fence *platformstate.UserFence) error
	GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error)
	GetManyUserAccounts(ctx context.Context, uids []string) (map[string]platformstate.UserAccountRecord, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	PutUserSecret(ctx context.Context, uid string, secret platformstate.UserSecret) error
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	PatchGatewayRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *platformstate.GatewayRootFence) error
	ListAssignments(ctx context.Context, gatewayID string) ([]platformstate.GatewayAssignment, error)
	GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
	FindAssignmentBySlug(ctx context.Context, gatewayID, slug string) (*platformstate.GatewayAssignment, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	ListUnrestoredScheduleTransfers(ctx context.Context) ([]platformstate.ScheduleTransfer, error)
	ListUnrestoredScheduleTransfersForUID(ctx context.Context, uid string) ([]platformstate.ScheduleTransfer, error)
	PatchFleetRegistry(ctx context.Context, gatewayID string, patch map[string]any, revision string) error
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	PutWorkspace(ctx context.Context, rec map[string]any) error
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
	ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error)
	PatchWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error
	GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error)
	PutWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, fields map[string]any) error
	ListOperationsForUID(ctx context.Context, uid, kind string, statuses []string) ([]platformstate.OperationRecord, error)
	GetOperation(ctx context.Context, opID string) (*platformstate.OperationRecord, error)
	WatchAggregate(ctx context.Context, aggregate string) (*platformstate.WatchSubscription, error)
	ReadSizingProfile(ctx context.Context, sizingKey string) (map[string]any, error)
}

type WorkspaceAccessBroker interface {
	http.Handler
	WorkspaceSlug(ctx context.Context, gatewayID string) (string, bool, error)
}

type RuntimePolicy = usersnapshot.RuntimePolicy

type FleetDeps struct {
	OnBudgetInterruption func(uid, reason string)
	WebLedger            *usageledger.PostgresUsageLedger
	AgentChat            http.Handler
	WorkspaceBlobUpload  http.Handler
	OnProjectReady       func(context.Context, string, string, string) error
	watches              *assignmentWatches
	vmWatches            *assignmentWatches
	workspaceWatches     *assignmentWatches
	WorkspaceAccess      WorkspaceAccessBroker
	ReadRuntimePolicies  func(context.Context, []string) (map[string]RuntimePolicy, error)
	ProvisioningService  *ProvisioningService
	Store                FleetBrokerStore
	Blobs                BlobStore
	VmHome               VmHomeStore
	Secrets              secretstore.SecretStore
	GitHost              *hosts.GiteaGitHost
	ChatHost             *hosts.MattermostChatHost
	NpmCapabilities      NpmCacheCapabilityStore

	Logger            *servicelogger.Logger
	BrokerLimiter     *middleware.RateLimiter
	Now               func() time.Time
	Namespace         string
	ProvisioningFn    func(ctx context.Context, gatewayID, uid string, report map[string]any) error
	UsageEventFn      func(ctx context.Context, ev map[string]any) error
	OnUserProvisioned func(ctx context.Context, user *platformstate.PlatformUserRecord, first bool) error
}

func boundGatewayFromReq(w http.ResponseWriter, r *http.Request, body map[string]any) (middleware.BoundTenant, bool) {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "gateway" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return middleware.BoundTenant{}, false
	}
	if claimed, exists := body["gatewayId"].(string); exists && strings.TrimSpace(claimed) != "" && claimed != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return middleware.BoundTenant{}, false
	}
	return bound, true
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func isValidSlug(s string) bool { return platformstate.ValidUsername(s) }

func isSafeDocID(s string) bool {
	return len(s) > 0 && len(s) <= 128 && !strings.Contains(s, "/")
}

func randomHexID(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type PlatformStateFleetStore struct {
	Store *platformstate.Store
}

func (p *PlatformStateFleetStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return p.Store.Users.Get(ctx, uid)
}

func (p *PlatformStateFleetStore) GetManyUsers(ctx context.Context, uids []string) (map[string]platformstate.PlatformUserRecord, error) {
	return p.Store.Users.GetMany(ctx, uids)
}

func (p *PlatformStateFleetStore) FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return p.Store.Users.FindBySlug(ctx, slug)
}

func (p *PlatformStateFleetStore) ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error) {
	return p.Store.Users.ListByGateway(ctx, gatewayID, platformstate.IsolatedGatewayFilter{})
}

func (p *PlatformStateFleetStore) PatchUser(ctx context.Context, uid string, patch map[string]any, fence *platformstate.UserFence) error {
	return p.Store.Users.Patch(ctx, uid, patch, fence)
}

func (p *PlatformStateFleetStore) GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	return p.Store.UserAccounts.Get(ctx, uid)
}

func (p *PlatformStateFleetStore) GetManyUserAccounts(ctx context.Context, uids []string) (map[string]platformstate.UserAccountRecord, error) {
	return p.Store.UserAccounts.GetMany(ctx, uids)
}

func (p *PlatformStateFleetStore) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return p.Store.Secrets.Get(ctx, uid, secretID)
}

func (p *PlatformStateFleetStore) PutUserSecret(ctx context.Context, uid string, secret platformstate.UserSecret) error {
	return p.Store.Secrets.Put(ctx, uid, secret)
}

func (p *PlatformStateFleetStore) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return p.Store.Gateways.GetRoot(ctx, gatewayID)
}

func (p *PlatformStateFleetStore) PatchGatewayRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	return p.Store.Gateways.PatchRoot(ctx, gatewayID, patch, fence)
}

func (p *PlatformStateFleetStore) ListAssignments(ctx context.Context, gatewayID string) ([]platformstate.GatewayAssignment, error) {
	return p.Store.Gateways.ListAssignments(ctx, gatewayID, 0)
}

func (p *PlatformStateFleetStore) GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return p.Store.Gateways.GetAssignment(ctx, gatewayID, uid)
}

func (p *PlatformStateFleetStore) FindAssignmentBySlug(ctx context.Context, gatewayID, slug string) (*platformstate.GatewayAssignment, error) {
	return p.Store.Gateways.FindAssignmentBySlug(ctx, gatewayID, slug)
}

func (p *PlatformStateFleetStore) GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error) {
	return p.Store.FleetRegistry.Get(ctx, gatewayID)
}

func (p *PlatformStateFleetStore) ListUnrestoredScheduleTransfers(ctx context.Context) ([]platformstate.ScheduleTransfer, error) {
	return p.Store.ScheduleTransfers.ListUnrestored(ctx)
}

func (p *PlatformStateFleetStore) ListUnrestoredScheduleTransfersForUID(ctx context.Context, uid string) ([]platformstate.ScheduleTransfer, error) {
	return p.Store.ScheduleTransfers.ListUnrestoredForUID(ctx, uid)
}

func (p *PlatformStateFleetStore) PatchFleetRegistry(ctx context.Context, gatewayID string, patch map[string]any, revision string) error {
	return p.Store.FleetRegistry.Patch(ctx, gatewayID, patch, &platformstate.FleetRegistryFence{Revision: revision})
}

func (p *PlatformStateFleetStore) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return p.Store.Workspaces.Get(ctx, slug)
}

func (p *PlatformStateFleetStore) PutWorkspace(ctx context.Context, rec map[string]any) error {
	return p.Store.Workspaces.Put(ctx, rec)
}

func (p *PlatformStateFleetStore) GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error) {
	return p.Store.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
}

func (p *PlatformStateFleetStore) ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error) {
	return p.Store.Workspaces.ListProjects(ctx, workspaceSlug)
}

func (p *PlatformStateFleetStore) PatchWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error {
	return p.Store.Workspaces.PatchProject(ctx, workspaceSlug, projectSlug, patch, revision)
}

func (p *PlatformStateFleetStore) GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error) {
	return p.Store.Workspaces.GetChannel(ctx, scope, channelID)
}

func (p *PlatformStateFleetStore) PutWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, fields map[string]any) error {
	return p.Store.Workspaces.PutChannel(ctx, scope, fields)
}

func (p *PlatformStateFleetStore) ListOperationsForUID(ctx context.Context, uid, kind string, statuses []string) ([]platformstate.OperationRecord, error) {
	return p.Store.Journal.ListOperationsForUID(ctx, uid, kind, statuses)
}

func (p *PlatformStateFleetStore) GetOperation(ctx context.Context, opID string) (*platformstate.OperationRecord, error) {
	return p.Store.Journal.GetOperation(ctx, opID)
}

func (p *PlatformStateFleetStore) WatchAggregate(ctx context.Context, aggregate string) (*platformstate.WatchSubscription, error) {
	return p.Store.Watch(ctx, platformstate.WatchRequest{
		Aggregate: aggregate,
	}, platformstate.WatchOptions{})
}

func (p *PlatformStateFleetStore) ReadSizingProfile(ctx context.Context, sizingKey string) (map[string]any, error) {
	return p.Store.Config.GetSizingProfile(ctx, sizingKey)
}

func (p *PlatformStateFleetStore) Transaction(ctx context.Context, label string, fn func(FleetBrokerStore) error) error {
	return p.Store.Transaction(ctx, platformstate.TransactionOptions{Label: label}, func(tx *platformstate.Store) error { return fn(&PlatformStateFleetStore{Store: tx}) })
}

func (p *PlatformStateFleetStore) ReadTransaction(ctx context.Context, label string, fn func(FleetBrokerStore) error) error {
	return p.Store.Transaction(ctx, platformstate.TransactionOptions{Label: label, ReadOnly: true}, func(tx *platformstate.Store) error { return fn(&PlatformStateFleetStore{Store: tx}) })
}

func (p *PlatformStateFleetStore) LoadSnapshotBatchData(ctx context.Context, uids, slugs []string) (usersnapshot.BatchData, error) {
	return (&usersnapshot.Postgres{Store: p.Store}).LoadSnapshotBatchData(ctx, uids, slugs)
}

func (p *PlatformStateFleetStore) SnapshotChannels(ctx context.Context, slug string) ([]platformstate.WorkspaceChannel, error) {
	return (&usersnapshot.Postgres{Store: p.Store}).SnapshotChannels(ctx, slug)
}
func (p *PlatformStateFleetStore) ProjectAgents(ctx context.Context, uid string) ([]platformstate.UserSecret, error) {
	return (&usersnapshot.Postgres{Store: p.Store}).ProjectAgents(ctx, uid)
}
func (p *PlatformStateFleetStore) SnapshotModels(ctx context.Context, uid string) (map[string]any, error) {
	return (&usersnapshot.Postgres{Store: p.Store}).SnapshotModels(ctx, uid)
}
func (p *PlatformStateFleetStore) ModelDefaults(ctx context.Context) (map[string]any, error) {
	return (&usersnapshot.Postgres{Store: p.Store}).ModelDefaults(ctx)
}

func (p *PlatformStateFleetStore) AddAgents(ctx context.Context, uid string, ids []string) error {
	for _, id := range ids {
		if strings.Contains(id, "-proj-") {
			return p.Store.Users.EnrollAgents(ctx, uid, ids)
		}
	}
	return p.Store.Users.AddAgents(ctx, uid, ids)
}
func (p *PlatformStateFleetStore) SetRuntimeReset(ctx context.Context, uid string, marker, expected map[string]any) error {
	return p.Store.Users.SetFence(ctx, uid, "runtimeReset", marker, expected)
}
func (p *PlatformStateFleetStore) MirrorIdentity(ctx context.Context, uid, slug string) (bool, string, error) {
	return p.Store.Workspaces.MirrorIdentity(ctx, uid, slug)
}

func (p *PlatformStateFleetStore) GetAudit(ctx context.Context, id string) (map[string]any, error) {
	return p.Store.Journal.GetAudit(ctx, id)
}
func (p *PlatformStateFleetStore) ListGatewayOperations(ctx context.Context, gw string) ([]platformstate.OperationRecord, error) {
	return p.Store.Journal.ListOperationsByGateway(ctx, gw, 0)
}

func (p *PlatformStateFleetStore) ListProjectsByOwner(ctx context.Context, uid string) ([]platformstate.WorkspaceProject, error) {
	return p.Store.Workspaces.ListProjectsByOwner(ctx, uid)
}
func (p *PlatformStateFleetStore) ListProjectMembers(ctx context.Context, slug, pid, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	return p.Store.Workspaces.ListProjectMembers(ctx, slug, pid, uid)
}

func ConnectorRuntimeMatches(b middleware.BoundTenant, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, preparing bool) bool {
	if rt == nil || root == nil || b.OwnerUID == "" || b.PodUID == "" || root.BuilderSlug == nil || !configuredOwner(root, b, b.OwnerUID, *root.BuilderSlug) || !isValidSlug(*root.BuilderSlug) {
		return false
	}
	if preparing && candidatePreparing(rt) || !preparing && rt.Lifecycle != "serving" {
		return false
	}
	if str(rt.Runtime) == "gce-vm" {
		return numericID.MatchString(b.PodUID) && rt.VM["instanceId"] == b.PodUID && b.PodName == "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID && rt.VMInstance["ownerUid"] == b.OwnerUID && rt.VMInstance["builderSlug"] == *root.BuilderSlug
	}
	if !preparing {
		return true
	}
	pods, _ := rt.Kubernetes["pods"].([]any)
	for _, item := range pods {
		pod := asObject(item)
		if pod["uid"] == b.PodUID && pod["name"] == b.PodName {
			return true
		}
	}
	return false
}

func (p *PlatformStateFleetStore) GetVMRuntime(ctx context.Context, gw string) (map[string]any, error) {
	bundle, _, err := p.Store.Gateways.GetVMRuntime(ctx, gw)
	return bundle, err
}
