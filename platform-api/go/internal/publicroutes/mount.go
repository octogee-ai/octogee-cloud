package publicroutes

import (
	"net/http"
	"strings"
)

type ExtraRouteMount struct {
	Prefix  string
	Handler http.Handler
}

type ClusterMountConfig struct {
	MMRestProxyHandler         http.Handler
	MattermostMintHandler      http.Handler
	MattermostTokenHandler     http.Handler
	StepUpAuthHandler          http.Handler
	OpenClawTicketHandler      http.Handler
	AdminHandler               http.Handler
	UserGatewaysHandler        http.Handler
	FeaturesHandler            http.Handler
	VoiceHandler               http.Handler
	ProjectsHandler            http.Handler
	WorkspaceHandler           http.Handler
	ChatArtifactsPublicHandler http.Handler
	ChatArtifactsWorkerHandler http.Handler
	MattermostCommandsHandler  http.Handler
	ProjectHomeUIHandler       http.Handler
	ProjectHomeEnabled         bool
	ExtraRoutes                []ExtraRouteMount
}

func mountPrefixed(mux *http.ServeMux, prefix string, h http.Handler) {
	if mux == nil || h == nil {
		return
	}
	clean := "/" + strings.Trim(prefix, "/")
	mux.Handle(clean+"/", http.StripPrefix(clean, h))
	mux.HandleFunc(clean, func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		u := *r.URL
		u.Path = "/"
		u.RawPath = "/"
		r2.URL = &u
		h.ServeHTTP(w, r2)
	})
}

func MountClusterRoutes(mux *http.ServeMux, cfg ClusterMountConfig) {
	if mux == nil {
		return
	}
	if cfg.MMRestProxyHandler != nil {
		mux.Handle("/api/v4/", cfg.MMRestProxyHandler)
		mux.Handle("/api/mm/", cfg.MMRestProxyHandler)
	}
	mountPrefixed(mux, "/api/auth/mattermost", cfg.MattermostMintHandler)
	mountPrefixed(mux, "/api/auth/step-up", cfg.StepUpAuthHandler)
	mountPrefixed(mux, "/api/mattermost", cfg.MattermostTokenHandler)
	mountPrefixed(mux, "/api/openclaw", cfg.OpenClawTicketHandler)
	mountPrefixed(mux, "/api/admin", cfg.AdminHandler)
	mountPrefixed(mux, "/api/builder", cfg.UserGatewaysHandler)
	mountPrefixed(mux, "/api/features", cfg.FeaturesHandler)
	mountPrefixed(mux, "/api/voice", cfg.VoiceHandler)
	mountPrefixed(mux, "/api/projects", cfg.ProjectsHandler)
	mountPrefixed(mux, "/api/workspace", cfg.WorkspaceHandler)
	mountPrefixed(mux, "/api/chat/artifacts", cfg.ChatArtifactsPublicHandler)
	mountPrefixed(mux, "/internal/chat-artifacts", cfg.ChatArtifactsWorkerHandler)
	mountPrefixed(mux, "/internal/mattermost/commands", cfg.MattermostCommandsHandler)
	if cfg.ProjectHomeEnabled && cfg.ProjectHomeUIHandler != nil {
		mountPrefixed(mux, "/project-home", cfg.ProjectHomeUIHandler)
	}
	for _, extra := range cfg.ExtraRoutes {
		if extra.Prefix != "" && extra.Handler != nil {
			mountPrefixed(mux, extra.Prefix, extra.Handler)
		}
	}
}
