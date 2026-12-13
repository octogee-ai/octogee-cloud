package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/apierr"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/resources"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/worker"
)

const (
	defaultWaitSeconds = 30
	maxWaitSeconds     = 300
	maxPageLimit       = 500
	maxBodyBytes       = 64 * 1024
	maxSafeInteger     = 9007199254740991
)

var (
	wholeDigitsRe = regexp.MustCompile(`^\d+$`)
	writeStatus   = map[string]int{
		"created":   http.StatusCreated,
		"changed":   http.StatusAccepted,
		"unchanged": http.StatusOK,
	}
	workStateFilters = map[string]struct{}{
		"queued":   {},
		"running":  {},
		"retrying": {},
		"parked":   {},
	}
)

type Dependencies struct {
	Store           *store.ProvisioningStore
	Queue           *worker.WorkQueue
	Credentials     store.CredentialStore
	Git             hosts.GitHost
	Notifier        *store.ChangeNotifier
	Reviewer        auth.Reviewer
	CallerNamespace string
	RoleTable       map[string][]string
	Metrics         *metrics.Metrics
	Log             *logger.Logger
	Limits          config.CallerLimits
	Probes          *ProbeState
}

type Server struct {
	deps        Dependencies
	reqLimiter  *CallerRequestLimiter
	waitLimiter *CallerWaitLimiter
	v1Handler   http.Handler
}

func NewHandler(deps Dependencies) http.Handler {
	s := &Server{
		deps:        deps,
		reqLimiter:  NewCallerRequestLimiter(deps.Limits.RequestsPerMinute, deps.Log, nil),
		waitLimiter: NewCallerWaitLimiter(deps.Limits.ConcurrentWaits, deps.Log),
	}
	v1Mux := http.HandlerFunc(s.serveV1)
	s.v1Handler = auth.Authenticate(
		deps.Reviewer,
		deps.CallerNamespace,
		deps.RoleTable,
		deps.Log,
		s.reqLimiter.Middleware(v1Mux),
	)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	escaped := r.URL.EscapedPath()
	switch {
	case r.Method == http.MethodGet && escaped == "/healthz":
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case r.Method == http.MethodGet && escaped == "/readyz":
		ready := s.deps.Probes.Ready()
		status := http.StatusServiceUnavailable
		if ready {
			status = http.StatusOK
		}
		writeJSON(w, status, map[string]bool{"ok": ready})
	case r.Method == http.MethodGet && escaped == "/metrics":
		snap := s.deps.Probes.Snapshot()
		if snap == nil {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("# no work snapshot yet\n"))
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s.deps.Metrics.Render(*snap)))
	case escaped == "/v1" || strings.HasPrefix(escaped, "/v1/"):
		s.v1Handler.ServeHTTP(w, r)
	default:
		writeError(w, http.StatusNotFound, "not-found", "no such route")
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, types.ProvisioningErrorBody{Code: code, Error: message})
}

func (s *Server) handleErr(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apierr.APIError
	if errors.As(err, &ae) {
		writeError(w, ae.Status, ae.Code, ae.Message)
		return
	}
	if s.deps.Log != nil {
		s.deps.Log.Error("request failed", map[string]any{
			"method": r.Method,
			"path":   r.URL.Path,
			"error":  err.Error(),
		})
	}
	w.Header().Set("Retry-After", "5")
	writeError(w, http.StatusServiceUnavailable, "unavailable", "the service could not complete the request; retry later")
}

func decodeBody(w http.ResponseWriter, r *http.Request, allowEmpty bool) (any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, apierr.New(400, "invalid-request", "the request body is not valid JSON or is too large")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil, nil
		}
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, apierr.New(400, "invalid-request", "the request body is not valid JSON or is too large")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, apierr.New(400, "invalid-request", "the request body is not valid JSON or is too large")
	}
	return out, nil
}

