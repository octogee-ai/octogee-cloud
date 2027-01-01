package control

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/broker"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

const (
	defaultFundedBudgetRetentionMs = int64(180) * 24 * 60 * 60 * 1000
	maxControlBodyBytes            = 1 << 20
)

type BadRequestError struct {
	Message string
}

func (e *BadRequestError) Error() string {
	return e.Message
}

type RouterDeps struct {
	Ledger           pgstore.UsageLedger
	Rails            broker.ModelBrokerRailRegistry
	Getenv           func(string) string
	Now              func() int64
	OnGrantChanged   func(ownerUID string)
	Logger           model.Logger
	Reviewer         ServiceAccountTokenReviewer
	OperatorIdentity OperatorIdentityVerifier
}

type controlAuthConfig struct {
	audience          string
	expectedNamespace string
	allowedSAs        map[string]struct{}
	reviewer          ServiceAccountTokenReviewer
	operatorIdentity  OperatorIdentityVerifier
	staticBearer      string
	logger            model.Logger
	now               func() int64
}

func allowedServiceAccountsFromEnv(getenv func(string) string) map[string]struct{} {
	raw := getenv("LLM_BROKER_CONTROL_ALLOWED_SAS")
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out[trimmed] = struct{}{}
		}
	}
	if len(out) == 0 {
		for _, def := range defaultAllowedServiceAccounts {
			out[def] = struct{}{}
		}
	}
	return out
}

