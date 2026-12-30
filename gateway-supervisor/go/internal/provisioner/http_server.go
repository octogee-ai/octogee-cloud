package provisioner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const (
	FleetStatePath = "/fleet-state"
)

type ServerOptions struct {
	SyncProfiles       profileSyncFunc
	SubscriptionCall   subscriptionCall
	GatewayID          string
	Version            string
	OpenClawVersion    string
	OpenClawVersionFn  func() string
	OpenClawDir        string
	PublicKey          string
	InternalServiceKey string
	StartedAtMs        int64
	LookupEnv          func(string) string
	Runtime            *RuntimeTracker
	Lifecycle          *LifecycleService
	Migration          *MigrationHTTPState
	SleepLifecycle     *SleepLifecycleOptions
	ProbeHealthz       func(context.Context) bool
	BrokerSettledFn    func() bool
	StateStore         func() *runtimerestore.PostgresAnchor
	Log                func(string)
}

func NewHTTPHandler(opts ServerOptions) http.Handler {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	startedAt := opts.StartedAtMs
	if startedAt == 0 {
		startedAt = time.Now().UnixMilli()
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	probeHealthz := opts.ProbeHealthz
	if probeHealthz == nil {
		probeHealthz = func(ctx context.Context) bool {
			port := strings.TrimSpace(lookup("OPENCLAW_GATEWAY_PORT"))
			if port == "" {
				port = strings.TrimSpace(lookup("GATEWAY_PORT"))
			}
			if port == "" {
				port = DefaultGatewayPort
			}
			return ProbeOpenClawHealth(ctx, nil, fmt.Sprintf("http://127.0.0.1:%s/healthz", port), 2*time.Second) &&
				identity.WorkspaceIdentityReady(lookup)
		}
	}
	brokerSettledFn := opts.BrokerSettledFn
	if brokerSettledFn == nil {
		brokerSettledFn = func() bool { return true }
	}
	tokenPath := strings.TrimSpace(lookup("OCTOGEE_API_SA_TOKEN_PATH"))
	dashboardRequired := lookup("OPENCLAW_DASHBOARD_BRIDGE_REQUIRED") == "true"

	computeReadiness := func(ctx context.Context, handoffReleased, processSettled bool) map[string]any {
		settled := brokerSettledFn()
		bridgeReady, _ := DashboardBridgeReady(opts.OpenClawDir, opts.GatewayID, dashboardRequired, time.Now().UnixMilli())
		tokFresh := IsProjectedTokenFresh(tokenPath, time.Now)
		if !processSettled {
			return map[string]any{
				"ready":                 false,
				"openclawUp":            false,
				"brokerProfilesSettled": settled,
				"dashboardBridgeReady":  bridgeReady,
				"projectedTokenFresh":   tokFresh,
			}
		}
		rtStatus := "booting"
		provisioning := false
		if opts.Runtime != nil {
			rtStatus = opts.Runtime.Status()
			provisioning = opts.Runtime.ActiveProvisioning() > 0
		}
		ocUp := false
		if rtStatus == "ready" {
			if !provisioning {
				ocUp = probeHealthz(ctx)
			} else {
				ocUp = true
			}
		}
		ready := handoffReleased && ocUp && settled && bridgeReady && tokFresh
		return map[string]any{
			"ready":                 ready,
			"openclawUp":            ocUp,
			"brokerProfilesSettled": settled,
			"dashboardBridgeReady":  bridgeReady,
			"projectedTokenFresh":   tokFresh,
		}
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		status := "booting"
		if opts.Runtime != nil {
			status = opts.Runtime.Status()
		}
		var podUID any
		if p := identity.CurrentPodUID(lookup); p != "" {
			podUID = p
		}
		body := map[string]any{
			"status":              status,
			"podUid":              podUID,
			"startedAt":           startedAt,
			"rsyncAttemptFencing": true,
		}
		// Older supervisors omit this flag. Fleet must not try suspending a
		// guest that cannot perform both authenticated lifecycle operations.
		if l := opts.Lifecycle; l != nil && l.Isolated && l.BuilderSlug != "" && opts.PublicKey != "" &&
			lookup("GATEWAY_RUNTIME_KIND") == "gce-vm" && identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) && resolveSleepRPC(opts) != nil {
			body["idleSleepSupported"] = true
		}
		if opts.StateStore != nil {
			if anchor := opts.StateStore(); anchor != nil {
				body["stateStore"] = anchor
			}
		}
		writeJSON(w, http.StatusOK, body)
	})

	mux.HandleFunc("GET /startup-ready", func(w http.ResponseWriter, r *http.Request) {
		prelaunch := "none"
		if opts.Lifecycle != nil {
			if ps, err := IsolatedPrelaunchState(opts.Lifecycle, nil); err == nil {
				prelaunch = ps
			} else {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "process state is unavailable"})
				return
			}
		}
		rtStatus := "booting"
		if opts.Runtime != nil {
			rtStatus = opts.Runtime.Status()
		}
		if prelaunch == "held" || prelaunch == "hydrated" {
			tokFresh := IsProjectedTokenFresh(tokenPath, time.Now)
			bridgeReady, _ := DashboardBridgeReady(opts.OpenClawDir, opts.GatewayID, dashboardRequired, time.Now().UnixMilli())
			st := http.StatusServiceUnavailable
			if tokFresh {
				st = http.StatusOK
			}
			writeJSON(w, st, map[string]any{
				"ready":                 tokFresh,
				"openclawUp":            false,
				"brokerProfilesSettled": brokerSettledFn(),
				"dashboardBridgeReady":  bridgeReady,
				"projectedTokenFresh":   tokFresh,
				"runtimeStatus":         rtStatus,
				"prelaunchState":        prelaunch,
			})
			return
		}
		processSettled := prelaunch == "none" || prelaunch == "serving"
		res := computeReadiness(r.Context(), true, processSettled)
		res["runtimeStatus"] = rtStatus
		res["prelaunchState"] = prelaunch
		st := http.StatusServiceUnavailable
		if ready, _ := res["ready"].(bool); ready {
			st = http.StatusOK
		}
		writeJSON(w, st, res)
	})

	mux.HandleFunc("GET /surge-ready", func(w http.ResponseWriter, r *http.Request) {
		handoffReleased := true
		if opts.Lifecycle != nil && opts.Lifecycle.ReadinessGate != nil {
			rel, err := opts.Lifecycle.ReadinessGate.Released()
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": err.Error()})
				return
			}
			handoffReleased = rel
		}
		prelaunch := "none"
		var terminal map[string]any
		if l := opts.Lifecycle; l != nil && l.Isolated && l.ProcessGate != nil {
			gate, err := l.ProcessGate.Read()
			if err != nil || gate != nil && gate.PodUID != identity.CurrentPodUID(lookup) {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": "process gate is unavailable"})
				return
			}
			prelaunch, err = IsolatedPrelaunchState(l, gate)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ready": false, "error": "process state is unavailable"})
				return
			}
			if gate != nil && gate.TerminalTarget != nil {
				t := gate.TerminalTarget
				terminal = map[string]any{"migrationId": t.MigrationID, "slug": t.Slug, "targetPodUid": t.TargetPodUID,
					"processHeld": gate.Role == "normal" && gate.Mode == "held" && gate.Phase == "held"}
				if t.CompletionStarted != nil {
					terminal["completionStarted"] = *t.CompletionStarted
				}
			}
		}
		rtStatus := "booting"
		if opts.Runtime != nil {
			rtStatus = opts.Runtime.Status()
		}
		processSettled := prelaunch == "none" || prelaunch == "serving"
		res := computeReadiness(r.Context(), handoffReleased, processSettled)
		res["runtimeStatus"] = rtStatus
		res["handoffReleased"] = handoffReleased
		if terminal != nil {
			res["terminalTarget"] = terminal
		}
		res["prelaunchState"] = prelaunch
		st := http.StatusServiceUnavailable
		if ready, _ := res["ready"].(bool); ready {
			st = http.StatusOK
		}
		writeJSON(w, st, res)
	})

	mux.HandleFunc("GET /toolchain-ready", func(w http.ResponseWriter, r *http.Request) {
		prelaunch := "none"
		var mounted bool
		var slug string
		if opts.Lifecycle != nil {
			if ps, err := IsolatedPrelaunchState(opts.Lifecycle, nil); err == nil {
				prelaunch = ps
			} else {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": "process state is unavailable"})
				return
			}
			slug = opts.Lifecycle.BuilderSlug
			if slug != "" {
				for _, m := range opts.Lifecycle.GetMountObservedSlugs() {
					if m == slug {
						mounted = true
						break
					}
				}
			}
		}
		ready := slug != "" && mounted && (prelaunch == "hydrated" || prelaunch == "starting" || prelaunch == "serving" || prelaunch == "none")
		st := http.StatusServiceUnavailable
		if ready {
			st = http.StatusOK
		}
		writeJSON(w, st, map[string]any{"ready": ready, "prelaunchState": prelaunch})
	})

	mux.HandleFunc("POST "+FleetStatePath+"/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
		pathGW := r.PathValue("gatewayId")
		rawBody, err := readLimitedRawBody(r, 0)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		var body map[string]any
		if json.Unmarshal([]byte(rawBody), &body) != nil || body == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
		reqID, _ := body["requestId"].(string)
		bodyGW, _ := body["gatewayId"].(string)
		if reqID == "" || bodyGW == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing requestId/gatewayId"})
			return
		}
		if !VerifyFleetHTTPRequest(opts.PublicKey, FleetHTTPRequest{
			Method:  r.Method,
			Path:    requestPathForSignature(r),
			JobID:   reqID,
			RawBody: rawBody,
		}, r.Header.Get(SignatureHeader), time.Now().UnixMilli()) {
			logFn(fmt.Sprintf("[fleet-state] bad signature requestId=%s", reqID))
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
			return
		}
		if bodyGW != opts.GatewayID || pathGW != opts.GatewayID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
			return
		}
		var podUID any
		if p := identity.CurrentPodUID(lookup); p != "" {
			podUID = p
		}
		rtStatus := "booting"
		if opts.Runtime != nil {
			rtStatus = opts.Runtime.Status()
		}
		var users, migrating []string
		if opts.Lifecycle != nil {
			users = opts.Lifecycle.GetMountObservedSlugs()
			migrating = ListMigratingInSlugs(opts.Lifecycle.CustomersDir, time.Now().UnixMilli())
		}
		if users == nil {
			users = []string{}
		}
		if migrating == nil {
			migrating = []string{}
		}
		configured := configuredUserReport(opts.OpenClawDir, opts.GatewayID)
		ocVersion := opts.OpenClawVersion
		if opts.OpenClawVersionFn != nil {
			if live := strings.TrimSpace(opts.OpenClawVersionFn()); live != "" {
				ocVersion = live
			}
		}
		resp := map[string]any{
			"status":            rtStatus,
			"gatewayId":         opts.GatewayID,
			"podUid":            podUID,
			"version":           opts.Version,
			"openclawVersion":   ocVersion,
			"startedAt":         startedAt,
			"customers":         users,
			"migratingIn":       migrating,
			"finishedImports":   finishedImports(opts.OpenClawDir, migrating),
			"configuredBuilder": configured,
		}
		// Send the mount identity even on cheap polls without channels.status.
		var mount string
		var mountedAt int64
		if l := opts.Lifecycle; l != nil && lookup("GATEWAY_RUNTIME_KIND") == "gce-vm" {
			if len(users) == 1 && identity.IsValidUsername(users[0]) && l.IsConfiguredUser(users[0]) {
				mount, mountedAt = coachMount(l)
			}
			resp["coachMount"] = mount
		}
		// Fleet checks the boot boundary. Here both the challenge and
		// marker are timestamped by the same guest. Recheck after the RPC.
		if slug, _ := body["wakeCoachSlug"].(string); slug != "" {
			var connectedAt int64
			scope, _ := body["wakeCoachScope"].(string)
			if l := opts.Lifecycle; rtStatus == "ready" && mount != "" && users[0] == slug && len(scope) == 64 && l.RPC != nil {
				connectedAt = l.wakeCoach.connectedAt(r.Context(), l.RPC, slug, scope+":"+mount)
				if current, _ := coachMount(l); current != mount || connectedAt <= mountedAt {
					connectedAt = 0
				}
			}
			resp["coachConfirmedAt"] = connectedAt
		}
		if slug, _ := body["privateProjectCoachSlug"].(string); identity.IsValidUsername(slug) {
			path := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH"))
			if path == "" {
				path = filepath.Join(opts.OpenClawDir, "openclaw.json")
			}
			raw, err := os.ReadFile(path)
			var config map[string]any
			if err != nil || json.Unmarshal(raw, &config) != nil || config == nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gateway config unavailable"})
				return
			}
			resp["privateProjectCoachWorkspace"] = privateProjectCoachWorkspace(config, opts.OpenClawDir, slug)
		}
		if opts.Lifecycle != nil {
			if procReport := OpenClawProcessReport(opts.Lifecycle); procReport != nil {
				resp["openclawProcess"] = procReport
			}
		}
		writeJSON(w, http.StatusOK, resp)
	})

	if mig := opts.Migration; mig != nil {
		mux.HandleFunc("POST /source-activation-ready/{gatewayId}", mig.sourceActivationReady)
		mux.HandleFunc("POST /held-native-source-reconcile/{gatewayId}", mig.heldNativeSourceReconcile)
		mux.HandleFunc("POST /quiesce/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleQuiesce(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /flush/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleFlush(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /durable-rebuild-preflight/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleConfigPreflight(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /verify/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleVerify(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /unmount/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleUnmount(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /export-paths/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleExportPaths(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /target-import-hold/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleTargetImportHold(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /prepare-import/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandlePrepareImport(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /activate-import/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleActivateImport(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /prepare-rsync-import/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandlePrepareRsyncImport(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /push-rsync-state/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandlePushRsyncState(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /finish-rsync-import/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleFinishRsyncImport(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /abort-rsync-import/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleAbortRsyncImport(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /quarantine-orphaned-agents/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleQuarantineOrphanedAgents(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /restore/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleRestore(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /resume-restore/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleRestore(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /migration-progress/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleMigrationProgress(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /resume-fresh-target/{gatewayId}", func(w http.ResponseWriter, r *http.Request) { mig.HandleResumeFresh(w, r, r.PathValue("gatewayId")) })
		mux.HandleFunc("POST /resume/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleResume(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /scheduler/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleScheduler(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /scheduler-ready/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleSchedulerReady(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /schedules/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleSchedulesTransfer(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /hold-surge-openclaw/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleSurgeProcessControl("hold", w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /resume-surge-openclaw/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleSurgeProcessControl("resume", w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /unreserve-surge-openclaw/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleSurgeProcessControl("unreserve", w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /complete-surge-handoff/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleCompleteSurgeHandoff(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /migrate/export", mig.HandleArchiveExport)
		mux.HandleFunc("POST /migrate/import", mig.HandleArchiveImport)
		mux.HandleFunc("POST /agent-import/doctor", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleAgentImportDoctor(w, r, opts.InternalServiceKey)
		})
	}

	mountInternalAuthStatusRoutes(mux, opts.InternalServiceKey, opts.SubscriptionCall)
	mountProfileSync(mux, opts.InternalServiceKey, opts.SyncProfiles)
	mountSleepLifecycleRoutes(mux, opts, lookup, probeHealthz, logFn)
	mountArchiveHomeRoute(mux, opts, lookup, logFn)
	return mux
}

