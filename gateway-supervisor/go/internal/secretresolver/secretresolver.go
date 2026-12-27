package secretresolver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const (
	BrokerAttempts          = 2
	BrokerAttemptTimeoutMs  = 4000
	BrokerRetryBackoffMs    = 250
	BrokerTotalBudgetMs     = 8500
	BrokerBatchDeadlineMs   = 35000
	BrokerConcurrency       = 21
	MaxAuditRejectsPerCall  = 10
	DefaultKSATokenPath     = "/var/run/secrets/octogee-gateway-broker/token"
	BrokerTokenExpirySubdir = "agent-model-token-expiry"
	ValidIDGrammarMessage   = "id does not match byok-{slug}-{provider}[/version], an agent model token, or an OpenAI embedding token"
)

var (
	ByokAPIKeyProviderIDs = []string{
		"openai",
		"anthropic",
		"openrouter",
		"grok",
		"minimax",
		"openai-compatible",
	}

	byokIDRe                = regexp.MustCompile(`^byok-([a-z0-9][a-z0-9-]{0,128})(?:/([a-zA-Z0-9-]{1,32}))?$`)
	slugRe                  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	agentModelTokenIDRe     = regexp.MustCompile(`^agent-model-token-(?:(openrouter|openai|vertex|meta)-)?(octogee-[a-z0-9-]{1,64}-coach)$`)
	agentEmbeddingTokenIDRe = regexp.MustCompile(`^agent-embedding-token-openai-(octogee-[a-z0-9-]{1,64}-coach)$`)

	byokProviderSuffixes = buildSortedSuffixes()
)

type providerSuffix struct {
	provider string
	suffix   string
}

func buildSortedSuffixes() []providerSuffix {
	out := make([]providerSuffix, len(ByokAPIKeyProviderIDs))
	for i, p := range ByokAPIKeyProviderIDs {
		out[i] = providerSuffix{provider: p, suffix: "-" + p}
	}
	sort.Slice(out, func(i, j int) bool {
		return len(out[i].suffix) > len(out[j].suffix)
	})
	return out
}

type Roster struct {
	Slugs    map[string]struct{}
	AgentIDs map[string]struct{}
}

type ResolverError struct {
	Message string `json:"message"`
}

type Response struct {
	ProtocolVersion int                      `json:"protocolVersion"`
	Values          map[string]string        `json:"values"`
	Errors          map[string]ResolverError `json:"errors,omitempty"`
}

type Config struct {
	BrokerBaseURL      string
	KSATokenPath       string
	InternalServiceKey string
	AgentsDir          string
	ExpiryDir          string
	BatchDeadlineMs    int64
	LookupEnv          func(string) string
	Stderr             io.Writer
	HTTPClient         *http.Client
	Now                func() int64
	Sleep              func(context.Context, time.Duration)
}

var defaultHTTPClient = &http.Client{Timeout: 10 * time.Second}

func ConfigFromEnv(lookup func(string) string, stderr io.Writer) Config {
	brokerHost := lookup("OCTOGEE_API_HOST")
	if brokerHost == "" {
		brokerHost = "octogee-api"
	}
	brokerBaseURL := lookup("FLEET_BROKER_URL")
	if brokerBaseURL == "" {
		brokerBaseURL = lookup("OCTOGEE_API_URL")
	}
	if brokerBaseURL == "" {
		brokerBaseURL = "http://" + brokerHost + ":3001"
	}
	ksaPath := lookup("OCTOGEE_API_SA_TOKEN_PATH")
	if ksaPath == "" {
		ksaPath = DefaultKSATokenPath
	}
	home := lookup("HOME")
	if home == "" {
		home = "/home/node"
	}
	agentsDir := lookup("OPENCLAW_AGENTS_DIR")
	if agentsDir == "" {
		agentsDir = filepath.Join(home, ".openclaw", "agents")
	}
	expiryDir := filepath.Join(home, ".openclaw", "secrets", BrokerTokenExpirySubdir)

	deadlineMs := int64(BrokerBatchDeadlineMs)
	if raw := lookup("OCTOGEE_SECRET_RESOLVER_BATCH_DEADLINE_MS"); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed > 0 && parsed < 1e15 {
			deadlineMs = int64(parsed)
		}
	}

	return Config{
		BrokerBaseURL:      brokerBaseURL,
		KSATokenPath:       ksaPath,
		InternalServiceKey: lookup("INTERNAL_SERVICE_KEY"),
		AgentsDir:          agentsDir,
		ExpiryDir:          expiryDir,
		BatchDeadlineMs:    deadlineMs,
		LookupEnv:          lookup,
		Stderr:             stderr,
		HTTPClient:         defaultHTTPClient,
		Now:                func() int64 { return time.Now().UnixMilli() },
		Sleep:              defaultSleep,
	}
}

func defaultSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func audit(stderr io.Writer, line string) {
	if stderr != nil {
		fmt.Fprintf(stderr, "[secret-resolver/audit] %s\n", line)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func LoadKnownAgentRoster(cfg Config) Roster {
	roster := Roster{
		Slugs:    make(map[string]struct{}),
		AgentIDs: make(map[string]struct{}),
	}
	if cfg.LookupEnv != nil {
		claim, err := identity.ReadUserClaimFromEnv(cfg.LookupEnv)
		if err != nil {
			if cfg.Stderr != nil {
				fmt.Fprintf(cfg.Stderr, "[secret-resolver] user claim unreadable; no user slug is admitted: %s\n", err.Error())
			}
		} else if claim != nil && identity.IsValidUsername(claim.BuilderSlug) {
			roster.Slugs[claim.BuilderSlug] = struct{}{}
		}
	}
	entries, err := os.ReadDir(cfg.AgentsDir)
	if err != nil {
		if cfg.Stderr != nil {
			fmt.Fprintf(cfg.Stderr, "[secret-resolver] could not enumerate AGENTS_DIR (%s): %s\n", cfg.AgentsDir, err.Error())
		}
		return roster
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		parsed := identity.ParseAgentID(entry.Name())
		if parsed.Kind == identity.AgentKindUnknown {
			continue
		}
		roster.Slugs[parsed.Username] = struct{}{}
		roster.AgentIDs[entry.Name()] = struct{}{}
	}
	return roster
}

func ParseByokAPIKeyID(id string) (slug string, provider string, version string, ok bool) {
	m := byokIDRe.FindStringSubmatch(id)
	if m == nil {
		return "", "", "", false
	}
	body := m[1]
	version = m[2]
	for _, ps := range byokProviderSuffixes {
		if strings.HasSuffix(body, ps.suffix) {
			slug = body[:len(body)-len(ps.suffix)]
			if slugRe.MatchString(slug) {
				return slug, ps.provider, version, true
			}
			return "", "", "", false
		}
	}
	return "", "", "", false
}

func parseAgentScopedID(id string, re *regexp.Regexp) (slug string, agentID string, provider string, ok bool) {
	m := re.FindStringSubmatch(id)
	if m == nil {
		return "", "", "", false
	}
	if len(m) == 3 {
		provider = m[1]
		agentID = m[2]
	} else {
		agentID = m[1]
	}
	parsed := identity.ParseAgentID(agentID)
	if parsed.Kind == identity.AgentKindUnknown {
		return "", "", "", false
	}
	return parsed.Username, agentID, provider, true
}

func scopedSlugForID(id string) (slug string, agentID string, ok bool) {
	if s, _, _, valid := ParseByokAPIKeyID(id); valid {
		return s, "", true
	}
	if s, a, _, valid := parseAgentScopedID(id, agentModelTokenIDRe); valid {
		return s, a, true
	}
	if s, a, _, valid := parseAgentScopedID(id, agentEmbeddingTokenIDRe); valid {
		return s, a, true
	}
	return "", "", false
}

func ValidateID(raw any, roster Roster) string {
	id, ok := raw.(string)
	if !ok || len(id) == 0 || len(id) > 256 {
		return "id is not a non-empty string ≤256 chars"
	}
	slug, agentID, valid := scopedSlugForID(id)
	if !valid {
		return ValidIDGrammarMessage
	}
	if _, exists := roster.Slugs[slug]; !exists {
		return fmt.Sprintf("slug %q has no provisioned agent dir", slug)
	}
	if agentID != "" {
		if _, exists := roster.AgentIDs[agentID]; !exists {
			return fmt.Sprintf("agent %q is not provisioned on this gateway", agentID)
		}
	}
	return ""
}

func brokerRouteFor(id string) (string, map[string]any) {
	if _, agentID, provider, ok := parseAgentScopedID(id, agentModelTokenIDRe); ok {
		payload := map[string]any{"agentId": agentID}
		if provider != "" {
			payload["provider"] = provider
		}
		return "/internal/byok/agent-model-token", payload
	}
	if _, agentID, _, ok := parseAgentScopedID(id, agentEmbeddingTokenIDRe); ok {
		return "/internal/byok/agent-model-token", map[string]any{
			"agentId":  agentID,
			"provider": "openai",
			"purpose":  "embeddings",
		}
	}
	return "/internal/byok/api-key", map[string]any{"id": id}
}

func isAgentBrokerTokenRef(id string) bool {
	return agentModelTokenIDRe.MatchString(id) || agentEmbeddingTokenIDRe.MatchString(id)
}

func recordBrokerTokenExpiry(id string, expiresAt int64, expiryDir string) error {
	if err := os.MkdirAll(expiryDir, 0o700); err != nil {
		return err
	}
	encodedID := base64.RawURLEncoding.EncodeToString([]byte(id))
	filename := filepath.Join(expiryDir, encodedID+".json")
	payload, err := json.Marshal(struct {
		RefID     string `json:"refId"`
		ExpiresAt int64  `json:"expiresAt"`
	}{
		RefID:     id,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return atomicfile.WriteFileStrictAtomically(filename, payload, 0o600)
}

func recordResolvedBrokerTokenExpiry(stderr io.Writer, id string, expiresAt *int64, expiryDir string) {
	if !isAgentBrokerTokenRef(id) {
		return
	}
	if expiresAt == nil || *expiresAt <= 0 {
		audit(stderr, fmt.Sprintf("expiry metadata unavailable id=%s", jsonQuote(id)))
		return
	}
	if err := recordBrokerTokenExpiry(id, *expiresAt, expiryDir); err != nil {
		audit(stderr, fmt.Sprintf("expiry metadata write failed id=%s reason=%s", jsonQuote(id), jsonQuote(err.Error())))
	}
}

type retryableError struct {
	err error
}

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func brokerAttempt(ctx context.Context, client *http.Client, url string, token string, internalKey string, payload map[string]any, timeout time.Duration) (string, *int64, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-k8s-sa-token", token)
	if internalKey != "" {
		req.Header.Set("x-internal-service-key", internalKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, &retryableError{err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := fmt.Errorf("byok broker returned %d", resp.StatusCode)
		if resp.StatusCode >= 500 {
			return "", nil, &retryableError{err: statusErr}
		}
		return "", nil, statusErr
	}

	var parsed map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", nil, err
	}
	val, ok := parsed["value"].(string)
	if !ok {
		return "", nil, errors.New("byok broker: malformed response (no value)")
	}
	var expiresAt *int64
	if rawExp, exists := parsed["expiresAt"]; exists {
		if f, ok := rawExp.(float64); ok && f > 0 && f == float64(int64(f)) && f <= 9007199254740991 {
			v := int64(f)
			expiresAt = &v
		}
	}
	return val, expiresAt, nil
}

func ResolveOne(ctx context.Context, id string, cfg Config) (string, error) {
	tokenBytes, err := os.ReadFile(cfg.KSATokenPath)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(tokenBytes))

	route, payload := brokerRouteFor(id)
	url := cfg.BrokerBaseURL + route
	now := cfg.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = defaultSleep
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}

	startedAt := now()
	remainingMs := func() int64 {
		return int64(BrokerTotalBudgetMs) - (now() - startedAt)
	}

	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return "", errors.New("batch deadline exceeded")
		}
		rem := remainingMs()
		if rem < 1 {
			rem = 1
		}
		timeoutMs := int64(BrokerAttemptTimeoutMs)
		if rem < timeoutMs {
			timeoutMs = rem
		}

		val, expiresAt, err := brokerAttempt(
			ctx,
			client,
			url,
			token,
			cfg.InternalServiceKey,
			payload,
			time.Duration(timeoutMs)*time.Millisecond,
		)
		if err == nil {
			recordResolvedBrokerTokenExpiry(cfg.Stderr, id, expiresAt, cfg.ExpiryDir)
			return val, nil
		}

		var rErr *retryableError
		isRetryable := errors.As(err, &rErr)
		budgetLeft := remainingMs() - BrokerRetryBackoffMs
		if ctx.Err() != nil || attempt >= BrokerAttempts || !isRetryable || budgetLeft <= 0 {
			return "", err
		}
		audit(cfg.Stderr, fmt.Sprintf("retry id=%s attempt=%d reason=%s", jsonQuote(id), attempt, jsonQuote(err.Error())))
		sleep(ctx, time.Duration(BrokerRetryBackoffMs)*time.Millisecond)
	}
}

func stringifyKey(raw any) string {
	if s, ok := raw.(string); ok {
		return s
	}
	if raw == nil {
		return "null"
	}
	return fmt.Sprintf("%v", raw)
}

func partitionRequestedIDs(ids []any, roster Roster, errorsMap map[string]ResolverError, stderr io.Writer) []string {
	var accepted []string
	seenAccepted := make(map[string]struct{})
	rejectAuditCount := 0
	rejectTotal := 0

	for _, rawID := range ids {
		reason := ValidateID(rawID, roster)
		if reason != "" {
			rejectTotal++
			if rejectAuditCount < MaxAuditRejectsPerCall {
				idForAudit, _ := json.Marshal(rawID)
				audit(stderr, fmt.Sprintf("reject id=%s reason=%s", string(idForAudit), jsonQuote(reason)))
				rejectAuditCount++
			}
			key := stringifyKey(rawID)
			if _, exists := errorsMap[key]; !exists {
				errorsMap[key] = ResolverError{Message: "Refused by resolver: " + reason}
			}
			continue
		}
		id := rawID.(string)
		if _, seen := seenAccepted[id]; seen {
			continue
		}
		seenAccepted[id] = struct{}{}
		audit(stderr, fmt.Sprintf("accept id=%s", jsonQuote(id)))
		accepted = append(accepted, id)
	}

	if rejectTotal > MaxAuditRejectsPerCall {
		audit(stderr, fmt.Sprintf("reject-summary suppressed=%d (cap=%d)", rejectTotal-MaxAuditRejectsPerCall, MaxAuditRejectsPerCall))
	}
	return accepted
}

func ResolveBatch(ctx context.Context, ids []string, resolve func(context.Context, string) (string, error), deadlineMs int64) (map[string]string, map[string]ResolverError) {
	values := make(map[string]string)
	errorsMap := make(map[string]ResolverError)
	if len(ids) == 0 {
		return values, errorsMap
	}

	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}

	if deadlineMs <= 0 {
		deadlineMs = BrokerBatchDeadlineMs
	}
	batchCtx, cancel := context.WithTimeout(ctx, time.Duration(deadlineMs)*time.Millisecond)
	defer cancel()

	jobs := make(chan string, len(unique))
	for _, id := range unique {
		jobs <- id
	}
	close(jobs)

	workers := BrokerConcurrency
	if len(unique) < workers {
		workers = len(unique)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if batchCtx.Err() != nil {
					return
				}
				type res struct {
					val string
					err error
				}
				ch := make(chan res, 1)
				go func(target string) {
					v, err := resolve(batchCtx, target)
					ch <- res{val: v, err: err}
				}(id)

				select {
				case r := <-ch:
					mu.Lock()
					if r.err != nil {
						errorsMap[id] = ResolverError{Message: r.err.Error()}
					} else {
						values[id] = r.val
					}
					mu.Unlock()
				case <-batchCtx.Done():
					mu.Lock()
					if _, exists := errorsMap[id]; !exists {
						errorsMap[id] = ResolverError{Message: "batch deadline exceeded"}
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()

	for _, id := range unique {
		_, hasVal := values[id]
		_, hasErr := errorsMap[id]
		if !hasVal && !hasErr {
			errorsMap[id] = ResolverError{Message: "batch deadline exceeded"}
		}
	}
	return values, errorsMap
}

func ResolveRequest(ctx context.Context, rawIDs []any, roster Roster, cfg Config, resolveFn func(context.Context, string) (string, error)) Response {
	values := make(map[string]string)
	errorsMap := make(map[string]ResolverError)
	accepted := partitionRequestedIDs(rawIDs, roster, errorsMap, cfg.Stderr)

	if resolveFn == nil {
		resolveFn = func(c context.Context, id string) (string, error) {
			return ResolveOne(c, id, cfg)
		}
	}

	batchVals, batchErrs := ResolveBatch(ctx, accepted, resolveFn, cfg.BatchDeadlineMs)
	for k, v := range batchVals {
		values[k] = v
	}
	for k, e := range batchErrs {
		errorsMap[k] = e
	}

	resp := Response{
		ProtocolVersion: 1,
		Values:          values,
	}
	if len(errorsMap) > 0 {
		resp.Errors = errorsMap
	}
	return resp
}

func Execute(stdin io.Reader, stdout, stderr io.Writer, cfg Config) int {
	writeFatal := func(err error) int {
		fmt.Fprintf(stderr, "[secret-resolver] fatal: %s\n", err.Error())
		resp := Response{
			ProtocolVersion: 1,
			Values:          map[string]string{},
			Errors: map[string]ResolverError{
				"_all": {Message: err.Error()},
			},
		}
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(resp)
		return 0
	}

	rawBytes, err := io.ReadAll(stdin)
	if err != nil {
		return writeFatal(err)
	}
	trimmed := bytes.TrimSpace(rawBytes)
	if len(trimmed) == 0 {
		return writeFatal(errors.New("empty stdin"))
	}

	var rawReq any
	if err := json.Unmarshal(trimmed, &rawReq); err != nil {
		return writeFatal(err)
	}

	var rawIDs []any
	if reqMap, ok := rawReq.(map[string]any); ok && reqMap != nil {
		if idsSlice, ok := reqMap["ids"].([]any); ok {
			rawIDs = idsSlice
		}
	}

	roster := LoadKnownAgentRoster(cfg)
	resp := ResolveRequest(context.Background(), rawIDs, roster, cfg, nil)

	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(resp); err != nil {
		return writeFatal(err)
	}
	return 0
}

func Run(_ []string) int {
	cfg := ConfigFromEnv(os.Getenv, os.Stderr)
	return Execute(os.Stdin, os.Stdout, os.Stderr, cfg)
}
