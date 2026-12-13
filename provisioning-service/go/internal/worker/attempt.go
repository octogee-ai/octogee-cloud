package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/giteanaming"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/resources"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const keyPutExpiry = "1 hour"

var chatSteps = []string{"chat-user", "chat-team", "chat-channels", "chat-agent", "user-chat-token"}

type AttemptDependencies struct {
	DB          *store.Database
	Queue       *WorkQueue
	Credentials store.CredentialStore
	Chat        hosts.ChatHost
	Git         hosts.GitHost
	Metrics     *metrics.Metrics
	Log         *logger.Logger
	Heartbeat   time.Duration
}

type snapshotKey struct {
	store.GitKeyRow
	BackingOff bool
	PutExpired bool
}

func (k snapshotKey) putPending() bool {
	return k.PutSequence > k.ObservedPutSequence && !k.PutExpired
}

type attemptSnapshot struct {
	generation int
	spec       types.UserProvisioningSpec
	outputs    types.StoredOutputs
	conditions []types.ProvisioningCondition
	keys       []snapshotKey
}

type failureInfo struct {
	reason  string
	message string
	kind    hosts.HostErrorKind
}

type chatResult struct {
	chat        *failureInfo
	credentials *failureInfo
}

type gitResult struct {
	git  *failureInfo
	keys *failureInfo
}

type stepFailedError struct {
	failure failureInfo
}

func (e *stepFailedError) Error() string {
	return e.failure.message
}

type keyRefusedError struct {
	cause    *hosts.HostError
	reason   string
	repeated bool
}

func (e *keyRefusedError) Error() string {
	return e.cause.Error()
}

type AttemptResult struct {
	State    string
	Attempts int
}

const (
	heldElsewhereMsg = "the key is held under another managed title; it is taken only while its gateway puts it"
	takenLaterMsg    = "another holder of this user took the key later in the same attempt"
)

var mismatchDetails = map[string]string{
	"GitKeyHeldElsewhere":  heldElsewhereMsg,
	"GitKeyNotOnHost":      "the git host holds no key under this holder's title; the service writes the key only when its gateway puts it",
	"GitKeyReplacedOnHost": "the git host holds a different key under this holder's title; the service writes the key only when its gateway puts it",
}

var refusalLogs = map[string]string{
	"GitKeyHeldElsewhere":  "the git host refused the git key; recorded on the key and the rest of the attempt continues",
	"GitKeyNotOnHost":      "the git host does not hold the row's key under its title; recorded on the key and left for its gateway's next put",
	"GitKeyReplacedOnHost": "the git host does not hold the row's key under its title; recorded on the key and left for its gateway's next put",
	"GitNotReady":          "the user's git account does not exist yet; the put key is refused until provisioning creates it",
}

func nextStepMsg(retryAfter *time.Time) string {
	if retryAfter != nil {
		return "next attempt after " + types.FormatISO(*retryAfter)
	}
	return "a later put is processed next"
}

func registeredCondition(k store.GitKeyRow) *types.ProvisioningCondition {
	for i := range k.Conditions {
		if k.Conditions[i].Type == "Registered" {
			return &k.Conditions[i]
		}
	}
	return nil
}

func observedMismatch(k store.GitKeyRow, observed string) *keyRefusedError {
	prev := registeredCondition(k)
	kept := observed
	if observed == "GitKeyNotOnHost" && prev != nil && prev.Status == "False" && prev.Reason == "GitKeyHeldElsewhere" {
		kept = "GitKeyHeldElsewhere"
	}
	repeated := prev != nil && prev.Status == "False" && prev.Reason == kept
	var he *hosts.HostError
	if kept == "GitKeyHeldElsewhere" {
		he = hosts.NewHostErrorWithCode(hosts.HostErrorTerminal, hosts.HostErrorKeyHeldElsewhere, mismatchDetails[kept], nil)
	} else {
		he = hosts.NewHostError(hosts.HostErrorTerminal, mismatchDetails[kept])
	}
	return &keyRefusedError{cause: he, reason: kept, repeated: repeated}
}

func heldElsewhere(present []hosts.AuthorizedGitKey, k store.GitKeyRow) bool {
	wanted := giteanaming.PublicKeyIdentity(k.PublicKey)
	for _, existing := range present {
		if (existing.Holder == nil || *existing.Holder != k.Holder) && giteanaming.PublicKeyIdentity(existing.PublicKey) == wanted {
			return true
		}
	}
	return false
}

func hostMismatch(present []hosts.AuthorizedGitKey, k store.GitKeyRow) string {
	if heldElsewhere(present, k) {
		return "GitKeyHeldElsewhere"
	}
	for _, existing := range present {
		if existing.Holder != nil && *existing.Holder == k.Holder {
			return "GitKeyReplacedOnHost"
		}
	}
	return "GitKeyNotOnHost"
}

func lostKey(present []hosts.AuthorizedGitKey, k store.GitKeyRow) *keyRefusedError {
	reason := hostMismatch(present, k)
	if reason == "GitKeyHeldElsewhere" {
		return &keyRefusedError{
			cause:  hosts.NewHostErrorWithCode(hosts.HostErrorTerminal, hosts.HostErrorKeyHeldElsewhere, takenLaterMsg, nil),
			reason: "GitKeyHeldElsewhere",
		}
	}
	return &keyRefusedError{
		cause:  hosts.NewHostError(hosts.HostErrorTerminal, mismatchDetails[reason]),
		reason: reason,
	}
}

func holdsKey(present []hosts.AuthorizedGitKey, k store.GitKeyRow) bool {
	wanted := giteanaming.PublicKeyIdentity(k.PublicKey)
	for _, existing := range present {
		if existing.Holder != nil && *existing.Holder == k.Holder && giteanaming.PublicKeyIdentity(existing.PublicKey) == wanted {
			return true
		}
	}
	return false
}

func deletionsFirst(keys []snapshotKey) []snapshotKey {
	out := make([]snapshotKey, 0, len(keys))
	for _, k := range keys {
		if k.DeletionRequestedAt != nil {
			out = append(out, k)
		}
	}
	for _, k := range keys {
		if k.DeletionRequestedAt == nil {
			out = append(out, k)
		}
	}
	return out
}

func staleKeys(k store.GitKeyRow) []string {
	seen := make(map[string]struct{})
	var candidates []string
	if k.RegisteredPublicKey != nil {
		seen[*k.RegisteredPublicKey] = struct{}{}
		candidates = append(candidates, *k.RegisteredPublicKey)
	}
	if k.DeletionRequestedAt != nil {
		if _, ok := seen[k.PublicKey]; !ok {
			candidates = append(candidates, k.PublicKey)
		}
		return candidates
	}
	wanted := giteanaming.PublicKeyIdentity(k.PublicKey)
	var out []string
	for _, c := range candidates {
		if giteanaming.PublicKeyIdentity(c) != wanted {
			out = append(out, c)
		}
	}
	return out
}

