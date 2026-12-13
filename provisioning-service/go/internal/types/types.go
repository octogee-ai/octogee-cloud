package types

import "time"

const (
	APIVersion      = "v1"
	ServiceAudience = "provisioning-service"
	ISO8601Millis   = "2006-01-02T15:04:05.000Z"
)

var (
	UserProvisioningConditionTypes = []string{"ChatReady", "GitReady", "CredentialsIssued", "Ready"}
	GitKeyConditionTypes           = []string{"Registered"}
	ProvisioningConditionReasons   = []string{
		"Converged",
		"Pending",
		"ChatUserFailed",
		"ChatTeamFailed",
		"ChatChannelsFailed",
		"ChatAgentFailed",
		"UserChatTokenFailed",
		"GitOwnerFailed",
		"GitRepositoryFailed",
		"GitKeyFailed",
		"GitKeyHeldElsewhere",
		"GitKeyNotOnHost",
		"GitKeyReplacedOnHost",
		"ChatNotReady",
		"GitNotReady",
		"CredentialsNotIssued",
	}
	ProvisioningWorkStates = []string{"queued", "running", "retrying", "parked", "idle"}
	GitRepositoryRoles     = []string{"workspace", "project-coaches"}
	CredentialNames        = []string{"agent-chat-token", "user-chat-token"}
	ProvisioningSteps      = []string{
		"chat-user",
		"chat-team",
		"chat-channels",
		"chat-agent",
		"user-chat-token",
		"git-owner",
		"git-repositories",
		"git-keys",
	}
	ErrorCodes = []string{
		"invalid-request",
		"unauthenticated",
		"forbidden",
		"not-found",
		"precondition-failed",
		"stale-source-revision",
		"idempotency-conflict",
		"work-running",
		"not-retryable",
		"not-issued",
		"resource-version-expired",
		"rate-limited",
		"unavailable",
	}
	ProvisioningRoles = []string{"writer", "key-writer", "key-retirer", "reader", "credential-reader"}
)

func FormatISO(t time.Time) string {
	return t.UTC().Format(ISO8601Millis)
}

func IsKnownConditionReason(reason string) bool {
	for _, candidate := range ProvisioningConditionReasons {
		if candidate == reason {
			return true
		}
	}
	return false
}

func IsKnownCredentialName(name string) bool {
	for _, candidate := range CredentialNames {
		if candidate == name {
			return true
		}
	}
	return false
}

func IsKnownGitRepositoryRole(role string) bool {
	for _, candidate := range GitRepositoryRoles {
		if candidate == role {
			return true
		}
	}
	return false
}

type ProvisioningCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	LastTransitionTime string `json:"lastTransitionTime"`
	ObservedGeneration int    `json:"observedGeneration"`
}

type DisplayName struct {
	First string `json:"first"`
	Last  string `json:"last"`
}

type DefaultAgentSpec struct {
	Enabled           bool    `json:"enabled"`
	ExistingBotUserID *string `json:"existingBotUserId,omitempty"`
}

type ChatSpec struct {
	TeamDisplayName string           `json:"teamDisplayName"`
	DefaultAgent    DefaultAgentSpec `json:"defaultAgent"`
}

type GitSpec struct {
	Repositories           []string `json:"repositories"`
	SystemConfigRepository bool     `json:"systemConfigRepository"`
}

type UserProvisioningSpec struct {
	Slug        string      `json:"slug"`
	DisplayName DisplayName `json:"displayName"`
	Email       string      `json:"email"`
	AvatarURL   *string     `json:"avatarUrl"`
	Chat        ChatSpec    `json:"chat"`
	Git         GitSpec     `json:"git"`
	AgentIDs    []string    `json:"agentIds"`
}

type ChatChannelsOutput struct {
	General string `json:"general"`
	Agent   string `json:"agent,omitempty"`
}

type ChatOutputs struct {
	UserID         string             `json:"userId"`
	TeamID         string             `json:"teamId"`
	Channels       ChatChannelsOutput `json:"channels"`
	AgentBotUserID string             `json:"agentBotUserId,omitempty"`
}

type GitRepositoryOutput struct {
	CloneURL string `json:"cloneUrl"`
	SSHURL   string `json:"sshUrl"`
}

