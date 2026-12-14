package rollroster

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

const (
	WorkspaceMovingCode    = "workspace-moving"
	WorkspaceMovingMessage = "Moving your workspace — reconnecting shortly"
)

type AssignmentState string

const (
	StateServing   AssignmentState = "serving"
	StateQuiescing AssignmentState = "quiescing"
	StateMigrating AssignmentState = "migrating"
)

func IsAssignmentState(v string) bool {
	return v == string(StateServing) || v == string(StateQuiescing) || v == string(StateMigrating)
}

type RosterEntry struct {
	UID   string
	State AssignmentState
	Epoch int64
}

type SubscribeFunc func(onDocs func([]RosterEntry), onError func(error)) (stop func())

type StoreOptions struct {
	Subscribe         SubscribeFunc
	Log               func(string)
	ScheduleReconnect func(attempt int, retry func())
}

type Store struct {
	mu      sync.RWMutex
	loaded  bool
	entries map[string]RosterEntry
	stopSub func()
	stopped bool
	attempt int
	opts    StoreOptions
}

func defaultScheduleReconnect(attempt int, retry func()) {
	exp := attempt
	if exp > 6 {
		exp = 6
	}
	delay := time.Duration(500*(1<<exp)) * time.Millisecond
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	time.AfterFunc(delay, retry)
}

func NewStore(opts StoreOptions) *Store {
	if opts.ScheduleReconnect == nil {
		opts.ScheduleReconnect = defaultScheduleReconnect
	}
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	s := &Store{
		entries: make(map[string]RosterEntry),
		opts:    opts,
	}
	s.connect()
	return s
}

func (s *Store) connect() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	unsub := s.opts.Subscribe(
		func(docs []RosterEntry) {
			next := make(map[string]RosterEntry, len(docs))
			for _, d := range docs {
				if d.UID == "" {
					continue
				}
				if !IsAssignmentState(string(d.State)) {
					d.State = StateServing
				}
				if d.Epoch < 0 {
					d.Epoch = 0
				}
				next[d.UID] = d
			}
			s.mu.Lock()
			s.entries = next
			s.loaded = true
			s.attempt = 0
			s.mu.Unlock()
		},
		func(err error) {
			s.mu.Lock()
			s.loaded = false
			s.entries = make(map[string]RosterEntry)
			prevUnsub := s.stopSub
			stopped := s.stopped
			attempt := s.attempt
			s.attempt++
			s.mu.Unlock()
			s.opts.Log(fmt.Sprintf("[roll-roster] assignment snapshot error: %v — roster DETACHED; readiness dropped (service traffic answers 503) until re-subscribe", err))
			if prevUnsub != nil {
				prevUnsub()
			}
			if stopped {
				return
			}
			s.opts.ScheduleReconnect(attempt, func() {
				s.connect()
			})
		},
	)

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		if unsub != nil {
			unsub()
		}
		return
	}
	s.stopSub = unsub
	s.mu.Unlock()
}

func (s *Store) Loaded() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loaded
}