type keyListing struct {
	attempt *Attempt
	owner   string
	holders []string
	present []hosts.AuthorizedGitKey
	has     bool
	written []string
}

func (l *keyListing) current(ctx context.Context) ([]hosts.AuthorizedGitKey, error) {
	if l.has {
		return l.present, nil
	}
	res, err := callHost(l.attempt, ctx, "git", "listKeys", func() ([]hosts.AuthorizedGitKey, error) {
		return l.attempt.deps.Git.ListKeys(ctx, l.owner, l.holders)
	})
	if err != nil {
		return nil, err
	}
	l.present = res
	l.has = true
	return l.present, nil
}

func (l *keyListing) changed(publicKey string) {
	l.has = false
	l.present = nil
	l.written = append(l.written, giteanaming.PublicKeyIdentity(publicKey))
}

func (l *keyListing) touchedSince(writes int, publicKey string) bool {
	wanted := giteanaming.PublicKeyIdentity(publicKey)
	for _, id := range l.written[writes:] {
		if id == wanted {
			return true
		}
	}
	return false
}

type heldKey struct {
	key    snapshotKey
	hold   string
	writes int
}

type Attempt struct {
	deps        AttemptDependencies
	claim       Claim
	snapshot    attemptSnapshot
	startedAt   time.Time
	stepsMu     sync.Mutex
	steps       []types.ProvisioningStepRecord
	outputsMu   sync.Mutex
	outputs     types.StoredOutputs
	ctx         context.Context
	cancel      context.CancelFunc
	leaseMu     sync.Mutex
	leaseLost   bool
	confirmedAt time.Time
	deadline    *time.Timer
}

func cloneStoredOutputs(in types.StoredOutputs) types.StoredOutputs {
	raw, _ := json.Marshal(in)
	var out types.StoredOutputs
	_ = json.Unmarshal(raw, &out)
	return out
}

func newAttempt(deps AttemptDependencies, claim Claim, snap attemptSnapshot) *Attempt {
	ctx, cancel := context.WithCancel(context.Background())
	return &Attempt{
		deps:        deps,
		claim:       claim,
		snapshot:    snap,
		startedAt:   time.Now().UTC(),
		outputs:     cloneStoredOutputs(snap.outputs),
		ctx:         ctx,
		cancel:      cancel,
		confirmedAt: claim.ClaimedAt,
	}
}

func (a *Attempt) armDeadline() {
	if a.deadline != nil {
		a.deadline.Stop()
	}
	remaining := time.Until(a.confirmedAt.Add(a.deps.Queue.LeaseDuration()))
	if remaining < 0 {
		remaining = 0
	}
	a.deadline = time.AfterFunc(remaining, func() {
		a.leaseMu.Lock()
		alreadyLost := a.leaseLost
		a.leaseMu.Unlock()
		if alreadyLost {
			return
		}
		if a.deps.Log != nil {
			a.deps.Log.Error("provisioning lease ran out without a confirmed heartbeat; attempt stopped", map[string]any{
				"uid":     a.claim.UID,
				"leaseMs": a.deps.Queue.LeaseDuration().Milliseconds(),
			})
		}
		a.loseLease()
	})
}

func (a *Attempt) loseLease() {
	a.leaseMu.Lock()
	a.leaseLost = true
	if a.deadline != nil {
		a.deadline.Stop()
	}
	a.leaseMu.Unlock()
	a.cancel()
}

func (a *Attempt) isLeaseLost() bool {
	a.leaseMu.Lock()
	defer a.leaseMu.Unlock()
	return a.leaseLost
}

func (a *Attempt) leaseConfirmed() bool {
	a.leaseMu.Lock()
	defer a.leaseMu.Unlock()
	return !a.leaseLost && time.Since(a.confirmedAt) < a.deps.Queue.LeaseDuration()
}

func (a *Attempt) beat() {
	sentAt := time.Now()
	held, err := a.deps.Queue.Heartbeat(a.ctx, a.claim.UID, a.claim.LeaseToken)
	if err != nil {
		if a.ctx.Err() == nil && a.deps.Log != nil {
			a.deps.Log.Error("lease heartbeat failed", map[string]any{
				"uid":   a.claim.UID,
				"error": err.Error(),
			})
		}
		return
	}
	if !held {
		a.loseLease()
		return
	}
	a.leaseMu.Lock()
	if !a.leaseLost {
		if sentAt.After(a.confirmedAt) {
			a.confirmedAt = sentAt
		}
		a.armDeadline()
	}
	a.leaseMu.Unlock()
}

func (a *Attempt) leased(body func() (FinishResult, error)) (AttemptResult, error) {
	hb := a.deps.Heartbeat
	if hb <= 0 {
		hb = DefaultHeartbeatInterval
	}
	stopHB := make(chan struct{})
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		ticker := time.NewTicker(hb)
		defer ticker.Stop()
		for {
			select {
			case <-stopHB:
				return
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				a.beat()
			}
		}
	}()

	a.leaseMu.Lock()
	a.armDeadline()
	a.leaseMu.Unlock()

	defer func() {
		close(stopHB)
		a.leaseMu.Lock()
		if a.deadline != nil {
			a.deadline.Stop()
		}
		a.leaseMu.Unlock()
		a.cancel()
		hbWG.Wait()
	}()

	res, err := body()
	if err != nil {
		if errors.Is(err, store.ErrLeaseLost) || a.isLeaseLost() {
			return a.recordLeaseLost(), nil
		}
		return AttemptResult{}, err
	}
	return AttemptResult{State: res.State, Attempts: res.Attempts}, nil
}

func (a *Attempt) run() (AttemptResult, error) {
	return a.leased(func() (FinishResult, error) {
		var (
			chatRes chatResult
			gitRes  gitResult
			chatErr error
			gitErr  error
			wg      sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			chatRes, chatErr = a.chatBranch()
		}()
		go func() {
			defer wg.Done()
			gitRes, gitErr = a.gitBranch()
		}()
		wg.Wait()
		if chatErr != nil {
			return FinishResult{}, chatErr
		}
		if gitErr != nil {
			return FinishResult{}, gitErr
		}
		return a.finish(chatRes, gitRes)
	})
}

func (a *Attempt) runParkedKeys() (AttemptResult, error) {
	return a.leased(func() (FinishResult, error) {
		if err := a.reconcileParkedKeys(); err != nil {
			return FinishResult{}, err
		}
		return a.deps.Queue.FinishParkedKeys(a.ctx, a.claim.UID, a.claim.LeaseToken)
	})
}

