package resources

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/apierr"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const (
	maxText         = 256
	maxPublicKeyLen = 16384
	invalidCode     = "invalid-request"
)

var (
	identifierRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	slugRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	emailRe      = regexp.MustCompile(`^([^\s@]+@[^\s@]+)?$`)
	publicKeyRe  = regexp.MustCompile(`^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp256|ecdsa-sha2-nistp384|ecdsa-sha2-nistp521) [A-Za-z0-9+/=]+( [^\r\n]*)?$`)
	podNameRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	sourceRevRe  = regexp.MustCompile(`^\d{1,19}$`)
)

func invalid(message string) error {
	return apierr.New(400, invalidCode, message)
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func asObject(value any, path string) (map[string]any, error) {
	m, ok := value.(map[string]any)
	if !ok || m == nil {
		return nil, invalid(fmt.Sprintf("%s must be an object", path))
	}
	return m, nil
}

func asText(value any, path string, pattern *regexp.Regexp, allowEmpty bool) (string, error) {
	s, ok := value.(string)
	if !ok || utf16Len(s) > maxText {
		return "", invalid(fmt.Sprintf("%s must be a string of at most %d characters", path, maxText))
	}
	if !allowEmpty && len(s) == 0 {
		return "", invalid(fmt.Sprintf("%s must not be empty", path))
	}
	if pattern != nil && !pattern.MatchString(s) {
		return "", invalid(fmt.Sprintf("%s is not in the expected form", path))
	}
	return s, nil
}

func asBool(value any, path string) (bool, error) {
	b, ok := value.(bool)
	if !ok {
		return false, invalid(fmt.Sprintf("%s must be a boolean", path))
	}
	return b, nil
}

func ValidIdentifier(value, name string) (string, error) {
	if !identifierRe.MatchString(value) {
		return "", invalid(fmt.Sprintf("%s is not a valid identifier", name))
	}
	return value, nil
}

type GitKeyHolder struct {
	Holder    string
	GatewayID string
}

func ParseGitKeyHolder(value string) (GitKeyHolder, error) {
	sep := strings.IndexByte(value, '/')
	if sep < 0 {
		return GitKeyHolder{}, invalid("holder must be a gateway id and a pod name joined by /")
	}
	gatewayID, err := ValidIdentifier(value[:sep], "holder gateway id")
	if err != nil {
		return GitKeyHolder{}, err
	}
	podName := value[sep+1:]
	if !podNameRe.MatchString(podName) {
		return GitKeyHolder{}, invalid("holder pod name is not a valid pod name")
	}
	return GitKeyHolder{Holder: value, GatewayID: gatewayID}, nil
}

func ParseUserProvisioningSpec(value any) (types.UserProvisioningSpec, error) {
	spec, err := asObject(value, "spec")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	displayNameObj, err := asObject(spec["displayName"], "spec.displayName")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	chatObj, err := asObject(spec["chat"], "spec.chat")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	defaultAgentObj, err := asObject(chatObj["defaultAgent"], "spec.chat.defaultAgent")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	gitObj, err := asObject(spec["git"], "spec.git")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}

	rawRepos, ok := gitObj["repositories"].([]any)
	if !ok || rawRepos == nil {
		return types.UserProvisioningSpec{}, invalid("spec.git.repositories must be an array")
	}
	repos := make([]string, 0, len(rawRepos))
	seenRepos := make(map[string]struct{}, len(rawRepos))
	for i, rawRole := range rawRepos {
		role, ok := rawRole.(string)
		if !ok || !types.IsKnownGitRepositoryRole(role) {
			return types.UserProvisioningSpec{}, invalid(fmt.Sprintf("spec.git.repositories[%d] is not a known role", i))
		}
		if _, dup := seenRepos[role]; dup {
			return types.UserProvisioningSpec{}, invalid("spec.git.repositories must not repeat a role")
		}
		seenRepos[role] = struct{}{}
		repos = append(repos, role)
	}

	rawAgentIDs, ok := spec["agentIds"].([]any)
	if !ok || rawAgentIDs == nil {
		return types.UserProvisioningSpec{}, invalid("spec.agentIds must be an array")
	}
	agentIDs := make([]string, 0, len(rawAgentIDs))
	for i, rawAgentID := range rawAgentIDs {
		id, err := asText(rawAgentID, fmt.Sprintf("spec.agentIds[%d]", i), identifierRe, false)
		if err != nil {
			return types.UserProvisioningSpec{}, err
		}
		agentIDs = append(agentIDs, id)
	}

	var avatarURL *string
	if rawAvatar, exists := spec["avatarUrl"]; exists && rawAvatar != nil {
		u, err := asText(rawAvatar, "spec.avatarUrl", nil, false)
		if err != nil {
			return types.UserProvisioningSpec{}, err
		}
		if !strings.HasPrefix(u, "https://") {
			return types.UserProvisioningSpec{}, invalid("spec.avatarUrl must be an https URL or null")
		}
		avatarURL = &u
	}

	slug, err := asText(spec["slug"], "spec.slug", slugRe, false)
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	first, err := asText(displayNameObj["first"], "spec.displayName.first", nil, true)
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	last, err := asText(displayNameObj["last"], "spec.displayName.last", nil, true)
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	email, err := asText(spec["email"], "spec.email", emailRe, true)
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	teamDisplayName, err := asText(chatObj["teamDisplayName"], "spec.chat.teamDisplayName", nil, false)
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	enabled, err := asBool(defaultAgentObj["enabled"], "spec.chat.defaultAgent.enabled")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}
	var existingBotUserID *string
	if rawBotID, exists := defaultAgentObj["existingBotUserId"]; exists {
		botID, err := asText(rawBotID, "spec.chat.defaultAgent.existingBotUserId", identifierRe, false)
		if err != nil {
			return types.UserProvisioningSpec{}, err
		}
		existingBotUserID = &botID
	}
	sysCfg, err := asBool(gitObj["systemConfigRepository"], "spec.git.systemConfigRepository")
	if err != nil {
		return types.UserProvisioningSpec{}, err
	}

	return types.UserProvisioningSpec{
		Slug:        slug,
		DisplayName: types.DisplayName{First: first, Last: last},
		Email:       email,
		AvatarURL:   avatarURL,
		Chat: types.ChatSpec{
			TeamDisplayName: teamDisplayName,
			DefaultAgent: types.DefaultAgentSpec{
				Enabled:           enabled,
				ExistingBotUserID: existingBotUserID,
			},
		},
		Git: types.GitSpec{
			Repositories:           repos,
			SystemConfigRepository: sysCfg,
		},
		AgentIDs: agentIDs,
	}, nil
}