func (s *Store) Get(uid string) (RosterEntry, bool) {
	if s == nil {
		return RosterEntry{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[uid]
	return e, ok
}

func (s *Store) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	unsub := s.stopSub
	s.stopSub = nil
	s.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

type ServiceRouteDecision struct {
	Serve  bool
	Reason string
}

func ResolveServiceRoute(rosterLoaded bool, entry *RosterEntry) ServiceRouteDecision {
	if !rosterLoaded {
		return ServiceRouteDecision{Serve: false, Reason: "roster-loading"}
	}
	if entry == nil {
		return ServiceRouteDecision{Serve: true}
	}
	if entry.State != StateServing {
		return ServiceRouteDecision{Serve: false, Reason: "customer-quiescing"}
	}
	return ServiceRouteDecision{Serve: true}
}

func UIDFromAuthHeader(header string) string {
	if !strings.HasPrefix(header, "Bearer ") {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(header, "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var payload struct {
		UserID string `json:"user_id"`
		Sub    string `json:"sub"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	if payload.UserID != "" {
		return payload.UserID
	}
	return payload.Sub
}

func UnavailableBody(reason string) map[string]any {
	if reason != "customer-quiescing" {
		return map[string]any{
			"error":  "gateway_revision_unavailable",
			"reason": reason,
		}
	}
	return map[string]any{
		"error":       "gateway_revision_unavailable",
		"reason":      reason,
		"code":        WorkspaceMovingCode,
		"id":          WorkspaceMovingCode,
		"status_code": 503,
		"message":     WorkspaceMovingMessage,
	}
}

func writeUnavailable(w http.ResponseWriter, reason string, retryAfter int) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(UnavailableBody(reason))
}

type GateOptions struct {
	Store             *Store
	GatewayID         string
	SelfRevisionID    string
	ResolveUID        func(r *http.Request) string
	RetryAfterSeconds int
	Log               func(string)
}

func HTTPMiddleware(opts GateOptions, next http.Handler) http.Handler {
	retryAfter := opts.RetryAfterSeconds
	if retryAfter <= 0 {
		retryAfter = 2
	}
	resolveUID := opts.ResolveUID
	if resolveUID == nil {
		resolveUID = func(r *http.Request) string {
			return UIDFromAuthHeader(r.Header.Get("Authorization"))
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opts.SelfRevisionID == "" {
			next.ServeHTTP(w, r)
			return
		}
		if opts.Store == nil || !opts.Store.Loaded() {
			writeUnavailable(w, "roster-loading", retryAfter)
			return
		}
		uid := resolveUID(r)
		var entryPtr *RosterEntry
		if uid != "" {
			if e, ok := opts.Store.Get(uid); ok {
				entryPtr = &e
			}
		}
		decision := ResolveServiceRoute(true, entryPtr)
		if decision.Serve {
			next.ServeHTTP(w, r)
			return
		}
		writeUnavailable(w, decision.Reason, retryAfter)
	})
}

type Verdict struct {
	Allow  bool
	Reason string
}

type UpgradeGate struct {
	store          *Store
	gatewayID      string
	selfRevisionID string
	resolveUID     func(r *http.Request) string
	retryAfter     int
	log            func(string)
}

func NewUpgradeGate(opts GateOptions) *UpgradeGate {
	retryAfter := opts.RetryAfterSeconds
	if retryAfter <= 0 {
		retryAfter = 2
	}
	resolveUID := opts.ResolveUID
	if resolveUID == nil {
		resolveUID = func(r *http.Request) string {
			return UIDFromAuthHeader(r.Header.Get("Authorization"))
		}
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	return &UpgradeGate{
		store:          opts.Store,
		gatewayID:      opts.GatewayID,
		selfRevisionID: opts.SelfRevisionID,
		resolveUID:     resolveUID,
		retryAfter:     retryAfter,
		log:            logFn,
	}
}

func (g *UpgradeGate) CheckUID(uid string) Verdict {
	if g == nil || g.selfRevisionID == "" {
		return Verdict{Allow: true}
	}
	if g.store == nil || !g.store.Loaded() {
		return Verdict{Allow: false, Reason: "roster-loading"}
	}
	var entryPtr *RosterEntry
	if uid != "" {
		if e, ok := g.store.Get(uid); ok {
			entryPtr = &e
		}
	}
	d := ResolveServiceRoute(true, entryPtr)
	return Verdict{Allow: d.Serve, Reason: d.Reason}
}

func (g *UpgradeGate) CheckUnmappedIdentity() Verdict {
	if g == nil || g.selfRevisionID == "" {
		return Verdict{Allow: true}
	}
	if g.store == nil || !g.store.Loaded() {
		return Verdict{Allow: false, Reason: "roster-loading"}
	}
	return Verdict{Allow: false, Reason: "identity-unmapped"}
}

func (g *UpgradeGate) CheckRequest(r *http.Request) Verdict {
	if g == nil {
		return Verdict{Allow: true}
	}
	return g.CheckUID(g.resolveUID(r))
}

func (g *UpgradeGate) Refuse(w http.ResponseWriter, verdict Verdict) {
	rev := "legacy"
	retryAfter := 2
	if g != nil {
		if g.selfRevisionID != "" {
			rev = g.selfRevisionID
		}
		retryAfter = g.retryAfter
		g.log(fmt.Sprintf("[roll-roster] refused WS upgrade on %s: %s", rev, verdict.Reason))
	}
	writeUnavailable(w, verdict.Reason, retryAfter)
}

func (g *UpgradeGate) GuardUpgradeRequest(w http.ResponseWriter, r *http.Request) bool {
	if g == nil {
		return false
	}
	v := g.CheckRequest(r)
	if v.Allow {
		return false
	}
	g.Refuse(w, v)
	return true
}

func MMRosterVerdictFor(ctx context.Context, gate *UpgradeGate, mmUserID string, lookupUID func(context.Context, string) (string, bool, error)) (Verdict, error) {
	if gate == nil {
		return Verdict{Allow: true}, nil
	}
	if mmUserID == "" {
		return gate.CheckUID(""), nil
	}
	uid, found, err := lookupUID(ctx, mmUserID)
	if err != nil {
		return Verdict{}, err
	}
	if !found || uid == "" {
		return gate.CheckUnmappedIdentity(), nil
	}
	return gate.CheckUID(uid), nil
}

type BrokerOptions struct {
	BrokerURL      string
	GatewayID      string
	RevisionID     string
	IdleTimeout    time.Duration
	ReconnectDelay time.Duration
	RequestTimeout time.Duration
	Client         *http.Client
	TokenPath      string
	Getenv         func(string) string
}

func isLowerDNSChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isOctogeeAPIServiceHost(host string) bool {
	const prefix = "octogee-api."
	const suffix = ".svc.cluster.local"
	if !strings.HasPrefix(host, prefix) || !strings.HasSuffix(host, suffix) {
		return false
	}
	ns := host[len(prefix) : len(host)-len(suffix)]
	if len(ns) == 0 || !isLowerDNSChar(ns[0]) || !isLowerDNSChar(ns[len(ns)-1]) {
		return false
	}
	for i := 0; i < len(ns); i++ {
		if !isLowerDNSChar(ns[i]) && ns[i] != '-' {
			return false
		}
	}
	return true
}

func TrustedRosterBrokerURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("fleet broker URL must be an absolute http(s) URL")
	}
	host := strings.ToLower(u.Hostname())
	if host != "octogee-api" && !isOctogeeAPIServiceHost(host) && host != "localhost" && host != "127.0.0.1" {
		return "", errors.New("fleet broker URL must target octogee-api or localhost")
	}
	return strings.TrimRight(raw, "/"), nil
}

func ReadBrokerRollRoster(ctx context.Context, opts BrokerOptions) ([]RosterEntry, error) {
	brokerURL, err := TrustedRosterBrokerURL(opts.BrokerURL)
	if err != nil {
		return nil, err
	}
	timeout := opts.RequestTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bodyBytes, _ := json.Marshal(map[string]string{
		"gatewayId":  opts.GatewayID,
		"revisionId": opts.RevisionID,
	})
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	resp, err := auth.InternalFetch(reqCtx, http.MethodPost, brokerURL+"/internal/fleet/assignment-roster", hdr, bodyBytes, auth.InternalFetchOptions{
		Client:    opts.Client,
		TokenPath: opts.TokenPath,
		Timeout:   timeout,
		Getenv:    opts.Getenv,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fleet broker assignment roster returned %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Assignments []struct {
			UID   *string `json:"uid"`
			State *string `json:"state"`
			Epoch *int64  `json:"epoch"`
		} `json:"assignments"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Assignments == nil {
		return nil, errors.New("fleet broker returned malformed assignment roster")
	}
	seen := make(map[string]bool, len(parsed.Assignments))
	entries := make([]RosterEntry, 0, len(parsed.Assignments))
	for _, a := range parsed.Assignments {
		if a.UID == nil || *a.UID == "" || seen[*a.UID] || a.State == nil || !IsAssignmentState(*a.State) || a.Epoch == nil || *a.Epoch < 0 {
			return nil, errors.New("fleet broker returned malformed assignment roster")
		}
		seen[*a.UID] = true
		entries = append(entries, RosterEntry{
			UID:   *a.UID,
			State: AssignmentState(*a.State),
			Epoch: *a.Epoch,
		})
	}
	return entries, nil
}

const (
	defaultWatchIdleTimeout    = 45 * time.Second
	defaultWatchReconnectDelay = time.Second
	watchStreamTimeout         = 24 * time.Hour
	watchFrameLimit            = 4096
)

var errWatchSilent = errors.New("fleet broker assignment watch went silent")

func watchBrokerRollRoster(ctx context.Context, opts BrokerOptions, onDocs func([]RosterEntry)) error {
	brokerURL, err := TrustedRosterBrokerURL(opts.BrokerURL)
	if err != nil {
		return err
	}
	hdr, err := auth.GatewayCredentialHeaders("", opts.Getenv)
	if err != nil {
		return err
	}
	hdr.Set("Content-Type", "application/json")
	bodyBytes, _ := json.Marshal(map[string]string{
		"gatewayId":  opts.GatewayID,
		"revisionId": opts.RevisionID,
	})
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultWatchIdleTimeout
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(idleTimeout, cancel)
	defer idle.Stop()
	streamErr := func(err error) error {
		if ctx.Err() == nil && streamCtx.Err() != nil {
			return errWatchSilent
		}
		return err
	}

	resp, err := auth.InternalFetch(streamCtx, http.MethodPost, brokerURL+"/internal/fleet/assignment-watch", hdr, bodyBytes, auth.InternalFetchOptions{
		Client:    opts.Client,
		TokenPath: opts.TokenPath,
		Timeout:   watchStreamTimeout,
		Getenv:    opts.Getenv,
	})
	if err != nil {
		return streamErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fleet broker assignment watch returned %d", resp.StatusCode)
	}
	read := func() error {
		docs, err := ReadBrokerRollRoster(ctx, opts)
		if err != nil {
			return err
		}
		onDocs(docs)
		return nil
	}
	if err := read(); err != nil {
		return err
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 0, 512), watchFrameLimit)
	for lines.Scan() {
		if lines.Text() == "data: changed" {
			if err := read(); err != nil {
				return err
			}
		}
		idle.Reset(idleTimeout)
	}
	if err := lines.Err(); err != nil {
		return streamErr(err)
	}
	return nil
}

func CreateBrokerSubscription(opts BrokerOptions) SubscribeFunc {
	reconnectDelay := opts.ReconnectDelay
	if reconnectDelay <= 0 {
		reconnectDelay = defaultWatchReconnectDelay
	}
	return func(onDocs func([]RosterEntry), onError func(error)) func() {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for {
				err := watchBrokerRollRoster(ctx, opts, onDocs)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					onError(err)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(reconnectDelay):
				}
			}
		}()
		return cancel
	}
}