func (a *Attempt) saveOutputs() error {
	a.outputsMu.Lock()
	raw, err := json.Marshal(a.outputs)
	a.outputsMu.Unlock()
	if err != nil {
		return err
	}
	return a.deps.Queue.Fenced(a.ctx, a.claim.UID, a.claim.LeaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		_, err = tx.Exec(a.ctx,
			fmt.Sprintf(`UPDATE %s SET outputs = $2, resource_version = $3 WHERE uid = $1`, a.deps.DB.Table("provisionings")),
			a.claim.UID, string(raw), ver,
		)
		return err
	})
}

func callHost[T any](a *Attempt, _ context.Context, host, operation string, call func() (T, error)) (T, error) {
	var zero T
	if !a.leaseConfirmed() {
		return zero, &store.LeaseLostError{UID: a.claim.UID}
	}
	began := time.Now()
	res, err := call()
	elapsed := time.Since(began).Seconds()
	if err != nil {
		a.deps.Metrics.HostCall(host, operation, string(hosts.GetHostErrorKind(err)), elapsed)
		return zero, err
	}
	a.deps.Metrics.HostCall(host, operation, "ok", elapsed)
	return res, nil
}

func (a *Attempt) step(name, reason string, body func() ([]string, error)) error {
	if !a.leaseConfirmed() {
		return &store.LeaseLostError{UID: a.claim.UID}
	}
	began := time.Now()
	warnings, err := body()
	durMs := time.Since(began).Milliseconds()
	if err != nil {
		if errors.Is(err, store.ErrLeaseLost) {
			return err
		}
		if a.isLeaseLost() {
			return &store.LeaseLostError{UID: a.claim.UID}
		}
		kind := hosts.GetHostErrorKind(err)
		failure := failureInfo{reason: reason, message: err.Error(), kind: kind}
		a.stepsMu.Lock()
		a.steps = append(a.steps, types.ProvisioningStepRecord{
			Step:       name,
			Outcome:    "failed",
			Reason:     reason,
			Message:    failure.message,
			DurationMs: durMs,
		})
		a.stepsMu.Unlock()
		if a.deps.Log != nil {
			a.deps.Log.Error("provisioning step failed", map[string]any{
				"uid":        a.claim.UID,
				"generation": a.snapshot.generation,
				"step":       name,
				"reason":     reason,
				"kind":       string(kind),
				"error":      failure.message,
			})
		}
		return &stepFailedError{failure: failure}
	}
	rec := types.ProvisioningStepRecord{
		Step:       name,
		Outcome:    "succeeded",
		DurationMs: durMs,
	}
	if len(warnings) > 0 {
		rec.Message = strings.Join(warnings, "; ")
	}
	a.stepsMu.Lock()
	a.steps = append(a.steps, rec)
	a.stepsMu.Unlock()
	return nil
}

func (a *Attempt) skip(names []string) {
	a.stepsMu.Lock()
	defer a.stepsMu.Unlock()
	for _, name := range names {
		a.steps = append(a.steps, types.ProvisioningStepRecord{
			Step:       name,
			Outcome:    "skipped",
			DurationMs: 0,
		})
	}
}

func (a *Attempt) issueOnce(name string, issue func() (string, error)) error {
	existing, err := a.deps.Credentials.Read(a.ctx, a.claim.UID, name)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	tok, err := issue()
	if err != nil {
		return err
	}
	_, err = a.deps.Credentials.Write(a.ctx, a.claim.UID, name, tok, a.claim.LeaseToken)
	return err
}

func (a *Attempt) ownerFirstName() string {
	first := strings.TrimSpace(a.snapshot.spec.DisplayName.First)
	if first != "" {
		return first
	}
	return a.snapshot.spec.Slug
}

func (a *Attempt) chatBranch() (chatResult, error) {
	completed := 0
	var stepErr error
	if stepErr = a.chatUser(); stepErr == nil {
		completed = 1
		if stepErr = a.chatTeam(); stepErr == nil {
			completed = 2
			if stepErr = a.chatChannels(); stepErr == nil {
				completed = 3
				stepErr = a.chatAgent()
			}
		}
	}
	if stepErr != nil {
		var sf *stepFailedError
		if !errors.As(stepErr, &sf) {
			return chatResult{}, stepErr
		}
		a.skip(chatSteps[completed+1:])
		f := sf.failure
		credFail := failureInfo{reason: "ChatNotReady", message: "", kind: f.kind}
		return chatResult{chat: &f, credentials: &credFail}, nil
	}

	a.outputsMu.Lock()
	userID := a.outputs.Chat.UserID
	a.outputsMu.Unlock()

	err := a.step("user-chat-token", "UserChatTokenFailed", func() ([]string, error) {
		return nil, a.issueOnce("user-chat-token", func() (string, error) {
			return callHost(a, a.ctx, "chat", "issueUserToken", func() (string, error) {
				return a.deps.Chat.IssueUserToken(a.ctx, userID)
			})
		})
	})
	if err != nil {
		var sf *stepFailedError
		if !errors.As(err, &sf) {
			return chatResult{}, err
		}
		f := sf.failure
		return chatResult{credentials: &f}, nil
	}
	return chatResult{}, nil
}

func (a *Attempt) chatUser() error {
	spec := a.snapshot.spec
	return a.step("chat-user", "ChatUserFailed", func() ([]string, error) {
		a.outputsMu.Lock()
		knownUserID := ""
		if a.outputs.Chat != nil {
			knownUserID = a.outputs.Chat.UserID
		}
		a.outputsMu.Unlock()
		type userOut struct {
			id       string
			warnings []string
		}
		res, err := callHost(a, a.ctx, "chat", "ensureUser", func() (userOut, error) {
			id, warnings, err := a.deps.Chat.EnsureUser(a.ctx, hosts.ChatUserInput{
				UID:         a.claim.UID,
				Slug:        spec.Slug,
				Email:       spec.Email,
				DisplayName: spec.DisplayName,
				AvatarURL:   spec.AvatarURL,
				KnownUserID: knownUserID,
			})
			return userOut{id: id, warnings: warnings}, err
		})
		if err != nil {
			return nil, err
		}
		a.outputsMu.Lock()
		if a.outputs.Chat == nil {
			a.outputs.Chat = &types.ChatOutputs{}
		}
		a.outputs.Chat.UserID = res.id
		a.outputsMu.Unlock()
		if err := a.saveOutputs(); err != nil {
			return nil, err
		}
		return res.warnings, nil
	})
}

func (a *Attempt) chatTeam() error {
	return a.step("chat-team", "ChatTeamFailed", func() ([]string, error) {
		a.outputsMu.Lock()
		userID := a.outputs.Chat.UserID
		knownTeamID := a.outputs.Chat.TeamID
		a.outputsMu.Unlock()
		teamID, err := callHost(a, a.ctx, "chat", "ensureTeam", func() (string, error) {
			return a.deps.Chat.EnsureTeam(a.ctx, hosts.ChatTeamInput{
				Slug:        a.snapshot.spec.Slug,
				DisplayName: a.snapshot.spec.Chat.TeamDisplayName,
				UserID:      userID,
				KnownTeamID: knownTeamID,
			})
		})
		if err != nil {
			return nil, err
		}
		a.outputsMu.Lock()
		a.outputs.Chat.TeamID = teamID
		a.outputsMu.Unlock()
		return nil, a.saveOutputs()
	})
}

