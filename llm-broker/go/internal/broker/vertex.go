package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	VertexEnabledEnv         = "PLATFORM_VERTEX_ENABLED"
	VertexProjectIDEnv       = "PLATFORM_VERTEX_PROJECT_ID"
	VertexLocationEnv        = "PLATFORM_VERTEX_LOCATION"
	VertexModelPricesEnv     = "PLATFORM_VERTEX_MODEL_PRICES"
	VertexUpstreamBaseURLEnv = "VERTEX_UPSTREAM_BASE_URL"
	DefaultVertexLocation    = "global"
	VertexAnthropicVersion   = "vertex-2023-10-16"
)

type VertexModelRates struct {
	InputPerMTok        float64 `json:"inputPerMTok"`
	OutputPerMTok       float64 `json:"outputPerMTok"`
	CacheReadPerMTok    float64 `json:"cacheReadPerMTok"`
	CacheWrite5mPerMTok float64 `json:"cacheWrite5mPerMTok"`
	CacheWrite1hPerMTok float64 `json:"cacheWrite1hPerMTok"`
}

type VertexLongContextRates struct {
	VertexModelRates
	AboveInputTokens float64 `json:"aboveInputTokens"`
}

type VertexModelPrice struct {
	VertexModelRates
	LongContext *VertexLongContextRates `json:"longContext,omitempty"`
}

type VertexModelPriceTable map[string]VertexModelPrice

type VertexProviderConfig struct {
	ProjectID string
	Location  string
	Prices    VertexModelPriceTable
	BaseURL   string
}

type VertexBrokerConfig struct {
	VertexProviderConfig
	AccessToken func(ctx context.Context) (string, error)
}

type VertexUsageCost struct {
	Input        float64
	Output       float64
	CacheRead    float64
	CacheWrite   float64
	Total        float64
	PricingModel string
}

type VertexRequestError struct {
	Message string
}

func (e *VertexRequestError) Error() string {
	return e.Message
}

type VertexUnpricedModelError struct {
	Model string
}

func (e *VertexUnpricedModelError) Error() string {
	return fmt.Sprintf("vertex price table has no price entry for model %s", e.Model)
}

func requireNonNegativeRate(modelName string, m map[string]any, field string) (float64, error) {
	v, ok := m[field]
	if !ok {
		return 0, fmt.Errorf("vertex price entry %s needs a non-negative %s", modelName, field)
	}
	f, isNum := model.AsFiniteFloat64(v)
	if !isNum || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, fmt.Errorf("vertex price entry %s needs a non-negative %s", modelName, field)
	}
	return f, nil
}

func parseVertexRates(modelName string, raw any) (VertexModelRates, map[string]any, error) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return VertexModelRates{}, nil, fmt.Errorf("vertex price entry %s must be an object", modelName)
	}
	inRate, err := requireNonNegativeRate(modelName, m, "inputPerMTok")
	if err != nil {
		return VertexModelRates{}, nil, err
	}
	outRate, err := requireNonNegativeRate(modelName, m, "outputPerMTok")
	if err != nil {
		return VertexModelRates{}, nil, err
	}
	cacheRead, err := requireNonNegativeRate(modelName, m, "cacheReadPerMTok")
	if err != nil {
		return VertexModelRates{}, nil, err
	}
	cacheWrite5m, err := requireNonNegativeRate(modelName, m, "cacheWrite5mPerMTok")
	if err != nil {
		return VertexModelRates{}, nil, err
	}
	cacheWrite1h, err := requireNonNegativeRate(modelName, m, "cacheWrite1hPerMTok")
	if err != nil {
		return VertexModelRates{}, nil, err
	}
	return VertexModelRates{
		InputPerMTok:        inRate,
		OutputPerMTok:       outRate,
		CacheReadPerMTok:    cacheRead,
		CacheWrite5mPerMTok: cacheWrite5m,
		CacheWrite1hPerMTok: cacheWrite1h,
	}, m, nil
}

func ParseVertexModelPrices(raw any) (VertexModelPriceTable, error) {
	table, ok := raw.(map[string]any)
	if !ok || len(table) == 0 {
		return nil, errors.New("vertex price table must list at least one model")
	}
	prices := make(VertexModelPriceTable, len(table))
	for modelName, entryRaw := range table {
		rates, entryMap, err := parseVertexRates(modelName, entryRaw)
		if err != nil {
			return nil, err
		}
		lcRaw, hasLC := entryMap["longContext"]
		if !hasLC || lcRaw == nil {
			prices[modelName] = VertexModelPrice{VertexModelRates: rates}
			continue
		}
		lcRates, lcMap, err := parseVertexRates(modelName+".longContext", lcRaw)
		if err != nil {
			return nil, err
		}
		above, err := requireNonNegativeRate(modelName+".longContext", lcMap, "aboveInputTokens")
		if err != nil {
			return nil, err
		}
		prices[modelName] = VertexModelPrice{
			VertexModelRates: rates,
			LongContext: &VertexLongContextRates{
				VertexModelRates: lcRates,
				AboveInputTokens: above,
			},
		}
	}
	return prices, nil
}

func envBoolEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func VertexProviderConfigFromEnv(getenv func(string) string) (*VertexProviderConfig, error) {
	if !envBoolEnabled(getenv(VertexEnabledEnv)) {
		return nil, nil
	}
	projectID := strings.TrimSpace(getenv(VertexProjectIDEnv))
	if projectID == "" {
		return nil, fmt.Errorf("%s is required when %s is set", VertexProjectIDEnv, VertexEnabledEnv)
	}
	rawPrices := strings.TrimSpace(getenv(VertexModelPricesEnv))
	if rawPrices == "" {
		return nil, fmt.Errorf("%s is required when %s is set", VertexModelPricesEnv, VertexEnabledEnv)
	}
	var parsed any
	if err := json.Unmarshal([]byte(rawPrices), &parsed); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %s", VertexModelPricesEnv, err.Error())
	}
	prices, err := ParseVertexModelPrices(parsed)
	if err != nil {
		return nil, err
	}
	location := strings.TrimSpace(getenv(VertexLocationEnv))
	if location == "" {
		location = DefaultVertexLocation
	}
	baseURL := strings.TrimSpace(getenv(VertexUpstreamBaseURLEnv))
	return &VertexProviderConfig{
		ProjectID: projectID,
		Location:  location,
		Prices:    prices,
		BaseURL:   baseURL,
	}, nil
}

func ResolveVertexModel(modelName string, api string) string {
	entry := ModelCatalogEntryFor("vertex", modelName)
	if entry == nil || entry.UpstreamID == "" {
		return ""
	}
	entryAPI := entry.API
	if entryAPI == "" {
		entryAPI = "anthropic-messages"
	}
	if api != "" && entryAPI != api {
		return ""
	}
	return entry.UpstreamID
}

func vertexBaseURL(cfg VertexProviderConfig) string {
	base := cfg.BaseURL
	if base == "" {
		if cfg.Location == "global" {
			base = "https://aiplatform.googleapis.com"
		} else {
			base = fmt.Sprintf("https://%s-aiplatform.googleapis.com", cfg.Location)
		}
	}
	return strings.TrimRight(base, "/")
}

func VertexUpstreamURL(cfg VertexProviderConfig, modelName string, stream bool) string {
	verb := "rawPredict"
	if stream {
		verb = "streamRawPredict"
	}
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s",
		vertexBaseURL(cfg), cfg.ProjectID, cfg.Location, modelName, verb)
}

func VertexOpenAIUpstreamURL(cfg VertexProviderConfig) string {
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/endpoints/openapi/chat/completions",
		vertexBaseURL(cfg), cfg.ProjectID, cfg.Location)
}

type VertexModelListItem struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int    `json:"created"`
	OwnedBy string `json:"owned_by"`
}

type VertexModelsListResponse struct {
	Object string                `json:"object"`
	Data   []VertexModelListItem `json:"data"`
}

func VertexModelsList(prices VertexModelPriceTable) VertexModelsListResponse {
	items := make([]VertexModelListItem, 0)
	for _, entry := range ModelCatalogForProvider("vertex") {
		if entry.UpstreamID == "" {
			continue
		}
		if _, ok := prices[entry.UpstreamID]; !ok {
			continue
		}
		ownedBy := "anthropic"
		if entry.API == "openai-completions" {
			ownedBy = "google"
		}
		items = append(items, VertexModelListItem{
			ID:      strings.TrimPrefix(entry.ID, "vertex/"),
			Object:  "model",
			Created: 0,
			OwnedBy: ownedBy,
		})
	}
	return VertexModelsListResponse{
		Object: "list",
		Data:   items,
	}
}

type TranslatedVertexRequest struct {
	Model  string
	Stream bool
	Body   []byte
}

