package internalroutes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type mattermostNamedResource struct {
	name        string
	displayName string
	kind        string
	teamID      string
	purpose     string
}

func registerMattermostEnsure(mux *http.ServeMux, deps PlatformStateAPIDeps) {
	for _, collection := range []string{"teams", "channels"} {
		channel := collection == "channels"
		mux.HandleFunc("POST /mattermost/"+collection+"/ensure", func(w http.ResponseWriter, r *http.Request) {
			if deps.ChatHost == nil {
				server.WriteError(w, http.StatusServiceUnavailable, "mattermost_unavailable")
				return
			}
			body, err := server.ReadJSONMap(r)
			if err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_mattermost_resource")
				return
			}
			resource, ok := namedMattermostResource(body, channel)
			if !ok {
				server.WriteError(w, http.StatusBadRequest, "invalid_mattermost_resource")
				return
			}
			found, err := ensureMattermostResource(r.Context(), deps.ChatHost, resource)
			if err != nil {
				server.WriteError(w, http.StatusBadGateway, "mattermost_failed")
				return
			}
			sendMattermostResource(w, resource, found)
		})
	}
}

func utf16Length(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func namedMattermostResource(body map[string]any, channel bool) (mattermostNamedResource, bool) {
	name, _ := body["name"].(string)
	display, ok := body["displayName"].(string)
	kind, _ := body["type"].(string)
	if !mmChannel.MatchString(name) || !ok || strings.TrimSpace(display) == "" || utf16Length(display) > 64 {
		return mattermostNamedResource{}, false
	}
	resource := mattermostNamedResource{name: name, displayName: strings.TrimSpace(display), kind: kind}
	if !channel {
		return resource, kind == "I" || kind == "O"
	}
	teamID, _ := body["teamId"].(string)
	purpose, ok := body["purpose"].(string)
	if !mmID.MatchString(teamID) || (kind != "O" && kind != "P") || !ok || utf16Length(purpose) > 250 {
		return mattermostNamedResource{}, false
	}
	resource.teamID, resource.purpose = teamID, purpose
	return resource, true
}

func ensureMattermostResource(ctx context.Context, chat *hosts.MattermostChatHost, resource mattermostNamedResource) (map[string]any, error) {
	find := func() (map[string]any, error) {
		if resource.teamID != "" {
			return chat.FindChannelByName(ctx, resource.teamID, resource.name)
		}
		return chat.FindTeamByName(ctx, resource.name)
	}
	existing, err := find()
	if err != nil || existing != nil {
		return existing, err
	}
	var created map[string]any
	if resource.teamID != "" {
		created, err = chat.CreateChannel(ctx, hosts.ChannelSpec{TeamID: resource.teamID, Name: resource.name, DisplayName: resource.displayName, Purpose: resource.purpose, Private: resource.kind == "P"})
	} else {
		created, err = chat.CreateTeam(ctx, hosts.ChannelTeamSpec{Name: resource.name, DisplayName: resource.displayName, InviteOnly: resource.kind == "I"})
	}
	var refused *hosts.ChatHostError
	if !errors.As(err, &refused) || (refused.Status != http.StatusBadRequest && refused.Status != http.StatusConflict) {
		return created, err
	}
	winner, lookupErr := find()
	if lookupErr != nil {
		return nil, lookupErr
	}
	if winner == nil {
		return nil, err
	}
	return winner, nil
}

func sendMattermostResource(w http.ResponseWriter, resource mattermostNamedResource, found map[string]any) {
	id, _ := found["id"].(string)
	name, _ := found["name"].(string)
	teamID, _ := found["team_id"].(string)
	if !mmID.MatchString(id) || name != resource.name || (resource.teamID != "" && teamID != resource.teamID) {
		server.WriteError(w, http.StatusBadGateway, "invalid_mattermost_response")
		return
	}
	kind, _ := found["type"].(string)
	if deleteAt := found["delete_at"]; kind != resource.kind || (deleteAt != nil && deleteAt != float64(0)) {
		server.WriteError(w, http.StatusConflict, "mattermost_resource_conflict")
		return
	}
	server.WriteJSON(w, http.StatusOK, map[string]any{"id": id})
}