func (a *Attempt) chatChannels() error {
	return a.step("chat-channels", "ChatChannelsFailed", func() ([]string, error) {
		a.outputsMu.Lock()
		teamID := a.outputs.Chat.TeamID
		userID := a.outputs.Chat.UserID
		knownGeneral := a.outputs.Chat.Channels.General
		knownAgent := a.outputs.Chat.Channels.Agent
		a.outputsMu.Unlock()
		channels, err := callHost(a, a.ctx, "chat", "ensureChannels", func() (types.ChatChannelsOutput, error) {
			return a.deps.Chat.EnsureChannels(a.ctx, hosts.ChatChannelsInput{
				Slug:           a.snapshot.spec.Slug,
				OwnerFirstName: a.ownerFirstName(),
				TeamID:         teamID,
				UserID:         userID,
				AgentChannel:   a.snapshot.spec.Chat.DefaultAgent.Enabled,
				KnownGeneral:   knownGeneral,
				KnownAgent:     knownAgent,
			})
		})
		if err != nil {
			return nil, err
		}
		a.outputsMu.Lock()
		a.outputs.Chat.Channels = channels
		a.outputsMu.Unlock()
		return nil, a.saveOutputs()
	})
}

func (a *Attempt) chatAgent() error {
	if !a.snapshot.spec.Chat.DefaultAgent.Enabled {
		a.skip([]string{"chat-agent"})
		return nil
	}
	return a.step("chat-agent", "ChatAgentFailed", func() ([]string, error) {
		a.outputsMu.Lock()
		teamID := a.outputs.Chat.TeamID
		generalID := a.outputs.Chat.Channels.General
		agentID := a.outputs.Chat.Channels.Agent
		knownBotID := a.outputs.Chat.AgentBotUserID
		a.outputsMu.Unlock()

		existingBotID := a.snapshot.spec.Chat.DefaultAgent.ExistingBotUserID
		if existingBotID != nil && knownBotID != "" && knownBotID != *existingBotID {
			return nil, hosts.NewHostError(hosts.HostErrorTerminal, "recorded agent bot differs from the bot already provisioned for this user")
		}
		botUserID, err := callHost(a, a.ctx, "chat", "ensureAgentBot", func() (string, error) {
			return a.deps.Chat.EnsureAgentBot(a.ctx, hosts.ChatAgentInput{
				Slug:              a.snapshot.spec.Slug,
				OwnerFirstName:    a.ownerFirstName(),
				TeamID:            teamID,
				GeneralChannelID:  generalID,
				AgentChannelID:    agentID,
				KnownBotUserID:    knownBotID,
				ExistingBotUserID: existingBotID,
			})
		})
		if err != nil {
			return nil, err
		}
		a.outputsMu.Lock()
		a.outputs.Chat.AgentBotUserID = botUserID
		a.outputsMu.Unlock()
		if err := a.saveOutputs(); err != nil {
			return nil, err
		}
		return nil, a.issueOnce("agent-chat-token", func() (string, error) {
			return callHost(a, a.ctx, "chat", "issueAgentToken", func() (string, error) {
				return a.deps.Chat.IssueAgentToken(a.ctx, botUserID)
			})
		})
	})
}

func (a *Attempt) gitBranch() (gitResult, error) {
	owner, err := a.gitOwner()
	if err != nil {
		var sf *stepFailedError
		if !errors.As(err, &sf) {
			return gitResult{}, err
		}
		a.skip([]string{"git-repositories", "git-keys"})
		f := sf.failure
		return gitResult{git: &f}, nil
	}
	if err := a.gitRepositories(owner); err != nil {
		var sf *stepFailedError
		if !errors.As(err, &sf) {
			return gitResult{}, err
		}
		a.skip([]string{"git-keys"})
		f := sf.failure
		return gitResult{git: &f}, nil
	}
	if len(a.snapshot.keys) == 0 {
		return gitResult{}, nil
	}
	if err := a.step("git-keys", "GitKeyFailed", func() ([]string, error) {
		return a.reconcileKeys(owner)
	}); err != nil {
		var sf *stepFailedError
		if !errors.As(err, &sf) {
			return gitResult{}, err
		}
		f := sf.failure
		return gitResult{keys: &f}, nil
	}
	return gitResult{}, nil
}

func (a *Attempt) gitOwner() (string, error) {
	err := a.step("git-owner", "GitOwnerFailed", func() ([]string, error) {
		a.outputsMu.Lock()
		knownOwner := ""
		if a.outputs.Git != nil {
			knownOwner = a.outputs.Git.Owner
		}
		a.outputsMu.Unlock()
		owner, err := callHost(a, a.ctx, "git", "ensureOwner", func() (string, error) {
			return a.deps.Git.EnsureOwner(a.ctx, a.snapshot.spec.Slug, knownOwner)
		})
		if err != nil {
			return nil, err
		}
		a.outputsMu.Lock()
		if a.outputs.Git == nil {
			a.outputs.Git = &types.GitOutputs{Repositories: make(map[string]types.GitRepositoryOutput)}
		} else if a.outputs.Git.Repositories == nil {
			a.outputs.Git.Repositories = make(map[string]types.GitRepositoryOutput)
		}
		a.outputs.Git.Owner = owner
		a.outputsMu.Unlock()
		return nil, a.saveOutputs()
	})
	if err != nil {
		return "", err
	}
	a.outputsMu.Lock()
	owner := a.outputs.Git.Owner
	a.outputsMu.Unlock()
	return owner, nil
}

func (a *Attempt) gitRepositories(owner string) error {
	return a.step("git-repositories", "GitRepositoryFailed", func() ([]string, error) {
		kinds := make([]string, 0, len(a.snapshot.spec.Git.Repositories)+1)
		kinds = append(kinds, a.snapshot.spec.Git.Repositories...)
		if a.snapshot.spec.Git.SystemConfigRepository {
			kinds = append(kinds, "system-config")
		}
		type repoResult struct {
			kind string
			repo types.GitRepositoryOutput
			err  error
		}
		results := make([]repoResult, len(kinds))
		var wg sync.WaitGroup
		wg.Add(len(kinds))
		for i, kind := range kinds {
			go func(idx int, k string) {
				defer wg.Done()
				repo, err := callHost(a, a.ctx, "git", "ensureRepository", func() (types.GitRepositoryOutput, error) {
					return a.deps.Git.EnsureRepository(a.ctx, owner, k)
				})
				results[idx] = repoResult{kind: k, repo: repo, err: err}
			}(i, kind)
		}
		wg.Wait()

		var firstErr error
		updated := false
		a.outputsMu.Lock()
		for _, r := range results {
			if r.err == nil {
				a.outputs.Git.Repositories[r.kind] = r.repo
				updated = true
			} else if firstErr == nil {
				firstErr = r.err
			}
		}
		a.outputsMu.Unlock()
		if updated {
			if err := a.saveOutputs(); err != nil {
				return nil, err
			}
		}
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, nil
	})
}

