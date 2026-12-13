package brokers

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

//go:embed picker_catalog.json
var pickerData []byte

var pickerCatalog []record
var pickerLabels = map[string]string{}
var modelSyntax = regexp.MustCompile("(?i)^[a-z0-9][a-z0-9._:-]*(/[a-z0-9][a-z0-9._:-]*){1,2}$")

func init() {
	if err := json.Unmarshal(pickerData, &pickerCatalog); err != nil {
		panic(err)
	}
	for _, entry := range pickerCatalog {
		pickerLabels[strField(entry, "ref")] = strField(entry, "label")
	}
}

func validModel(model string) bool { return len(model) <= 128 && modelSyntax.MatchString(model) }

func offerings(providers []string) []record {
	var result []record
	for _, provider := range providers {
		add := func(prefix, id, label string) {
			result = append(result, record{"ref": prefix + "/" + id, "id": id, "provider": provider, "label": label, "billing": "subscription"})
		}
		switch provider {
		case "google":
			for _, name := range []string{"4 Hydrogen", "4 Neon", "4 Carbon", "3.5 Flash-Lite", "Flash-Lite Latest"} {
				add("google", "gemini-"+strings.ToLower(strings.ReplaceAll(name, " ", "-")), "Gemini "+name)
			}
		case "anthropic":
			for _, id := range []string{"claude-opus-5", "claude-sonnet-5", "claude-opus-4-8", "claude-opus-4-7", "claude-sonnet-4-6", "claude-opus-4-6"} {
				label := pickerLabels["anthropic/"+id]
				if label == "" {
					label = id
				}
				add("claude-cli", id, label)
			}
		case "openai":
			for _, m := range pickerCatalog {
				if m["provider"] == "openai" {
					add("openai", strField(m, "id"), strField(m, "label"))
				}
			}
		}
	}
	for _, entry := range pickerCatalog {
		if entry["hidden"] != true {
			result = append(result, entry)
		}
	}
	return result
}

type ModelPicker struct {
	Runtime               OpenClawRuntimeDeps
	TriggerCredentialSync func(context.Context, string) error
	VerifyToken           middleware.TokenVerifier
}

func (p ModelPicker) Handler() http.Handler {
	mux := http.NewServeMux()
	read := middleware.NewRateLimiter(120, time.Minute, nil, nil)
	write := middleware.NewRateLimiter(30, time.Minute, nil, nil)
	for _, path := range []string{"/api/agent-models", "/api/agent-models/{$}"} {
		mux.Handle("GET "+path, read.Middleware("user", http.HandlerFunc(p.agent)))
	}
	for _, method := range []string{"PUT", "DELETE"} {
		mux.Handle(method+" /api/agent-models/{agentId}", write.Middleware("user", http.HandlerFunc(p.agent)))
	}
	mux.Handle("GET /api/channel-session-models/{channelId}", read.Middleware("user", http.HandlerFunc(p.channelModel)))
	mux.Handle("POST /api/channel-session-models/{channelId}", write.Middleware("user", http.HandlerFunc(p.channelModel)))
	return middleware.RequireAuthenticatedUser(p.VerifyToken, mux)
}
func (p ModelPicker) policy(ctx context.Context, user *platformstate.PlatformUserRecord) (string, []string, bool, error) {
	access := "catalog"
	var err error
	if p.Runtime.ReadModelAccess != nil {
		access, err = p.Runtime.ReadModelAccess(ctx, user.UID)
		if err != nil {
			return "", nil, false, err
		}
		if access != "catalog" && access != "house_only" {
			return "", nil, false, errMissing
		}
	}
	providers := []string{}
	links, err := p.Runtime.DB.Users.SubscriptionSummaries(ctx, user.UID)
	if err != nil {
		return "", nil, false, err
	}
	for _, link := range links {
		if link["status"] != "connected" {
			continue
		}
		provider := byosubProviders[strField(link, "provider")]
		if provider == "" {
			provider = byosubProviders[strField(link, "modelCredentialProvider")]
		}
		if provider != "" && !slices.Contains(providers, provider) {
			providers = append(providers, provider)
		}
	}
	if len(providers) > 0 && user.Gateway != nil {
		g, err := p.Runtime.Store.GetGatewayRoot(ctx, user.Gateway.GatewayID)
		if err != nil {
			return "", nil, false, err
		}
		if g != nil && g.GatewayClass == "isolated" && val(g.OwnerUID) == user.UID {
			return "catalog", providers, true, nil
		}
	}
	return access, providers, false, nil
}