func mountInternalAuthStatusRoutes(mux *http.ServeMux, internalKey string, call subscriptionCall) {
	requireKey := func(w http.ResponseWriter, r *http.Request, disabledMsg string) bool {
		if strings.TrimSpace(internalKey) == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": disabledMsg})
			return false
		}
		if !constantTimeEquals(r.Header.Get(InternalServiceKeyHeader), internalKey) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return false
		}
		return true
	}

	for provider, label := range map[string]string{"device-auth": "BYOSub device-auth", "claude-sso": "Claude SSO", "google-plan": "Google plan OAuth"} {
		base := "/internal/byosub/" + provider
		route := func(pattern, action string) {
			mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				if !requireKey(w, r, label+" internal auth is not configured") {
					return
				}
				input := subscriptionInput{}
				if action == "status" {
					input.FlowID = r.PathValue("flowId")
				} else {
					raw, err := readLimitedRawBody(r, 64*1024)
					if err != nil || json.Unmarshal([]byte(raw), &input) != nil {
						input = subscriptionInput{}
					}
					if action == "start" {
						if input.AgentID == "" {
							writeJSON(w, 400, map[string]string{"error": "agentId required"})
							return
						}
						if !prebootconfig.IsSafeAgentID(input.AgentID) {
							writeJSON(w, 400, map[string]string{"error": "agentId is not path-safe"})
							return
						}
					} else if input.FlowID == "" || input.Code == "" {
						writeJSON(w, 400, map[string]string{"error": "flowId and code required"})
						return
					}
				}
				input.Action = action
				if call != nil {
					value, err := call(r.Context(), provider, input)
					if err == nil {
						if len(value) == 0 || string(value) == "null" {
							writeJSON(w, 404, map[string]string{"error": "flow not found"})
							return
						}
						writeJSON(w, 200, value)
						return
					}
				}
				writeJSON(w, 503, map[string]string{"error": label + " unavailable"})
			})
		}
		route("POST "+base+"/start", "start")
		route("GET "+base+"/status/{flowId}", "status")
		if provider != "device-auth" {
			route("POST "+base+"/submit", "submit")
		}
	}
}