func querySingle(q url.Values, name string) (string, bool, error) {
	vals, ok := q[name]
	if !ok || len(vals) == 0 {
		return "", false, nil
	}
	if len(vals) > 1 {
		return "", false, apierr.New(400, "invalid-request", fmt.Sprintf("%s must be given once", name))
	}
	return vals[0], true, nil
}

func queryInteger(q url.Values, name string, minVal, maxVal int64) (int64, bool, error) {
	text, ok, err := querySingle(q, name)
	if err != nil || !ok {
		return 0, ok, err
	}
	if !wholeDigitsRe.MatchString(text) {
		return 0, false, apierr.New(400, "invalid-request", fmt.Sprintf("%s must be a whole number", name))
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil || parsed < minVal || parsed > maxVal {
		return 0, false, apierr.New(400, "invalid-request", fmt.Sprintf("%s must be between %d and %d", name, minVal, maxVal))
	}
	return parsed, true, nil
}

func queryBool(q url.Values, name string) (bool, bool, error) {
	text, ok, err := querySingle(q, name)
	if err != nil || !ok {
		return false, ok, err
	}
	switch text {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	default:
		return false, false, apierr.New(400, "invalid-request", fmt.Sprintf("%s must be true or false", name))
	}
}

func parseDeadline(q url.Values) (time.Time, error) {
	secs, ok, err := queryInteger(q, "timeoutSeconds", 0, maxWaitSeconds)
	if err != nil {
		return time.Time{}, err
	}
	if !ok {
		secs = defaultWaitSeconds
	}
	return time.Now().Add(time.Duration(secs) * time.Second), nil
}

func splitV1Segments(escapedPath string) ([]string, bool) {
	trimmed := strings.TrimPrefix(escapedPath, "/v1")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		return nil, true
	}
	rawParts := strings.Split(trimmed, "/")
	if len(rawParts) > 0 && rawParts[len(rawParts)-1] == "" {
		rawParts = rawParts[:len(rawParts)-1]
	}
	out := make([]string, len(rawParts))
	for i, part := range rawParts {
		if part == "" {
			return nil, false
		}
		decoded, err := url.PathUnescape(part)
		if err != nil {
			return nil, false
		}
		out[i] = decoded
	}
	return out, true
}

func requireCallerRoles(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	caller, ok := auth.CallerFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusInternalServerError, "unavailable", "missing authenticated caller")
		return false
	}
	if !auth.HasAnyRole(caller, allowed...) {
		auth.ForbiddenRoleError(w, allowed...)
		return false
	}
	return true
}