func (a *Attempt) newKeyListing(owner string, keys []snapshotKey) *keyListing {
	holders := make([]string, len(keys))
	for i, k := range keys {
		holders[i] = k.Holder
	}
	return &keyListing{attempt: a, owner: owner, holders: holders}
}

func (a *Attempt) settleHeldKeys(present []hosts.AuthorizedGitKey, held []heldKey) ([]string, error) {
	var refused []string
	for _, entry := range held {
		if holdsKey(present, entry.key.GitKeyRow) {
			if entry.hold != "written" {
				pub := entry.key.PublicKey
				if err := a.writeKeyStatus(entry.key.GitKeyRow, resources.ConditionUpdate{
					Type: "Registered", Status: "True", Reason: "Converged",
				}, &pub); err != nil {
					return nil, err
				}
			}
			continue
		}
		refusal := lostKey(present, entry.key.GitKeyRow)
		if err := a.writeKeyRefusal(entry.key.GitKeyRow, refusal); err != nil {
			return nil, err
		}
		refused = append(refused, fmt.Sprintf("%s: %s", entry.key.Holder, refusal.cause.Error()))
	}
	return refused, nil
}

func unsettled(listing *keyListing, held []heldKey) []heldKey {
	var out []heldKey
	for _, entry := range held {
		if entry.hold != "written" || len(listing.written) > entry.writes {
			out = append(out, entry)
		}
	}
	return out
}

func (a *Attempt) reconcileKeys(owner string) ([]string, error) {
	keys := deletionsFirst(a.snapshot.keys)
	listing := a.newKeyListing(owner, keys)
	if _, err := listing.current(a.ctx); err != nil {
		return nil, err
	}
	var failures []string
	var refused []string
	var held []heldKey
	kind := hosts.HostErrorTransient
	for _, k := range keys {
		hold, err := a.reconcileKey(owner, k, listing)
		if err != nil {
			if errors.Is(err, store.ErrLeaseLost) || a.isLeaseLost() {
				return nil, err
			}
			var kr *keyRefusedError
			if errors.As(err, &kr) {
				if writeErr := a.writeKeyRefusal(k.GitKeyRow, kr); writeErr != nil {
					return nil, writeErr
				}
				refused = append(refused, fmt.Sprintf("%s: %s", k.Holder, kr.cause.Error()))
				continue
			}
			failures = append(failures, fmt.Sprintf("%s: %s", k.Holder, err.Error()))
			if hosts.GetHostErrorKind(err) == hosts.HostErrorTerminal {
				kind = hosts.HostErrorTerminal
			}
			if k.DeletionRequestedAt == nil {
				if writeErr := a.writeKeyStatus(k.GitKeyRow, resources.ConditionUpdate{
					Type: "Registered", Status: "False", Reason: "GitKeyFailed", Message: err.Error(),
				}, k.RegisteredPublicKey); writeErr != nil {
					return nil, writeErr
				}
			}
			continue
		}
		if hold != "" {
			held = append(held, heldKey{key: k, hold: hold, writes: len(listing.written)})
		}
	}
	pending := unsettled(listing, held)
	if len(pending) > 0 {
		present, err := listing.current(a.ctx)
		if err != nil {
			return nil, err
		}
		settledRefused, err := a.settleHeldKeys(present, pending)
		if err != nil {
			return nil, err
		}
		refused = append(refused, settledRefused...)
	}
	if len(failures) > 0 {
		return nil, hosts.NewHostError(kind, strings.Join(failures, "; "))
	}
	return refused, nil
}

func (a *Attempt) reconcileParkedKeys() error {
	var due []snapshotKey
	for _, k := range a.snapshot.keys {
		if k.DeletionRequestedAt == nil || !k.BackingOff {
			due = append(due, k)
		}
	}
	a.outputsMu.Lock()
	var owner string
	if a.outputs.Git != nil {
		owner = a.outputs.Git.Owner
	}
	a.outputsMu.Unlock()
	if owner == "" {
		return a.settleKeysWithoutGitAccount(due)
	}
	keys := deletionsFirst(due)
	listing := a.newKeyListing(owner, keys)
	if _, err := listing.current(a.ctx); err != nil {
		if errors.Is(err, store.ErrLeaseLost) || a.isLeaseLost() {
			return err
		}
		return a.recordParkedListingFailure(keys, err)
	}
	var held []heldKey
	for _, k := range keys {
		hold, err := a.reconcileParkedKey(owner, k, listing)
		if err != nil {
			return err
		}
		if hold != "" {
			held = append(held, heldKey{key: k, hold: hold, writes: len(listing.written)})
		}
	}
	pending := unsettled(listing, held)
	if len(pending) == 0 {
		return nil
	}
	present, err := listing.current(a.ctx)
	if err != nil {
		if errors.Is(err, store.ErrLeaseLost) || a.isLeaseLost() {
			return err
		}
		for _, entry := range pending {
			if entry.hold == "written" {
				continue
			}
			if entry.hold == "observed" && !listing.touchedSince(entry.writes, entry.key.PublicKey) {
				pub := entry.key.PublicKey
				if writeErr := a.writeKeyStatus(entry.key.GitKeyRow, resources.ConditionUpdate{
					Type: "Registered", Status: "True", Reason: "Converged",
				}, &pub); writeErr != nil {
					return writeErr
				}
			} else {
				if writeErr := a.writeParkedKeyFailure(entry.key.GitKeyRow, err); writeErr != nil {
					return writeErr
				}
			}
		}
		if a.deps.Log != nil {
			a.deps.Log.Error("confirming a parked user's git keys on the git host failed; put rows the pass registered or whose key it moved back off, put rows it saw holding their keys are recorded registered, and its other rows are observed on the next pass", map[string]any{
				"uid":   a.claim.UID,
				"error": err.Error(),
			})
		}
		return nil
	}
	_, err = a.settleHeldKeys(present, pending)
	return err
}

