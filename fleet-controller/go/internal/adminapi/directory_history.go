package adminapi

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// Only project aggregate quantities, never the provider or request metadata
// stored alongside broker usage events.
func directoryHistory(ctx context.Context, db *platformstate.Store, uid string, now int64) ([]map[string]any, map[string]any, error) {
	table := pgx.Identifier{db.Schema(), "model_broker_usage_events"}.Sanitize()
	rows, err := db.Pool().Query(ctx, `SELECT day,model,sum(tokens)::bigint,sum(cost),count(*),max(created_at)
 FROM (SELECT CASE WHEN created_at >= $2 THEN to_char(to_timestamp(created_at/1000.0) AT TIME ZONE 'UTC','YYYY-MM-DD') END AS day,
   regexp_replace(coalesce(event->>'model',''),'-[0-9]{8}$','') AS model,created_at,
   coalesce((event->>'totalTokens')::bigint,0) AS tokens,coalesce((event->>'costUsd')::double precision,0) AS cost
   FROM `+table+` WHERE owner_key=$1) e
 GROUP BY GROUPING SETS ((day),(model)) ORDER BY day DESC NULLS LAST`, uid, now-(30*24*time.Hour).Milliseconds())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	logs := []map[string]any{}
	models := map[string]any{}
	for rows.Next() {
		var date, model *string
		var cost float64
		var tokens, calls, last int64
		if err := rows.Scan(&date, &model, &tokens, &cost, &calls, &last); err != nil {
			return nil, nil, err
		}
		if date != nil {
			logs = append(logs, map[string]any{"date": *date, "tokensUsed": tokens, "brokerTokens": tokens, "interactions": calls, "costUsd": cost})
		} else if model != nil && *model != "" {
			models[*model] = map[string]any{"tokens": tokens, "costUsd": cost, "lastUsedAt": directoryTime(last)}
		}
	}
	return logs, models, rows.Err()
}

// Match shared/types/account-lifecycle.ts. Archived records can predate the
// current schema, so no free-form string is copied to the directory.
var anonymousModels = map[string][]string{
	"anthropic":  {"fable", "mythos", "opus-latest", "opus-legacy", "sonnet", "haiku-4.5", "haiku-3.5", "unknown-fable-fallback"},
	"openrouter": {"openrouter:z-ai/glm-5.2", "openrouter:deepseek/deepseek-v4-pro", "openrouter:openai/gpt-5.6-luna", "openrouter:unknown-fallback"},
	"openai":     {"openai:gpt-6-luna", "openai:gpt-6.1-terra", "openai:gpt-6.1-sol", "openai:gpt-5.4-mini", "openai:unknown-fallback"},
	"brave":      {"brave/web-search", "brave/unknown"},
	"tavily":     {"tavily/search-basic", "tavily/search-advanced", "tavily/extract-basic", "tavily/extract-advanced", "tavily/unknown"},
	"unknown":    {"unknown"},
}
var archiveMonthPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}$`)

func archiveMonth(v any) any {
	if s := asString(v); archiveMonthPattern.MatchString(s) {
		return s
	}
	return nil
}

type archiveTotals struct {
	CostUSD      float64 `json:"costUsd"`
	TotalTokens  int64   `json:"totalTokens"`
	RequestCount int64   `json:"requestCount"`
}

func anonymousTotals(data map[string]any) archiveTotals {
	cost, _ := parseJSONNumberFloat64(data["costUsd"])
	tokens, _ := parseJSONNumberInt64(data["totalTokens"])
	calls, _ := parseJSONNumberInt64(data["requestCount"])
	return archiveTotals{max(0, cost), max(0, tokens), max(0, calls)}
}

func anonymousDirectoryArchive(id string, at int64, raw map[string]any) (map[string]any, archiveTotals) {
	type obj = map[string]any
	env := asString(raw["environment"])
	if env != "test" && env != "prod" {
		env = "unknown"
	}
	gateway := asString(raw["gatewayClass"])
	if gateway == "builder" {
		gateway = "isolated"
	}
	if gateway != "isolated" && gateway != "shared" {
		gateway = ""
	}
	v, _ := parseJSONNumberInt64(raw["schemaVersion"])
	if v != 1 {
		v = 0
	}
	models := []obj{}
	list, _ := raw["models"].([]any)
	for _, entry := range list {
		m, _ := entry.(obj)
		provider, model := asString(m["provider"]), asString(m["model"])
		if !slices.Contains(anonymousModels[provider], model) {
			continue
		}
		t := anonymousTotals(m)
		models = append(models, obj{"provider": provider, "model": model, "costUsd": t.CostUSD, "totalTokens": t.TotalTokens, "requestCount": t.RequestCount})
	}
	codes := []string{}
	cleanup, _ := raw["cleanupOutcomeCodes"].([]any)
	for _, code := range cleanup {
		if code == "verified_erasure" {
			codes = append(codes, "verified_erasure")
		}
	}
	totals, _ := raw["totals"].(obj)
	t := anonymousTotals(totals)
	return obj{"id": id, "archivedAt": at, "schemaVersion": v, "accountCreatedMonth": archiveMonth(raw["accountCreatedMonth"]),
		"deletionRequestedMonth": archiveMonth(raw["deletionRequestedMonth"]), "environment": env, "gatewayClass": directoryString(gateway),
		"planTier": nil, "totals": t, "models": models, "cleanupOutcomeCodes": codes}, t
}

func handleListUserArchives(d *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		table := pgx.Identifier{d.Store.Schema(), "anonymous_operational_archives"}.Sanitize()
		rows, err := d.Store.Pool().Query(r.Context(), "SELECT id,archived_at,record FROM "+table+" ORDER BY archived_at DESC,id DESC")
		if err != nil {
			directoryFailure(w, err)
			return
		}
		defer rows.Close()
		archives := []map[string]any{}
		var sum archiveTotals
		for rows.Next() {
			var id string
			var at int64
			var raw map[string]any
			if err = rows.Scan(&id, &at, &raw); err != nil {
				directoryFailure(w, err)
				return
			}
			item, totals := anonymousDirectoryArchive(id, at, raw)
			archives = append(archives, item)
			sum.CostUSD += totals.CostUSD
			sum.TotalTokens += totals.TotalTokens
			sum.RequestCount += totals.RequestCount
		}
		if err = rows.Err(); err != nil {
			directoryFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"archives": archives, "generatedAt": directoryTime(d.Now().UnixMilli()),
			"summary": map[string]any{"archiveCount": len(archives), "totalCostUsd": sum.CostUSD, "totalTokens": sum.TotalTokens, "requestCount": sum.RequestCount}})
	}
}
