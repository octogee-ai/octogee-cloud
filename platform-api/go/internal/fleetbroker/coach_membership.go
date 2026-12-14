package fleetbroker

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func handleReconcileProjectCoachMembership(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	user, status, code := requireOwnedGatewayUser(r.Context(), deps, b, stringField(body, "uid"))
	if user == nil {
		server.WriteError(w, status, code)
		return
	}
	if str(user.Slug) == "" {
		server.WriteError(w, 404, "not_found")
		return
	}
	pending, err := reconcileProjectMembership(r.Context(), deps, user.UID, *user.Slug)
	if err != nil {
		server.WriteError(w, 502, "mattermost_reconcile_failed")
		return
	}
	server.WriteJSON(w, 200, map[string]any{"pendingProjectAgents": pending})
}

func reconcileProjectMembership(ctx context.Context, deps FleetDeps, uid, slug string) ([]string, error) {
	projects, err := deps.Store.ListWorkspaceProjects(ctx, slug)
	if err != nil {
		return nil, err
	}
	channels, err := deps.Store.SnapshotChannels(ctx, slug)
	if err != nil {
		return nil, err
	}
	coach, err := deps.Store.GetUserSecret(ctx, uid, platformstate.DefaultAgentMattermostSecretID)
	if err != nil {
		return nil, err
	}
	creds, err := deps.Store.ProjectAgents(ctx, uid)
	if err != nil {
		return nil, err
	}
	agents := map[string]string{}
	for _, secret := range creds {
		agents[str(secret.ProjectID)] = str(secret.MattermostUserID)
	}
	bindings := map[string]map[string]bool{}
	configured := map[string]bool{}
	for _, pr := range projects {
		bindings[pr.ProjectSlug] = map[string]bool{}
		configured[pr.ProjectSlug] = pr.Agent != nil
	}
	owners := map[string]string{}
	for _, ch := range channels {
		id, mm := str(ch.Scope.ProjectSlug), str(ch.MattermostChannelID)
		if id == "" || mm == "" || bindings[id] == nil {
			continue
		}
		if other, ok := owners[mm]; ok && other != id {
			return nil, errors.New("channel bound to multiple projects")
		}
		owners[mm] = id
		bindings[id][mm] = true
	}
	ensure := func(channel, user string) error {
		if user == "" {
			return nil
		}
		if deps.ChatHost == nil {
			return errors.New("chat unavailable")
		}
		_, err := deps.ChatHost.EnsureChannelMember(ctx, channel, user)
		return err
	}
	pending := []string{}
	for _, project := range slices.Sorted(maps.Keys(bindings)) {
		if len(bindings[project]) == 0 {
			continue
		}
		if configured[project] && agents[project] == "" {
			pending = append(pending, project)
		}
		for _, channel := range slices.Sorted(maps.Keys(bindings[project])) {
			var err error
			if configured[project] {
				err = ensure(channel, agents[project])
			}
			if coach != nil {
				err = errors.Join(err, ensure(channel, str(coach.MattermostUserID)))
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return pending, nil
}