func (s *Server) serveV1(w http.ResponseWriter, r *http.Request) {
	parts, ok := splitV1Segments(r.URL.EscapedPath())
	if !ok {
		writeError(w, http.StatusNotFound, "not-found", "no such route")
		return
	}
	q := r.URL.Query()
	holdsWait := q.Has("waitForGeneration") || q.Get("watch") == "true"

	switch {
	case len(parts) == 1 && parts[0] == "provisionings" && r.Method == http.MethodGet:
		if !requireCallerRoles(w, r, "writer", "reader") {
			return
		}
		if holdsWait {
			release, acquired := s.waitLimiter.Acquire(w, r)
			if !acquired {
				return
			}
			defer release()
		}
		s.handleListOrWatchProvisionings(w, r, q)

	case len(parts) == 3 && parts[0] == "users" && parts[2] == "provisioning":
		switch r.Method {
		case http.MethodPut:
			if !requireCallerRoles(w, r, "writer") {
				return
			}
			s.handlePutProvisioning(w, r, parts[1])
		case http.MethodGet:
			if !requireCallerRoles(w, r, "writer", "reader") {
				return
			}
			if holdsWait {
				release, acquired := s.waitLimiter.Acquire(w, r)
				if !acquired {
					return
				}
				defer release()
			}
			s.handleGetProvisioning(w, r, parts[1], q)
		case http.MethodDelete:
			if !requireCallerRoles(w, r, "writer") {
				return
			}
			s.handleDeleteProvisioning(w, r, parts[1])
		default:
			writeError(w, http.StatusNotFound, "not-found", "no such route")
		}

	case len(parts) == 4 && parts[0] == "users" && parts[2] == "provisioning" && parts[3] == "retry" && r.Method == http.MethodPost:
		if !requireCallerRoles(w, r, "writer") {
			return
		}
		s.handleRetryProvisioning(w, r, parts[1])

	case len(parts) == 4 && parts[0] == "users" && parts[2] == "provisioning" && parts[3] == "initial-shared-system-config" && r.Method == http.MethodPost:
		if !requireCallerRoles(w, r, "writer") {
			return
		}
		s.handleInitialSharedConfig(w, r, parts[1])

	case len(parts) == 4 && parts[0] == "users" && parts[2] == "provisioning" && parts[3] == "events" && r.Method == http.MethodGet:
		if !requireCallerRoles(w, r, "writer", "reader") {
			return
		}
		s.handleProvisioningEvents(w, r, parts[1])

	case len(parts) == 4 && parts[0] == "users" && parts[2] == "git-keys":
		if !requireCallerRoles(w, r, "key-writer") {
			return
		}
		switch r.Method {
		case http.MethodPut:
			s.handlePutGitKey(w, r, parts[1], parts[3])
		case http.MethodGet:
			s.handleGetGitKey(w, r, parts[1], parts[3])
		case http.MethodDelete:
			s.handleDeleteGitKey(w, r, parts[1], parts[3])
		default:
			writeError(w, http.StatusNotFound, "not-found", "no such route")
		}

	case len(parts) == 1 && parts[0] == "git-key-holders" && r.Method == http.MethodGet:
		if !requireCallerRoles(w, r, "key-retirer") {
			return
		}
		s.handleListGitKeyHolders(w, r)

	case len(parts) == 2 && parts[0] == "git-key-holders" && r.Method == http.MethodDelete:
		if !requireCallerRoles(w, r, "key-retirer") {
			return
		}
		s.handleDeleteGitKeyHolder(w, r, parts[1])

	case len(parts) == 3 && parts[0] == "gateways" && parts[2] == "git-keys" && r.Method == http.MethodDelete:
		if !requireCallerRoles(w, r, "key-retirer") {
			return
		}
		s.handleDeleteGatewayGitKeys(w, r, parts[1])

	case len(parts) == 4 && parts[0] == "users" && parts[2] == "credentials" && r.Method == http.MethodGet:
		if !requireCallerRoles(w, r, "credential-reader") {
			return
		}
		s.handleGetCredential(w, r, parts[1], parts[3])

	default:
		writeError(w, http.StatusNotFound, "not-found", "no such route")
	}
}

func (s *Server) handlePutProvisioning(w http.ResponseWriter, r *http.Request, rawUID string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, false)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	body, _ := rawBody.(map[string]any)
	if body == nil {
		body = map[string]any{}
	}
	spec, err := resources.ParseUserProvisioningSpec(body["spec"])
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	sourceRevision, err := resources.ParseSourceRevision(body["sourceRevision"])
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	var expectedRV *string
	if rawExpected, exists := body["expectedResourceVersion"]; exists {
		rvStr, ok := rawExpected.(string)
		if !ok || !wholeDigitsRe.MatchString(rvStr) {
			s.handleErr(w, r, apierr.New(400, "invalid-request", "expectedResourceVersion must be a resource version string"))
			return
		}
		expectedRV = &rvStr
	}

	outcome, resource, err := s.deps.Store.Put(r.Context(), uid, spec, sourceRevision, expectedRV)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll(uid)
	writeJSON(w, writeStatus[outcome], resource)
}