func bearerTokenFromRequest(r *http.Request) (string, bool) {
	auth := r.Header.Get("authorization")
	if auth == "" {
		return "", false
	}
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func newControlAuthConfig(deps RouterDeps) controlAuthConfig {
	audience := strings.TrimSpace(deps.Getenv("LLM_BROKER_CONTROL_TOKEN_AUDIENCE"))
	if audience == "" {
		audience = strings.TrimSpace(deps.Getenv("TENANT_BINDING_AUDIENCE"))
	}
	if audience == "" {
		audience = defaultControlAudience
	}
	ns := strings.TrimSpace(deps.Getenv("K8S_NAMESPACE"))
	if ns == "" {
		ns = defaultControlNamespace
	}
	reviewer := deps.Reviewer
	if reviewer == nil {
		reviewer = NewInClusterServiceAccountReviewer(deps.Getenv, audience, deps.Now, nil)
	}
	opID := deps.OperatorIdentity
	if opID == nil {
		pubKey := strings.TrimSpace(deps.Getenv("LLM_BROKER_OPERATOR_PUBLIC_KEY"))
		if pubKey == "" {
			pubKey = strings.TrimSpace(deps.Getenv("FLEET_OPERATOR_PUBLIC_KEY"))
		}
		if pubKey != "" {
			aud := strings.TrimSpace(deps.Getenv("FLEET_OPERATOR_TOKEN_AUDIENCE"))
			v, err := NewEd25519OperatorVerifier(pubKey, aud)
			if err == nil {
				opID = v
			} else if deps.Logger != nil {
				deps.Logger.Error("invalid operator public key", map[string]any{"err": err.Error()})
			}
		}
	}
	return controlAuthConfig{
		audience:          audience,
		expectedNamespace: ns,
		allowedSAs:        allowedServiceAccountsFromEnv(deps.Getenv),
		reviewer:          reviewer,
		operatorIdentity:  opID,
		staticBearer:      strings.TrimSpace(deps.Getenv("LLM_BROKER_CONTROL_BEARER_TOKEN")),
		logger:            deps.Logger,
		now:               deps.Now,
	}
}

type controlPrincipal struct {
	actor              string
	canMutateFinancial bool
}

func (c controlAuthConfig) authenticate(r *http.Request) (principal controlPrincipal, status int, errMsg string, ok bool) {
	if saToken := strings.TrimSpace(r.Header.Get(K8sSATokenHeader)); saToken != "" {
		if !IsWellFormedServiceAccountJWT(saToken) {
			return controlPrincipal{}, http.StatusUnauthorized, "malformed service account token", false
		}
		review, err := c.reviewer(r.Context(), saToken)
		if err != nil {
			if c.logger != nil {
				c.logger.Error("llm-broker control TokenReview failed", map[string]any{"err": err.Error()})
			}
			return controlPrincipal{}, http.StatusServiceUnavailable, "control authentication unavailable", false
		}
		if !review.Authenticated || !containsString(review.Audiences, c.audience) {
			return controlPrincipal{}, http.StatusUnauthorized, "invalid service account token", false
		}
		if _, allowed := c.allowedSAs[review.SAName]; review.Namespace != c.expectedNamespace || !allowed {
			return controlPrincipal{}, http.StatusForbidden, "service account is not authorized for control API", false
		}
		_, canMutate := financialMutationServiceAccounts[review.SAName]
		actor := fmt.Sprintf("system:serviceaccount:%s:%s", review.Namespace, review.SAName)
		return controlPrincipal{actor: actor, canMutateFinancial: canMutate}, http.StatusOK, "", true
	}

	if bearer, hasBearer := bearerTokenFromRequest(r); hasBearer {
		if c.staticBearer != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(c.staticBearer)) == 1 {
			return controlPrincipal{actor: "static-bearer", canMutateFinancial: true}, http.StatusOK, "", true
		}
		if c.operatorIdentity == nil {
			return controlPrincipal{}, http.StatusUnauthorized, "invalid control bearer token", false
		}
		actor, isOp, err := c.operatorIdentity.VerifyBearer(bearer, c.now())
		if err != nil {
			return controlPrincipal{}, http.StatusUnauthorized, "invalid operator bearer token", false
		}
		if isOp {
			actor = strings.TrimSpace(actor)
			if actor == "" {
				actor = "operator"
			}
			return controlPrincipal{actor: actor, canMutateFinancial: true}, http.StatusOK, "", true
		}
		return controlPrincipal{}, http.StatusForbidden, "operator identity required", false
	}

	return controlPrincipal{}, http.StatusUnauthorized, "control authentication required", false
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

type Handler struct {
	deps      RouterDeps
	auth      controlAuthConfig
	rateLimit *broker.FixedWindowRateLimiter
}

func NewHandler(deps RouterDeps) *Handler {
	return &Handler{
		deps:      deps,
		auth:      newControlAuthConfig(deps),
		rateLimit: broker.NewFixedWindowRateLimiter(60_000, 2400, deps.Now),
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func (h *Handler) handleError(w http.ResponseWriter, err error) {
	var badReq *BadRequestError
	if errors.As(err, &badReq) {
		writeJSONError(w, http.StatusBadRequest, badReq.Message)
		return
	}
	var conflict *model.FundedBudgetConflictError
	if errors.As(err, &conflict) {
		writeJSONError(w, http.StatusConflict, conflict.Error())
		return
	}
	if h.deps.Logger != nil {
		h.deps.Logger.Error("llm-broker control route error", map[string]any{"err": err.Error()})
	}
	writeJSONError(w, http.StatusServiceUnavailable, "control plane storage unavailable")
}

func readJSONBodyObject(r *http.Request) (map[string]any, error) {
	limited := io.LimitReader(r.Body, maxControlBodyBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, &BadRequestError{Message: "invalid JSON body"}
	}
	if len(raw) > maxControlBodyBytes {
		return nil, &BadRequestError{Message: "request body too large"}
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &BadRequestError{Message: "invalid JSON body"}
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, &BadRequestError{Message: "body must be an object"}
	}
	return obj, nil
}

func asPlainObject(v any, field string) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, &BadRequestError{Message: field + " must be an object"}
	}
	return m, nil
}

func requireNonEmptyStr(v any, field string) (string, error) {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", &BadRequestError{Message: field + " must be a non-empty string"}
	}
	return strings.TrimSpace(s), nil
}

