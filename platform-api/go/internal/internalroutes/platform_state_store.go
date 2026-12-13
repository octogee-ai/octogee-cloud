package internalroutes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	safeUIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,128}$`)
)

type PlatformStateAPIStore interface {
	PutAgentIdentity(context.Context, string, string, int64) error
	SubscriptionSummaries(context.Context, string) ([]map[string]any, error)
	AddAgents(context.Context, string, []string) error
	ListProjectMembers(context.Context, string, string, string) ([]platformstate.WorkspaceProjectMember, error)
	FindChannelByMattermostID(context.Context, string) (*platformstate.WorkspaceChannel, error)
	GetAgentIdentity(context.Context, string) (map[string]any, error)
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetManyUsers(ctx context.Context, uids []string) (map[string]platformstate.PlatformUserRecord, error)
	FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	PatchUser(ctx context.Context, uid string, patch map[string]any, fence *platformstate.UserFence) error
	GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error)
	PutUserAccount(ctx context.Context, acc platformstate.UserAccountRecord, create bool) error
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	PutUserSecret(ctx context.Context, uid string, secret platformstate.UserSecret) error
	DeleteUserSecret(ctx context.Context, uid, secretID string) error
	ListUserConnectors(ctx context.Context, uid string) ([]platformstate.UserSecret, error)
	CreateConnectFlow(ctx context.Context, flow map[string]any) error
	GetConnectFlow(ctx context.Context, flowID string) (map[string]any, error)
	PatchConnectFlow(ctx context.Context, flowID string, patch map[string]any) error
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	PutControlSession(ctx context.Context, cs platformstate.ControlSession) error
	DeleteControlSession(ctx context.Context, sessionHash string) error
	DeleteControlSessionsByAttachment(ctx context.Context, attachmentID string) (int, error)
	GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error)
	PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error
	GetSizingProfile(ctx context.Context, key string) (map[string]any, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	PutWorkspace(ctx context.Context, rec map[string]any) error
	DeleteWorkspace(ctx context.Context, slug string) error
	ListWorkspaceMembers(ctx context.Context, slug string) ([]platformstate.WorkspaceMember, error)
	PutWorkspaceMember(ctx context.Context, member map[string]any) error
	DeleteWorkspaceMember(ctx context.Context, slug, uid string) error
	ListWorkspaceChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error)
	GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error)
	PutWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, fields map[string]any) error
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
	ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error)
	ListAllProjectsByOwner(ctx context.Context, ownerUID string) ([]platformstate.WorkspaceProject, error)
	PutWorkspaceProject(ctx context.Context, project map[string]any) error
	PatchWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error
	DeleteWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) error
	PutProjectMember(ctx context.Context, member map[string]any) error
	DeleteProjectMember(ctx context.Context, workspaceSlug, projectSlug, uid string) error
	GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error)
	LeaseStore
	LeaseTransaction(context.Context, func(LeaseStore) error) error
	CreateDeletionJob(ctx context.Context, job map[string]any) error
	FindByAgent(context.Context, string, string) (*platformstate.PlatformUserRecord, error)
	GetFleetRegistry(context.Context, string) (*platformstate.FleetRegistryRecord, error)
	PutScheduleTicket(context.Context, platformstate.GatewayTicket) error
	GetGatewayTicket(context.Context, string) (*platformstate.GatewayTicket, error)
	DeleteGatewayTicket(context.Context, string) error
	CreateControlTicket(context.Context, platformstate.ControlTicket) error
	GetControlTicket(context.Context, string) (*platformstate.ControlTicket, error)
	MarkControlTicketRedeemed(context.Context, string, int64) error
}

type PlatformStateExternalDeps interface {
	AddGiteaCollaborator(ctx context.Context, org, repo, username, permission string) error
	RemoveGiteaCollaborator(ctx context.Context, org, repo, username string) error
	GetProjectFiles(ctx context.Context, workspaceSlug, projectSlug, filePath string) (map[string]any, error)
	PutProjectFiles(ctx context.Context, workspaceSlug, projectSlug string, body map[string]any) (map[string]any, error)
	ListProjectIssues(ctx context.Context, workspaceSlug, projectSlug string) ([]map[string]any, error)
	GetProjectIssue(ctx context.Context, workspaceSlug, projectSlug string, num int) (map[string]any, error)
	CreateProjectIssue(ctx context.Context, workspaceSlug, projectSlug string, body map[string]any) (map[string]any, error)
	PatchProjectIssue(ctx context.Context, workspaceSlug, projectSlug string, num int, body map[string]any) (map[string]any, error)
	AddIssueComment(ctx context.Context, workspaceSlug, projectSlug string, num int, body string) (map[string]any, error)
	PublishGithubExport(ctx context.Context, workspaceSlug, projectSlug string, body map[string]any) (map[string]any, error)
	ListUserGithubRepos(ctx context.Context, uid, accessToken string) (any, error)
	RefreshConnectorToken(ctx context.Context, uid, connectorID string) (string, error)
}

type PlatformStateAPIDeps struct {
	ProjectCreator http.Handler
	Intents        projects.DeliveryIntentsStore
	Store          PlatformStateAPIStore
	ChatHost       *hosts.MattermostChatHost
	GitHost        *hosts.GiteaGitHost
	Secrets        secretstore.SecretStore
	External       PlatformStateExternalDeps
	Now            func() time.Time
}

func requireProductAPIActor(w http.ResponseWriter, r *http.Request) bool {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || bound.Kind != "platform" || bound.Actor != "product-api" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

func isSafeUID(s string) bool {
	return s != "" && safeUIDRe.MatchString(s) && !strings.Contains(s, "/")
}

func randomPlatformID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

type FullPlatformStateAdapter struct {
	Store *platformstate.Store
}

func (a *FullPlatformStateAdapter) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.Get(ctx, uid)
}

func (a *FullPlatformStateAdapter) GetManyUsers(ctx context.Context, uids []string) (map[string]platformstate.PlatformUserRecord, error) {
	return a.Store.Users.GetMany(ctx, uids)
}

func (a *FullPlatformStateAdapter) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.FindByMattermostUserID(ctx, mmUserID)
}

func (a *FullPlatformStateAdapter) FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.FindBySlug(ctx, slug)
}

func (a *FullPlatformStateAdapter) PatchUser(ctx context.Context, uid string, patch map[string]any, fence *platformstate.UserFence) error {
	return a.Store.Users.Patch(ctx, uid, patch, fence)
}

func (a *FullPlatformStateAdapter) GetUserAccount(ctx context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	return a.Store.UserAccounts.Get(ctx, uid)
}

func (a *FullPlatformStateAdapter) PutUserAccount(ctx context.Context, acc platformstate.UserAccountRecord, create bool) error {
	if create {
		if user, err := a.Store.Users.Get(ctx, acc.UID); err != nil {
			return err
		} else if user == nil {
			err := a.Store.Users.Create(ctx, platformstate.NewUserRecord{UID: acc.UID, CreatedAt: acc.CreatedAt})
			var exists *platformstate.AlreadyExistsError
			if err != nil && !errors.As(err, &exists) {
				return err
			}
		}
		return a.Store.UserAccounts.Create(ctx, acc)
	}
	return errors.New("account updates require explicit fields")
}

func (a *FullPlatformStateAdapter) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.Store.Secrets.Get(ctx, uid, secretID)
}

func (a *FullPlatformStateAdapter) PutUserSecret(ctx context.Context, uid string, secret platformstate.UserSecret) error {
	return a.Store.Secrets.Put(ctx, uid, secret)
}

func (a *FullPlatformStateAdapter) DeleteUserSecret(ctx context.Context, uid, secretID string) error {
	return a.Store.Secrets.Delete(ctx, uid, secretID)
}

func (a *FullPlatformStateAdapter) ListUserConnectors(ctx context.Context, uid string) ([]platformstate.UserSecret, error) {
	return a.Store.Secrets.List(ctx, uid, "connector")
}

func (a *FullPlatformStateAdapter) CreateConnectFlow(ctx context.Context, flow map[string]any) error {
	flowID, _ := flow["flowId"].(string)
	if flowID == "" {
		return errors.New("flowId required")
	}
	return a.Store.Config.PutPlatformConfig(ctx, "connect-flow:"+flowID, flow, "product-api", time.Now().UnixMilli())
}

func (a *FullPlatformStateAdapter) GetConnectFlow(ctx context.Context, flowID string) (map[string]any, error) {
	entry, err := a.Store.Config.GetPlatformConfig(ctx, "connect-flow:"+flowID)
	if err != nil || entry == nil {
		return nil, err
	}
	return entry.Value, nil
}

func (a *FullPlatformStateAdapter) PatchConnectFlow(ctx context.Context, flowID string, patch map[string]any) error {
	entry, err := a.Store.Config.GetPlatformConfig(ctx, "connect-flow:"+flowID)
	if err != nil {
		return err
	}
	if entry == nil {
		return &platformstate.MissingRecordError{}
	}
	merged := make(map[string]any, len(entry.Value)+len(patch))
	for k, v := range entry.Value {
		merged[k] = v
	}
	for k, v := range patch {
		merged[k] = v
	}
	return a.Store.Config.PutPlatformConfig(ctx, "connect-flow:"+flowID, merged, "product-api", time.Now().UnixMilli())
}

func (a *FullPlatformStateAdapter) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return a.Store.Gateways.GetRoot(ctx, gatewayID)
}

func (a *FullPlatformStateAdapter) PutControlSession(ctx context.Context, cs platformstate.ControlSession) error {
	return a.Store.Access.PutControlSession(ctx, cs)
}

func (a *FullPlatformStateAdapter) DeleteControlSession(ctx context.Context, sessionHash string) error {
	return a.Store.Access.DeleteControlSession(ctx, sessionHash)
}

func (a *FullPlatformStateAdapter) DeleteControlSessionsByAttachment(ctx context.Context, id string) (int, error) {
	return a.Store.Access.DeleteSessionsByAttachment(ctx, id)
}

func (a *FullPlatformStateAdapter) GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error) {
	return a.Store.Config.GetPlatformConfig(ctx, key)
}

func (a *FullPlatformStateAdapter) PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error {
	return a.Store.Config.PutPlatformConfig(ctx, key, value, updatedBy, updatedAt)
}

func (a *FullPlatformStateAdapter) GetSizingProfile(ctx context.Context, key string) (map[string]any, error) {
	return a.Store.Config.GetSizingProfile(ctx, key)
}

func (a *FullPlatformStateAdapter) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.Store.Workspaces.Get(ctx, slug)
}

func (a *FullPlatformStateAdapter) PutWorkspace(ctx context.Context, rec map[string]any) error {
	return a.Store.Workspaces.Put(ctx, rec)
}

func (a *FullPlatformStateAdapter) DeleteWorkspace(ctx context.Context, slug string) error {
	return a.Store.Workspaces.Delete(ctx, slug)
}

func (a *FullPlatformStateAdapter) ListWorkspaceMembers(ctx context.Context, slug string) ([]platformstate.WorkspaceMember, error) {
	return a.Store.Workspaces.ListMembers(ctx, slug)
}

func (a *FullPlatformStateAdapter) PutWorkspaceMember(ctx context.Context, member map[string]any) error {
	return a.Store.Workspaces.PutMember(ctx, member)
}

func (a *FullPlatformStateAdapter) DeleteWorkspaceMember(ctx context.Context, slug, uid string) error {
	return a.Store.Workspaces.DeleteMember(ctx, slug, uid)
}

func (a *FullPlatformStateAdapter) ListWorkspaceChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	return a.Store.Workspaces.ListChannels(ctx, scope)
}

func (a *FullPlatformStateAdapter) GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error) {
	return a.Store.Workspaces.GetChannel(ctx, scope, channelID)
}

func (a *FullPlatformStateAdapter) PutWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, fields map[string]any) error {
	return a.Store.Workspaces.PutChannel(ctx, scope, fields)
}

func (a *FullPlatformStateAdapter) GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error) {
	return a.Store.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
}

func (a *FullPlatformStateAdapter) ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error) {
	return a.Store.Workspaces.ListProjects(ctx, workspaceSlug)
}

func (a *FullPlatformStateAdapter) ListAllProjectsByOwner(ctx context.Context, uid string) ([]platformstate.WorkspaceProject, error) {
	return a.Store.Workspaces.ListProjectsByOwner(ctx, uid)
}

func (a *FullPlatformStateAdapter) PutWorkspaceProject(ctx context.Context, project map[string]any) error {
	return a.Store.Workspaces.PutProject(ctx, project)
}

func (a *FullPlatformStateAdapter) PatchWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error {
	return a.Store.Workspaces.PatchProject(ctx, workspaceSlug, projectSlug, patch, revision)
}

func (a *FullPlatformStateAdapter) DeleteWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) error {
	return a.Store.Workspaces.DeleteProject(ctx, workspaceSlug, projectSlug)
}

func (a *FullPlatformStateAdapter) PutProjectMember(ctx context.Context, member map[string]any) error {
	return a.Store.Workspaces.PutProjectMember(ctx, member)
}

func (a *FullPlatformStateAdapter) DeleteProjectMember(ctx context.Context, workspaceSlug, projectSlug, uid string) error {
	return a.Store.Workspaces.DeleteProjectMember(ctx, workspaceSlug, projectSlug, uid)
}

func (a *FullPlatformStateAdapter) GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error) {
	return a.Store.Secrets.GetModelCredential(ctx, uid)
}

func (a *FullPlatformStateAdapter) LeaseTransaction(ctx context.Context, fn func(LeaseStore) error) error {
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "users.activationLease"}, func(tx *platformstate.Store) error { return fn(&FullPlatformStateAdapter{Store: tx}) })
}
func (a *FullPlatformStateAdapter) SetActivationLease(ctx context.Context, uid string, lease map[string]any, fence platformstate.ActivationLeaseFence) error {
	return a.Store.Users.SetActivationLease(ctx, uid, lease, fence)
}
func (a *FullPlatformStateAdapter) GetAssignment(ctx context.Context, gw, uid string) (*platformstate.GatewayAssignment, error) {
	return a.Store.Gateways.GetAssignment(ctx, gw, uid)
}
func (a *FullPlatformStateAdapter) CreateDeletionJob(ctx context.Context, job map[string]any) error {
	return a.Store.Jobs.CreateDeletion(ctx, job)
}

func (a *FullPlatformStateAdapter) FindByAgent(ctx context.Context, id, gw string) (*platformstate.PlatformUserRecord, error) {
	return a.Store.Users.FindByAgent(ctx, id, gw)
}
func (a *FullPlatformStateAdapter) GetFleetRegistry(ctx context.Context, id string) (*platformstate.FleetRegistryRecord, error) {
	return a.Store.FleetRegistry.Get(ctx, id)
}
func (a *FullPlatformStateAdapter) PutScheduleTicket(ctx context.Context, t platformstate.GatewayTicket) error {
	return a.Store.Access.PutScheduleTicket(ctx, t)
}
func (a *FullPlatformStateAdapter) GetGatewayTicket(ctx context.Context, id string) (*platformstate.GatewayTicket, error) {
	return a.Store.Access.GetGatewayTicket(ctx, id)
}
func (a *FullPlatformStateAdapter) DeleteGatewayTicket(ctx context.Context, id string) error {
	return a.Store.Access.DeleteGatewayTicket(ctx, id, "")
}
func (a *FullPlatformStateAdapter) CreateControlTicket(ctx context.Context, t platformstate.ControlTicket) error {
	return a.Store.Access.CreateControlTicket(ctx, t)
}
func (a *FullPlatformStateAdapter) GetControlTicket(ctx context.Context, id string) (*platformstate.ControlTicket, error) {
	return a.Store.Access.GetControlTicket(ctx, id)
}
func (a *FullPlatformStateAdapter) MarkControlTicketRedeemed(ctx context.Context, id string, now int64) error {
	return a.Store.Access.MarkControlTicketRedeemed(ctx, id, now)
}
func (a *FullPlatformStateAdapter) ListUsersByGateway(ctx context.Context, id string) ([]platformstate.PlatformUserRecord, error) {
	return a.Store.Users.ListByGateway(ctx, id, platformstate.IsolatedGatewayFilter{})
}
func (a *FullPlatformStateAdapter) ConsumeVmApproval(ctx context.Context, req VerifyVmApprovalInput) (map[string]any, error) {
	return consumeApproval(ctx, a, req)
}
func (a *FullPlatformStateAdapter) ListProjectMembers(ctx context.Context, slug, project, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	return a.Store.Workspaces.ListProjectMembers(ctx, slug, project, uid)
}
func (a *FullPlatformStateAdapter) FindChannelByMattermostID(ctx context.Context, id string) (*platformstate.WorkspaceChannel, error) {
	return a.Store.Workspaces.FindChannelByMattermostID(ctx, id)
}
func (a *FullPlatformStateAdapter) GetAgentIdentity(ctx context.Context, uid string) (map[string]any, error) {
	return a.Store.Workspaces.GetAgentIdentity(ctx, uid)
}

func (a *FullPlatformStateAdapter) AddAgents(ctx context.Context, uid string, ids []string) error {
	return a.Store.Users.AddAgents(ctx, uid, ids)
}
func (a *FullPlatformStateAdapter) PutAgentIdentity(ctx context.Context, uid, id string, now int64) error {
	return a.Store.Workspaces.PutAgentIdentity(ctx, uid, id, now)
}
func (a *FullPlatformStateAdapter) SubscriptionSummaries(ctx context.Context, uid string) ([]map[string]any, error) {
	return a.Store.Users.SubscriptionSummaries(ctx, uid)
}