func (a *Attempt) settleKeysWithoutGitAccount(keys []snapshotKey) error {
	for _, k := range keys {
		if k.DeletionRequestedAt != nil {
			if err := a.deleteReleasedRow(k.GitKeyRow); err != nil {
				return err
			}
		} else if !k.BackingOff && k.PutSequence > k.ObservedPutSequence {
			err := a.writeKeyRefusal(k.GitKeyRow, &keyRefusedError{
				cause:  hosts.NewHostError(hosts.HostErrorTerminal, "the user's git account does not exist yet; put the key again once provisioning has created it"),
				reason: "GitNotReady",
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Attempt) recordParkedListingFailure(keys []snapshotKey, cause error) error {
	for _, k := range keys {
		if k.BackingOff {
			continue
		}
		if k.DeletionRequestedAt != nil || k.putPending() {
			if err := a.writeParkedKeyFailure(k.GitKeyRow, cause); err != nil {
				return err
			}
		} else {
			if err := a.backOffUnobservedKey(k.GitKeyRow); err != nil {
				return err
			}
		}
	}
	if a.deps.Log != nil {
		a.deps.Log.Error("listing a parked user's git keys failed; its rows back off and are observed again after that", map[string]any{
			"uid":   a.claim.UID,
			"error": cause.Error(),
		})
	}
	return nil
}

func (a *Attempt) reconcileParkedKey(owner string, k snapshotKey, listing *keyListing) (string, error) {
	hold, err := a.reconcileKey(owner, k, listing)
	if err == nil {
		return hold, nil
	}
	if errors.Is(err, store.ErrLeaseLost) || a.isLeaseLost() {
		return "", err
	}
	var kr *keyRefusedError
	if errors.As(err, &kr) {
		return "", a.writeKeyRefusal(k.GitKeyRow, kr)
	}
	return "", a.writeParkedKeyFailure(k.GitKeyRow, err)
}

func (a *Attempt) armKeyBackoff(tx pgx.Tx, k store.GitKeyRow) (*time.Time, error) {
	var retryAfter time.Time
	err := tx.QueryRow(a.ctx,
		fmt.Sprintf(`UPDATE %s SET refusals = refusals + 1,
          retry_after = now() + LEAST($4::double precision * power(2, LEAST(refusals, 20)), $5::double precision) * interval '1 millisecond'
        WHERE uid = $1 AND holder = $2 AND generation = $3 AND put_sequence = $6 RETURNING retry_after`, a.deps.DB.Table("git_keys")),
		a.claim.UID, k.Holder, k.Generation, float64(KeyRefusalBackoff.Milliseconds()), float64(KeyRefusalMaxBackoff.Milliseconds()), k.PutSequence,
	).Scan(&retryAfter)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &retryAfter, nil
}

func (a *Attempt) backOffUnobservedKey(k store.GitKeyRow) error {
	return a.deps.Queue.Fenced(a.ctx, a.claim.UID, a.claim.LeaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		retryAfter, err := a.armKeyBackoff(tx, k)
		if err != nil || retryAfter == nil {
			return err
		}
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		_, err = tx.Exec(a.ctx,
			fmt.Sprintf(`UPDATE %s SET resource_version = $4 WHERE uid = $1 AND holder = $2 AND generation = $3`, a.deps.DB.Table("git_keys")),
			a.claim.UID, k.Holder, k.Generation, ver,
		)
		return err
	})
}

func (a *Attempt) writeParkedKeyFailure(k store.GitKeyRow, cause error) error {
	action, noun := "registering", "registration"
	if k.DeletionRequestedAt != nil {
		action, noun = "releasing", "release"
	}
	return a.deps.Queue.Fenced(a.ctx, a.claim.UID, a.claim.LeaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		retryAfter, err := a.armKeyBackoff(tx, k)
		if err != nil {
			return err
		}
		conds := resources.ApplyConditions(k.Conditions, []resources.ConditionUpdate{{
			Type:    "Registered",
			Status:  "Unknown",
			Reason:  "GitKeyFailed",
			Message: fmt.Sprintf("%s failed: %s; %s", noun, cause.Error(), nextStepMsg(retryAfter)),
		}}, k.Generation, time.Now().UTC())
		condsJSON, err := json.Marshal(conds)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(a.ctx,
			fmt.Sprintf(`UPDATE %s SET conditions = $4, resource_version = $5 WHERE uid = $1 AND holder = $2 AND generation = $3`, a.deps.DB.Table("git_keys")),
			a.claim.UID, k.Holder, k.Generation, string(condsJSON), ver,
		); err != nil {
			return err
		}
		if a.deps.Log != nil {
			var nextAttemptAt any
			if retryAfter != nil {
				nextAttemptAt = types.FormatISO(*retryAfter)
			}
			a.deps.Log.Error(action+" a parked user's git key failed; recorded on the key and retried after backoff", map[string]any{
				"uid":           a.claim.UID,
				"holder":        k.Holder,
				"nextAttemptAt": nextAttemptAt,
				"error":         cause.Error(),
			})
		}
		return nil
	})
}

func (a *Attempt) deleteReleasedRow(k store.GitKeyRow) error {
	return a.deps.Queue.Fenced(a.ctx, a.claim.UID, a.claim.LeaseToken, func(tx pgx.Tx, _ func() (int64, error)) error {
		_, err := tx.Exec(a.ctx,
			fmt.Sprintf(`DELETE FROM %s WHERE uid = $1 AND holder = $2 AND generation = $3 AND deletion_requested_at IS NOT NULL`, a.deps.DB.Table("git_keys")),
			a.claim.UID, k.Holder, k.Generation,
		)
		return err
	})
}

func (a *Attempt) releaseStaleKeys(owner string, k snapshotKey, listing *keyListing) (bool, error) {
	present, err := listing.current(a.ctx)
	if err != nil {
		return false, err
	}
	var stale []string
	for _, pub := range staleKeys(k.GitKeyRow) {
		id := giteanaming.PublicKeyIdentity(pub)
		for _, existing := range present {
			if existing.Holder != nil && *existing.Holder == k.Holder && giteanaming.PublicKeyIdentity(existing.PublicKey) == id {
				stale = append(stale, pub)
				break
			}
		}
	}
	if len(stale) > 0 && k.BackingOff && k.DeletionRequestedAt == nil {
		return true, nil
	}
	for _, pub := range stale {
		listing.changed(pub)
		_, err := callHost(a, a.ctx, "git", "releaseKey", func() (struct{}, error) {
			return struct{}{}, a.deps.Git.ReleaseKey(a.ctx, owner, pub, k.Holder)
		})
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func (a *Attempt) reconcileKey(owner string, k snapshotKey, listing *keyListing) (string, error) {
	put := k.putPending()
	released := k.DeletionRequestedAt != nil
	if k.PutExpired && !released && a.deps.Log != nil {
		a.deps.Log.Warn(fmt.Sprintf("an unobserved git key put expired: nothing put it again for %s, so it is observed without writing the key, like a reconcile without a put", keyPutExpiry), map[string]any{
			"uid":    a.claim.UID,
			"holder": k.Holder,
		})
	}
	if put || released {
		backingOff, err := a.releaseStaleKeys(owner, k, listing)
		if err != nil {
			return "", err
		}
		if backingOff {
			return "", nil
		}
	}
	if released {
		if err := a.deleteReleasedRow(k.GitKeyRow); err != nil {
			return "", err
		}
		return "", nil
	}
	present, err := listing.current(a.ctx)
	if err != nil {
		return "", err
	}
	if holdsKey(present, k.GitKeyRow) {
		if put {
			return "observed", nil
		}
		pub := k.PublicKey
		if err := a.writeKeyStatus(k.GitKeyRow, resources.ConditionUpdate{
			Type: "Registered", Status: "True", Reason: "Converged",
		}, &pub); err != nil {
			return "", err
		}
		return "written", nil
	}
	if k.BackingOff {
		return "", nil
	}
	if !put {
		return "", observedMismatch(k.GitKeyRow, hostMismatch(present, k.GitKeyRow))
	}
	if heldElsewhere(present, k.GitKeyRow) && a.deps.Log != nil {
		a.deps.Log.Info("adopting the identical git key the user's account holds under another managed title, at its gateway's put", map[string]any{
			"uid":    a.claim.UID,
			"holder": k.Holder,
		})
	}
	listing.changed(k.PublicKey)
	_, err = callHost(a, a.ctx, "git", "registerKey", func() (struct{}, error) {
		return struct{}{}, a.deps.Git.RegisterKey(a.ctx, owner, k.PublicKey, k.Holder)
	})
	if err != nil {
		var he *hosts.HostError
		if errors.As(err, &he) && he.Code == hosts.HostErrorKeyHeldElsewhere {
			return "", &keyRefusedError{cause: he, reason: "GitKeyHeldElsewhere"}
		}
		return "", err
	}
	return "confirm", nil
}

func (a *Attempt) writeKeyRefusal(k store.GitKeyRow, refusal *keyRefusedError) error {
	return a.deps.Queue.Fenced(a.ctx, a.claim.UID, a.claim.LeaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		retryAfter, err := a.armKeyBackoff(tx, k)
		if err != nil {
			return err
		}
		conds := resources.ApplyConditions(k.Conditions, []resources.ConditionUpdate{{
			Type:    "Registered",
			Status:  "False",
			Reason:  refusal.reason,
			Message: fmt.Sprintf("%s; %s", refusal.cause.Error(), nextStepMsg(retryAfter)),
		}}, k.Generation, time.Now().UTC())
		condsJSON, err := json.Marshal(conds)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(a.ctx,
			fmt.Sprintf(`UPDATE %s SET conditions = $4, observed_generation = $3, resource_version = $5,
            observed_put_sequence = GREATEST(observed_put_sequence, $6)
          WHERE uid = $1 AND holder = $2 AND generation = $3`, a.deps.DB.Table("git_keys")),
			a.claim.UID, k.Holder, k.Generation, string(condsJSON), ver, k.PutSequence,
		); err != nil {
			return err
		}
		if a.deps.Log != nil {
			var nextAttemptAt any
			if retryAfter != nil {
				nextAttemptAt = types.FormatISO(*retryAfter)
			}
			fields := map[string]any{
				"uid":           a.claim.UID,
				"holder":        k.Holder,
				"reason":        refusal.reason,
				"nextAttemptAt": nextAttemptAt,
				"error":         refusal.cause.Error(),
			}
			mismatch := refusal.reason == "GitKeyNotOnHost" || refusal.reason == "GitKeyReplacedOnHost"
			if mismatch && !refusal.repeated {
				a.deps.Log.Warn(refusalLogs[refusal.reason], fields)
			} else {
				a.deps.Log.Error(refusalLogs[refusal.reason], fields)
			}
		}
		return nil
	})
}

func (a *Attempt) writeKeyStatus(k store.GitKeyRow, update resources.ConditionUpdate, registered *string) error {
	return a.deps.Queue.Fenced(a.ctx, a.claim.UID, a.claim.LeaseToken, func(tx pgx.Tx, bumpVersion func() (int64, error)) error {
		conds := resources.ApplyConditions(k.Conditions, []resources.ConditionUpdate{update}, k.Generation, time.Now().UTC())
		condsJSON, err := json.Marshal(conds)
		if err != nil {
			return err
		}
		ver, err := bumpVersion()
		if err != nil {
			return err
		}
		if update.Status == "True" {
			_, err = tx.Exec(a.ctx,
				fmt.Sprintf(`UPDATE %s SET conditions = $4, observed_generation = $3, registered_public_key = $5, resource_version = $6,
            refusals = 0, retry_after = NULL, observed_put_sequence = GREATEST(observed_put_sequence, $7)
          WHERE uid = $1 AND holder = $2 AND generation = $3`, a.deps.DB.Table("git_keys")),
				a.claim.UID, k.Holder, k.Generation, string(condsJSON), registered, ver, k.PutSequence,
			)
			return err
		}
		_, err = tx.Exec(a.ctx,
			fmt.Sprintf(`UPDATE %s SET conditions = $4, observed_generation = $3, registered_public_key = $5, resource_version = $6
          WHERE uid = $1 AND holder = $2 AND generation = $3`, a.deps.DB.Table("git_keys")),
			a.claim.UID, k.Holder, k.Generation, string(condsJSON), registered, ver,
		)
		return err
	})
}

func readinessUpdate(failure *failureInfo, condType string) resources.ConditionUpdate {
	if failure != nil {
		return resources.ConditionUpdate{Type: condType, Status: "False", Reason: failure.reason, Message: failure.message}
	}
	return resources.ConditionUpdate{Type: condType, Status: "True", Reason: "Converged"}
}

func readyConditionUpdate(chat chatResult, git gitResult) resources.ConditionUpdate {
	if chat.chat != nil {
		return resources.ConditionUpdate{Type: "Ready", Status: "False", Reason: "ChatNotReady"}
	}
	if git.git != nil {
		return resources.ConditionUpdate{Type: "Ready", Status: "False", Reason: "GitNotReady"}
	}
	if chat.credentials != nil {
		return resources.ConditionUpdate{Type: "Ready", Status: "False", Reason: "CredentialsNotIssued"}
	}
	return resources.ConditionUpdate{Type: "Ready", Status: "True", Reason: "Converged"}
}

func (a *Attempt) finish(chat chatResult, git gitResult) (FinishResult, error) {
	uid := a.claim.UID
	gen := a.snapshot.generation
	updates := []resources.ConditionUpdate{
		readinessUpdate(chat.chat, "ChatReady"),
		readinessUpdate(git.git, "GitReady"),
		readinessUpdate(chat.credentials, "CredentialsIssued"),
		readyConditionUpdate(chat, git),
	}
	var failures []failureInfo
	if chat.chat != nil {
		failures = append(failures, *chat.chat)
	} else if chat.credentials != nil {
		failures = append(failures, *chat.credentials)
	}
	if git.git != nil {
		failures = append(failures, *git.git)
	}
	if git.keys != nil {
		failures = append(failures, *git.keys)
	}

	var outcome AttemptOutcome
	var firstReason string
	if len(failures) == 0 {
		outcome = AttemptOutcome{Succeeded: true}
		firstReason = "Converged"
	} else {
		firstReason = failures[0].reason
		kind := hosts.HostErrorTransient
		msgs := make([]string, len(failures))
		for i, f := range failures {
			if f.kind == hosts.HostErrorTerminal {
				kind = hosts.HostErrorTerminal
			}
			msgs[i] = f.message
		}
		outcome = AttemptOutcome{
			Succeeded: false,
			ErrorKind: kind,
			Reason:    firstReason,
			Message:   strings.Join(msgs, "; "),
		}
	}

	finishedAt := time.Now().UTC()
	a.stepsMu.Lock()
	stepsCopy := make([]types.ProvisioningStepRecord, len(a.steps))
	copy(stepsCopy, a.steps)
	a.stepsMu.Unlock()

	attemptReason := ""
	if len(failures) > 0 {
		attemptReason = firstReason
	}
	res, err := a.deps.Queue.Finish(a.ctx, uid, a.claim.LeaseToken, FinishInput{
		Generation: gen,
		Conditions: resources.ApplyConditions(a.snapshot.conditions, updates, gen, finishedAt),
		Attempt: FinishAttemptRecord{
			Generation: gen,
			StartedAt:  a.startedAt,
			FinishedAt: finishedAt,
			Reason:     attemptReason,
			Steps:      stepsCopy,
		},
		Outcome: outcome,
	})
	if err != nil {
		return FinishResult{}, err
	}

	metricOutcome := "succeeded"
	if res.State == "parked" {
		metricOutcome = "parked"
	} else if len(failures) > 0 {
		metricOutcome = "failed"
	}
	a.deps.Metrics.Attempt(metricOutcome, firstReason)
	if a.deps.Log != nil {
		stepSummaries := make([]map[string]any, len(stepsCopy))
		for i, rec := range stepsCopy {
			stepSummaries[i] = map[string]any{
				"step":       rec.Step,
				"outcome":    rec.Outcome,
				"durationMs": rec.DurationMs,
			}
		}
		a.deps.Log.Info("provisioning attempt finished", map[string]any{
			"uid":        uid,
			"generation": gen,
			"state":      res.State,
			"attempts":   res.Attempts,
			"reason":     firstReason,
			"durationMs": finishedAt.Sub(a.startedAt).Milliseconds(),
			"steps":      stepSummaries,
		})
		if res.State == "parked" {
			a.deps.Log.Error("provisioning work parked", map[string]any{
				"uid":        uid,
				"generation": gen,
				"reason":     firstReason,
				"attempts":   res.Attempts,
			})
		}
	}
	return res, nil
}

func (a *Attempt) recordLeaseLost() AttemptResult {
	finishedAt := time.Now().UTC()
	if a.deps.Log != nil {
		a.deps.Log.Error("provisioning lease lost; attempt stopped", map[string]any{
			"uid":        a.claim.UID,
			"generation": a.snapshot.generation,
		})
	}
	a.deps.Metrics.Attempt("lease-lost", "LeaseLost")
	a.stepsMu.Lock()
	stepsCopy := make([]types.ProvisioningStepRecord, len(a.steps))
	copy(stepsCopy, a.steps)
	a.stepsMu.Unlock()

	recCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.deps.Queue.RecordLeaseLost(recCtx, a.claim.UID, FinishAttemptRecord{
		Generation: a.snapshot.generation,
		StartedAt:  a.startedAt,
		FinishedAt: finishedAt,
		Steps:      stepsCopy,
	}); err != nil && a.deps.Log != nil {
		a.deps.Log.Error("recording a lost lease failed", map[string]any{
			"uid":   a.claim.UID,
			"error": err.Error(),
		})
	}
	return AttemptResult{State: "lease-lost"}
}

func RunAttempt(deps AttemptDependencies, claim Claim) (AttemptResult, error) {
	t := deps.DB.Table
	ctx := context.Background()
	var (
		generation int
		specRaw    []byte
		outputsRaw []byte
		condsRaw   []byte
	)
	err := deps.DB.Pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT generation, spec, outputs, conditions FROM %s WHERE uid = $1`, t("provisionings")),
		claim.UID,
	).Scan(&generation, &specRaw, &outputsRaw, &condsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return AttemptResult{State: "gone"}, nil
	}
	if err != nil {
		return AttemptResult{}, err
	}

	var spec types.UserProvisioningSpec
	if err := json.Unmarshal(specRaw, &spec); err != nil {
		return AttemptResult{}, err
	}
	var outputs types.StoredOutputs
	if err := json.Unmarshal(outputsRaw, &outputs); err != nil {
		return AttemptResult{}, err
	}
	var conds []types.ProvisioningCondition
	if err := json.Unmarshal(condsRaw, &conds); err != nil {
		return AttemptResult{}, err
	}

	rows, err := deps.DB.Pool.Query(ctx,
		fmt.Sprintf(`SELECT uid, gateway_id, generation, resource_version, public_key, registered_public_key, deletion_requested_at, observed_generation, conditions, refusals, retry_after, holder, put_sequence, observed_put_sequence, last_put_at,
        (retry_after IS NOT NULL AND retry_after > now()) AS backing_off,
        (put_sequence > observed_put_sequence AND last_put_at < now() - $2::interval) AS put_expired
      FROM %s WHERE uid = $1 ORDER BY last_put_at, holder`, t("git_keys")),
		claim.UID, keyPutExpiry,
	)
	if err != nil {
		return AttemptResult{}, err
	}
	defer rows.Close()

	var keys []snapshotKey
	for rows.Next() {
		var k snapshotKey
		var kCondsRaw []byte
		if err := rows.Scan(
			&k.UID, &k.GatewayID, &k.Generation, &k.ResourceVersion,
			&k.PublicKey, &k.RegisteredPublicKey, &k.DeletionRequestedAt,
			&k.ObservedGeneration, &kCondsRaw, &k.Refusals, &k.RetryAfter,
			&k.Holder, &k.PutSequence, &k.ObservedPutSequence, &k.LastPutAt,
			&k.BackingOff, &k.PutExpired,
		); err != nil {
			return AttemptResult{}, err
		}
		if err := json.Unmarshal(kCondsRaw, &k.Conditions); err != nil {
			return AttemptResult{}, err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return AttemptResult{}, err
	}

	attempt := newAttempt(deps, claim, attemptSnapshot{
		generation: generation,
		spec:       spec,
		outputs:    outputs,
		conditions: conds,
		keys:       keys,
	})
	if claim.KeysOnly {
		return attempt.runParkedKeys()
	}
	return attempt.run()
}