func optionalNonNegativeNum(v any, field string) (*float64, error) {
	if v == nil {
		return nil, nil
	}
	f, ok := model.AsFiniteFloat64(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return nil, &BadRequestError{Message: field + " must be null or a finite number >= 0"}
	}
	return &f, nil
}

func requireNonNegativeNum(v any, field string) (float64, error) {
	f, ok := model.AsFiniteFloat64(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, &BadRequestError{Message: field + " must be a finite number >= 0"}
	}
	return f, nil
}

func requireNonNegativeSafeInt(v any, field string) (int64, error) {
	f, ok := model.AsFiniteFloat64(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f || f > 9007199254740991 {
		return 0, &BadRequestError{Message: field + " must be a non-negative integer"}
	}
	return int64(f), nil
}

func parseUnlockSchedule(v any) ([]model.FundedBudgetUnlockStep, bool, error) {
	if v == nil {
		return nil, false, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, false, &BadRequestError{Message: "fundedBudget.unlockSchedule must be an array"}
	}
	steps := make([]model.FundedBudgetUnlockStep, len(arr))
	for i, item := range arr {
		raw, err := asPlainObject(item, fmt.Sprintf("fundedBudget.unlockSchedule[%d]", i))
		if err != nil {
			return nil, false, err
		}
		atMs, err := requireNonNegativeSafeInt(raw["atMs"], fmt.Sprintf("fundedBudget.unlockSchedule[%d].atMs", i))
		if err != nil {
			return nil, false, err
		}
		capUsd, err := requireNonNegativeNum(raw["capUsd"], fmt.Sprintf("fundedBudget.unlockSchedule[%d].capUsd", i))
		if err != nil {
			return nil, false, err
		}
		steps[i] = model.FundedBudgetUnlockStep{AtMs: atMs, CapUsd: capUsd}
	}
	return steps, true, nil
}

func parseFundedBudget(v any, ownerUID string) (*model.FundedBudget, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := asPlainObject(v, "fundedBudget")
	if err != nil {
		return nil, err
	}
	if rawOwner, exists := raw["ownerUid"]; exists && rawOwner != ownerUID {
		return nil, &BadRequestError{Message: "fundedBudget.ownerUid must match the route owner uid"}
	}
	ledgerKey, err := requireNonEmptyStr(raw["ledgerKey"], "fundedBudget.ledgerKey")
	if err != nil {
		return nil, err
	}
	ledgerCollection := model.FundedBudgetCollection
	if lcRaw, exists := raw["ledgerCollection"]; exists {
		ledgerCollection, err = requireNonEmptyStr(lcRaw, "fundedBudget.ledgerCollection")
		if err != nil {
			return nil, err
		}
	}
	rawBindingObj, err := asPlainObject(raw["ledgerBinding"], "fundedBudget.ledgerBinding")
	if err != nil {
		return nil, err
	}
	ledgerBinding, err := model.ValidateBindingRecord(rawBindingObj, "fundedBudget.ledgerBinding")
	if err != nil {
		return nil, &BadRequestError{Message: err.Error()}
	}
	ledgerRetentionMs := defaultFundedBudgetRetentionMs
	if lrRaw, exists := raw["ledgerRetentionMs"]; exists {
		ledgerRetentionMs, err = requireNonNegativeSafeInt(lrRaw, "fundedBudget.ledgerRetentionMs")
		if err != nil {
			return nil, err
		}
	}
	expiresAtMs, err := requireNonNegativeSafeInt(raw["expiresAtMs"], "fundedBudget.expiresAtMs")
	if err != nil {
		return nil, err
	}
	capUsd, err := requireNonNegativeNum(raw["capUsd"], "fundedBudget.capUsd")
	if err != nil {
		return nil, err
	}
	hardCapUsd, err := requireNonNegativeNum(raw["hardCapUsd"], "fundedBudget.hardCapUsd")
	if err != nil {
		return nil, err
	}
	var nextCapIncreaseAtMs *int64
	if rawNext, exists := raw["nextCapIncreaseAtMs"]; exists && rawNext != nil {
		n, err := requireNonNegativeSafeInt(rawNext, "fundedBudget.nextCapIncreaseAtMs")
		if err != nil {
			return nil, err
		}
		nextCapIncreaseAtMs = &n
	}
	var unlockSchedule []model.FundedBudgetUnlockStep
	if rawSched, exists := raw["unlockSchedule"]; exists {
		steps, hasSched, err := parseUnlockSchedule(rawSched)
		if err != nil {
			return nil, err
		}
		if hasSched {
			unlockSchedule = steps
		}
	}
	logFields := map[string]any{}
	if rawLog, exists := raw["logFields"]; exists {
		logObj, err := asPlainObject(rawLog, "fundedBudget.logFields")
		if err != nil {
			return nil, err
		}
		logFields, err = model.ValidateBindingRecord(logObj, "fundedBudget.logFields")
		if err != nil {
			return nil, &BadRequestError{Message: err.Error()}
		}
	}
	return &model.FundedBudget{
		OwnerUID:            ownerUID,
		LedgerCollection:    ledgerCollection,
		LedgerKey:           ledgerKey,
		LedgerBinding:       ledgerBinding,
		LedgerRetentionMs:   ledgerRetentionMs,
		ExpiresAtMs:         expiresAtMs,
		CapUsd:              capUsd,
		HardCapUsd:          hardCapUsd,
		NextCapIncreaseAtMs: nextCapIncreaseAtMs,
		UnlockSchedule:      unlockSchedule,
		LogFields:           logFields,
	}, nil
}

func parseGrantLimits(v any) (model.ModelBrokerTokenLimits, error) {
	if v == nil {
		return model.ModelBrokerTokenLimits{}, nil
	}
	raw, err := asPlainObject(v, "limits")
	if err != nil {
		return model.ModelBrokerTokenLimits{}, err
	}
	win, err := optionalNonNegativeNum(raw["spendWindowUsd"], "limits.spendWindowUsd")
	if err != nil {
		return model.ModelBrokerTokenLimits{}, err
	}
	wk, err := optionalNonNegativeNum(raw["spendWeekUsd"], "limits.spendWeekUsd")
	if err != nil {
		return model.ModelBrokerTokenLimits{}, err
	}
	rpm, err := optionalNonNegativeNum(raw["requestsPerMinute"], "limits.requestsPerMinute")
	if err != nil {
		return model.ModelBrokerTokenLimits{}, err
	}
	return model.ModelBrokerTokenLimits{
		SpendWindowUsd:    win,
		SpendWeekUsd:      wk,
		RequestsPerMinute: rpm,
	}, nil
}

func parseGrantPolicy(v any) (model.ModelBrokerTokenPolicy, error) {
	if v == nil {
		return model.ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: true}, nil
	}
	raw, err := asPlainObject(v, "policy")
	if err != nil {
		return model.ModelBrokerTokenPolicy{}, err
	}
	for _, field := range []string{"freeTier", "houseOnly", "houseFallback"} {
		if val, exists := raw[field]; exists {
			if _, ok := val.(bool); !ok {
				return model.ModelBrokerTokenPolicy{}, &BadRequestError{Message: fmt.Sprintf("policy.%s must be a boolean", field)}
			}
		}
	}
	ft, _ := raw["freeTier"].(bool)
	ho, _ := raw["houseOnly"].(bool)
	hf := true
	if val, exists := raw["houseFallback"]; exists {
		hf, _ = val.(bool)
	}
	return model.ModelBrokerTokenPolicy{
		FreeTier:      ft || ho,
		HouseFallback: hf,
	}, nil
}