// The mounted marker is atomically replaced at each mount. Bind the
// receipt to the actual file and supervisor process so a remount between
// polls or a supervisor restart cannot reuse a previous confirmation.
var wakeProcess = sync.OnceValue(rand.Text)

func coachMount(l *LifecycleService) (string, int64) {
	// The path is derived only from this guest's configured Builder.
	slug := l.BuilderSlug
	if !l.Isolated || !identity.IsValidUsername(slug) {
		return "", 0
	}
	fi, err := os.Lstat(filepath.Join(l.CustomersDir, slug, MountedMarkerFile))
	if err != nil || !fi.Mode().IsRegular() {
		return "", 0
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", 0
	}
	key := fmt.Sprintf("%s:%s:%d:%d:%d", wakeProcess(), slug, stat.Dev, stat.Ino, fi.ModTime().UnixNano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key))), fi.ModTime().UnixMilli()
}

// All HTTP handlers for a lifecycle share one live probe. A timed-out RPC
// keeps its slot until it exits, so a stuck write cannot pile up connections.
type wakeCoachProbes struct {
	mu     sync.Mutex
	active *wakeCoachProbe
}

type wakeCoachProbe struct {
	scope    string // Fingerprint of the assigned owner, epoch, boot and mount generation.
	slug     string
	deadline time.Time
	done     chan struct{}
	at       int64
}

