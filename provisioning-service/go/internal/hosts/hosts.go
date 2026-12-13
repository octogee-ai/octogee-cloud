package hosts

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type ChatUserInput struct {
	UID         string
	Slug        string
	Email       string
	DisplayName types.DisplayName
	AvatarURL   *string
	KnownUserID string
}

type ChatTeamInput struct {
	Slug        string
	DisplayName string
	UserID      string
	KnownTeamID string
}

type ChatChannelsInput struct {
	Slug           string
	OwnerFirstName string
	TeamID         string
	UserID         string
	AgentChannel   bool
	KnownGeneral   string
	KnownAgent     string
}

type ChatAgentInput struct {
	Slug              string
	OwnerFirstName    string
	TeamID            string
	GeneralChannelID  string
	AgentChannelID    string
	KnownBotUserID    string
	ExistingBotUserID *string
}

type ChatHost interface {
	EnsureUser(ctx context.Context, input ChatUserInput) (userID string, warnings []string, err error)
	EnsureTeam(ctx context.Context, input ChatTeamInput) (teamID string, err error)
	EnsureChannels(ctx context.Context, input ChatChannelsInput) (types.ChatChannelsOutput, error)
	EnsureAgentBot(ctx context.Context, input ChatAgentInput) (botUserID string, err error)
	IssueAgentToken(ctx context.Context, botUserID string) (string, error)
	IssueUserToken(ctx context.Context, userID string) (string, error)
}

type AuthorizedGitKey struct {
	PublicKey string
	Holder    *string
}

type GitHost interface {
	InitializeSharedSystemConfig(ctx context.Context, owner string, startedAt, gitCreatedAt int64) (*string, error)
	EnsureOwner(ctx context.Context, slug, knownOwner string) (string, error)
	EnsureRepository(ctx context.Context, owner, kind string) (types.GitRepositoryOutput, error)
	ListKeys(ctx context.Context, owner string, holders []string) ([]AuthorizedGitKey, error)
	RegisterKey(ctx context.Context, owner, publicKey, holder string) error
	ReleaseKey(ctx context.Context, owner, publicKey, holder string) error
}