func (p ModelPicker) agent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	actor, _ := middleware.AuthUserFromContext(ctx)
	user, err := p.Runtime.Store.GetUser(ctx, actor.UID)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if !userAllowsInteractive(user) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	slug := val(user.Slug)
	agent := r.PathValue("agentId")
	if r.Method != "GET" {
		if slug == "" {
			server.WriteError(w, 409, "No workspace slug on account")
			return
		}
		if owner, _, ok := slugFromAgentID(agent); !ok || owner != slug {
			server.WriteError(w, 403, "Agent is not yours")
			return
		}
	}
	access, providers, subscription, err := p.policy(ctx, user)
	if err != nil {
		server.WriteError(w, 503, "Model access is unavailable.")
		return
	}
	if r.Method == "GET" {
		selections, err := p.Runtime.DB.Users.SnapshotAgentModels(ctx, user.UID)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		cfg, _ := p.Runtime.DB.Config.GetPlatformConfig(ctx, "models")
		var values record
		if cfg != nil {
			values = cfg.Value
		}
		ref := func(k, fallback string) string {
			v := strField(values, k)
			if pickerLabels[v] == "" {
				return fallback
			}
			return v
		}
		primary := ref("builderAgentModelRef", "platform-openai/gpt-6.1-terra")
		fallbacks := []string{}
		if v, present := values["builderAgentFallbackModelRef"]; !present || v != nil {
			if f := ref("builderAgentFallbackModelRef", "platform-openrouter/z-ai/glm-5.2"); f != primary {
				fallbacks = append(fallbacks, f)
			}
		}
		out := record{"modelAccess": access, "builderTools": true, "byosub": subscription, "subscriptionProviders": providers, "catalog": offerings(providers), "selections": selections, "platformDefault": record{"primary": primary, "fallbacks": fallbacks}}
		if slug != "" {
			out["coachAgentId"] = "octogee-" + slug + "-coach"
		}
		if access == "house_only" {
			model := ref("freeTierModelRef", "platform-openai/gpt-6-luna")
			out["lockedModel"] = record{"ref": model, "label": pickerLabels[model]}
		}
		server.WriteJSON(w, 200, out)
		return
	}
	if access == "house_only" {
		server.WriteError(w, 402, "Model selection is locked on the Free allowance.")
		return
	}
	db := p.Runtime.DB
	table := pgx.Identifier{db.Schema(), "user_agent_models"}.Sanitize()
	out := record{"ok": true, "agentId": agent}
	if r.Method == "PUT" {
		b, e := server.ReadJSONMap(r)
		primary := strField(b, "primary")
		fb, present := b["fallbacks"]
		items, ok := fb.([]any)
		valid := e == nil && validModel(primary) && (!present || ok) && len(items) <= 3
		fallbacks := []string{}
		for _, item := range items {
			v, _ := item.(string)
			if !validModel(v) {
				valid = false
			}
			fallbacks = append(fallbacks, v)
		}
		if !valid {
			server.WriteError(w, 400, "primary (and optional fallbacks) must be valid model refs")
			return
		}
		if !subscription {
			for _, id := range append([]string{primary}, fallbacks...) {
				if pickerLabels[id] == "" {
					server.WriteError(w, 400, "Not in the platform catalog: "+id)
					return
				}
			}
		}
		_, err = db.Pool().Exec(ctx, `INSERT INTO `+table+`(uid,agent_id,primary_model,fallback_models,updated_at) VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(uid,agent_id) DO UPDATE SET primary_model=EXCLUDED.primary_model,fallback_models=EXCLUDED.fallback_models,updated_at=EXCLUDED.updated_at`, user.UID, agent, primary, fallbacks, time.Now().UnixMilli())
		out["selection"] = record{"primary": primary, "fallbacks": fallbacks}
	} else {
		_, err = db.Pool().Exec(ctx, "DELETE FROM "+table+" WHERE uid=$1 AND agent_id=$2", user.UID, agent)
	}
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if p.TriggerCredentialSync != nil {
		_ = p.TriggerCredentialSync(ctx, user.UID)
	}
	server.WriteJSON(w, 200, out)
}