func parseOptionalPriceMultiplier(raw map[string]any) (*float64, error) {
	v, exists := raw["priceMultiplier"]
	if !exists {
		return nil, nil
	}
	f, ok := model.AsFiniteFloat64(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 1 {
		return nil, &BadRequestError{Message: "priceMultiplier must be a finite number >= 1"}
	}
	return &f, nil
}

func parseOptionalWebPriceMultiplier(raw map[string]any) (model.NullableFloat64, error) {
	v, exists := raw["webPriceMultiplier"]
	if !exists {
		return model.NullableFloat64{}, nil
	}
	if v == nil {
		return model.NullableFloat64{Set: true, Valid: false}, nil
	}
	f, ok := model.AsFiniteFloat64(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 1 {
		return model.NullableFloat64{}, &BadRequestError{Message: "webPriceMultiplier must be null or a finite number >= 1"}
	}
	return model.NullableFloat64{Set: true, Valid: true, Value: f}, nil
}

func parseControlGrantPayload(body map[string]any, ownerUID string, rails broker.ModelBrokerRailRegistry) (model.OwnerModelBrokerGrant, error) {
	rail, err := requireNonEmptyStr(body["rail"], "rail")
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	if !rails.HasRail(rail) {
		b, _ := json.Marshal(rail)
		return model.OwnerModelBrokerGrant{}, &BadRequestError{Message: "unsupported rail: " + string(b)}
	}
	limits, err := parseGrantLimits(body["limits"])
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	policy, err := parseGrantPolicy(body["policy"])
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	pm, err := parseOptionalPriceMultiplier(body)
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	wpm, err := parseOptionalWebPriceMultiplier(body)
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	fb, err := parseFundedBudget(body["fundedBudget"], ownerUID)
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	if rail == broker.FundedBudgetRailID && fb == nil {
		return model.OwnerModelBrokerGrant{}, &BadRequestError{Message: "fundedBudget is required when rail is funded_budget"}
	}
	return model.OwnerModelBrokerGrant{
		Limits:             limits,
		Policy:             policy,
		Rail:               rail,
		FundedBudget:       fb,
		PriceMultiplier:    pm,
		WebPriceMultiplier: wpm,
	}, nil
}

func parseQueryInteger(q url.Values, field string, minVal int64, maxVal *int64) (*int64, error) {
	vals, exists := q[field]
	if !exists || len(vals) == 0 {
		return nil, nil
	}
	if len(vals) > 1 {
		return nil, &BadRequestError{Message: field + " must be a non-negative integer"}
	}
	raw := vals[0]
	if raw == "" {
		return nil, &BadRequestError{Message: field + " must be a non-negative integer"}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return nil, &BadRequestError{Message: field + " must be a non-negative integer"}
		}
	}
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || val < minVal || (maxVal != nil && val > *maxVal) {
		if maxVal == nil {
			return nil, &BadRequestError{Message: fmt.Sprintf("%s must be >= %d", field, minVal)}
		}
		return nil, &BadRequestError{Message: fmt.Sprintf("%s must be between %d and %d", field, minVal, *maxVal)}
	}
	return &val, nil
}

func MatchesControlPath(pathname string) bool {
	return pathname == "/v1/owners" ||
		strings.HasPrefix(pathname, "/v1/owners/") ||
		pathname == "/v1/usage" ||
		strings.HasPrefix(pathname, "/v1/usage/")
}

func clientIP(r *http.Request) string {
	if r.RemoteAddr == "" {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ipKey := clientIP(r)
	allowed, _, retryAfter := h.rateLimit.CheckAndIncrement(ipKey)
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeJSONError(w, http.StatusTooManyRequests, "control API rate limit exceeded")
		return
	}
	principal, status, errMsg, ok := h.auth.authenticate(r)
	if !ok {
		writeJSONError(w, status, errMsg)
		return
	}

	pathname := r.URL.Path
	if pathname == "/v1/usage/events" && r.Method == http.MethodGet {
		h.handleListUsageEvents(w, r)
		return
	}
	if !strings.HasPrefix(pathname, "/v1/owners/") {
		writeJSONError(w, http.StatusNotFound, "unsupported control endpoint")
		return
	}
	rest := strings.TrimPrefix(pathname, "/v1/owners/")
	segments := strings.Split(rest, "/")
	if len(segments) < 2 {
		writeJSONError(w, http.StatusNotFound, "unsupported control endpoint")
		return
	}
	uid, err := url.PathUnescape(segments[0])
	if err != nil || strings.TrimSpace(uid) == "" {
		h.handleError(w, &BadRequestError{Message: "missing route parameter uid"})
		return
	}
	uid = strings.TrimSpace(uid)

	if len(segments) == 2 && segments[1] == "grant" {
		switch r.Method {
		case http.MethodPut:
			h.handlePutGrant(w, r, uid, principal)
		case http.MethodGet:
			h.handleGetGrant(w, r, uid)
		case http.MethodDelete:
			h.handleDeleteGrant(w, r, uid, principal)
		default:
			writeJSONError(w, http.StatusNotFound, "unsupported control endpoint")
		}
		return
	}
	if len(segments) == 2 && segments[1] == "balance" && r.Method == http.MethodGet {
		h.handleGetBalance(w, r, uid)
		return
	}
	if len(segments) == 3 && segments[1] == "balance" && segments[2] == "adjust" && r.Method == http.MethodPost {
		h.handleAdjustBalance(w, r, uid, principal)
		return
	}
	if len(segments) == 3 && segments[1] == "funded-budgets" {
		ledgerKey, err := url.PathUnescape(segments[2])
		if err != nil || strings.TrimSpace(ledgerKey) == "" {
			h.handleError(w, &BadRequestError{Message: "missing route parameter ledgerKey"})
			return
		}
		ledgerKey = strings.TrimSpace(ledgerKey)
		switch r.Method {
		case http.MethodPut:
			h.handlePutFundedBudget(w, r, uid, ledgerKey, principal)
		case http.MethodGet:
			h.handleGetFundedBudget(w, r, uid, ledgerKey)
		default:
			writeJSONError(w, http.StatusNotFound, "unsupported control endpoint")
		}
		return
	}
	if len(segments) == 3 && segments[1] == "usage" && (segments[2] == "reset" || segments[2] == "reset-receipt" || segments[2] == "resolve-reset") && r.Method == http.MethodPost {
		body, err := readJSONBodyObject(r)
		if err != nil {
			h.handleError(w, err)
			return
		}
		raw, err := json.Marshal(body)
		var terms pgstore.ResetTerms
		if err != nil || json.Unmarshal(raw, &terms) != nil || len(terms.RequestID) != 36 || strings.TrimSpace(terms.Actor) == "" {
			writeJSONError(w, 400, "invalid allowance reset")
			return
		}
		var receipt pgstore.Receipt
		switch segments[2] {
		case "reset":
			receipt, err = h.deps.Ledger.ResetAllowance(r.Context(), uid, terms, h.deps.Now)
		case "resolve-reset":
			receipt, err = h.deps.Ledger.ResolveAllowanceReset(r.Context(), uid, terms)
		case "reset-receipt":
			receipt, err = h.deps.Ledger.ReadAllowanceReset(r.Context(), uid, terms)
		}
		if errors.Is(err, pgstore.ErrResetConflict) {
			writeJSONError(w, 409, err.Error())
			return
		}
		if err != nil {
			h.handleError(w, err)
			return
		}
		writeJSON(w, 200, receipt)
		return
	}
	if len(segments) == 3 && segments[1] == "usage" && segments[2] == "summary" && r.Method == http.MethodGet {
		h.handleUsageSummary(w, r, uid)
		return
	}
	writeJSONError(w, http.StatusNotFound, "unsupported control endpoint")
}

func (h *Handler) requireFinancialMutation(w http.ResponseWriter, principal controlPrincipal) bool {
	if !principal.canMutateFinancial {
		writeJSONError(w, http.StatusForbidden, "principal is not authorized for financial mutations")
		return false
	}
	return true
}

func sanitizeAuditString(raw string) string {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(raw, "\r", ""), "\n", "")
	var b strings.Builder
	b.Grow(len(cleaned))
	for i := 0; i < len(cleaned); i++ {
		if c := cleaned[i]; c >= 0x20 && c <= 0x7e {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (h *Handler) auditFinancialMutation(principal controlPrincipal, ownerUID string, action string, extra map[string]any) {
	if h.deps.Logger == nil {
		return
	}
	fields := map[string]any{
		"actor":  sanitizeAuditString(principal.actor),
		"owner":  sanitizeAuditString(ownerUID),
		"action": sanitizeAuditString(action),
	}
	for k, v := range extra {
		if s, ok := v.(string); ok {
			fields[k] = sanitizeAuditString(s)
		} else {
			fields[k] = v
		}
	}
	h.deps.Logger.Info("llm-broker control financial mutation", fields)
}

func (h *Handler) handlePutGrant(w http.ResponseWriter, r *http.Request, uid string, principal controlPrincipal) {
	if !h.requireFinancialMutation(w, principal) {
		return
	}
	body, err := readJSONBodyObject(r)
	if err != nil {
		h.handleError(w, err)
		return
	}
	grant, err := parseControlGrantPayload(body, uid, h.deps.Rails)
	if err != nil {
		h.handleError(w, err)
		return
	}
	stored, err := h.deps.Ledger.PutOwnerGrant(r.Context(), uid, grant, h.deps.Now())
	if err != nil {
		h.handleError(w, err)
		return
	}
	if h.deps.OnGrantChanged != nil {
		h.deps.OnGrantChanged(uid)
	}
	auditExtra := map[string]any{"rail": grant.Rail}
	if grant.FundedBudget != nil {
		auditExtra["ledgerKey"] = grant.FundedBudget.LedgerKey
	}
	h.auditFinancialMutation(principal, uid, "put_grant", auditExtra)
	writeJSON(w, http.StatusOK, stored)
}

func (h *Handler) handleGetGrant(w http.ResponseWriter, r *http.Request, uid string) {
	stored, err := h.deps.Ledger.GetOwnerGrant(r.Context(), uid)
	if err != nil {
		h.handleError(w, err)
		return
	}
	if stored == nil {
		writeJSONError(w, http.StatusNotFound, "owner grant not found")
		return
	}
	writeJSON(w, http.StatusOK, stored)
}

func (h *Handler) handleDeleteGrant(w http.ResponseWriter, r *http.Request, uid string, principal controlPrincipal) {
	if !h.requireFinancialMutation(w, principal) {
		return
	}
	if _, err := h.deps.Ledger.DeleteOwnerGrant(r.Context(), uid); err != nil {
		h.handleError(w, err)
		return
	}
	if h.deps.OnGrantChanged != nil {
		h.deps.OnGrantChanged(uid)
	}
	h.auditFinancialMutation(principal, uid, "delete_grant", nil)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleGetBalance(w http.ResponseWriter, r *http.Request, uid string) {
	bal, err := h.deps.Ledger.ReadBalance(r.Context(), uid)
	if err != nil {
		h.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ownerUid": uid, "balanceUsd": bal})
}

func (h *Handler) handleAdjustBalance(w http.ResponseWriter, r *http.Request, uid string, principal controlPrincipal) {
	if !h.requireFinancialMutation(w, principal) {
		return
	}
	body, err := readJSONBodyObject(r)
	if err != nil {
		h.handleError(w, err)
		return
	}
	idempotencyKey, err := requireNonEmptyStr(body["idempotencyKey"], "idempotencyKey")
	if err != nil {
		h.handleError(w, err)
		return
	}
	deltaUsd, ok := model.AsFiniteFloat64(body["deltaUsd"])
	if !ok || math.IsNaN(deltaUsd) || math.IsInf(deltaUsd, 0) {
		h.handleError(w, &BadRequestError{Message: "deltaUsd must be a finite number"})
		return
	}
	res, err := h.deps.Ledger.AdjustBalance(r.Context(), model.AdjustBalanceInput{
		IdempotencyKey: idempotencyKey,
		OwnerUID:       uid,
		DeltaUsd:       deltaUsd,
		NowMs:          h.deps.Now(),
	})
	if err != nil {
		h.handleError(w, err)
		return
	}
	h.auditFinancialMutation(principal, uid, "adjust_balance", map[string]any{
		"idempotencyKey": idempotencyKey,
		"deltaUsd":       deltaUsd,
		"applied":        res.Applied,
		"balanceUsd":     res.BalanceUsd,
	})
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handlePutFundedBudget(w http.ResponseWriter, r *http.Request, uid string, ledgerKey string, principal controlPrincipal) {
	if !h.requireFinancialMutation(w, principal) {
		return
	}
	body, err := readJSONBodyObject(r)
	if err != nil {
		h.handleError(w, err)
		return
	}
	rawBinding := body["binding"]
	if rawBinding == nil {
		rawBinding = body["ledgerBinding"]
	}
	bindingObj, err := asPlainObject(rawBinding, "binding")
	if err != nil {
		h.handleError(w, err)
		return
	}
	binding, err := model.ValidateBindingRecord(bindingObj, "binding")
	if err != nil {
		h.handleError(w, &BadRequestError{Message: err.Error()})
		return
	}
	expiresAtMs, err := requireNonNegativeSafeInt(body["expiresAtMs"], "expiresAtMs")
	if err != nil {
		h.handleError(w, err)
		return
	}
	stored, err := h.deps.Ledger.UpsertFundedBudget(r.Context(), model.UpsertFundedBudgetInput{
		LedgerKey:   ledgerKey,
		OwnerUID:    uid,
		Binding:     binding,
		ExpiresAtMs: expiresAtMs,
		NowMs:       h.deps.Now(),
	})
	if err != nil {
		h.handleError(w, err)
		return
	}
	h.auditFinancialMutation(principal, uid, "put_funded_budget", map[string]any{
		"ledgerKey":   ledgerKey,
		"expiresAtMs": expiresAtMs,
	})
	writeJSON(w, http.StatusOK, stored)
}

func (h *Handler) handleGetFundedBudget(w http.ResponseWriter, r *http.Request, uid string, ledgerKey string) {
	stored, err := h.deps.Ledger.ReadFundedBudgetLedger(r.Context(), ledgerKey)
	if err != nil {
		h.handleError(w, err)
		return
	}
	if stored == nil || stored.OwnerUID != uid {
		writeJSONError(w, http.StatusNotFound, "funded budget ledger not found")
		return
	}
	writeJSON(w, http.StatusOK, stored)
}

func (h *Handler) handleUsageSummary(w http.ResponseWriter, r *http.Request, uid string) {
	summary, err := h.deps.Ledger.ReadOwnerUsageSummary(r.Context(), uid, h.deps.Now())
	if err != nil {
		h.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *Handler) handleListUsageEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	afterSeqPtr, err := parseQueryInteger(q, "afterSeq", 0, nil)
	if err != nil {
		h.handleError(w, err)
		return
	}
	maxLim := int64(1000)
	limitPtr, err := parseQueryInteger(q, "limit", 1, &maxLim)
	if err != nil {
		h.handleError(w, err)
		return
	}
	var input model.ListUsageEventsInput
	if afterSeqPtr != nil {
		input.AfterSeq = *afterSeqPtr
	}
	if limitPtr != nil {
		limit := *limitPtr
		if limit < 1 || limit > 1000 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		input.Limit = int(limit)
	}
	res, err := h.deps.Ledger.ListUsageEvents(r.Context(), input)
	if err != nil {
		h.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
