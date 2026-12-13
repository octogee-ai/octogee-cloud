package configureduserbootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

type Input struct {
	OpenClawDir string
	GatewayID   string
	Slug        string
	DesktopHome string
}

type BrokerAPI interface {
	ConfiguredUserBootstrap(ctx context.Context, slug string) (fleetbroker.ConfiguredUserBootstrap, error)
	UIDForSlug(ctx context.Context, slug string) (string, error)
	ProvisionMattermost(ctx context.Context, uid string) (map[string]any, error)
	SetMattermostFields(ctx context.Context, uid string, mmUpdate map[string]any) error
	EnsureAgentIds(ctx context.Context, uid string, agentIds []string) error
}

type Dependencies struct {
	CreateClient func(gatewayID, revisionID string) BrokerAPI
	WriteSecrets func(ctx context.Context, openclawDir string, change mmsecrets.SecretChange) (bool, error)
	WriteDesk    func(desktopHome string, desk fleetbroker.ConfiguredUserDesk) (bool, error)
	Log          func(message string)
}

func requiredEnv(lookup func(string) string, name string) (string, error) {
	val := strings.TrimSpace(lookup(name))
	if val == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return val, nil
}

func ResolveInput(lookup func(string) string) (Input, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	openclawDir, err := requiredEnv(lookup, "OPENCLAW_DIR")
	if err != nil {
		return Input{}, err
	}
	gatewayID, err := requiredEnv(lookup, "GATEWAY_ID")
	if err != nil {
		return Input{}, err
	}
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil {
		return Input{}, err
	}
	if slug == "" {
		return Input{}, errors.New("a user claim is required for the configured user bootstrap")
	}
	desktopHome := ""
	if lookup("GATEWAY_RUNTIME_KIND") == "cluster" && lookup("GATEWAY_COMPUTER_DESKTOP") == "x11" {
		desktopHome = HobbyDesktopHome
	}
	return Input{
		OpenClawDir: openclawDir,
		GatewayID:   gatewayID,
		Slug:        slug,
		DesktopHome: desktopHome,
	}, nil
}

func matchesProjectCredential(cred fleetbroker.ConfiguredUserProjectCredential, slug string, seen map[string]bool) bool {
	if !identity.IsValidProjectID(cred.ProjectID) {
		return false
	}
	expectedAgentID := identity.AgentIDPrefix + slug + "-" + identity.ProjectDiscriminator + "-" + cred.ProjectID + identity.AgentIDSuffix
	if cred.AgentID != expectedAgentID || cred.AccountID != slug+"-proj-"+cred.ProjectID || cred.Token == "" || seen[cred.ProjectID] {
		return false
	}
	seen[cred.ProjectID] = true
	return true
}

func matchesConfiguredUser(bootstrap fleetbroker.ConfiguredUserBootstrap, slug string) bool {
	if bootstrap.Slug != slug {
		return false
	}
	if bootstrap.AgentID != identity.AgentIDPrefix+slug+identity.AgentIDSuffix ||
		bootstrap.AccountID != slug+"-coach" ||
		bootstrap.CoachToken == "" ||
		bootstrap.ProjectCredentials == nil {
		return false
	}
	seen := map[string]bool{}
	for _, cred := range bootstrap.ProjectCredentials {
		if !matchesProjectCredential(cred, slug, seen) {
			return false
		}
	}
	return true
}

func isBootstrapUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "→ 404") && strings.Contains(msg, `"error":"configured_builder_bootstrap_unavailable"`)
}

func Hydrate(ctx context.Context, input Input, deps Dependencies, revisionID string) error {
	createClient := deps.CreateClient
	if createClient == nil {
		createClient = func(gatewayID, revID string) BrokerAPI {
			return fleetbroker.NewClient(gatewayID, revID, fleetbroker.ClientOptions{})
		}
	}
	writeSecrets := deps.WriteSecrets
	if writeSecrets == nil {
		writeSecrets = mmsecrets.UpdateMattermostAccountSecrets
	}
	writeDesk := deps.WriteDesk
	if writeDesk == nil {
		writeDesk = func(desktopHome string, desk fleetbroker.ConfiguredUserDesk) (bool, error) {
			return WriteDeskIdentity(desktopHome, desk, nil)
		}
	}
	logFn := deps.Log
	if logFn == nil {
		logFn = func(msg string) {
			fmt.Fprintln(os.Stderr, msg)
		}
	}
	client := createClient(input.GatewayID, revisionID)
	bootstrap, err := client.ConfiguredUserBootstrap(ctx, input.Slug)
	if err != nil {
		if !isBootstrapUnavailableError(err) {
			return err
		}
		uid, uErr := client.UIDForSlug(ctx, input.Slug)
		if uErr != nil {
			return uErr
		}
		if uid == "" {
			return fmt.Errorf("configured user %s has no assigned uid", input.Slug)
		}
		mmUpdate, mErr := client.ProvisionMattermost(ctx, uid)
		if mErr != nil {
			return mErr
		}
		if err := client.SetMattermostFields(ctx, uid, mmUpdate); err != nil {
			return err
		}
		if err := client.EnsureAgentIds(ctx, uid, []string{identity.AgentIDPrefix + input.Slug + identity.AgentIDSuffix}); err != nil {
			return err
		}
		bootstrap, err = client.ConfiguredUserBootstrap(ctx, input.Slug)
		if err != nil {
			return err
		}
	}
	if !matchesConfiguredUser(bootstrap, input.Slug) {
		return errors.New("configured user bootstrap identity mismatch")
	}
	var desk *fleetbroker.ConfiguredUserDesk
	if input.DesktopHome != "" {
		parsed, ok := ParseDeskIdentity(bootstrap.Desk)
		if !ok {
			return errors.New("configured user bootstrap carries no valid desk identity")
		}
		desk = &parsed
	}
	set := map[string]string{
		bootstrap.AccountID: bootstrap.CoachToken,
	}
	for _, cred := range bootstrap.ProjectCredentials {
		set[cred.AccountID] = cred.Token
	}
	if _, err := writeSecrets(ctx, input.OpenClawDir, mmsecrets.SecretChange{
		RemovePrefixes: []string{input.Slug + "-proj-"},
		Set:            set,
	}); err != nil {
		return err
	}
	if input.DesktopHome != "" && desk != nil {
		if _, err := writeDesk(input.DesktopHome, *desk); err != nil {
			var malformed *MalformedDeskFileError
			if !errors.As(err, &malformed) {
				return err
			}
			logFn(fmt.Sprintf("[configured-builder-bootstrap] %s; writing a fresh Desk without the stored note", malformed.Error()))
			if _, err := writeDesk(input.DesktopHome, *desk); err != nil {
				return err
			}
		}
	}
	return nil
}

func Run(ctx context.Context, lookup func(string) string, deps Dependencies) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	input, err := ResolveInput(lookup)
	if err != nil {
		return err
	}
	return Hydrate(ctx, input, deps, strings.TrimSpace(lookup("GATEWAY_REVISION_ID")))
}

func RunCommand(args []string) int {
	_ = args
	logger := servicelogger.New("configured-builder-bootstrap")
	if err := Run(context.Background(), os.Getenv, Dependencies{}); err != nil {
		logger.Error(fmt.Sprintf("[configured-builder-bootstrap] Fatal: %v", err))
		return 1
	}
	return 0
}