func (s *Server) handleGetProvisioning(w http.ResponseWriter, r *http.Request, rawUID string, q url.Values) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	waitFor, hasWait, err := queryInteger(q, "waitForGeneration", 1, maxSafeInteger)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	waitIfMissing, _, err := queryBool(q, "waitIfMissing")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	var until time.Time
	if hasWait {
		until, err = parseDeadline(q)
		if err != nil {
			s.handleErr(w, r, err)
			return
		}
	}

	ctx := r.Context()
	for {
		epoch := s.deps.Notifier.EpochFor(uid)
		resource, err := s.deps.Store.Get(ctx, uid)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.handleErr(w, r, err)
			return
		}
		if resource == nil {
			if hasWait && waitIfMissing && time.Now().Before(until) && ctx.Err() == nil {
				s.deps.Notifier.WaitSince(ctx, epoch, time.Until(until), uid)
				continue
			}
			s.handleErr(w, r, apierr.New(404, "not-found", "no provisioning for this user"))
			return
		}
		settled := !hasWait ||
			int64(resource.Status.ObservedGeneration) >= waitFor ||
			resource.Status.Work.State == "parked" ||
			!time.Now().Before(until) ||
			ctx.Err() != nil
		if settled {
			writeJSON(w, http.StatusOK, resource)
			return
		}
		s.deps.Notifier.WaitSince(ctx, epoch, time.Until(until), uid)
	}
}

func (s *Server) handleDeleteProvisioning(w http.ResponseWriter, r *http.Request, rawUID string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, false)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	body, _ := rawBody.(map[string]any)
	if body == nil {
		body = map[string]any{}
	}
	sourceRevision, err := resources.ParseSourceRevision(body["sourceRevision"])
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if err := s.deps.Store.Delete(r.Context(), uid, sourceRevision); err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll(uid)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRetryProvisioning(w http.ResponseWriter, r *http.Request, rawUID string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, true)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	body, _ := rawBody.(map[string]any)
	var expected *int
	if body != nil {
		if rawExpected, exists := body["expectedAttempts"]; exists {
			num, ok := rawExpected.(float64)
			if !ok || math.Trunc(num) != num || num < 0 || num > maxSafeInteger {
				s.handleErr(w, r, apierr.New(400, "invalid-request", "expectedAttempts must be a whole number"))
				return
			}
			val := int(num)
			expected = &val
		}
	}

	var idempotencyKey *string
	if vals, hasHeader := r.Header["Idempotency-Key"]; hasHeader {
		key := ""
		if len(vals) > 0 {
			key = vals[0]
		}
		if len(key) == 0 || len(key) > 200 {
			s.handleErr(w, r, apierr.New(400, "invalid-request", "Idempotency-Key must be 1 to 200 characters"))
			return
		}
		idempotencyKey = &key
	}

	outcome, err := s.deps.Store.Retry(r.Context(), uid, expected, idempotencyKey)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll(uid)
	if outcome.Replayed {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(outcome.Status)
		_, _ = w.Write(outcome.RawBody)
		return
	}
	writeJSON(w, http.StatusAccepted, outcome.Resource)
}

func (s *Server) handleInitialSharedConfig(w http.ResponseWriter, r *http.Request, rawUID string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, true)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	body, _ := rawBody.(map[string]any)
	if body == nil {
		body = map[string]any{}
	}
	slug, okSlug := body["slug"].(string)
	startedFloat, okStart := body["startedAt"].(float64)
	gitCreatedFloat, okCreated := body["gitCreatedAt"].(float64)
	if !okSlug || !okStart || !okCreated ||
		math.Trunc(startedFloat) != startedFloat || startedFloat <= 0 || startedFloat > maxSafeInteger ||
		math.Trunc(gitCreatedFloat) != gitCreatedFloat || gitCreatedFloat > maxSafeInteger ||
		startedFloat > gitCreatedFloat {
		s.handleErr(w, r, apierr.New(400, "invalid-request", "Initial Shared config requires its original provisioning scope"))
		return
	}
	startedAt := int64(startedFloat)
	gitCreatedAt := int64(gitCreatedFloat)

	prov, err := s.deps.Store.Get(r.Context(), uid)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	hasSysConfigRepo := false
	if prov != nil && prov.Status.Outputs.Git != nil {
		_, hasSysConfigRepo = prov.Status.Outputs.Git.Repositories["system-config"]
	}
	if prov == nil || prov.Spec.Slug != slug || !prov.Spec.Git.SystemConfigRepository ||
		prov.Status.ObservedGeneration != prov.Generation ||
		prov.Status.Outputs.Git == nil || prov.Status.Outputs.Git.Owner != slug || !hasSysConfigRepo {
		s.handleErr(w, r, apierr.New(404, "not-found", "No provisioned Shared system config repository for this owner"))
		return
	}
	if s.deps.Git == nil {
		s.handleErr(w, r, apierr.New(503, "unavailable", "Initial Shared config is unavailable"))
		return
	}
	commit, err := s.deps.Git.InitializeSharedSystemConfig(r.Context(), slug, startedAt, gitCreatedAt)
	if err != nil {
		var he *hosts.HostError
		if errors.As(err, &he) {
			if he.Kind == hosts.HostErrorTerminal {
				writeError(w, http.StatusConflict, "precondition-failed", he.Error())
				return
			}
			writeError(w, http.StatusBadGateway, "unavailable", he.Error())
			return
		}
		s.handleErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]*string{"commit": commit})
}

