package publicroutes

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// UserGatewayStore uses the same repositories for API reads and transactional access checks.
type UserGatewayStore struct{ DB *platformstate.Store }

func (a *UserGatewayStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.DB.Users.Get(ctx, uid)
}

func (a *UserGatewayStore) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return a.DB.Users.FindByMattermostUserID(ctx, mmUserID)
}

func (a *UserGatewayStore) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.DB.Secrets.Get(ctx, uid, secretID)
}

func (a *UserGatewayStore) GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error) {
	return a.DB.Gateways.GetRoot(ctx, gatewayID)
}

func (a *UserGatewayStore) ListGatewayRootsByOwner(ctx context.Context, ownerUID string) ([]platformstate.GatewayRoot, error) {
	return a.DB.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: ownerUID})
}

func (a *UserGatewayStore) GetGatewayRelease(ctx context.Context, gatewayID string, release int) (*platformstate.GatewayRelease, error) {
	return a.DB.Gateways.GetRelease(ctx, gatewayID, release)
}

func (a *UserGatewayStore) GetGatewayAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error) {
	return a.DB.Gateways.GetAssignment(ctx, gatewayID, uid)
}

func (a *UserGatewayStore) GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error) {
	return a.DB.FleetRegistry.Get(ctx, gatewayID)
}

func (a *UserGatewayStore) GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	return a.DB.SleepState.Get(ctx, gatewayID)
}

func (a *UserGatewayStore) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.DB.Workspaces.Get(ctx, slug)
}

func (a *UserGatewayStore) FindWorkspaceByMattermostTeamID(ctx context.Context, teamID string) (*platformstate.WorkspaceRecord, error) {
	return a.DB.Workspaces.FindByMattermostTeamID(ctx, teamID)
}

func (a *UserGatewayStore) ListWorkspaceMembersForUID(ctx context.Context, uid string) ([]platformstate.WorkspaceMember, error) {
	return a.DB.Workspaces.MembersForUID(ctx, uid)
}

func (a *UserGatewayStore) GetWorkspaceMember(ctx context.Context, slug, uid string) (*platformstate.WorkspaceMember, error) {
	return a.DB.Workspaces.GetMember(ctx, slug, uid)
}

func (a *UserGatewayStore) ListProjectMembersForUID(ctx context.Context, uid string) ([]string, error) {
	return a.DB.Workspaces.ProjectMembershipWorkspaces(ctx, uid)
}

func (a *UserGatewayStore) CreateControlTicket(ctx context.Context, ticket platformstate.ControlTicket) error {
	return a.DB.Access.CreateControlTicket(ctx, ticket)
}

func (a *UserGatewayStore) RecordAccessDenial(ctx context.Context, at int64, gatewayID string, uid *string, reason string, detail map[string]any) error {
	_, err := a.DB.Access.RecordAccessDenial(ctx, at, gatewayID, uid, reason, detail)
	return err
}