func ParseGitKeySpec(value any) (types.GitKeySpec, error) {
	spec, err := asObject(value, "spec")
	if err != nil {
		return types.GitKeySpec{}, err
	}
	pub, ok := spec["publicKey"].(string)
	if !ok || utf16Len(pub) > maxPublicKeyLen || !publicKeyRe.MatchString(strings.TrimSpace(pub)) {
		return types.GitKeySpec{}, invalid("spec.publicKey must be one OpenSSH public key line")
	}
	return types.GitKeySpec{PublicKey: strings.TrimSpace(pub)}, nil
}

func ParseGitKeyRelease(value any) (*string, error) {
	if value == nil {
		return nil, nil
	}
	body, err := asObject(value, "body")
	if err != nil {
		return nil, err
	}
	raw, exists := body["expectedPublicKey"]
	if !exists {
		return nil, nil
	}
	pub, ok := raw.(string)
	if !ok || utf16Len(pub) > maxPublicKeyLen || !publicKeyRe.MatchString(strings.TrimSpace(pub)) {
		return nil, invalid("expectedPublicKey must be one OpenSSH public key line")
	}
	trimmed := strings.TrimSpace(pub)
	return &trimmed, nil
}

func ParseSourceRevision(value any) (int64, error) {
	s, ok := value.(string)
	if !ok || !sourceRevRe.MatchString(s) {
		return 0, invalid("sourceRevision must be a decimal string between 0 and 2^63 - 1")
	}
	parsed, err := strconv.ParseUint(s, 10, 64)
	if err != nil || parsed > math.MaxInt64 {
		return 0, invalid("sourceRevision must be a decimal string between 0 and 2^63 - 1")
	}
	return int64(parsed), nil
}

func ParseGitKeyHolderRelease(value any) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	body, err := asObject(value, "body")
	if err != nil {
		return nil, err
	}
	raw, exists := body["putBefore"]
	if !exists {
		return nil, nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil, invalid("putBefore must be an ISO 8601 timestamp")
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, invalid("putBefore must be an ISO 8601 timestamp")
	}
	utc := parsed.UTC()
	return &utc, nil
}

func SameSpec(left, right types.UserProvisioningSpec) bool {
	if left.Git.Repositories == nil {
		left.Git.Repositories = []string{}
	}
	if right.Git.Repositories == nil {
		right.Git.Repositories = []string{}
	}
	if left.AgentIDs == nil {
		left.AgentIDs = []string{}
	}
	if right.AgentIDs == nil {
		right.AgentIDs = []string{}
	}
	return reflect.DeepEqual(left, right)
}

func CanonicalJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}
