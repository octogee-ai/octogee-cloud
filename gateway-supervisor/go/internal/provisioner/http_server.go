package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
)

const (
	FleetStatePath = "/fleet-state"
)

type ServerOptions struct {
	GatewayID          string
	Version            string
	OpenClawVersion    string
	OpenClawDir        string
	PublicKey          string
	InternalServiceKey string
	StartedAtMs        int64
	LookupEnv          func(string) string
	Runtime            *RuntimeTracker
	Lifecycle          *LifecycleService
	Migration          *MigrationHTTPState
	ProbeHealthz       func(context.Context) bool
	BrokerSettledFn    func() bool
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
		if p := lookup("POD_UID"); p != "" {
			podUID = p
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":              status,
			"podUid":              podUID,
			"startedAt":           startedAt,
			"rsyncAttemptFencing": true,
		})
	})

	mux.HandleFunc("GET /startup-ready", func(w http.ResponseWriter, r *http.Request) {
		prelaunch := "none"
		if opts.Lifecycle != nil {
			if ps, err := IsolatedPrelaunchState(opts.Lifecycle, nil); err == nil {
				prelaunch = ps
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
		if opts.Lifecycle != nil {
			if ps, err := IsolatedPrelaunchState(opts.Lifecycle, nil); err == nil {
				prelaunch = ps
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
		if p := lookup("POD_UID"); p != "" {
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
		resp := map[string]any{
			"status":            rtStatus,
			"gatewayId":         opts.GatewayID,
			"podUid":            podUID,
			"version":           opts.Version,
			"openclawVersion":   opts.OpenClawVersion,
			"startedAt":         startedAt,
			"customers":         users,
			"migratingIn":       migrating,
			"configuredBuilder": configured,
		}
		if opts.Lifecycle != nil {
			if procReport := OpenClawProcessReport(opts.Lifecycle); procReport != nil {
				resp["openclawProcess"] = procReport
			}
		}
		writeJSON(w, http.StatusOK, resp)
	})

	if mig := opts.Migration; mig != nil {
		mux.HandleFunc("POST /quiesce/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleQuiesce(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /flush/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleFlush(w, r, r.PathValue("gatewayId"))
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
		mux.HandleFunc("POST /restore/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleRestore(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /resume-restore/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleRestore(w, r, r.PathValue("gatewayId"))
		})
		mux.HandleFunc("POST /migration-progress/{gatewayId}", func(w http.ResponseWriter, r *http.Request) {
			mig.HandleMigrationProgress(w, r, r.PathValue("gatewayId"))
		})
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

	mountInternalAuthStatusRoutes(mux, opts.InternalServiceKey)
	return mux
}

func mountInternalAuthStatusRoutes(mux *http.ServeMux, internalKey string) {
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

	for _, prefix := range []struct {
		base        string
		disabledMsg string
	}{
		{"/internal/byosub/device-auth", "BYOSub device-auth internal auth is not configured"},
		{"/internal/byosub/claude-sso", "Claude SSO internal auth is not configured"},
		{"/internal/byosub/google-plan", "Google plan OAuth internal auth is not configured"},
	} {
		p := prefix
		mux.HandleFunc("POST "+p.base+"/start", func(w http.ResponseWriter, r *http.Request) {
			if !requireKey(w, r, p.disabledMsg) {
				return
			}
			var body struct {
				AgentID string `json:"agentId"`
			}
			raw, _ := readLimitedRawBody(r, 64*1024)
			if json.Unmarshal([]byte(raw), &body) != nil || body.AgentID == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agentId required"})
				return
			}
			if !prebootconfig.IsSafeAgentID(body.AgentID) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agentId is not path-safe"})
				return
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "flow runner unavailable"})
		})
		mux.HandleFunc("GET "+p.base+"/status/{flowId}", func(w http.ResponseWriter, r *http.Request) {
			if !requireKey(w, r, p.disabledMsg) {
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "flow not found"})
		})
	}
	for _, base := range []string{"/internal/byosub/claude-sso", "/internal/byosub/google-plan"} {
		b := base
		mux.HandleFunc("POST "+b+"/submit", func(w http.ResponseWriter, r *http.Request) {
			if !requireKey(w, r, "auth submit not configured") {
				return
			}
			var body struct {
				FlowID string `json:"flowId"`
				Code   string `json:"code"`
			}
			raw, _ := readLimitedRawBody(r, 64*1024)
			if json.Unmarshal([]byte(raw), &body) != nil || body.FlowID == "" || body.Code == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "flowId and code required"})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "flow not found"})
		})
	}
}

func configuredUserReport(openclawDir, gatewayID string) map[string]any {
	claim, err := identity.ReadUserClaim(openclawDir, gatewayID)
	if err != nil || claim == nil {
		return nil
	}
	return map[string]any{
		"slug":             claim.BuilderSlug,
		"ownerUid":         claim.OwnerUID,
		"overlayAppliedAt": claim.OverlayAppliedAt,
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
var _ = filepath.Join