func (s *Server) handleProvisioningEvents(w http.ResponseWriter, r *http.Request, rawUID string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	items, found, err := s.deps.Store.Events(r.Context(), uid)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if !found {
		s.handleErr(w, r, apierr.New(404, "not-found", "no provisioning for this user"))
		return
	}
	writeJSON(w, http.StatusOK, types.ProvisioningEventsResponse{Items: items})
}

func (s *Server) handleListOrWatchProvisionings(w http.ResponseWriter, r *http.Request, q url.Values) {
	isWatch, hasWatch, err := queryBool(q, "watch")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if hasWatch && isWatch {
		s.handleWatchProvisionings(w, r, q)
		return
	}
	readyVal, hasReady, err := queryBool(q, "ready")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	reasonStr, hasReason, err := querySingle(q, "reason")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if hasReason && !types.IsKnownConditionReason(reasonStr) {
		s.handleErr(w, r, apierr.New(400, "invalid-request", "reason is not a known reason"))
		return
	}
	workStateStr, hasWorkState, err := querySingle(q, "workState")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if hasWorkState {
		if _, ok := workStateFilters[workStateStr]; !ok {
			s.handleErr(w, r, apierr.New(400, "invalid-request", "workState is not a filterable state"))
			return
		}
	}
	limitVal, hasLimit, err := queryInteger(q, "limit", 1, maxPageLimit)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	pageTokenStr, hasPageToken, err := querySingle(q, "pageToken")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}

	var query types.UserProvisioningListQuery
	if hasReady {
		query.Ready = &readyVal
	}
	if hasReason {
		query.Reason = &reasonStr
	}
	if hasWorkState {
		query.WorkState = &workStateStr
	}
	if hasLimit {
		query.Limit = int(limitVal)
	}
	if hasPageToken {
		query.PageToken = &pageTokenStr
	}

	list, err := s.deps.Store.List(r.Context(), query)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleWatchProvisionings(w http.ResponseWriter, r *http.Request, q url.Values) {
	fromStr, hasFrom, err := querySingle(q, "resourceVersion")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if !hasFrom || !wholeDigitsRe.MatchString(fromStr) {
		s.handleErr(w, r, apierr.New(400, "invalid-request", "watch needs resourceVersion"))
		return
	}
	fromRV, parseErr := strconv.ParseInt(fromStr, 10, 64)
	if parseErr != nil {
		s.handleErr(w, r, apierr.New(410, "resource-version-expired", "resourceVersion is outside the retained change window; list again"))
		return
	}
	limitVal, hasLimit, err := queryInteger(q, "limit", 1, maxPageLimit)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	limit := maxPageLimit
	if hasLimit {
		limit = int(limitVal)
	}
	until, err := parseDeadline(q)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}

	ctx := r.Context()
	for {
		epoch := s.deps.Notifier.Epoch()
		changes, err := s.deps.Store.ChangesSince(ctx, fromRV, limit)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.handleErr(w, r, err)
			return
		}
		if changes.Expired {
			s.handleErr(w, r, apierr.New(410, "resource-version-expired", "resourceVersion is outside the retained change window; list again"))
			return
		}
		changed := len(changes.Items) > 0 || len(changes.Deleted) > 0
		if changed || !time.Now().Before(until) || ctx.Err() != nil {
			writeJSON(w, http.StatusOK, types.UserProvisioningWatchResponse{
				Items:           changes.Items,
				Deleted:         changes.Deleted,
				ResourceVersion: changes.ResourceVersion,
			})
			return
		}
		s.deps.Notifier.WaitSince(ctx, epoch, time.Until(until), "")
	}
}

