package main

import (
	"context"
	"errors"
	"regexp"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

var callbackNamespace = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func convergeControlUICommands(ctx context.Context, namespace string, host *hosts.MattermostChatHost,
	find func(context.Context, string) (*platformstate.WorkspaceRecord, error),
) (servicelogger.Fields, error) {
	// Only the actual pod namespace can select the callback router.
	if !callbackNamespace.MatchString(namespace) {
		return nil, errors.New("invalid K8S_NAMESPACE")
	}
	spec := hosts.ChannelCommandSpec{
		Trigger:                 publicroutes.ControlUICommandTrigger,
		URL:                     "http://mattermost-callback-router." + namespace + ".svc.cluster.local:3001/internal/mattermost/commands/" + publicroutes.ControlUICommandName,
		DisplayName:             "Control UI",
		Description:             "Open the OpenClaw Control UI of your isolated gateway",
		AutocompleteDescription: "Get a one-time link to your OpenClaw Control UI (isolated gateways only)",
	}
	teams, err := host.ListTeamIDs(ctx)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{"created": 0, "updated": 0, "present": 0, "failed": 0, "skipped": 0}
	for _, id := range teams {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		workspace, err := find(ctx, id)
		if err != nil {
			counts["failed"]++
			continue
		}
		if workspace == nil {
			counts["skipped"]++
			continue
		}
		spec.TeamID = id
		result, err := host.EnsureCommand(ctx, spec)
		if err != nil {
			counts["failed"]++
			continue
		}
		counts[result]++
	}
	summary := servicelogger.Fields{}
	for k, n := range counts {
		summary[k] = n
	}
	return summary, ctx.Err()
}