type GitOutputs struct {
	Owner        string                         `json:"owner"`
	Repositories map[string]GitRepositoryOutput `json:"repositories"`
}

type StoredOutputs struct {
	Chat *ChatOutputs `json:"chat,omitempty"`
	Git  *GitOutputs  `json:"git,omitempty"`
}

type UserProvisioningOutputs struct {
	Chat        *ChatOutputs `json:"chat,omitempty"`
	Git         *GitOutputs  `json:"git,omitempty"`
	Credentials []string     `json:"credentials"`
}

type ProvisioningWorkStatus struct {
	State         string  `json:"state"`
	Attempts      int     `json:"attempts"`
	NextAttemptAt *string `json:"nextAttemptAt"`
	LastAttemptAt *string `json:"lastAttemptAt"`
}

type UserProvisioningStatus struct {
	ObservedGeneration int                     `json:"observedGeneration"`
	Conditions         []ProvisioningCondition `json:"conditions"`
	Outputs            UserProvisioningOutputs `json:"outputs"`
	Work               ProvisioningWorkStatus  `json:"work"`
}

type UserProvisioning struct {
	UID             string                 `json:"uid"`
	Generation      int                    `json:"generation"`
	ResourceVersion string                 `json:"resourceVersion"`
	SourceRevision  string                 `json:"sourceRevision"`
	Spec            UserProvisioningSpec   `json:"spec"`
	Status          UserProvisioningStatus `json:"status"`
}

type GitKeySpec struct {
	PublicKey string `json:"publicKey"`
}

type GitKeyStatus struct {
	ObservedGeneration  int                     `json:"observedGeneration"`
	Conditions          []ProvisioningCondition `json:"conditions"`
	NextAttemptAt       *string                 `json:"nextAttemptAt"`
	ObservedPutSequence int                     `json:"observedPutSequence"`
}

type GitKey struct {
	UID                 string       `json:"uid"`
	GatewayID           string       `json:"gatewayId"`
	Holder              string       `json:"holder"`
	Generation          int          `json:"generation"`
	PutSequence         int          `json:"putSequence"`
	ResourceVersion     string       `json:"resourceVersion"`
	DeletionRequestedAt *string      `json:"deletionRequestedAt"`
	Spec                GitKeySpec   `json:"spec"`
	Status              GitKeyStatus `json:"status"`
}

type GitKeyHolderSummary struct {
	Holder    string `json:"holder"`
	GatewayID string `json:"gatewayId"`
}

type GitKeyHoldersResponse struct {
	Holders []GitKeyHolderSummary `json:"holders"`
	AsOf    string                `json:"asOf"`
}

type GitKeyRelease struct {
	Remaining int `json:"remaining"`
}

type ProvisioningCredential struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Version int    `json:"version"`
}

type UserProvisioningList struct {
	Items           []UserProvisioning `json:"items"`
	ResourceVersion string             `json:"resourceVersion"`
	NextPageToken   string             `json:"nextPageToken,omitempty"`
}

type UserProvisioningDeletion struct {
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

type UserProvisioningWatchResponse struct {
	Items           []UserProvisioning         `json:"items"`
	Deleted         []UserProvisioningDeletion `json:"deleted,omitempty"`
	ResourceVersion string                     `json:"resourceVersion"`
}

type UserProvisioningListQuery struct {
	Ready     *bool
	Reason    *string
	WorkState *string
	Limit     int
	PageToken *string
}

type ProvisioningStepRecord struct {
	Step       string `json:"step"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason,omitempty"`
	Message    string `json:"message,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

type ProvisioningAttempt struct {
	Generation int                      `json:"generation"`
	StartedAt  string                   `json:"startedAt"`
	FinishedAt string                   `json:"finishedAt"`
	DurationMs int64                    `json:"durationMs"`
	Result     string                   `json:"result"`
	Reason     string                   `json:"reason,omitempty"`
	Steps      []ProvisioningStepRecord `json:"steps"`
}

type ProvisioningEventsResponse struct {
	Items []ProvisioningAttempt `json:"items"`
}

type ProvisioningErrorBody struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}