func (s *Server) handlePutGitKey(w http.ResponseWriter, r *http.Request, rawUID, rawHolder string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	holder, err := resources.ParseGitKeyHolder(rawHolder)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, false)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	body, _ := rawBody.(map[string]any)
	if body == nil {
		body = map[string]any{}
	}
	spec, err := resources.ParseGitKeySpec(body["spec"])
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	outcome, key, err := s.deps.Store.PutGitKey(r.Context(), uid, holder, spec)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll("")
	writeJSON(w, writeStatus[outcome], key)
}

func (s *Server) handleGetGitKey(w http.ResponseWriter, r *http.Request, rawUID, rawHolder string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	holder, err := resources.ParseGitKeyHolder(rawHolder)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	key, err := s.deps.Store.GetGitKey(r.Context(), uid, holder.Holder)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if key == nil {
		s.handleErr(w, r, apierr.New(404, "not-found", "no git key for this user and holder"))
		return
	}
	writeJSON(w, http.StatusOK, key)
}

func (s *Server) handleDeleteGitKey(w http.ResponseWriter, r *http.Request, rawUID, rawHolder string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	holder, err := resources.ParseGitKeyHolder(rawHolder)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, true)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	expectedPub, err := resources.ParseGitKeyRelease(rawBody)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if err := s.deps.Store.DeleteGitKey(r.Context(), uid, holder.Holder, expectedPub); err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll("")
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleListGitKeyHolders(w http.ResponseWriter, r *http.Request) {
	res, err := s.deps.Store.ListGitKeyHolders(r.Context())
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteGitKeyHolder(w http.ResponseWriter, r *http.Request, rawHolder string) {
	holder, err := resources.ParseGitKeyHolder(rawHolder)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	rawBody, err := decodeBody(w, r, true)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	putBefore, err := resources.ParseGitKeyHolderRelease(rawBody)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	released, err := s.deps.Store.ReleaseGitKeys(r.Context(), "holder", holder.Holder, putBefore)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll("")
	writeJSON(w, http.StatusAccepted, released)
}

func (s *Server) handleDeleteGatewayGitKeys(w http.ResponseWriter, r *http.Request, rawGatewayID string) {
	gatewayID, err := resources.ValidIdentifier(rawGatewayID, "gatewayId")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	released, err := s.deps.Store.ReleaseGitKeys(r.Context(), "gateway_id", gatewayID, nil)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	s.deps.Notifier.WakeAll("")
	writeJSON(w, http.StatusAccepted, released)
}

func (s *Server) handleGetCredential(w http.ResponseWriter, r *http.Request, rawUID, name string) {
	uid, err := resources.ValidIdentifier(rawUID, "uid")
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !types.IsKnownCredentialName(name) {
		s.handleErr(w, r, apierr.New(404, "not-found", "unknown credential name"))
		return
	}
	cred, err := s.deps.Credentials.Read(r.Context(), uid, name)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if cred != nil {
		writeJSON(w, http.StatusOK, cred)
		return
	}
	prov, err := s.deps.Store.Get(r.Context(), uid)
	if err != nil {
		s.handleErr(w, r, err)
		return
	}
	if prov == nil {
		s.handleErr(w, r, apierr.New(404, "not-found", "no provisioning for this user"))
		return
	}
	s.handleErr(w, r, apierr.New(409, "not-issued", "this credential has not been issued yet"))
}
