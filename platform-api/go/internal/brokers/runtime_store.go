package brokers

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type RuntimeStore struct {
	DB *platformstate.Store
}

func (a *RuntimeStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return a.DB.Users.Get(ctx, uid)
}

func (a *RuntimeStore) FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error) {
	return a.DB.Users.FindByMattermostUserID(ctx, mmUserID)
}

func (a *RuntimeStore) FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return a.DB.Users.FindBySlug(ctx, slug)
}

func (a *RuntimeStore) GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return a.DB.Secrets.Get(ctx, uid, secretID)
}

func (a *RuntimeStore) GetGatewayRoot(ctx context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return a.DB.Gateways.GetRoot(ctx, gwID)
}

func (a *RuntimeStore) GetGatewayTicket(ctx context.Context, ticketID string) (*platformstate.GatewayTicket, error) {
	return a.DB.Access.GetGatewayTicket(ctx, ticketID)
}

func (a *RuntimeStore) CreateGatewayTicket(ctx context.Context, ticket platformstate.GatewayTicket) error {
	return a.DB.Access.CreateGatewayTicket(ctx, ticket)
}

func (a *RuntimeStore) DeleteGatewayTicket(ctx context.Context, ticketID, revision string) error {
	return a.DB.Access.DeleteGatewayTicket(ctx, ticketID, revision)
}

func (a *RuntimeStore) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return a.DB.Workspaces.Get(ctx, slug)
}

func (a *RuntimeStore) GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error) {
	return a.DB.Workspaces.GetProject(ctx, workspaceSlug, projectSlug)
}

func (a *RuntimeStore) GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error) {
	return a.DB.Workspaces.GetChannel(ctx, scope, channelID)
}

func (a *RuntimeStore) ListWorkspaceChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	return a.DB.Workspaces.ListChannels(ctx, scope)
}
