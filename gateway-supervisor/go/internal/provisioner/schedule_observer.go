package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type scheduleOwner struct {
	UID             string
	Slug            string
	AssignmentEpoch int64
	AgentIDs        []string
}

type ScheduleObserverDeps struct {
	RPC            GatewayRPCClient
	Broker         *ProvisionerBroker
	Log            func(string)
	OnConfigChange func()
}

func schedulerHandoffAgentIDs(config any, slug string, additional []string) []string {
	seen := make(map[string]bool)
	defaultID := "octogee-" + slug + "-coach"
	seen[defaultID] = true
	for _, id := range sysconfig.AgentIDsFromConfigMap(asMap(config)) {
		if sysconfig.AgentIDBelongsToSlug(id, slug) {
			seen[id] = true
		}
	}
	for _, id := range additional {
		if sysconfig.AgentIDBelongsToSlug(id, slug) {
			seen[id] = true
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func scheduleOwners(ctx context.Context, deps ScheduleObserverDeps) ([]scheduleOwner, error) {
	var (
		roster []fleetbroker.AssignmentRosterEntry
		users  []*BrokerUserSnapshot
		cfgRes ConfigGetResult
		err1   error
		err2   error
		err3   error
		wg     sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		roster, err1 = deps.Broker.Base.AssignmentRoster(ctx)
	}()
	go func() {
		defer wg.Done()
		users, err2 = deps.Broker.AssignedFullUsers(ctx, true)
	}()
	go func() {
		defer wg.Done()
		cfgRes, err3 = deps.RPC.ConfigGet(ctx)
	}()
	wg.Wait()
	if err1 != nil {
		return nil, err1
	}
	if err2 != nil {
		return nil, err2
	}
	if err3 != nil {
		return nil, err3
	}
	epochs := make(map[string]int64)
	for _, row := range roster {
		if row.State == "serving" {
			epochs[row.UID] = row.Epoch
		}
	}
	var owners []scheduleOwner
	for _, u := range users {
		epoch, ok := epochs[u.UID]
		if !ok {
			continue
		}
		agentIDs := schedulerHandoffAgentIDs(cfgRes.Config, u.Slug, nil)
		if len(agentIDs) > 0 {
			owners = append(owners, scheduleOwner{
				UID:             u.UID,
				Slug:            u.Slug,
				AssignmentEpoch: epoch,
				AgentIDs:        agentIDs,
			})
		}
	}
	return owners, nil
}

func captureScheduleOwner(ctx context.Context, deps ScheduleObserverDeps, owner scheduleOwner) (bool, error) {
	observedAt := time.Now().UnixMilli()
	sum := sha256.Sum256([]byte(owner.UID))
	operationID := "checkpoint-" + hex.EncodeToString(sum[:])[:32]
	res, err := deps.RPC.SchedulerMigration(ctx, map[string]any{
		"operationId":       operationID,
		"phase":             "checkpoint",
		"agentIds":          owner.AgentIDs,
		"retainNonportable": true,
	})
	if err != nil {
		return false, err
	}
	if drained, _ := res["drained"].(bool); !drained || ctx.Err() != nil {
		return false, nil
	}
	snap, _ := res["snapshot"].(map[string]any)
	if snap == nil {
		return false, errors.New("scheduler returned a missing checkpoint")
	}
	snapOpID, _ := snap["operationId"].(string)
	if snapOpID != operationID {
		return false, errors.New("scheduler returned a mismatched checkpoint")
	}
	if err := deps.Broker.RecordScheduleCheckpoint(ctx, owner.UID, owner.AssignmentEpoch, observedAt, snap); err != nil {
		return false, err
	}
	return true, nil
}

func CheckpointGatewaySchedules(ctx context.Context, deps ScheduleObserverDeps, requireSlug string) error {
	return checkpointGatewaySchedules(ctx, deps, requireSlug, nil)
}

func CheckpointGatewaySchedulesForSlug(ctx context.Context, slug, gatewayID string, lookup func(string) string) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	gw := strings.TrimSpace(gatewayID)
	if gw == "" {
		gw = strings.TrimSpace(lookup("GATEWAY_ID"))
	}
	rpc := NewGatewayRPCClient(GatewayRPCOptions{
		LookupEnv:                       lookup,
		AllowLegacyGatewayTokenFallback: true,
		ConnectTimeout:                  3 * time.Second,
		CallTimeout:                     3 * time.Second,
	})
	defer func() { _ = rpc.Close() }()
	broker := NewProvisionerBroker(gw, strings.TrimSpace(lookup("GATEWAY_REVISION_ID")), lookup, nil)
	return CheckpointGatewaySchedules(ctx, ScheduleObserverDeps{
		RPC:    rpc,
		Broker: broker,
		Log:    func(m string) { fmt.Fprintln(os.Stderr, m) },
	}, slug)
}

func RunCheckpointGatewaySchedules(args []string) int {
	fs := flag.NewFlagSet("checkpoint-gateway-schedules", flag.ContinueOnError)
	slug := fs.String("slug", "", "user slug")
	gatewayID := fs.String("gateway-id", "", "gateway id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	reqSlug := strings.TrimSpace(*slug)
	gwID := strings.TrimSpace(*gatewayID)
	rest := fs.Args()
	if reqSlug == "" && len(rest) >= 1 {
		reqSlug = strings.TrimSpace(rest[0])
	}
	if gwID == "" && len(rest) >= 2 {
		gwID = strings.TrimSpace(rest[1])
	}
	if err := CheckpointGatewaySchedulesForSlug(context.Background(), reqSlug, gwID, os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func missingRecordedJobs(err error) bool {
	var httpErr *fleetbroker.HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusConflict && strings.Contains(httpErr.Message, "schedule_checkpoint_missing_jobs")
}

func restoreOperationID(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return "restore-" + hex.EncodeToString(sum[:])[:32]
}

const (
	schedulerMissingOperationMessage = "Cron migration requires an exact nonempty agentIds scope"
	schedulerAbortedOperationMessage = "Cron migration already aborted"
)

// An aborted operation is terminal in OpenClaw. Follow its deterministic
// successor on the next audit so a restart can rediscover staged jobs. Only
// advance on a confirmed abort, never on a timeout or a busy scheduler.
type restoreAttempt struct {
	id       string
	resolved bool
}

func activateStagedRestore(ctx context.Context, deps ScheduleObserverDeps, owner scheduleOwner, settled *settledOwners) bool {
	attempt := settled.restores[owner.UID]
	if attempt.resolved {
		return true
	}
	if attempt.id == "" {
		attempt.id = restoreOperationID(owner.UID)
	}
	res, err := deps.RPC.SchedulerMigration(ctx, map[string]any{"operationId": attempt.id, "phase": "activate"})
	if err != nil && strings.Contains(err.Error(), schedulerAbortedOperationMessage) {
		settled.restores[owner.UID] = restoreAttempt{id: restoreOperationID(owner.UID + "\x00" + attempt.id)}
		delete(settled.owners, owner.UID)
		return false
	}
	drained, _ := res["drained"].(bool)
	if err == nil && drained || err != nil && strings.Contains(err.Error(), schedulerMissingOperationMessage) {
		attempt.resolved = true
		settled.restores[owner.UID] = attempt
		if last, ok := settled.owners[owner.UID]; err == nil && ok && last.generation == settled.generation {
			// Recheck immediately, but never stage twice after a confirmed
			// activation in the same generation. OpenClaw can also return
			// success here for an older, already activated operation.
			settled.owners[owner.UID] = settledCapture{generation: settled.generation}
		}
		delete(settled.logged, "restore:"+owner.UID)
		return true
	}
	if err == nil {
		err = errors.New("scheduler did not activate the staged restore")
	}
	if !settled.logged["restore:"+owner.UID] && ctx.Err() == nil {
		deps.Log(fmt.Sprintf("[gateway-schedules] staged restore unresolved for %s: %v", owner.Slug, err))
		settled.logged["restore:"+owner.UID] = true
	}
	return false
}

func restoreRecordedSchedules(ctx context.Context, deps ScheduleObserverDeps, owner scheduleOwner, settled *settledOwners) error {
	snapshot, err := deps.Broker.RecordedSchedules(ctx, owner.UID, owner.AssignmentEpoch)
	if err != nil {
		return err
	}
	operationID := settled.restores[owner.UID].id
	// A lost stage or activation response can leave held jobs visible in a
	// checkpoint. Probe the operation before allowing the next report.
	settled.restores[owner.UID] = restoreAttempt{id: operationID}
	snapshot["operationId"] = operationID
	agentIDs := snapshot["agentIds"]
	staged, err := deps.RPC.SchedulerMigration(ctx, map[string]any{"operationId": operationID, "phase": "stage", "agentIds": agentIDs, "snapshot": snapshot})
	if err != nil {
		return err
	}
	if drained, _ := staged["drained"].(bool); !drained {
		return errors.New("scheduler did not stage the recorded schedules")
	}
	activated, err := deps.RPC.SchedulerMigration(ctx, map[string]any{"operationId": operationID, "phase": "activate", "agentIds": agentIDs})
	if err != nil {
		return err
	}
	if drained, _ := activated["drained"].(bool); !drained {
		return errors.New("scheduler did not activate the recorded schedules")
	}
	settled.restores[owner.UID] = restoreAttempt{id: operationID, resolved: true}
	return nil
}

func recoverRecordedSchedules(ctx context.Context, deps ScheduleObserverDeps, owner scheduleOwner, settled *settledOwners, retries int) bool {
	err := restoreRecordedSchedules(ctx, deps, owner, settled)
	if err == nil {
		deps.Log("[gateway-schedules] restored recorded schedules for " + owner.Slug)
		var done bool
		if done, err = captureScheduleOwner(ctx, deps, owner); err == nil {
			return done
		}
	} else if retries < len(restoreBackoff) && retryableScheduleRestore(err) {
		// The next audit probes an uncertain stage first. Only a missing
		// operation and a fresh missing-jobs checkpoint permit restaging.
		settled.owners[owner.UID] = settledCapture{generation: settled.generation, at: time.Now(), retry: retries + 1}
	}
	deps.Log(fmt.Sprintf("[gateway-schedules] schedule restore failed for %s: %v", owner.Slug, err))
	return false
}

const settledOwnerRecheck = 10 * time.Minute

var restoreBackoff = [...]time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

func retryableScheduleRestore(err error) bool {
	var brokerErr *fleetbroker.HTTPError
	if errors.As(err, &brokerErr) {
		return brokerErr.Status >= 500 || brokerErr.Status == http.StatusTooManyRequests || brokerErr.Status == http.StatusRequestTimeout
	}
	return !strings.Contains(err.Error(), "Cron migration target job conflict")
}

type settledCapture struct {
	generation uint64
	at         time.Time
	retry      int // one-based index into restoreBackoff, zero after settlement or exhaustion
}

func newSettledOwners() settledOwners {
	return settledOwners{owners: map[string]settledCapture{}, logged: map[string]bool{}, restores: map[string]restoreAttempt{}}
}

type settledOwners struct {
	generation uint64
	owners     map[string]settledCapture
	logged     map[string]bool
	restores   map[string]restoreAttempt
}

func checkpointGatewaySchedules(ctx context.Context, deps ScheduleObserverDeps, requireSlug string, settled *settledOwners) error {
	owners, err := scheduleOwners(ctx, deps)
	if err != nil {
		return err
	}
	if requireSlug != "" {
		for _, o := range owners {
			if o.Slug == requireSlug {
				done, err := captureScheduleOwner(ctx, deps, o)
				if err != nil {
					return err
				}
				if !done {
					return errors.New("schedule checkpoint is waiting for running jobs to settle")
				}
				return nil
			}
		}
		return errors.New("schedule checkpoint owner or assignment is unavailable")
	}
	for _, owner := range owners {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		restoreDue, retries := true, 0
		if settled != nil {
			if !activateStagedRestore(ctx, deps, owner, settled) {
				continue
			}
			last, ok := settled.owners[owner.UID]
			if ok && last.generation == settled.generation {
				retries = last.retry
				restoreDue = retries > 0
				wait := settledOwnerRecheck
				if restoreDue {
					wait = restoreBackoff[retries-1]
				}
				if time.Since(last.at) < wait {
					continue
				}
			}
		}
		done, err := captureScheduleOwner(ctx, deps, owner)
		if err == nil {
			if done && settled != nil {
				settled.owners[owner.UID] = settledCapture{generation: settled.generation, at: time.Now()}
				delete(settled.logged, owner.UID)
			}
			continue
		}
		if settled != nil && missingRecordedJobs(err) {
			settled.owners[owner.UID] = settledCapture{generation: settled.generation, at: time.Now()}
			if restoreDue && recoverRecordedSchedules(ctx, deps, owner, settled, retries) {
				delete(settled.logged, owner.UID)
				continue
			}
			if settled.logged[owner.UID] {
				continue
			}
			settled.logged[owner.UID] = true
		}
		if deps.Log != nil {
			deps.Log(fmt.Sprintf("[gateway-schedules] checkpoint failed for %s: %v", owner.Slug, err))
		}
	}
	return nil
}

type ScheduleObserver struct {
	deps    ScheduleObserverDeps
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	pending bool
	running bool
	wg      sync.WaitGroup
	settled settledOwners
}

func StartGatewayScheduleObserver(ctx context.Context, deps ScheduleObserverDeps, auditInterval time.Duration) *ScheduleObserver {
	if auditInterval <= 0 {
		auditInterval = 30 * time.Second
	}
	if deps.Log == nil {
		deps.Log = func(string) {}
	}
	obsCtx, cancel := context.WithCancel(ctx)
	obs := &ScheduleObserver{
		deps:    deps,
		ctx:     obsCtx,
		cancel:  cancel,
		settled: newSettledOwners(),
	}
	obs.wg.Add(2)
	go obs.runAuditLoop(auditInterval)
	go obs.runSubscribeLoop()
	return obs
}

func (o *ScheduleObserver) notify(event string) {
	if o.ctx.Err() != nil {
		return
	}
	if (event == "config.changed" || event == "connected") && o.deps.OnConfigChange != nil {
		o.deps.OnConfigChange()
	}
	o.mu.Lock()
	if event != "" {
		o.settled.generation++
	}
	o.pending = true
	shouldStart := !o.running
	if shouldStart {
		o.running = true
	}
	o.mu.Unlock()
	if shouldStart {
		o.wg.Add(1)
		go o.refresh()
	}
}

func (o *ScheduleObserver) Wake() {
	o.notify("wake")
}

func (o *ScheduleObserver) refresh() {
	defer o.wg.Done()
	for {
		o.mu.Lock()
		if !o.pending || o.ctx.Err() != nil {
			o.running = false
			o.mu.Unlock()
			return
		}
		o.pending = false
		settled := o.settled
		o.mu.Unlock()

		if err := checkpointGatewaySchedules(o.ctx, o.deps, "", &settled); err != nil && o.ctx.Err() == nil {
			o.deps.Log(fmt.Sprintf("[gateway-schedules] checkpoint failed: %v", err))
		}
	}
}

func (o *ScheduleObserver) runAuditLoop(interval time.Duration) {
	defer o.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-o.ctx.Done():
			return
		case <-ticker.C:
			o.notify("")
		}
	}
}

func (o *ScheduleObserver) runSubscribeLoop() {
	defer o.wg.Done()
	for o.ctx.Err() == nil {
		if err := o.deps.RPC.WatchScheduleInventory(o.ctx, o.notify); err != nil && o.ctx.Err() == nil {
			o.deps.Log(fmt.Sprintf("[gateway-schedules] notification connection failed: %v", err))
		}
		if o.ctx.Err() != nil {
			return
		}
		t := time.NewTimer(2 * time.Second)
		select {
		case <-o.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (o *ScheduleObserver) Close() {
	o.cancel()
	o.wg.Wait()
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func isValidUsernameSlug(slug string) bool {
	return identity.IsValidUsername(slug)
}
