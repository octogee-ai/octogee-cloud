package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type profileSyncFunc func(context.Context, string, string) error

type profileSync struct {
	mu         sync.Mutex
	isolated   bool
	claim      func() (*identity.UserClaimRecord, error)
	readConfig func(context.Context) (ConfigGetResult, error)
	fetch      func(context.Context, string) ([]fleetbroker.SubscriptionCredential, error)
	call       subscriptionCall
	restart    func(context.Context, string, bool) (map[string]any, error)
}

var errProfileOwner = errors.New("subscription owner is not mounted")

// Resolve authority from this runtime's current claim and broker. The sidecar
// passes the slug and expected provider. It cannot supply secrets, agent IDs or paths.
func (s *profileSync) reconcile(ctx context.Context, slug, required string) error {
	if !s.isolated || !identity.IsValidUsername(slug) {
		return errProfileOwner
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	claim, err := s.claim()
	if err != nil || claim == nil || claim.OwnerUID == "" || claim.BuilderSlug != slug {
		return errProfileOwner
	}
	config, err := s.readConfig(ctx)
	if err != nil {
		return err
	}
	coach := "octogee-" + slug + "-coach"
	var ids []string
	for _, id := range sysconfig.AgentIDsFromConfigMap(asMap(config.Config)) {
		if parsed := identity.ParseAgentID(id); parsed.Kind != identity.AgentKindUnknown && parsed.Username == slug {
			ids = append(ids, id)
		}
	}
	if !slices.Contains(ids, coach) {
		return errProfileOwner
	}
	creds, err := s.fetch(ctx, coach)
	if err != nil {
		return err
	}
	removed := []string{"openai", "anthropic", "google"}
	for _, cred := range creds {
		i := slices.Index(removed, cred.Provider)
		if i < 0 || cred.SecretName != "byosub-"+claim.OwnerUID+"-"+cred.Provider || cred.Credential == "" {
			return errors.New("invalid subscription metadata")
		}
		removed = slices.Delete(removed, i, i+1)
	}
	current, err := s.claim()
	if err != nil || !reflect.DeepEqual(claim, current) {
		return errProfileOwner
	}
	response, err := s.call(ctx, "profiles", subscriptionInput{
		Action: "reconcile", AgentID: coach, AgentIDs: ids,
		Credentials: creds, Disconnected: removed,
	})
	var result struct {
		Ready, RestartRequired bool
		Expired                []string
	}
	if err != nil || json.Unmarshal(response, &result) != nil || !result.Ready {
		return errors.New("OpenClaw subscription profile update failed")
	}
	if required != "" && (slices.Contains(removed, required) || slices.Contains(result.Expired, required)) {
		return errors.New("selected subscription is unavailable")
	}
	if result.RestartRequired {
		_, err = s.restart(ctx, "byosub.oauth-runtime", true)
	}
	return err
}

func mountProfileSync(mux *http.ServeMux, internalKey string, syncProfiles profileSyncFunc) {
	mux.HandleFunc("POST /internal/byosub/reconcile", func(w http.ResponseWriter, r *http.Request) {
		if internalKey == "" || !constantTimeEquals(r.Header.Get(InternalServiceKeyHeader), internalKey) {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		var input struct {
			Username string `json:"username"`
			Provider string `json:"provider"`
		}
		raw, err := readLimitedRawBody(r, 1024)
		if err != nil || json.Unmarshal([]byte(raw), &input) != nil || !identity.IsValidUsername(input.Username) || !slices.Contains([]string{"", "openai", "anthropic", "google"}, input.Provider) {
			writeJSON(w, 400, map[string]string{"error": "invalid model owner or provider"})
			return
		}
		if syncProfiles == nil {
			writeJSON(w, 503, map[string]string{"error": "subscription profiles unavailable"})
			return
		}
		err = syncProfiles(r.Context(), input.Username, input.Provider)
		if errors.Is(err, errProfileOwner) {
			writeJSON(w, 403, map[string]string{"error": "forbidden"})
			return
		}
		if err != nil {
			writeJSON(w, 503, map[string]string{"error": "subscription profile sync failed"})
			return
		}
		writeJSON(w, 200, map[string]bool{"ready": true})
	})
}

// RunProfileSync is the narrow bridge for the bundled provisioner while it owns
// the fleet listener. It must never launch the provisioner or reset boot flags.
func RunProfileSync(args []string) int {
	if len(args) != 2 || !identity.IsValidUsername(args[0]) || !slices.Contains([]string{"", "openai", "anthropic", "google"}, args[1]) {
		return 2
	}
	if !identity.IsIsolatedGatewayClassValue(os.Getenv("GATEWAY_CLASS")) {
		return 3
	}
	cfg := ResolveFleetControllerEntrypointConfig(os.Getenv)
	dir := sysconfig.OpenClawDir(os.Getenv)
	ctx, cancel := context.WithTimeout(context.Background(), 23*time.Second)
	defer cancel()
	rpc := CreateFleetControllerMutationGatedRPC(dir, GatewayRPCOptions{LookupEnv: os.Getenv, Log: func(string) {}})
	defer func() { _ = rpc.Close() }()
	broker := NewProvisionerBroker(cfg.GatewayID, os.Getenv("GATEWAY_REVISION_ID"), os.Getenv, nil)
	worker := &subscriptionWorker{ctx: ctx, dir: dir, runner: subscriptionRunner}
	defer worker.close()
	err := newIsolatedProfileSync(dir, cfg.GatewayID, rpc, broker, worker).reconcile(ctx, args[0], args[1])
	if errors.Is(err, errProfileOwner) {
		return 3
	}
	if err != nil {
		return 1
	}
	return 0
}

const subscriptionRunner = "/octogee/scripts/shared-runners/openclaw-subscriptions.mjs"

func newIsolatedProfileSync(dir, gatewayID string, rpc GatewayRPCClient, broker *ProvisionerBroker, worker *subscriptionWorker) *profileSync {
	return &profileSync{
		isolated:   true,
		claim:      func() (*identity.UserClaimRecord, error) { return identity.ReadUserClaim(dir, gatewayID) },
		readConfig: rpc.ConfigGet, fetch: broker.Base.FetchSubscriptionCredentials,
		call: worker.call, restart: rpc.GatewayRestartRequest,
	}
}
