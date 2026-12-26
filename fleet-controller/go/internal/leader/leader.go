package leader

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const (
	DefaultLeaseName            = "glm-controller-leader"
	DefaultLeaseDurationSeconds = 15
	DefaultRenewDeadlineSeconds = 10
	DefaultRetryPeriodMs        = 2000
	LeaderPodLabelKey           = "octogee.ai/leader"
	LeaderPodLabelValue         = "true"
	podLabelPatchTimeout        = 3 * time.Second
	microTimeFormat             = "2006-01-02T15:04:05.000000Z"
)

type LeaseSpec struct {
	HolderIdentity       string `json:"holderIdentity,omitempty"`
	LeaseDurationSeconds int    `json:"leaseDurationSeconds,omitempty"`
	AcquireTime          string `json:"acquireTime,omitempty"`
	RenewTime            string `json:"renewTime,omitempty"`
	LeaseTransitions     int    `json:"leaseTransitions"`
}

type LeaseMetadata struct {
	Name            string `json:"name"`
	Namespace       string `json:"namespace"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

type Lease struct {
	APIVersion string        `json:"apiVersion"`
	Kind       string        `json:"kind"`
	Metadata   LeaseMetadata `json:"metadata"`
	Spec       LeaseSpec     `json:"spec"`
}

type Config struct {
	Enabled              bool
	Namespace            string
	LeaseName            string
	Identity             string
	PodName              string
	LeaseDurationSeconds int
	RenewDeadlineSeconds int
	RetryPeriod          time.Duration
}

type Status struct {
	IsLeader       bool   `json:"isLeader"`
	Identity       string `json:"identity"`
	HolderIdentity string `json:"holderIdentity"`
	LeaseName      string `json:"leaseName"`
	Transitions    int    `json:"transitions"`
}

type ElectorDeps struct {
	Client               *kube.Client
	Namespace            string
	LeaseName            string
	Identity             string
	PodName              string
	LeaseDurationSeconds int
	RenewDeadlineSeconds int
	RetryPeriod          time.Duration
	Now                  func() time.Time
	Log                  func(string)
	OnStartedLeading     func(ctx context.Context)
	OnStoppedLeading     func()
}

func randomHex4() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(b[:])
}

func parsePositiveInt(raw string, fallback int) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func ConfigFromEnv(env map[string]string, namespace string) Config {
	enabled := env["LEADER_ELECTION_ENABLED"] != "false"
	podName := strings.TrimSpace(env["POD_NAME"])
	identity := podName
	if identity == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			host = "controller"
		}
		identity = host + "-" + randomHex4()
	}
	leaseName := strings.TrimSpace(env["LEADER_ELECTION_LEASE_NAME"])
	if leaseName == "" {
		leaseName = DefaultLeaseName
	}
	retryMs := parsePositiveInt(env["LEADER_ELECTION_RETRY_PERIOD_MS"], DefaultRetryPeriodMs)
	return Config{
		Enabled:              enabled,
		Namespace:            namespace,
		LeaseName:            leaseName,
		Identity:             identity,
		PodName:              podName,
		LeaseDurationSeconds: parsePositiveInt(env["LEADER_ELECTION_LEASE_DURATION_SECONDS"], DefaultLeaseDurationSeconds),
		RenewDeadlineSeconds: parsePositiveInt(env["LEADER_ELECTION_RENEW_DEADLINE_SECONDS"], DefaultRenewDeadlineSeconds),
		RetryPeriod:          time.Duration(retryMs) * time.Millisecond,
	}
}

func formatMicroTime(t time.Time) string {
	return t.UTC().Format(microTimeFormat)
}

func parseMicroTime(raw string) (time.Time, bool) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed, true
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed, true
	}
	return time.Time{}, false
}

func leaseCollectionPath(namespace string) string {
	if namespace == "" {
		namespace = "default"
	}
	return "/apis/coordination.k8s.io/v1/namespaces/" + url.PathEscape(namespace) + "/leases"
}

func leaseObjectPath(namespace, leaseName string) string {
	return leaseCollectionPath(namespace) + "/" + url.PathEscape(leaseName)
}

func podObjectPath(namespace, podName string) string {
	return "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/" + url.PathEscape(podName)
}

// isValidPodName validates a Kubernetes Pod metadata.name against the RFC 1123
// DNS subdomain rules (lowercase alphanumeric, '-', '.', max 253 chars, each
// label 1..63 chars starting and ending with alphanumeric).
func isValidPodName(name string) bool {
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isLowerAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
			if !isLowerAlnum && c != '-' {
				return false
			}
			if (i == 0 || i == len(label)-1) && c == '-' {
				return false
			}
		}
	}
	return true
}

type podLabelPatch struct {
	Metadata podLabelPatchMetadata `json:"metadata"`
}

type podLabelPatchMetadata struct {
	Labels map[string]*string `json:"labels"`
}

func newLeaderPodLabelPatch(leader bool) podLabelPatch {
	var value *string
	if leader {
		v := LeaderPodLabelValue
		value = &v
	}
	return podLabelPatch{
		Metadata: podLabelPatchMetadata{
			Labels: map[string]*string{
				LeaderPodLabelKey: value,
			},
		},
	}
}

type Elector struct {
	deps                 ElectorDeps
	leaseDurationSeconds int
	renewDeadlineSeconds int
	retryPeriod          time.Duration
	now                  func() time.Time
	collectionPath       string
	objectPath           string
	podNamespace         string
	podName              string
	podObjectPath        string

	// tickMu serializes claim, renew and step-down, including manual RunOnce
	// calls. mu must stay available for Status and cancellation during I/O.
	tickMu              sync.Mutex
	mu                  sync.Mutex
	started             bool
	stopped             bool
	isLeader            bool
	podLabelSet         bool
	leadershipTerm      int
	holderIdentity      string
	transitions         int
	currentLease        *Lease
	lastWritten         *Lease
	startupDone         chan struct{}
	stopDone            chan struct{}
	stopErr             error
	lastRenewedAt       time.Time
	observedFingerprint string
	observedAt          time.Time
	leadershipCtx       context.Context
	leadershipCancel    context.CancelFunc
	stopCh              chan struct{}
	doneCh              chan struct{}
}

func NewElector(deps ElectorDeps) *Elector {
	rawNamespace := strings.TrimSpace(deps.Namespace)
	podName := strings.TrimSpace(deps.PodName)
	if podName == "" {
		podName = strings.TrimSpace(deps.Identity)
	}
	var podPath string
	if deps.Client != nil && rawNamespace != "" && isValidPodName(podName) {
		podPath = podObjectPath(rawNamespace, podName)
	}
	if deps.LeaseName == "" {
		deps.LeaseName = DefaultLeaseName
	}
	if deps.Namespace == "" {
		deps.Namespace = "default"
	}
	if deps.LeaseDurationSeconds <= 0 {
		deps.LeaseDurationSeconds = DefaultLeaseDurationSeconds
	}
	if deps.RenewDeadlineSeconds <= 0 {
		deps.RenewDeadlineSeconds = DefaultRenewDeadlineSeconds
	}
	if deps.RetryPeriod <= 0 {
		deps.RetryPeriod = DefaultRetryPeriodMs * time.Millisecond
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Log == nil {
		deps.Log = func(string) {}
	}
	return &Elector{
		deps:                 deps,
		leaseDurationSeconds: deps.LeaseDurationSeconds,
		renewDeadlineSeconds: deps.RenewDeadlineSeconds,
		retryPeriod:          deps.RetryPeriod,
		now:                  deps.Now,
		collectionPath:       leaseCollectionPath(deps.Namespace),
		objectPath:           leaseObjectPath(deps.Namespace, deps.LeaseName),
		podNamespace:         rawNamespace,
		podName:              podName,
		podObjectPath:        podPath,
		stopCh:               make(chan struct{}),
		stopDone:             make(chan struct{}),
		doneCh:               make(chan struct{}),
	}
}

func (e *Elector) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	return Status{
		IsLeader:       e.isLeader && !e.stopped,
		Identity:       e.deps.Identity,
		HolderIdentity: e.holderIdentity,
		LeaseName:      e.deps.LeaseName,
		Transitions:    e.transitions,
	}
}

func (e *Elector) Start(ctx context.Context) {
	e.mu.Lock()
	if e.started || e.stopped {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.mu.Unlock()
	go e.run(ctx)
}

// Stop initiates a single drain. Each caller may independently stop waiting,
// but no caller can cancel the drain or observe success before release.
func (e *Elector) Stop(ctx context.Context) error {
	e.mu.Lock()
	if !e.stopped {
		e.stopped = true
		close(e.stopCh)
		if e.leadershipCancel != nil {
			e.leadershipCancel()
		}
		go e.finishStop(e.started)
	}
	e.mu.Unlock()
	select {
	case <-e.stopDone:
		return e.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Elector) finishStop(started bool) {
	if started {
		<-e.doneCh
	}
	e.tickMu.Lock()
	e.stepDown(context.Background(), "controller shutting down")
	lease := e.lastWritten
	e.tickMu.Unlock()

	// Only release a version we successfully wrote. A GET (even with
	// the same holder identity) does not establish ownership.
	if lease != nil && lease.Spec.HolderIdentity == e.deps.Identity {
		e.stopErr = e.release(lease)
		if e.stopErr != nil {
			e.deps.Log(fmt.Sprintf("[leader-election] lease release failed lease=%s: %v", e.deps.LeaseName, e.stopErr))
		}
	}
	close(e.stopDone)
}

func (e *Elector) release(lease *Lease) error {
	if lease.Metadata.ResourceVersion == "" {
		return fmt.Errorf("cannot release lease without resourceVersion")
	}
	released := e.buildLeasePayload(formatMicroTime(e.now()), lease.Metadata.ResourceVersion, lease.Spec.AcquireTime, lease.Spec.LeaseTransitions, "")
	released.Spec.LeaseDurationSeconds = 1
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var saved Lease
	if err := e.deps.Client.Replace(ctx, e.objectPath, released, &saved); err != nil {
		return err
	}
	e.mu.Lock()
	e.holderIdentity = saved.Spec.HolderIdentity
	e.mu.Unlock()
	return nil
}

func (e *Elector) buildLeasePayload(microNow, resourceVersion, acquireTime string, transitions int, holder string) Lease {
	if acquireTime == "" {
		acquireTime = microNow
	}
	return Lease{
		APIVersion: "coordination.k8s.io/v1",
		Kind:       "Lease",
		Metadata: LeaseMetadata{
			Name:            e.deps.LeaseName,
			Namespace:       e.deps.Namespace,
			ResourceVersion: resourceVersion,
		},
		Spec: LeaseSpec{
			HolderIdentity:       holder,
			LeaseDurationSeconds: e.leaseDurationSeconds,
			AcquireTime:          acquireTime,
			RenewTime:            microNow,
			LeaseTransitions:     transitions,
		},
	}
}

func (e *Elector) run(ctx context.Context) {
	defer close(e.doneCh)
	defer func() {
		e.tickMu.Lock()
		defer e.tickMu.Unlock()
		e.stepDown(ctx, "controller context closed")
	}()
	e.tickMu.Lock()
	e.mu.Lock()
	shouldClearOnStartup := !e.stopped && !e.isLeader && ctx.Err() == nil
	e.mu.Unlock()
	if shouldClearOnStartup {
		e.clearLeaderPodLabel(ctx)
	}
	e.tickMu.Unlock()
	for {
		e.mu.Lock()
		stopped := e.stopped
		e.mu.Unlock()
		if stopped || ctx.Err() != nil {
			return
		}
		e.RunOnce(ctx)
		timer := time.NewTimer(e.retryPeriod)
		select {
		case <-e.stopCh:
			timer.Stop()
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			e.checkDeadline()
		}
	}
}

func (e *Elector) checkDeadline() {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	e.mu.Lock()
	expired := e.isLeader && !e.stopped && !e.now().Before(e.lastRenewedAt.Add(time.Duration(e.renewDeadlineSeconds)*time.Second))
	e.mu.Unlock()
	if expired {
		e.stepDown(context.Background(), fmt.Sprintf("lease renewal deadline (%ds) exceeded", e.renewDeadlineSeconds))
	}
}

func (e *Elector) RunOnce(ctx context.Context) {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return
	}
	leading := e.isLeader
	e.mu.Unlock()

	var err error
	if leading {
		err = e.tryRenew(ctx)
	} else {
		err = e.tryAcquire(ctx)
	}
	if err != nil {
		e.mu.Lock()
		stopped := e.stopped
		isLeader := e.isLeader
		lastRenewed := e.lastRenewedAt
		e.mu.Unlock()
		if stopped {
			return
		}
		e.deps.Log(fmt.Sprintf("[leader-election] tick error lease=%s: %s", e.deps.LeaseName, err.Error()))
		if isLeader && !e.now().Before(lastRenewed.Add(time.Duration(e.renewDeadlineSeconds)*time.Second)) {
			e.stepDown(ctx, fmt.Sprintf("lease renewal deadline (%ds) exceeded", e.renewDeadlineSeconds))
		}
	}
}

func (e *Elector) tryAcquire(ctx context.Context) error {
	now := e.now()
	var existing Lease
	found, err := e.deps.Client.Get(ctx, e.objectPath, &existing)
	if err != nil {
		return err
	}
	e.mu.Lock()
	stopped := e.stopped
	if stopped {
		e.mu.Unlock()
		return nil
	}
	var existingPtr *Lease
	if found {
		existingPtr = &existing
		e.recordObservationLocked(existing, now)
		if !e.isLeaseExpiredLocked(existing, now) {
			e.mu.Unlock()
			return nil
		}
	}
	e.mu.Unlock()

	microNow := formatMicroTime(now)
	if existingPtr == nil {
		candidate := e.buildLeasePayload(microNow, "", microNow, 0, e.deps.Identity)
		var created Lease
		if err := e.deps.Client.Create(ctx, e.collectionPath, candidate, &created); err != nil {
			if kube.IsConflictError(err) {
				return nil
			}
			return err
		}
		e.lastWritten = &created
		e.enterLeadership(ctx, &created, now)
		return nil
	}

	sameHolder := existingPtr.Spec.HolderIdentity == e.deps.Identity
	transitions := existingPtr.Spec.LeaseTransitions
	acquireTime := microNow
	if sameHolder && existingPtr.Spec.AcquireTime != "" {
		acquireTime = existingPtr.Spec.AcquireTime
	} else if !sameHolder {
		transitions++
	}
	updated := e.buildLeasePayload(microNow, existingPtr.Metadata.ResourceVersion, acquireTime, transitions, e.deps.Identity)
	var saved Lease
	if err := e.deps.Client.Replace(ctx, e.objectPath, updated, &saved); err != nil {
		if kube.IsConflictError(err) {
			return nil
		}
		return err
	}
	e.lastWritten = &saved
	e.enterLeadership(ctx, &saved, now)
	return nil
}

func (e *Elector) tryRenew(ctx context.Context) error {
	now := e.now()
	e.mu.Lock()
	deadlineAt := e.lastRenewedAt.Add(time.Duration(e.renewDeadlineSeconds) * time.Second)
	remaining := deadlineAt.Sub(now)
	term := e.leadershipTerm
	active := e.currentLease
	e.mu.Unlock()

	if remaining <= 0 {
		e.stepDown(ctx, fmt.Sprintf("lease renewal deadline (%ds) exceeded", e.renewDeadlineSeconds))
		return nil
	}

	renewCtx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()

	if active == nil {
		var fetched Lease
		found, err := e.deps.Client.Get(renewCtx, e.objectPath, &fetched)
		if err != nil {
			return e.handleRenewError(ctx, term, deadlineAt, err)
		}
		if found {
			active = &fetched
		}
	}
	if !e.sameLeaderTerm(term) {
		return nil
	}
	if active == nil || active.Spec.HolderIdentity != e.deps.Identity {
		holder := ""
		if active != nil {
			holder = active.Spec.HolderIdentity
		}
		e.mu.Lock()
		e.holderIdentity = holder
		e.mu.Unlock()
		if holder == "" {
			holder = "none"
		}
		e.stepDown(ctx, "lease holder changed to "+holder)
		return nil
	}

	microNow := formatMicroTime(now)
	acquireTime := active.Spec.AcquireTime
	if acquireTime == "" {
		acquireTime = microNow
	}
	payload := e.buildLeasePayload(microNow, active.Metadata.ResourceVersion, acquireTime, active.Spec.LeaseTransitions, e.deps.Identity)
	var saved Lease
	if err := e.deps.Client.Replace(renewCtx, e.objectPath, payload, &saved); err != nil {
		return e.handleRenewError(ctx, term, deadlineAt, err)
	}
	// Stop may have canceled leadership while Kubernetes committed the PUT.
	e.lastWritten = &saved
	if !e.sameLeaderTerm(term) {
		return nil
	}
	if !e.now().Before(deadlineAt) {
		e.stepDown(ctx, fmt.Sprintf("lease renewal deadline (%ds) exceeded", e.renewDeadlineSeconds))
		return nil
	}
	e.enterLeadership(ctx, &saved, now)
	return nil
}

func (e *Elector) handleRenewError(ctx context.Context, term int, deadlineAt time.Time, err error) error {
	if !e.sameLeaderTerm(term) {
		return nil
	}
	if kube.IsConflictError(err) || kube.IsNotFoundError(err) {
		var fresh Lease
		found, getErr := e.deps.Client.Get(ctx, e.objectPath, &fresh)
		if getErr == nil {
			if !found || fresh.Spec.HolderIdentity != e.deps.Identity {
				holder := ""
				var nextLease *Lease
				if found {
					holder = fresh.Spec.HolderIdentity
					nextLease = &fresh
				}
				e.mu.Lock()
				e.holderIdentity = holder
				e.currentLease = nextLease
				e.lastWritten = nil
				e.mu.Unlock()
				label := holder
				if label == "" {
					label = "none"
				}
				e.stepDown(ctx, "lease taken over by "+label)
				return nil
			}
			e.mu.Lock()
			e.currentLease = &fresh
			e.mu.Unlock()
		}
	}
	if !e.now().Before(deadlineAt) {
		e.stepDown(ctx, fmt.Sprintf("lease renewal failed past deadline: %s", err.Error()))
		return nil
	}
	return err
}

func (e *Elector) sameLeaderTerm(term int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.stopped && e.isLeader && e.leadershipTerm == term
}

func (e *Elector) recordObservationLocked(lease Lease, observedNow time.Time) {
	e.currentLease = &lease
	if lease.Spec.HolderIdentity != e.deps.Identity {
		e.lastWritten = nil
	}
	e.holderIdentity = lease.Spec.HolderIdentity
	e.transitions = lease.Spec.LeaseTransitions
	fp := fmt.Sprintf("%s|%s|%d", lease.Spec.HolderIdentity, lease.Spec.RenewTime, lease.Spec.LeaseTransitions)
	if fp != e.observedFingerprint {
		e.observedFingerprint = fp
		e.observedAt = observedNow
	}
}

func (e *Elector) isLeaseExpiredLocked(lease Lease, now time.Time) bool {
	holder := lease.Spec.HolderIdentity
	if holder == "" || holder == e.deps.Identity {
		return true
	}
	durSec := lease.Spec.LeaseDurationSeconds
	if durSec <= 0 {
		durSec = e.leaseDurationSeconds
	}
	dur := time.Duration(durSec) * time.Second
	if !now.Before(e.observedAt.Add(dur)) {
		return true
	}
	if renewTime, ok := parseMicroTime(lease.Spec.RenewTime); ok {
		if !now.Before(renewTime.Add(dur)) {
			return true
		}
	}
	return false
}

func (e *Elector) setLeaderPodLabel(ctx, leaderCtx context.Context, term int) {
	if e.deps.Client == nil || e.podObjectPath == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	patchCtx, cancel := context.WithTimeout(ctx, podLabelPatchTimeout)
	defer cancel()
	if leaderCtx != nil {
		stopWatch := context.AfterFunc(leaderCtx, cancel)
		defer stopWatch()
	}
	if err := e.deps.Client.PatchJSONMerge(patchCtx, e.podObjectPath, newLeaderPodLabelPatch(true), nil); err != nil {
		if e.sameLeaderTerm(term) {
			e.deps.Log(fmt.Sprintf("[leader-election] warning: failed to set leader pod label pod=%s/%s: %v", e.podNamespace, e.podName, err))
		}
		return
	}
	e.mu.Lock()
	if !e.stopped && e.isLeader && e.leadershipTerm == term {
		e.podLabelSet = true
	}
	e.mu.Unlock()
}

func (e *Elector) clearLeaderPodLabel(ctx context.Context) {
	if e.deps.Client == nil || e.podObjectPath == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	patchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), podLabelPatchTimeout)
	defer cancel()
	if err := e.deps.Client.PatchJSONMerge(patchCtx, e.podObjectPath, newLeaderPodLabelPatch(false), nil); err != nil {
		if kube.IsNotFoundError(err) {
			return
		}
		e.deps.Log(fmt.Sprintf("[leader-election] warning: failed to clear leader pod label pod=%s/%s: %v", e.podNamespace, e.podName, err))
	}
}

func (e *Elector) enterLeadership(ctx context.Context, lease *Lease, acquiredAt time.Time) {
	e.mu.Lock()
	if e.stopped || ctx.Err() != nil {
		e.mu.Unlock()
		return
	}
	e.currentLease = lease
	if lease.Spec.HolderIdentity != "" {
		e.holderIdentity = lease.Spec.HolderIdentity
	} else {
		e.holderIdentity = e.deps.Identity
	}
	e.transitions = lease.Spec.LeaseTransitions
	e.lastRenewedAt = acquiredAt
	becameLeader := !e.isLeader
	var leaderCtx context.Context
	if becameLeader {
		e.isLeader = true
		e.podLabelSet = false
		e.leadershipTerm++
		var cancel context.CancelFunc
		leaderCtx, cancel = context.WithCancel(context.Background())
		e.leadershipCancel = cancel
		e.leadershipCtx = leaderCtx
	} else {
		leaderCtx = e.leadershipCtx
	}
	term := e.leadershipTerm
	needsPodLabel := e.podObjectPath != "" && !e.podLabelSet
	transitions := e.transitions
	e.mu.Unlock()

	if needsPodLabel {
		e.setLeaderPodLabel(ctx, leaderCtx, term)
	}

	if becameLeader {
		if !e.sameLeaderTerm(term) {
			return
		}
		e.deps.Log(fmt.Sprintf("[leader-election] acquired lease=%s identity=%s transitions=%d", e.deps.LeaseName, e.deps.Identity, transitions))
		if e.deps.OnStartedLeading != nil {
			done := make(chan struct{})
			e.startupDone = done
			go func() {
				defer close(done)
				e.deps.OnStartedLeading(leaderCtx)
			}()
		}
	}
}

func (e *Elector) stepDown(ctx context.Context, reason string) {
	e.mu.Lock()
	if !e.isLeader {
		e.mu.Unlock()
		return
	}
	e.isLeader = false
	e.podLabelSet = false
	e.leadershipTerm++
	cancel := e.leadershipCancel
	e.leadershipCancel = nil
	e.leadershipCtx = nil
	e.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	// Registration can still install a runner after cancellation. Join it
	// before draining writers, otherwise the stop callback can miss it.
	if e.startupDone != nil {
		<-e.startupDone
		e.startupDone = nil
	}
	e.clearLeaderPodLabel(ctx)
	e.deps.Log(fmt.Sprintf("[leader-election] stepped down lease=%s identity=%s: %s", e.deps.LeaseName, e.deps.Identity, reason))
	if e.deps.OnStoppedLeading != nil {
		e.deps.OnStoppedLeading()
	}
}
