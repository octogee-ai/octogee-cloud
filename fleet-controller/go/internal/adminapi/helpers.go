package adminapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/jstext"
)

const (
	errInvalidRequest = "invalid_request"
	errInternalError  = "internal_error"
	errUserNotFound   = "user not found"
	errGwNotFound     = "gateway not found"
)

var (
	slugPattern       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	gatewayIDPattern  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	sharedGwPattern   = regexp.MustCompile(`^shared-[a-f0-9]{12}$`)
	sizingNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	sourceSHAPattern  = regexp.MustCompile(`^[a-f0-9]{40}$`)
	digestPattern     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	previewIDPattern  = regexp.MustCompile(`^rebuild-[a-f0-9]{64}$`)
)

func writeJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error","message":"marshal failed"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeClientError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error":   code,
		"message": message,
	})
}

func decodeJSONObjectBody(r *http.Request) (map[string]any, error) {
	if r.Body == nil {
		return map[string]any{}, nil
	}
	limited := io.LimitReader(r.Body, 4<<20)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return map[string]any{}, nil
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, errors.New("request body must be valid JSON")
	}
	if out == nil {
		return nil, errors.New("request body must be a JSON object")
	}
	return out, nil
}

func onlyFields(body map[string]any, names ...string) error {
	for _, field := range slices.Sorted(maps.Keys(body)) {
		if !slices.Contains(names, field) {
			return fmt.Errorf("%s is not accepted; the fields are %s", field, strings.Join(names, ", "))
		}
	}
	return nil
}

func isValidEmailAddress(value string) bool {
	if jstext.Length(value) > 254 || strings.ContainsAny(value, " \t\n\r") {
		return false
	}
	at := strings.IndexByte(value, '@')
	lastAt := strings.LastIndexByte(value, '@')
	if at <= 0 || at != lastAt {
		return false
	}
	domain := value[at+1:]
	dot := strings.IndexByte(domain, '.')
	return dot > 0 && !strings.HasSuffix(value, ".")
}

func isValidSlug(value string) bool {
	return slugPattern.MatchString(value)
}

func isValidGatewayID(value string) bool {
	return gatewayIDPattern.MatchString(value)
}

func isTruthyQuery(r *http.Request, name string) bool {
	v := strings.TrimSpace(strings.ToLower(r.URL.Query().Get(name)))
	return v == "true" || v == "1"
}

func parseIntQuery(r *http.Request, name string, fallback, minVal, maxVal int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if n < minVal {
		return minVal
	}
	if maxVal > 0 && n > maxVal {
		return maxVal
	}
	return n
}

func parseJSONNumberInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		iv, err := n.Int64()
		return iv, err == nil
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case int32: // pgx decodes PostgreSQL integer fields including placement generations as int32.
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	default:
		return 0, false
	}
}

func parseJSONNumberFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func randomHexBytes(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func respondMutationOutcome[T any](
	w http.ResponseWriter,
	r *http.Request,
	auditor *MutationAuditor,
	input MutationInput,
	successStatus int,
	dryRunCheck func() (bool, int, any, error),
	action func(claim AuditClaim) (T, MutationClassification, error),
) bool {
	dryRunHandled, res, err := RunAuditedMutation(r.Context(), auditor, input, func(_ context.Context) (bool, int, any, error) {
		if dryRunCheck == nil {
			return false, 0, nil, nil
		}
		return dryRunCheck()
	}, func(_ context.Context, claim AuditClaim) (T, MutationClassification, error) {
		return action(claim)
	})
	if err != nil {
		if RespondAuditOrRefusalError(w, err) {
			return true
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": errInternalError, "message": err.Error()})
		return true
	}
	if dryRunHandled {
		WriteDryRunResponse(w, BuildDryRunPlan(input))
		return true
	}
	if any(res) != nil {
		writeJSON(w, successStatus, res)
	}
	return false
}

func isValidAddressableID(v string) bool {
	return v != "" && v != "." && v != ".." && !strings.Contains(v, "/") && len(v) <= 256
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func ptrStringValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func ptrIntValue(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func toMapViaJSON(v any) map[string]any {
	if v == nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func mapPlatformErrorStatus(err error) (int, bool) {
	var missing *platformstate.MissingRecordError
	if errors.As(err, &missing) {
		return http.StatusNotFound, true
	}
	var exists *platformstate.AlreadyExistsError
	if errors.As(err, &exists) {
		return http.StatusConflict, true
	}
	var dup *platformstate.DuplicateRecordError
	if errors.As(err, &dup) {
		return http.StatusConflict, true
	}
	var fence *platformstate.FenceMismatchError
	if errors.As(err, &fence) {
		return http.StatusConflict, true
	}
	return 0, false
}

func fields(src map[string]any, keys ...string) map[string]any {
	if src == nil {
		return nil
	}
	dst := map[string]any{}
	for _, k := range keys {
		if v, ok := src[k]; ok {
			dst[k] = v
		}
	}
	return dst
}