func parseVertexRequestObject(body []byte) (map[string]any, string, error) {
	if len(body) == 0 {
		return nil, "", &VertexRequestError{Message: "vertex request body must be JSON"}
	}
	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, "", &VertexRequestError{Message: "vertex request body must be JSON"}
	}
	record, ok := parsed.(map[string]any)
	if !ok || record == nil {
		return nil, "", &VertexRequestError{Message: "vertex request body must be a JSON object"}
	}
	reqModel, _ := record["model"].(string)
	if reqModel == "" {
		return nil, "", &VertexRequestError{Message: "vertex request needs a model"}
	}
	return record, reqModel, nil
}

func TranslateVertexMessagesRequest(body []byte, betaHeader string) (TranslatedVertexRequest, error) {
	record, requestedModel, err := parseVertexRequestObject(body)
	if err != nil {
		return TranslatedVertexRequest{}, err
	}
	modelID := ResolveVertexModel(requestedModel, "anthropic-messages")
	if modelID == "" {
		return TranslatedVertexRequest{}, &VertexRequestError{Message: fmt.Sprintf("vertex does not serve model %s", requestedModel)}
	}
	out := make(map[string]any, len(record)+2)
	for k, v := range record {
		if k == "model" {
			continue
		}
		out[k] = v
	}
	out["anthropic_version"] = VertexAnthropicVersion
	if betaHeader != "" {
		var betas []string
		for _, part := range strings.Split(betaHeader, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" {
				betas = append(betas, trimmed)
			}
		}
		if len(betas) > 0 {
			out["anthropic_beta"] = betas
		}
	}
	stream, _ := record["stream"].(bool)
	encoded, err := json.Marshal(out)
	if err != nil {
		return TranslatedVertexRequest{}, err
	}
	return TranslatedVertexRequest{
		Model:  modelID,
		Stream: stream,
		Body:   encoded,
	}, nil
}

func TranslateVertexChatCompletionsRequest(body []byte) (TranslatedVertexRequest, error) {
	record, requestedModel, err := parseVertexRequestObject(body)
	if err != nil {
		return TranslatedVertexRequest{}, err
	}
	modelID := ResolveVertexModel(requestedModel, "openai-completions")
	if modelID == "" {
		return TranslatedVertexRequest{}, &VertexRequestError{Message: fmt.Sprintf("vertex does not serve model %s", requestedModel)}
	}
	out := make(map[string]any, len(record)+2)
	for k, v := range record {
		out[k] = v
	}
	out["model"] = modelID
	stream, _ := record["stream"].(bool)
	if stream {
		streamOpts := make(map[string]any)
		if existing, ok := record["stream_options"].(map[string]any); ok {
			for k, v := range existing {
				streamOpts[k] = v
			}
		}
		streamOpts["include_usage"] = true
		out["stream_options"] = streamOpts
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return TranslatedVertexRequest{}, err
	}
	return TranslatedVertexRequest{
		Model:  modelID,
		Stream: stream,
		Body:   encoded,
	}, nil
}

func ComputeVertexCost(prices VertexModelPriceTable, modelName string, usage model.AnthropicTokenUsage, ttl model.AnthropicCacheWriteTTL) (VertexUsageCost, error) {
	entry, ok := prices[modelName]
	if !ok {
		return VertexUsageCost{}, fmt.Errorf("vertex price table has no price entry for model %s", modelName)
	}
	inputTokens := usage.InputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	rates := entry.VertexModelRates
	if entry.LongContext != nil && inputTokens > entry.LongContext.AboveInputTokens {
		rates = entry.LongContext.VertexModelRates
	}
	input := tokensUSD(usage.InputTokens, rates.InputPerMTok)
	output := tokensUSD(usage.OutputTokens, rates.OutputPerMTok)
	cacheRead := tokensUSD(usage.CacheReadInputTokens, rates.CacheReadPerMTok)
	writeRate := rates.CacheWrite5mPerMTok
	if ttl == model.CacheWrite1h {
		writeRate = rates.CacheWrite1hPerMTok
	}
	cacheWrite := tokensUSD(usage.CacheCreationInputTokens, writeRate)
	return VertexUsageCost{
		Input:        input,
		Output:       output,
		CacheRead:    cacheRead,
		CacheWrite:   cacheWrite,
		Total:        input + output + cacheRead + cacheWrite,
		PricingModel: "vertex:" + modelName,
	}, nil
}

func CreateVertexAccessTokenResolver(httpClient *http.Client, getenv func(string) string) func(ctx context.Context) (string, error) {
	ts := pgstore.NewGCPTokenSource(httpClient, getenv)
	return func(ctx context.Context) (string, error) {
		tok, err := ts.Token(ctx)
		if err != nil {
			return "", err
		}
		if tok == "" {
			return "", errors.New("vertex access token resolution returned no token")
		}
		return tok, nil
	}
}
