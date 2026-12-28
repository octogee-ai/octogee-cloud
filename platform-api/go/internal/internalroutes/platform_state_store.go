package internalroutes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	safeUIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,128}$`)
)

type PlatformStateAPIStore interface {
	SnapshotAgentModels(context.Context, string) (map[string]any, error)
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
	RecordAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, setup any, agent map[string]any, secret *platformstate.UserSecret) error
	DeleteUserSecret(ctx context.Context, uid, secretID string) error
	RefuseWhileMoving(ctx context.Context, uid string) error
	RefuseSetup(ctx context.Context, uid string) error
	ListUserConnectors(context.Context, string, string) ([]map[string]any, error)
	PutConnector(context.Context, map[string]any) error
	CreateConnectFlow(ctx context.Context, flow map[string]any) error
	GetConnectFlow(ctx context.Context, flowID string) (map[string]any, error)
	PatchConnectFlow(ctx context.Context, flowID string, patch map[string]any) error
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetGatewayTurnCapabilityKey(ctx context.Context, gatewayID string) (*platformstate.GatewayTurnCapabilityKey, error)
	PatchGatewayRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *platformstate.GatewayRootFence) error
	PutControlSession(ctx context.Context, cs platformstate.ControlSession) error
	DeleteControlSession(ctx context.Context, sessionHash string) error
	DeleteControlSessionsByAttachment(ctx context.Context, attachmentID string) (int, error)
	GetPlatformConfig(ctx context.Context, key string) (*platformstate.PlatformConfigEntry, error)
	PutPlatformConfig(ctx context.Context, key string, value map[string]any, updatedBy string, updatedAt any) error
	GetSizingProfile(ctx context.Context, key string) (map[string]any, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	ReserveWorkspace(ctx context.Context, rec map[string]any) error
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
	OwnAgentNames(ctx context.Context, uid, slug string, names []string) ([]string, error)
	PatchWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error
	DeleteWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) error
	PutProjectMember(ctx context.Context, member map[string]any) error
	DeleteProjectMember(ctx context.Context, workspaceSlug, projectSlug, uid string) error
	GetModelCredential(ctx context.Context, uid string) (*platformstate.ModelCredentialRecord, error)
	LeaseStore
	LeaseTransaction(context.Context, func(LeaseStore) error) error
	ScheduleDeletion(context.Context, string, map[string]any, int64) (deletionResult, error)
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
}

type PlatformStateAPIDeps struct {
	RevokeConnectorGrants func(context.Context, string) error
	ReadRuntimePolicies   func(context.Context, []string) (map[string]fleetbroker.RuntimePolicy, error)
	Publisher             hosts.GitCheckpointPublisher
	Syncer                hosts.GitCheckpointSyncer
	ReadFreshToken        func(context.Context, string, string) (string, string, error)
	Github                *projects.GithubClient
	ProjectCreator        http.Handler
	ProjectRetrier        http.Handler
	Intents               projects.DeliveryIntentsStore
	Store                 PlatformStateAPIStore
	ChatHost              *hosts.MattermostChatHost
	GitHost               *hosts.GiteaGitHost
	Secrets               secretstore.SecretStore
	External              PlatformStateExternalDeps
	WebhookOrigin         string
	Now                   func() time.Time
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

func (a *FullPlatformStateAdapter) OwnAgentNames(ctx context.Context, uid, slug string, names []string) ([]string, error) {
	return a.Store.OwnAgentNames(ctx, uid, slug, names)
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
	return a.changeSecret(ctx, uid, secret.SecretID, (*platformstate.UsersRepo).RefuseSetup, func(tx *platformstate.Store) error { return tx.Secrets.Put(ctx, uid, secret) })
}

// RecordAgentSetup writes the claim or the outcome of an agent setup into the
// project's agent, together with the token that the setup issued. It refuses if
// setup is not the last one that claimed the project, but keeps all other changes made meanwhile. A
// new owner gets only a failure, because the token belongs to the previous one.
func (a *FullPlatformStateAdapter) RecordAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, setup any, agent map[string]any, secret *platformstate.UserSecret) error {
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.agentSetup"}, func(tx *platformstate.Store) error {
		if secret != nil {
			if err := tx.Users.RefuseSetup(ctx, p.OwnerUID); err != nil {
				return err
			}
		}
		current, err := tx.Workspaces.GetProject(ctx, p.WorkspaceSlug, p.ProjectSlug)
		if err != nil {
			return err
		}
		if current == nil || current.Agent["setupId"] != setup || current.PendingDeletion != nil && *current.PendingDeletion {
			return errProjectChanged
		}
		if current.OwnerUID != p.OwnerUID && agent["status"] != "error" {
			return errProjectChanged
		}
		// A setup that has finished since the caller read the project did not fail.
		if agent["status"] == "error" && (current.Agent["status"] != "provisioning" || current.Agent["activationId"] != nil) {
			return errProjectChanged
		}
		if secret != nil && current.CommercialLifecycleStatus != nil && *current.CommercialLifecycleStatus == "archived" {
			return errProjectChanged
		}
		next := agentObject(current.Agent)
		maps.Copy(next, agent)
		if err := patchProject(ctx, tx, p.WorkspaceSlug, p.ProjectSlug, map[string]any{"agent": next, "updatedAt": agent["updatedAt"]}, current.Revision); err != nil || secret == nil {
			return err
		}
		return tx.Secrets.Put(ctx, p.OwnerUID, *secret)
	})
}

func (a *FullPlatformStateAdapter) DeleteUserSecret(ctx context.Context, uid, secretID string) error {
	return a.changeSecret(ctx, uid, secretID, (*platformstate.UsersRepo).RefuseWhileMoving, func(tx *platformstate.Store) error { return tx.Secrets.Delete(ctx, uid, secretID) })
}

// changeSecret refuses to change a project agent's token during a move: the
// token decides whether the agent is on the list that the move compares. A
// closing revokes the tokens it finds once, so none may be stored after it.
func (a *FullPlatformStateAdapter) changeSecret(ctx context.Context, uid, secretID string, refuse func(*platformstate.UsersRepo, context.Context, string) error, write func(*platformstate.Store) error) error {
	if !strings.HasPrefix(secretID, platformstate.ProjectAgentSecretPrefix) {
		return write(a.Store)
	}
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.agentSecret"}, func(tx *platformstate.Store) error {
		if err := refuse(tx.Users, ctx, uid); err != nil {
			return err
		}
		return write(tx)
	})
}

func (a *FullPlatformStateAdapter) ListUserConnectors(ctx context.Context, uid, id string) ([]map[string]any, error) {
	return a.Store.Users.ListConnectors(ctx, uid, id)
}
func (a *FullPlatformStateAdapter) PutConnector(ctx context.Context, input map[string]any) error {
	return a.Store.Users.PutConnector(ctx, input)
}
func (a *FullPlatformStateAdapter) CreateConnectFlow(ctx context.Context, flow map[string]any) error {
	return a.Store.Users.CreateConnectFlow(ctx, flow)
}
func (a *FullPlatformStateAdapter) GetConnectFlow(ctx context.Context, id string) (map[string]any, error) {
	return a.Store.Users.GetConnectFlow(ctx, id)
}
func (a *FullPlatformStateAdapter) PatchConnectFlow(ctx context.Context, id string, patch map[string]any) error {
	return a.Store.Users.PatchConnectFlow(ctx, id, patch)
}
func loadGatewayRootWithTurnKey(
	ctx context.Context,
	gatewayID string,
	getRoot func(context.Context, string) (*platformstate.GatewayRoot, error),
	getKey func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error),
) (*platformstate.GatewayRoot, error) {
	root, err := getRoot(ctx, gatewayID)
	if err != nil || root == nil {
		return root, err
	}
	key, kerr := getKey(ctx, gatewayID)
	if kerr != nil {
		var missing *platformstate.MissingRecordError
		if !errors.As(kerr, &missing) {
			return nil, kerr
		}
		key = nil
	}
	cloned := *root
	cloned.TurnCapabilityPublicKey = nil
	cloned.TurnCapabilityKeyID = nil
	if key != nil {
		if key.PublicKeyPEM != "" {
			pem := key.PublicKeyPEM
			cloned.TurnCapabilityPublicKey = &pem
		}
		if key.KID != "" {
			kid := key.KID
			cloned.TurnCapabilityKeyID = &kid
		}
	}
	return &cloned, nil
}

func (a *FullPlatformStateAdapter) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return a.Store.Gateways.GetRoot(ctx, gatewayID)
}

func (a *FullPlatformStateAdapter) GetGatewayTurnCapabilityKey(ctx context.Context, gatewayID string) (*platformstate.GatewayTurnCapabilityKey, error) {
	return a.Store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
}

func (a *FullPlatformStateAdapter) PatchGatewayRoot(ctx context.Context, gatewayID string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	return a.Store.Gateways.PatchRoot(ctx, gatewayID, patch, fence)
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

func (a *FullPlatformStateAdapter) ReserveWorkspace(ctx context.Context, rec map[string]any) error {
	return a.Store.Workspaces.ReserveWorkspace(ctx, rec)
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

// refuseOwners refuses a project change while one of its owners moves. If the
// owner changes, the new one must also have an active account. That refusal is
// final, so it comes before a move, which callers retry. The owners are locked
// in one order, so that two transfers cannot deadlock.
func refuseOwners(ctx context.Context, tx *platformstate.Store, transfer bool, owner string, previous ...string) error {
	owners := append(previous, owner)
	slices.Sort(owners)
	var moving error
	for _, uid := range slices.Compact(owners) {
		refuse := tx.Users.RefuseWhileMoving
		if transfer && uid == owner {
			refuse = tx.Users.RefuseSetup
		}
		if err := refuse(ctx, uid); errors.Is(err, platformstate.ErrUserMoving) {
			moving = err
		} else if err != nil {
			return err
		}
	}
	return moving
}

func (a *FullPlatformStateAdapter) PutWorkspaceProject(ctx context.Context, project map[string]any) error {
	workspaceSlug, _ := project["workspaceSlug"].(string)
	projectSlug, _ := project["projectSlug"].(string)
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.put"}, func(tx *platformstate.Store) error {
		owner, _ := project["ownerUid"].(string)
		stored, err := tx.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
		if err != nil {
			return err
		}
		var previous []string
		if stored != nil {
			previous = []string{stored.OwnerUID}
			if project["ownerUid"] == nil {
				owner = stored.OwnerUID
			}
		}
		if err := refuseOwners(ctx, tx, stored == nil || stored.OwnerUID != owner, owner, previous...); err != nil {
			return err
		}
		return tx.Workspaces.PutProject(ctx, project)
	})
}

func (a *FullPlatformStateAdapter) PatchWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string, patch map[string]any, revision string) error {
	decides := func(field string) bool { _, ok := patch[field]; return ok }
	if !slices.ContainsFunc([]string{"agent", "status", "commercialLifecycleStatus", "ownerUid"}, decides) {
		return a.Store.Workspaces.PatchProject(ctx, workspaceSlug, projectSlug, patch, revision)
	}
	return a.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "project.patch"}, func(tx *platformstate.Store) error {
		return patchProject(ctx, tx, workspaceSlug, projectSlug, patch, revision)
	})
}

// patchProject patches a project in tx. It asks the owners first if the patch
// changes whether a gateway runs the agent.
func patchProject(ctx context.Context, tx *platformstate.Store, workspaceSlug, projectSlug string, patch map[string]any, revision string) error {
	before, err := tx.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
	if err != nil {
		return err
	}
	if before != nil {
		secret, err := tx.Secrets.Get(ctx, before.OwnerUID, platformstate.ProjectAgentSecretPrefix+projectSlug)
		if err != nil {
			return err
		}
		after, token := patchedProject(*before, patch), secret != nil && secret.PersonalToken != ""
		transfer := before.OwnerUID != after.OwnerUID
		if transfer || usersnapshot.ProjectServes(*before, token) != usersnapshot.ProjectServes(after, token) {
			if err := refuseOwners(ctx, tx, transfer, after.OwnerUID, before.OwnerUID); err != nil {
				return err
			}
		}
	}
	return tx.Workspaces.PatchProject(ctx, workspaceSlug, projectSlug, patch, revision)
}

// patchedProject returns p with the patched fields that decide whether a
// gateway runs its agent.
func patchedProject(p platformstate.WorkspaceProject, patch map[string]any) platformstate.WorkspaceProject {
	if v, ok := patch["agent"]; ok {
		p.Agent, _ = v.(map[string]any)
	}
	for field, value := range map[string]**string{"status": &p.Status, "commercialLifecycleStatus": &p.CommercialLifecycleStatus} {
		if v, ok := patch[field]; ok {
			*value = nil
			if s, ok := v.(string); ok {
				*value = &s
			}
		}
	}
	if owner, ok := patch["ownerUid"]; ok {
		p.OwnerUID, _ = owner.(string)
	}
	return p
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
	return a.Store.Users.RegisterAgents(ctx, uid, ids)
}
func (a *FullPlatformStateAdapter) PutAgentIdentity(ctx context.Context, uid, id string, now int64) error {
	return a.Store.Workspaces.PutAgentIdentity(ctx, uid, id, now)
}
func (a *FullPlatformStateAdapter) SubscriptionSummaries(ctx context.Context, uid string) ([]map[string]any, error) {
	return a.Store.Users.SubscriptionSummaries(ctx, uid)
}

func (a *FullPlatformStateAdapter) SnapshotAgentModels(ctx context.Context, uid string) (map[string]any, error) {
	return a.Store.Users.SnapshotAgentModels(ctx, uid)
}