func (p *wakeCoachProbes) connectedAt(parent context.Context, rpc GatewayRPCClient, slug, scope string) int64 {
	if parent.Err() != nil {
		return 0
	}
	p.mu.Lock()
	call := p.active
	if call == nil {
		call = &wakeCoachProbe{slug: slug, scope: scope, deadline: time.Now().Add(wakeProbeTimeout), done: make(chan struct{})}
		p.active = call
		// A canceled initiating request must not cancel a concurrent Fleet poll.
		go func() {
			ctx, cancel := context.WithDeadline(context.WithoutCancel(parent), call.deadline)
			defer cancel()
			status, err := rpc.MattermostStatus(ctx)
			if err == nil && ctx.Err() == nil {
				call.at = coachConfirmedAt(status, slug)
			}
			p.mu.Lock()
			p.active = nil
			close(call.done)
			p.mu.Unlock()
		}()
	}
	p.mu.Unlock()
	if call.slug != slug || call.scope != scope {
		return 0
	}
	ctx, cancel := context.WithDeadline(parent, call.deadline)
	defer cancel()
	select {
	case <-ctx.Done():
		return 0
	case <-call.done:
		if ctx.Err() != nil {
			return 0
		}
		return call.at
	}
}

func coachConfirmedAt(status any, slug string) int64 {
	if asMap(status)["partial"] == true {
		return 0
	}
	// Require a single live account row, never the channel summary.
	rows, _ := asMap(asMap(status)["channelAccounts"])["mattermost"].([]any)
	var account map[string]any
	for _, row := range rows {
		if candidate := asMap(row); candidate["accountId"] == slug+"-coach" {
			if account != nil {
				return 0
			}
			account = candidate
		}
	}
	if account["running"] != true || account["connected"] != true ||
		account["lifecycle"] != "ready" || account["ingressUnavailable"] == true ||
		(account["lastError"] != nil && account["lastError"] != "") {
		return 0
	}
	login := coachTimestamp(account["lastConnectedAt"])
	if login == 0 {
		return 0
	}
	// In the pinned Mattermost monitor this is the send time of a matched
	// authenticated application ping. A protocol pong or event is insufficient.
	transport := account["lastTransportActivityAt"]
	if at, ok := jsonNumberFloat(transport); ok && at > 9007199254740991 {
		return 0
	}
	return max(login, coachTimestamp(transport))
}

func coachTimestamp(raw any) int64 {
	at, ok := jsonNumberFloat(raw)
	if !ok || at <= 0 || at > 9007199254740991 || at != float64(int64(at)) {
		return 0
	}
	return int64(at)
}

func privateProjectCoachWorkspace(config map[string]any, root, slug string) bool {
	for _, entry := range fullAgentListFromCurrent(config) {
		id, _ := entry["id"].(string)
		parsed := identity.ParseAgentID(id)
		if parsed.Kind == identity.AgentKindProject && parsed.Username == slug &&
			entry["workspace"] == filepath.Join(root, filepath.Join(coachParts(slug, parsed.Project)...)) {
			return true
		}
	}
	return false
}

func configuredUserReport(openclawDir, gatewayID string) map[string]any {
	claim, err := identity.ReadUserClaim(openclawDir, gatewayID)
	if err != nil || claim == nil {
		return nil
	}
	return map[string]any{
		"state":      "claimed",
		"generation": claim.Generation,
	}
}

type startedProvisioner struct {
	whenReady chan struct{}
	readyOnce sync.Once
	server    *http.Server
	cancel    context.CancelFunc
	stopLoops func()
}

var _ = errors.New
