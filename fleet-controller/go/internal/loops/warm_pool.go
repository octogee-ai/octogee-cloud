package loops

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

const (
	DefaultWarmPoolSReplicas       = 3
	DefaultWarmPoolReconcilePeriod = 5 * time.Second
	warmPoolAppLabel               = "octogee-gateway"
	warmPoolTierLabelKey           = "octogee.ai/warm-pool"
	warmPoolStateLabelKey          = "octogee.ai/pool-state"
	warmPoolSlotLabelKey           = "octogee.ai/warm-slot"
	warmPoolSpecHashAnnotationKey  = "octogee.ai/warm-spec-hash"
	warmPoolStandbyState           = "standby"
	warmPoolDefaultPreStopTimeoutS = 20
	warmPoolDefaultGracePeriodS    = 30
	maxWarmSlotCreateAttempts      = 5
)

// ParseWarmPoolReplicas parses WARM_POOL_S_REPLICAS from env, defaulting to
// DefaultWarmPoolSReplicas (3) when unset or invalid while honoring explicit 0.
func ParseWarmPoolReplicas(env map[string]string) int {
	raw := strings.TrimSpace(env["WARM_POOL_S_REPLICAS"])
	if raw == "" {
		return DefaultWarmPoolSReplicas
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return DefaultWarmPoolSReplicas
	}
	return n
}

// WarmPoolConfig configures WarmPoolController.
type WarmPoolConfig struct {
	Client                *kube.Client
	Namespace             string
	ControlPlaneNamespace string
	SharedSecretsEnsurer  *kube.SharedGatewaySecretsEnsurer
	ChartPath             string
	ReleaseEnvironment    string
	TargetReplicas        int
	RuntimeClassName      string
	NodeSelector          map[string]string
	PublicAppOrigins      string
	Env                   map[string]string
	ResolveCurrentImages  func(ctx context.Context) (gatewayImage, edgeImage string, err error)
	SlotIDGen             func() (string, error)
	Logger                *servicelogger.Logger
	Now                   func() time.Time
}

type warmGatewayValuesFile struct {
	AllowOlderOpenclawMainBuilds bool              `yaml:"allowOlderOpenclawMainBuilds"`
	ComputeClass                 string            `yaml:"computeClass"`
	NodeSelector                 map[string]string `yaml:"nodeSelector"`
	Env                          map[string]any    `yaml:"env"`
	GatewayEdge                  struct {
		PublicAppOrigins []string          `yaml:"publicAppOrigins"`
		Env              map[string]string `yaml:"env"`
	} `yaml:"gatewayEdge"`
}

func loadWarmGatewayValues(cfg WarmPoolConfig) warmGatewayValuesFile {
	var candidates []string
	if explicit := strings.TrimSpace(cfg.Env["GATEWAY_VALUES_FILE"]); explicit != "" {
		candidates = append(candidates, explicit)
	}
	chartDir := strings.TrimSpace(cfg.ChartPath)
	if chartDir == "" {
		chartDir = "/charts/octogee-gateway"
	}
	if relEnv := strings.TrimSpace(cfg.ReleaseEnvironment); relEnv != "" {
		candidates = append(candidates, filepath.Join(chartDir, "values."+relEnv+".yaml"))
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var parsed warmGatewayValuesFile
		if yaml.Unmarshal(raw, &parsed) == nil {
			return parsed
		}
	}
	return warmGatewayValuesFile{}
}

func valString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func extractImageTagFromRef(imageRef string) string {
	trimmed := strings.TrimSpace(imageRef)
	if trimmed == "" {
		return ""
	}
	lastSlash := strings.LastIndex(trimmed, "/")
	tail := trimmed
	if lastSlash >= 0 {
		tail = trimmed[lastSlash+1:]
	}
	atIdx := strings.Index(tail, "@")
	colonIdx := strings.Index(tail, ":")
	if colonIdx >= 0 && (atIdx < 0 || colonIdx < atIdx) {
		return tail[colonIdx+1:]
	}
	if atIdx >= 0 {
		return tail[atIdx+1:]
	}
	return ""
}

// WarmPoolTickResult summarizes one warm-pool reconciliation pass.
type WarmPoolTickResult struct {
	TargetReplicas  int
	CurrentStandby  int
	Created         int
	DrainedOutdated int
	CleanedFailed   int
	TrimmedExcess   int
}

// WarmPoolController maintains a pool of pre-booted bare "S" Spot gVisor pods
// in standby mode, each with its own slot ServiceAccount and edge-only Ed25519
// turn-capability signing Secret.
type WarmPoolController struct {
	cfg WarmPoolConfig
}

func NewWarmPoolController(cfg WarmPoolConfig) *WarmPoolController {
	if strings.TrimSpace(cfg.Namespace) == "" && cfg.Client != nil {
		cfg.Namespace = cfg.Client.Namespace
	}
	if strings.TrimSpace(cfg.Namespace) == "" {
		cfg.Namespace = "default"
	}
	if strings.TrimSpace(cfg.ControlPlaneNamespace) == "" {
		cfg.ControlPlaneNamespace = cfg.Namespace
	}
	if strings.TrimSpace(cfg.RuntimeClassName) == "" {
		cfg.RuntimeClassName = "gvisor"
	}
	if cfg.SlotIDGen == nil {
		cfg.SlotIDGen = generateWarmSlotID
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &WarmPoolController{cfg: cfg}
}

func generateWarmSlotID() (string, error) {
	buf := make([]byte, 5)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func warmPodImages(pod kube.K8sObject) (gwImg, edgeImg string) {
	containers, _ := pod.Spec["containers"].([]any)
	for _, raw := range containers {
		c, _ := raw.(map[string]any)
		if c == nil {
			continue
		}
		name, _ := c["name"].(string)
		img, _ := c["image"].(string)
		switch name {
		case "gateway":
			gwImg = strings.TrimSpace(img)
		case "gateway-edge":
			edgeImg = strings.TrimSpace(img)
		}
	}
	return gwImg, edgeImg
}

func warmPodSlotID(pod kube.K8sObject) string {
	if slot := strings.TrimSpace(pod.Metadata.Labels[warmPoolSlotLabelKey]); slot != "" {
		return slot
	}
	if slot, ok := strings.CutPrefix(pod.Metadata.Name, sleepdriver.WarmSlotPodPrefix); ok {
		return strings.TrimSpace(slot)
	}
	return ""
}

func hasTerminatedContainer(pod kube.K8sObject) bool {
	checkStatuses := func(key string, onlyNonZero bool) bool {
		rawList, _ := pod.Status[key].([]any)
		for _, raw := range rawList {
			cs, _ := raw.(map[string]any)
			if cs == nil {
				continue
			}
			for _, stateKey := range []string{"state", "lastState"} {
				st, _ := cs[stateKey].(map[string]any)
				if st == nil {
					continue
				}
				term, _ := st["terminated"].(map[string]any)
				if term == nil {
					continue
				}
				if !onlyNonZero {
					return true
				}
				if code, ok := term["exitCode"].(float64); ok && code != 0 {
					return true
				}
			}
		}
		return false
	}
	return checkStatuses("containerStatuses", false) || checkStatuses("initContainerStatuses", true)
}

func computeWarmSpecHash(podSpec map[string]any) string {
	raw, err := json.Marshal(podSpec)
	if err != nil {
		return ""
	}
	var cloned map[string]any
	if err := json.Unmarshal(raw, &cloned); err != nil {
		return ""
	}
	cloned["serviceAccountName"] = ""
	if containers, ok := cloned["containers"].([]any); ok {
		for _, rawC := range containers {
			c, _ := rawC.(map[string]any)
			if c == nil {
				continue
			}
			envs, _ := c["env"].([]any)
			for _, rawE := range envs {
				e, _ := rawE.(map[string]any)
				if e == nil {
					continue
				}
				switch e["name"] {
				case "K8S_SERVICE_ACCOUNT_NAME":
					e["value"] = ""
				case "TURN_CAPABILITY_SIGNING_KEY":
					if vf, ok := e["valueFrom"].(map[string]any); ok {
						if ref, ok := vf["secretKeyRef"].(map[string]any); ok {
							ref["name"] = ""
						}
					}
				}
			}
		}
	}
	norm, err := json.Marshal(cloned)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(norm)
	return hex.EncodeToString(sum[:])
}

func deletePreconditions(podUID, podRV string) any {
	precond := map[string]any{}
	if strings.TrimSpace(podUID) != "" {
		precond["uid"] = strings.TrimSpace(podUID)
	}
	if strings.TrimSpace(podRV) != "" {
		precond["resourceVersion"] = strings.TrimSpace(podRV)
	}
	if len(precond) == 0 {
		return nil
	}
	return map[string]any{
		"apiVersion":    "v1",
		"kind":          "DeleteOptions",
		"preconditions": precond,
	}
}

func (c *WarmPoolController) deleteStandbySlot(ctx context.Context, podName, podUID, podRV, slotID string) error {
	ns := c.cfg.Namespace
	if podName != "" {
		podPath, err := kube.ResourcePath("v1", "Pod", ns, podName)
		if err != nil {
			return err
		}
		deleteOpts := deletePreconditions(podUID, podRV)
		if _, err := c.cfg.Client.DeleteWithOptions(ctx, podPath, nil, deleteOpts); err != nil && !kube.IsNotFoundError(err) {
			// Stop immediately on any pod delete failure (including 409 Conflict
			// from a concurrent claim) so we never destroy an active slot's KSA/Secret.
			return fmt.Errorf("delete standby pod %s/%s: %w", ns, podName, err)
		}
	}
	var errs []error
	if slotID != "" {
		saPath, err := kube.ResourcePath("v1", "ServiceAccount", ns, sleepdriver.WarmSlotSAPrefix+slotID)
		if err != nil {
			errs = append(errs, err)
		} else if _, err := c.cfg.Client.Delete(ctx, saPath, nil); err != nil && !kube.IsNotFoundError(err) {
			errs = append(errs, fmt.Errorf("delete slot SA %s/%s: %w", ns, sleepdriver.WarmSlotSAPrefix+slotID, err))
		}
		secPath, err := kube.ResourcePath("v1", "Secret", ns, sleepdriver.WarmSlotTurnCapPrefix+slotID)
		if err != nil {
			errs = append(errs, err)
		} else if _, err := c.cfg.Client.Delete(ctx, secPath, nil); err != nil && !kube.IsNotFoundError(err) {
			errs = append(errs, fmt.Errorf("delete slot turn-cap secret %s/%s: %w", ns, sleepdriver.WarmSlotTurnCapPrefix+slotID, err))
		}
	}
	return errors.Join(errs...)
}

func (c *WarmPoolController) createStandbySlot(ctx context.Context, gatewayImage, edgeImage string) error {
	ns := c.cfg.Namespace
	for attempt := 0; attempt < maxWarmSlotCreateAttempts; attempt++ {
		slotID, err := c.cfg.SlotIDGen()
		if err != nil {
			return fmt.Errorf("generate warm slot ID: %w", err)
		}
		slotID = strings.TrimSpace(slotID)
		if slotID == "" {
			return errors.New("empty warm slot ID")
		}
		saName := sleepdriver.WarmSlotSAPrefix + slotID
		secretName := sleepdriver.WarmSlotTurnCapPrefix + slotID
		podName := sleepdriver.WarmSlotPodPrefix + slotID

		createdSA := false
		createdSecret := false
		cleanup := func(deletePod bool) {
			if !deletePod && !createdSA && !createdSecret {
				return
			}
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if deletePod {
				podPath, pathErr := kube.ResourcePath("v1", "Pod", ns, podName)
				if pathErr == nil {
					var existingPod kube.K8sObject
					found, getErr := c.cfg.Client.Get(cleanupCtx, podPath, &existingPod)
					if getErr != nil {
						return
					}
					if found {
						if existingPod.Metadata.Labels[sleepdriver.WarmPoolStateLabelKey] != "standby" {
							return
						}
						delOpts := deletePreconditions(existingPod.Metadata.UID, existingPod.Metadata.ResourceVersion)
						if _, delErr := c.cfg.Client.DeleteWithOptions(cleanupCtx, podPath, nil, delOpts); delErr != nil && !kube.IsNotFoundError(delErr) {
							return
						}
					}
				}
			}
			if createdSecret {
				if secPath, pathErr := kube.ResourcePath("v1", "Secret", ns, secretName); pathErr == nil {
					_, _ = c.cfg.Client.Delete(cleanupCtx, secPath, nil)
				}
			}
			if createdSA {
				if saPath, pathErr := kube.ResourcePath("v1", "ServiceAccount", ns, saName); pathErr == nil {
					_, _ = c.cfg.Client.Delete(cleanupCtx, saPath, nil)
				}
			}
		}

		// 1. Create per-slot ServiceAccount.
		saManifest := map[string]any{
			"apiVersion": "v1",
			"kind":       "ServiceAccount",
			"metadata": map[string]any{
				"name":      saName,
				"namespace": ns,
				"labels": map[string]string{
					"app.kubernetes.io/part-of":    "octogee-gateway",
					"app.kubernetes.io/managed-by": "glm-controller",
					warmPoolTierLabelKey:           "s",
					warmPoolSlotLabelKey:           slotID,
				},
			},
		}
		saPath, err := kube.ResourcePath("v1", "ServiceAccount", ns, "")
		if err != nil {
			return err
		}
		if err := c.cfg.Client.Create(ctx, saPath, saManifest, nil); err != nil {
			if kube.IsAlreadyExistsError(err) {
				continue
			}
			return fmt.Errorf("create warm slot ServiceAccount %s/%s: %w", ns, saName, err)
		}
		createdSA = true

		// 2. Create edge-only Ed25519 turn-capability signing Secret.
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			cleanup(false)
			return fmt.Errorf("generate Ed25519 turn capability key: %w", err)
		}
		privDER, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			cleanup(false)
			return err
		}
		pubDER, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			cleanup(false)
			return err
		}
		privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
		pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
		kid := turncap.KeyIDFromPublicKey(pub)

		secManifest := map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"type":       "Opaque",
			"metadata": map[string]any{
				"name":      secretName,
				"namespace": ns,
				"labels": map[string]string{
					"app.kubernetes.io/part-of":    "octogee-gateway",
					"app.kubernetes.io/managed-by": "glm-controller",
					"octogee.io/secret-role":       "turn-capability",
					warmPoolTierLabelKey:           "s",
					warmPoolSlotLabelKey:           slotID,
				},
				"annotations": map[string]string{
					"octogee.ai/public-key": pubPEM,
					"octogee.ai/kid":        kid,
				},
			},
			"data": map[string]string{
				"private-key": base64.StdEncoding.EncodeToString([]byte(privPEM)),
				"public-key":  base64.StdEncoding.EncodeToString([]byte(pubPEM)),
				"kid":         base64.StdEncoding.EncodeToString([]byte(kid)),
			},
		}
		secPath, err := kube.ResourcePath("v1", "Secret", ns, "")
		if err != nil {
			cleanup(false)
			return err
		}
		if err := c.cfg.Client.Create(ctx, secPath, secManifest, nil); err != nil {
			cleanup(false)
			if kube.IsAlreadyExistsError(err) {
				continue
			}
			return fmt.Errorf("create warm slot turn capability secret %s/%s: %w", ns, secretName, err)
		}
		createdSecret = true

		// 3. Create bare "S" Spot gVisor standby Pod.
		podManifest := c.buildStandbyPodManifest(podName, slotID, saName, secretName, gatewayImage, edgeImage)
		podCollPath, err := kube.ResourcePath("v1", "Pod", ns, "")
		if err != nil {
			cleanup(false)
			return err
		}
		if err := c.cfg.Client.Create(ctx, podCollPath, podManifest, nil); err != nil {
			if kube.IsAlreadyExistsError(err) {
				cleanup(false)
				continue
			}
			cleanup(true)
			return fmt.Errorf("create warm standby pod %s/%s: %w", ns, podName, err)
		}
		return nil
	}
	return fmt.Errorf("exhausted %d attempts generating unique warm slot ID", maxWarmSlotCreateAttempts)
}

func (c *WarmPoolController) envOr(key, fallback string) string {
	if v := strings.TrimSpace(c.cfg.Env[key]); v != "" {
		return v
	}
	return fallback
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (c *WarmPoolController) buildStandbyPodManifest(podName, slotID, saName, turnCapSecretName, gatewayImage, edgeImage string) map[string]any {
	ns := c.cfg.Namespace
	cpNS := c.cfg.ControlPlaneNamespace
	gwVals := loadWarmGatewayValues(c.cfg)

	llmBrokerURL := firstNonEmpty(valString(gwVals.Env, "llmBrokerUrl"), c.envOr("LLM_BROKER_URL", ""), fmt.Sprintf("http://llm-broker.%s.svc.cluster.local:3010", cpNS))
	llmBrokerTrimmed := strings.TrimRight(llmBrokerURL, "/")
	mmInternalURL := firstNonEmpty(valString(gwVals.Env, "mmInternalUrl"), valString(gwVals.Env, "mmUrl"), c.envOr("MM_INTERNAL_URL", ""), fmt.Sprintf("http://mattermost.%s.svc.cluster.local:8065", cpNS))
	mmURL := firstNonEmpty(valString(gwVals.Env, "mmUrl"), mmInternalURL)
	mmSiteURL := firstNonEmpty(valString(gwVals.Env, "mmSiteUrl"), c.envOr("MM_SITE_URL", ""), mmURL)
	apiURL := fmt.Sprintf("http://octogee-api.%s.svc.cluster.local:3001", cpNS)
	giteaAPIURL := firstNonEmpty(valString(gwVals.Env, "gitApiUrl"), c.envOr("GIT_API_URL", ""), fmt.Sprintf("http://octogee-gitea-http.%s.svc.cluster.local:3000/api/v1", cpNS))
	giteaSSHHost := firstNonEmpty(valString(gwVals.Env, "gitSshHost"), c.envOr("GIT_SSH_HOST", ""), fmt.Sprintf("octogee-gitea-ssh.%s.svc.cluster.local", cpNS))

	var originsFromValues string
	if len(gwVals.GatewayEdge.PublicAppOrigins) > 0 {
		var cleaned []string
		for _, o := range gwVals.GatewayEdge.PublicAppOrigins {
			if t := strings.TrimSpace(o); t != "" {
				cleaned = append(cleaned, t)
			}
		}
		originsFromValues = strings.Join(cleaned, ",")
	}
	publicAppOrigins := firstNonEmpty(c.cfg.PublicAppOrigins, originsFromValues, c.envOr("PUBLIC_APP_ORIGINS", ""), "https://app.example.com")

	gcloudProject := firstNonEmpty(c.envOr("GCP_PROJECT_ID", ""), c.envOr("GOOGLE_CLOUD_PROJECT", ""), valString(gwVals.Env, "gcloudProject"))
	firebaseProjectID := firstNonEmpty(c.envOr("GCP_PROJECT_ID", ""), valString(gwVals.Env, "firebaseProjectId"), gwVals.GatewayEdge.Env["FIREBASE_PROJECT_ID"])
	logLevel := firstNonEmpty(valString(gwVals.Env, "logLevel"), "info")
	logKeepLong := firstNonEmpty(valString(gwVals.Env, "logKeepLongIdentifiers"), "false")
	openclawLogLevel := firstNonEmpty(valString(gwVals.Env, "openclawLogLevel"), "info")
	appURL := firstNonEmpty(gwVals.GatewayEdge.Env["APP_URL"], valString(gwVals.Env, "appUrl"), "https://app.example.com")
	apiPublicURL := firstNonEmpty(valString(gwVals.Env, "apiPublicUrl"), gwVals.GatewayEdge.Env["API_PUBLIC_URL"])
	gatewayImageTag := extractImageTagFromRef(gatewayImage)

	var nodeSelector map[string]string
	if len(c.cfg.NodeSelector) > 0 {
		nodeSelector = maps.Clone(c.cfg.NodeSelector)
	} else if computeClass := firstNonEmpty(c.envOr("GATEWAY_COMPUTE_CLASS", ""), gwVals.ComputeClass); computeClass != "" {
		nodeSelector = map[string]string{
			"cloud.google.com/compute-class": computeClass,
			"kubernetes.io/arch":             "amd64",
		}
	} else {
		nodeSelector = map[string]string{
			"cloud.google.com/gke-spot": "true",
			"kubernetes.io/arch":        "amd64",
		}
		for k, v := range gwVals.NodeSelector {
			if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
				nodeSelector[k] = v
			}
		}
	}

	gwEnv := []any{
		map[string]any{"name": "OCTOGEE_WARM_STANDBY", "value": "true"},
		map[string]any{"name": "LOG_LEVEL", "value": logLevel},
		map[string]any{"name": "LOG_KEEP_LONG_IDENTIFIERS", "value": logKeepLong},
		map[string]any{"name": "HOME", "value": "/home/node"},
		map[string]any{"name": "OPENCLAW_DIR", "value": "/home/node/.openclaw"},
		map[string]any{"name": "OPENCLAW_CONFIG_PATH", "value": "/home/node/.openclaw/system_config/openclaw.json"},
		map[string]any{"name": "OPENCLAW_DASHBOARD_BRIDGE_REQUIRED", "value": "true"},
		map[string]any{"name": "OPENCLAW_CONTROL_IDENTITY", "value": "per-user"},
		map[string]any{"name": "NPM_CONFIG_CACHE", "value": "/work/cache/npm"},
		map[string]any{"name": "OCTOGEE_BUILDER_TOOLCHAIN_ROOT", "value": "/work/cache/toolchains"},
		map[string]any{"name": "CUSTOMERS_DIR", "value": "/home/node/.openclaw/customers"},
		map[string]any{"name": "AGENTS_DIR", "value": "/home/node/.openclaw/agents"},
		map[string]any{"name": "K8S_NAMESPACE", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.namespace"}}},
		map[string]any{"name": "CONTROL_PLANE_NAMESPACE", "value": cpNS},
		map[string]any{"name": "POD_UID", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.uid"}}},
		map[string]any{"name": "OCTOGEE_POD_UID_FILE", "value": "/var/run/octogee/pod-info/uid"},
		map[string]any{"name": "GCLOUD_PROJECT", "value": gcloudProject},
		map[string]any{"name": "CLOUDSDK_CORE_PROJECT", "value": gcloudProject},
		map[string]any{"name": "GCP_PROJECT_ID", "value": gcloudProject},
		map[string]any{"name": "FIREBASE_PROJECT_ID", "value": firebaseProjectID},
		map[string]any{"name": "AGENT_PREFIX", "value": valString(gwVals.Env, "agentPrefix")},
		map[string]any{"name": "GATEWAY_IMAGE_TAG", "value": gatewayImageTag},
		map[string]any{"name": "GATEWAY_CLASS", "value": "isolated"},
		map[string]any{"name": "GATEWAY_PROFILE", "value": "isolated"},
		map[string]any{"name": "GATEWAY_RUNTIME_KIND", "value": "cluster"},
		map[string]any{"name": "GATEWAY_EPHEMERAL_HOME", "value": "true"},
		map[string]any{"name": "UV_THREADPOOL_SIZE", "value": "4"},
		map[string]any{"name": "NODE_OPTIONS", "value": "--no-deprecation --max-old-space-size=3072"},
		map[string]any{"name": "ANTHROPIC_BASE_URL", "value": llmBrokerURL},
		map[string]any{"name": "OPENROUTER_BASE_URL", "value": llmBrokerTrimmed + "/v1"},
		map[string]any{"name": "PLATFORM_OPENAI_BASE_URL", "value": llmBrokerTrimmed + "/v1"},
		map[string]any{"name": "GITHUB_ORG", "value": valString(gwVals.Env, "githubOrg")},
		map[string]any{"name": "MM_URL", "value": mmURL},
		map[string]any{"name": "MM_SITE_URL", "value": mmSiteURL},
		map[string]any{"name": "MM_INTERACTIONS_ALLOWED_SOURCE_IPS", "value": "127.0.0.1"},
		map[string]any{"name": "MM_REPLY_TO_MODE", "value": valString(gwVals.Env, "mmReplyToMode")},
		map[string]any{"name": "MM_STREAMING_MODE", "value": valString(gwVals.Env, "mmStreamingMode")},
		map[string]any{"name": "GIT_API_URL", "value": giteaAPIURL},
		map[string]any{"name": "GIT_SSH_HOST", "value": giteaSSHHost},
		map[string]any{"name": "API_PUBLIC_URL", "value": apiPublicURL},
		map[string]any{"name": "APP_URL", "value": appURL},
		map[string]any{"name": "PUBLIC_APP_ORIGINS", "value": publicAppOrigins},
		map[string]any{"name": "OPENCLAW_LOG_LEVEL", "value": openclawLogLevel},
		map[string]any{"name": "FLEET_CONTROLLER_PORT", "value": "3003"},
		map[string]any{"name": "OCTOGEE_BUILDER_NPM_FALLBACK_REGISTRY", "value": valString(gwVals.Env, "builderNpmFallbackRegistry")},
		map[string]any{"name": "MIGRATION_RSYNC_PORT", "value": "30873"},
		map[string]any{"name": "GATEWAY_EDGE_INTERNAL_URL", "value": "http://127.0.0.1:3001"},
		map[string]any{"name": "GITEA_ADMIN_BROKER_URL", "value": apiURL},
		map[string]any{"name": "FLEET_BROKER_URL", "value": apiURL},
		map[string]any{"name": "OCTOGEE_API_SA_TOKEN_PATH", "value": "/var/run/secrets/octogee-gateway-broker/token"},
		map[string]any{"name": "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH", "value": "/var/run/secrets/octogee-gateway-credentials/token"},
		map[string]any{
			"name": "FLEET_CONTROLLER_PUBLIC_KEY",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": "octogee-fleet-controller", "key": "public-key"},
			},
		},
	}
	if gwVals.AllowOlderOpenclawMainBuilds && strings.Contains(gatewayImageTag, "-main.") {
		gwEnv = append(gwEnv, map[string]any{"name": "OPENCLAW_ALLOW_OLDER_BINARY_DESTRUCTIVE_ACTIONS", "value": "1"})
	}
	if valString(gwVals.Env, "platformMetaEnabled") == "true" {
		gwEnv = append(gwEnv, map[string]any{"name": "PLATFORM_META_BASE_URL", "value": llmBrokerTrimmed + "/v1"})
	}
	if valString(gwVals.Env, "platformVertexEnabled") == "true" {
		gwEnv = append(gwEnv, map[string]any{"name": "PLATFORM_VERTEX_BASE_URL", "value": llmBrokerTrimmed})
	}
	if embEnabled := valString(gwVals.Env, "openaiEmbeddingsEnabled"); embEnabled != "" {
		gwEnv = append(gwEnv, map[string]any{"name": "OPENAI_EMBEDDINGS_ENABLED", "value": embEnabled})
	}
	if embModel := valString(gwVals.Env, "openaiEmbeddingsModel"); embModel != "" {
		gwEnv = append(gwEnv, map[string]any{"name": "OPENAI_EMBEDDINGS_MODEL", "value": embModel})
	}

	edgeEnv := []any{
		map[string]any{"name": "OCTOGEE_WARM_STANDBY", "value": "true"},
		map[string]any{"name": "LOG_LEVEL", "value": logLevel},
		map[string]any{"name": "LOG_KEEP_LONG_IDENTIFIERS", "value": logKeepLong},
		map[string]any{"name": "PORT", "value": "3001"},
		map[string]any{"name": "PUBLIC_APP_ORIGINS", "value": publicAppOrigins},
		map[string]any{"name": "K8S_NAMESPACE", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.namespace"}}},
		map[string]any{"name": "CONTROL_PLANE_NAMESPACE", "value": cpNS},
		map[string]any{"name": "K8S_SERVICE_ACCOUNT_NAME", "value": saName},
		map[string]any{"name": "OPENCLAW_GATEWAY_URL", "value": "http://127.0.0.1:18789"},
		map[string]any{"name": "GATEWAY_API_URL", "value": "http://127.0.0.1:18789"},
		map[string]any{"name": "OPENCLAW_GATEWAY_DEVICE_TOKEN_PATH", "value": "/var/run/octogee/openclaw-device-auth/token"},
		map[string]any{"name": "OPENCLAW_CONFIG", "value": "/home/node/.openclaw/system_config/openclaw.json"},
		map[string]any{"name": "OPENCLAW_DIR", "value": "/home/node/.openclaw"},
		map[string]any{"name": "OPENCLAW_CONFIG_PATH", "value": "/home/node/.openclaw/system_config/openclaw.json"},
		map[string]any{"name": "OPENCLAW_CONTROL_IDENTITY", "value": "per-user"},
		map[string]any{"name": "OPENCLAW_DASHBOARD_BRIDGE_ENABLED", "value": "true"},
		map[string]any{"name": "OPENCLAW_CONTROL_BROKER_URL", "value": apiURL},
		map[string]any{"name": "GATEWAY_CLASS", "value": "isolated"},
		map[string]any{"name": "GATEWAY_PROFILE", "value": "isolated"},
		map[string]any{"name": "GATEWAY_RUNTIME_KIND", "value": "cluster"},
		map[string]any{"name": "GATEWAY_EPHEMERAL_HOME", "value": "true"},
		map[string]any{"name": "OPENROUTER_BASE_URL", "value": llmBrokerTrimmed + "/v1"},
		map[string]any{"name": "PLATFORM_OPENAI_BASE_URL", "value": llmBrokerTrimmed + "/v1"},
		map[string]any{"name": "GATEWAY_EDGE_INTERNAL_URL", "value": "http://localhost:3001"},
		map[string]any{"name": "MM_INTERNAL_URL", "value": mmInternalURL},
		map[string]any{"name": "MM_PUBLIC_URL", "value": mmInternalURL},
		map[string]any{"name": "OPENCLAW_RUNTIME_BROKER_URL", "value": apiURL},
		map[string]any{"name": "CONNECTOR_TOKEN_BROKER_URL", "value": apiURL},
		map[string]any{"name": "WORKSPACE_COMMIT_PROOF_BROKER_URL", "value": apiURL},
		map[string]any{"name": "FLEET_BROKER_URL", "value": apiURL},
		map[string]any{"name": "OCTOGEE_API_SA_TOKEN_PATH", "value": "/var/run/secrets/octogee-api/token"},
		map[string]any{"name": "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH", "value": "/var/run/secrets/octogee-gateway-credentials/token"},
		map[string]any{"name": "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH", "value": "/var/run/secrets/octogee-sidecar-broker/token"},
		map[string]any{"name": "OCTOGEE_ALLOWED_WS_ORIGINS", "value": valString(gwVals.Env, "allowedWsOrigins")},
		map[string]any{
			"name": "FLEET_CONTROLLER_PUBLIC_KEY",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": "octogee-fleet-controller", "key": "public-key"},
			},
		},
		map[string]any{
			"name": "AGENT_CONTROL_ROUTER_PUBLIC_KEY",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": "agent-control-router", "key": "public-key"},
			},
		},
		map[string]any{
			"name": "BYOT_SYNC_INTERNAL_PUBLIC_KEY",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": "byot-sync-internal", "key": "public-key"},
			},
		},
		// Ed25519 turn capability signing key: strictly mounted ONLY in gateway-edge.
		map[string]any{
			"name": "TURN_CAPABILITY_SIGNING_KEY",
			"valueFrom": map[string]any{
				"secretKeyRef": map[string]any{"name": turnCapSecretName, "key": "private-key"},
			},
		},
	}
	if valString(gwVals.Env, "platformMetaEnabled") == "true" {
		edgeEnv = append(edgeEnv, map[string]any{"name": "PLATFORM_META_BASE_URL", "value": llmBrokerTrimmed + "/v1"})
	}
	if valString(gwVals.Env, "platformVertexEnabled") == "true" {
		edgeEnv = append(edgeEnv, map[string]any{"name": "PLATFORM_VERTEX_BASE_URL", "value": llmBrokerTrimmed})
	}
	if giteaPublicBase := valString(gwVals.Env, "giteaPublicBaseUrl"); giteaPublicBase != "" {
		edgeEnv = append(edgeEnv, map[string]any{"name": "GITEA_PUBLIC_BASE_URL", "value": giteaPublicBase})
	}
	extraEdgeEnv := map[string]string{}
	for k, v := range gwVals.GatewayEdge.Env {
		if k == "OCTOGEE_KMS_KEY_NAME" || strings.TrimSpace(v) == "" {
			continue
		}
		extraEdgeEnv[k] = strings.TrimSpace(v)
	}
	if v := c.envOr("DEPLOYMENT_TARGET_ID", ""); v != "" {
		extraEdgeEnv["DEPLOYMENT_TARGET_ID"] = v
	}
	if gcloudProject != "" {
		extraEdgeEnv["FIREBASE_PROJECT_ID"] = firebaseProjectID
		extraEdgeEnv["GCLOUD_PROJECT"] = gcloudProject
		extraEdgeEnv["GCP_PROJECT_ID"] = gcloudProject
	}
	if v := c.envOr("GATEWAY_SERVICE_ACCOUNT", ""); v != "" {
		extraEdgeEnv["GATEWAY_SERVICE_ACCOUNT"] = v
	}
	var extraEdgeKeys []string
	for k := range extraEdgeEnv {
		extraEdgeKeys = append(extraEdgeKeys, k)
	}
	sort.Strings(extraEdgeKeys)
	for _, k := range extraEdgeKeys {
		edgeEnv = append(edgeEnv, map[string]any{"name": k, "value": extraEdgeEnv[k]})
	}

	podSpec := map[string]any{
		"restartPolicy":                 "Never",
		"serviceAccountName":            saName,
		"automountServiceAccountToken":  false,
		"runtimeClassName":              c.cfg.RuntimeClassName,
		"terminationGracePeriodSeconds": warmPoolDefaultGracePeriodS,
		"nodeSelector":                  nodeSelector,
		"securityContext": map[string]any{
			"runAsNonRoot":        true,
			"runAsUser":           1000,
			"runAsGroup":          1000,
			"fsGroup":             1000,
			"fsGroupChangePolicy": "OnRootMismatch",
			"seccompProfile":      map[string]any{"type": "RuntimeDefault"},
		},
		"initContainers": []any{
			map[string]any{
				"name":  "fix-perms",
				"image": gatewayImage,
				"command": []string{
					"sh", "-c",
					`set -eu
chown 1000:1000 /home/node
chmod 0755 /home/node
exec setpriv --reuid=1000 --regid=1000 --keep-groups sh -c '
  set -eu
  cp -rn /etc/skel/. /home/node/
  mkdir -p /home/node/.npm-cache
  install -m 0500 /octogee/scripts/secret-resolver.mjs /octogee-secret-resolver/secret-resolver.mjs
'`,
				},
				"securityContext": map[string]any{
					"runAsUser":                0,
					"runAsNonRoot":             false,
					"allowPrivilegeEscalation": false,
					"capabilities": map[string]any{
						"drop": []string{"ALL"},
						"add":  []string{"CHOWN", "FOWNER", "SETUID", "SETGID"},
					},
				},
				"volumeMounts": []any{
					map[string]any{"name": "data", "mountPath": "/home/node", "subPath": "home"},
					map[string]any{"name": "builder-cache", "mountPath": "/work/cache"},
					map[string]any{"name": "secret-resolver", "mountPath": "/octogee-secret-resolver"},
				},
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "50m", "memory": "32Mi"},
				},
			},
		},
		"containers": []any{
			map[string]any{
				"name":  "gateway",
				"image": gatewayImage,
				"ports": []any{
					map[string]any{"containerPort": 18789},
					map[string]any{"containerPort": 9092, "name": "runner-metrics"},
					map[string]any{"containerPort": 3003, "name": "fleet-http"},
					map[string]any{"containerPort": 30873, "name": "migration-rsync"},
				},
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": false,
					"readOnlyRootFilesystem":   false,
					"capabilities":             map[string]any{"drop": []string{"ALL"}},
				},
				"lifecycle": map[string]any{
					"preStop": map[string]any{
						"exec": map[string]any{
							"command": []string{
								"sh", "-c",
								fmt.Sprintf(`exec > /proc/1/fd/1 2> /proc/1/fd/2
timeout %ds /octogee/gateway/bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/prestop-flush.ts
status=$?
touch /home/node/.openclaw/prestop-finished
exit "$status"`, warmPoolDefaultPreStopTimeoutS),
							},
						},
					},
				},
				"env": gwEnv,
				"volumeMounts": []any{
					map[string]any{"name": "data", "mountPath": "/home/node", "subPath": "home"},
					map[string]any{"name": "builder-cache", "mountPath": "/work/cache"},
					map[string]any{"name": "secret-resolver", "mountPath": "/octogee/scripts/secret-resolver.mjs", "subPath": "secret-resolver.mjs", "readOnly": true},
					map[string]any{"name": "gateway-broker-sa-token", "mountPath": "/var/run/secrets/octogee-gateway-broker", "readOnly": true},
					map[string]any{"name": "gateway-credential-sa-token", "mountPath": "/var/run/secrets/octogee-gateway-credentials", "readOnly": true},
					map[string]any{"name": "pod-info", "mountPath": "/var/run/octogee/pod-info", "readOnly": true},
				},
				"readinessProbe": map[string]any{
					"httpGet":             map[string]any{"path": "/health", "port": 3003},
					"initialDelaySeconds": 1,
					"periodSeconds":       2,
				},
				"livenessProbe": map[string]any{
					"httpGet":             map[string]any{"path": "/health", "port": 3003},
					"initialDelaySeconds": 5,
					"periodSeconds":       10,
					"failureThreshold":    12,
				},
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "1000m", "memory": "4Gi", "ephemeral-storage": "7Gi"},
					"limits":   map[string]any{"cpu": "1000m", "memory": "4Gi", "ephemeral-storage": "7Gi"},
				},
			},
			map[string]any{
				"name":  "gateway-edge",
				"image": edgeImage,
				"ports": []any{
					map[string]any{"containerPort": 3001, "name": "gateway-edge"},
				},
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": false,
					"readOnlyRootFilesystem":   true,
					"capabilities":             map[string]any{"drop": []string{"ALL"}},
				},
				"lifecycle": map[string]any{
					"preStop": map[string]any{
						"exec": map[string]any{
							"command": []string{
								"sh", "-c",
								fmt.Sprintf(`remaining=%d
while [ ! -f /home/node/.openclaw/prestop-finished ] && [ "$remaining" -gt 0 ]; do
  sleep 1
  remaining=$((remaining - 1))
done`, warmPoolDefaultPreStopTimeoutS+2),
							},
						},
					},
				},
				"env": edgeEnv,
				"volumeMounts": []any{
					map[string]any{"name": "data", "mountPath": "/home/node", "subPath": "home"},
					map[string]any{"name": "builder-cache", "mountPath": "/work/cache"},
					map[string]any{"name": "tmp", "mountPath": "/tmp"},
					map[string]any{"name": "openclaw-device-auth", "mountPath": "/var/run/octogee/openclaw-device-auth"},
					map[string]any{"name": "octogee-api-sa-token", "mountPath": "/var/run/secrets/octogee-api", "readOnly": true},
					map[string]any{"name": "gateway-credential-sa-token", "mountPath": "/var/run/secrets/octogee-gateway-credentials", "readOnly": true},
					map[string]any{"name": "sidecar-broker-sa-token", "mountPath": "/var/run/secrets/octogee-sidecar-broker", "readOnly": true},
					map[string]any{"name": "k8s-api-token", "mountPath": "/var/run/secrets/kubernetes.io/serviceaccount", "readOnly": true},
				},
				"readinessProbe": map[string]any{
					"httpGet":             map[string]any{"path": "/health", "port": 3001},
					"initialDelaySeconds": 1,
					"periodSeconds":       2,
				},
				"livenessProbe": map[string]any{
					"httpGet":             map[string]any{"path": "/health", "port": 3001},
					"initialDelaySeconds": 5,
					"periodSeconds":       10,
				},
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "512Mi"},
					"limits":   map[string]any{"cpu": "500m", "memory": "512Mi", "ephemeral-storage": "512Mi"},
				},
			},
		},
		"volumes": []any{
			map[string]any{"name": "data", "emptyDir": map[string]any{"sizeLimit": "4Gi"}},
			map[string]any{"name": "builder-cache", "emptyDir": map[string]any{"sizeLimit": "2Gi"}},
			map[string]any{"name": "tmp", "emptyDir": map[string]any{"sizeLimit": "1Gi"}},
			map[string]any{"name": "secret-resolver", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "16Mi"}},
			map[string]any{"name": "openclaw-device-auth", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "16Mi"}},
			map[string]any{
				"name": "pod-info",
				"downwardAPI": map[string]any{
					"items": []any{
						map[string]any{"path": "uid", "fieldRef": map[string]any{"fieldPath": "metadata.uid"}},
					},
				},
			},
			map[string]any{
				"name": "octogee-api-sa-token",
				"projected": map[string]any{
					"sources": []any{
						map[string]any{"serviceAccountToken": map[string]any{"path": "token", "audience": "octogee-api", "expirationSeconds": 3600}},
					},
				},
			},
			map[string]any{
				"name": "gateway-broker-sa-token",
				"projected": map[string]any{
					"sources": []any{
						map[string]any{"serviceAccountToken": map[string]any{"path": "token", "audience": "octogee-api", "expirationSeconds": 3600}},
					},
				},
			},
			map[string]any{
				"name": "gateway-credential-sa-token",
				"projected": map[string]any{
					"sources": []any{
						map[string]any{"serviceAccountToken": map[string]any{"path": "token", "audience": "octogee-api-gateway-credentials", "expirationSeconds": 3600}},
					},
				},
			},
			map[string]any{
				"name": "sidecar-broker-sa-token",
				"projected": map[string]any{
					"sources": []any{
						map[string]any{"serviceAccountToken": map[string]any{"path": "token", "audience": "octogee-api-sidecar-broker", "expirationSeconds": 3600}},
					},
				},
			},
			map[string]any{
				"name": "k8s-api-token",
				"projected": map[string]any{
					"sources": []any{
						map[string]any{"serviceAccountToken": map[string]any{"path": "token", "expirationSeconds": 3600}},
						map[string]any{"configMap": map[string]any{"name": "kube-root-ca.crt", "items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}}}},
					},
				},
			},
		},
	}

	specHash := computeWarmSpecHash(podSpec)
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      podName,
			"namespace": ns,
			"labels": map[string]string{
				"app":                          warmPoolAppLabel,
				"app.kubernetes.io/part-of":    "octogee-gateway",
				"app.kubernetes.io/managed-by": "glm-controller",
				warmPoolTierLabelKey:           "s",
				warmPoolStateLabelKey:          warmPoolStandbyState,
				warmPoolSlotLabelKey:           slotID,
				"gateway-class":                "isolated",
				"tier":                         "s",
			},
			"annotations": map[string]string{
				warmPoolSpecHashAnnotationKey: specHash,
			},
		},
		"spec": podSpec,
	}
}

// ReconcileOnce drains unclaimed standby pods from older releases or terminal
// phases, trims excess standby pods, sweeps orphaned slot SAs/Secrets, and
// replenishes the warm pool up to TargetReplicas.
func (c *WarmPoolController) ReconcileOnce(ctx context.Context) (WarmPoolTickResult, error) {
	res := WarmPoolTickResult{TargetReplicas: c.cfg.TargetReplicas}
	if c == nil || c.cfg.Client == nil {
		return res, errors.New("warm pool controller requires a Kubernetes client")
	}
	if c.cfg.ResolveCurrentImages == nil {
		return res, errors.New("warm pool controller requires ResolveCurrentImages")
	}
	gwImg, edgeImg, err := c.cfg.ResolveCurrentImages(ctx)
	if err != nil {
		return res, fmt.Errorf("resolve current warm pool images: %w", err)
	}
	gwImg = strings.TrimSpace(gwImg)
	edgeImg = strings.TrimSpace(edgeImg)
	if gwImg == "" || edgeImg == "" {
		return res, nil
	}
	if c.cfg.SharedSecretsEnsurer != nil && c.cfg.ControlPlaneNamespace != "" && c.cfg.Namespace != "" && c.cfg.ControlPlaneNamespace != c.cfg.Namespace {
		if err := c.cfg.SharedSecretsEnsurer.EnsureSharedGatewaySecrets(ctx, c.cfg.ControlPlaneNamespace, c.cfg.Namespace); err != nil {
			return res, fmt.Errorf("sync shared gateway secrets into %s: %w", c.cfg.Namespace, err)
		}
	}

	templatePod := c.buildStandbyPodManifest("", "", "", "", gwImg, edgeImg)
	templateSpec, _ := templatePod["spec"].(map[string]any)
	desiredSpecHash := computeWarmSpecHash(templateSpec)

	allWarmPods, err := c.cfg.Client.ListResources(ctx, "v1", "Pod", c.cfg.Namespace, warmPoolTierLabelKey+"=s")
	if err != nil {
		return res, fmt.Errorf("list warm pool pods: %w", err)
	}
	liveSlots := map[string]bool{}
	for _, pod := range allWarmPods.Items {
		if slotID := warmPodSlotID(pod); slotID != "" {
			liveSlots[slotID] = true
		}
	}

	var errs []error
	// Sweep orphaned slot SAs and turn-capability Secrets whose pod no longer exists.
	if saList, saErr := c.cfg.Client.ListResources(ctx, "v1", "ServiceAccount", c.cfg.Namespace, warmPoolTierLabelKey+"=s"); saErr == nil && saList != nil {
		for _, sa := range saList.Items {
			slotID := strings.TrimSpace(sa.Metadata.Labels[warmPoolSlotLabelKey])
			if slotID == "" || liveSlots[slotID] {
				continue
			}
			saPath, pErr := kube.ResourcePath("v1", "ServiceAccount", c.cfg.Namespace, sa.Metadata.Name)
			if pErr != nil {
				errs = append(errs, pErr)
				continue
			}
			if _, delErr := c.cfg.Client.Delete(ctx, saPath, nil); delErr != nil && !kube.IsNotFoundError(delErr) {
				errs = append(errs, fmt.Errorf("sweep orphaned slot SA %s/%s: %w", c.cfg.Namespace, sa.Metadata.Name, delErr))
			}
		}
	} else if saErr != nil && !kube.IsNotFoundError(saErr) {
		errs = append(errs, fmt.Errorf("list warm slot ServiceAccounts: %w", saErr))
	}
	if secList, secErr := c.cfg.Client.ListResources(ctx, "v1", "Secret", c.cfg.Namespace, warmPoolTierLabelKey+"=s"); secErr == nil && secList != nil {
		for _, sec := range secList.Items {
			slotID := strings.TrimSpace(sec.Metadata.Labels[warmPoolSlotLabelKey])
			if slotID == "" || liveSlots[slotID] {
				continue
			}
			secPath, pErr := kube.ResourcePath("v1", "Secret", c.cfg.Namespace, sec.Metadata.Name)
			if pErr != nil {
				errs = append(errs, pErr)
				continue
			}
			if _, delErr := c.cfg.Client.Delete(ctx, secPath, nil); delErr != nil && !kube.IsNotFoundError(delErr) {
				errs = append(errs, fmt.Errorf("sweep orphaned slot secret %s/%s: %w", c.cfg.Namespace, sec.Metadata.Name, delErr))
			}
		}
	} else if secErr != nil && !kube.IsNotFoundError(secErr) {
		errs = append(errs, fmt.Errorf("list warm slot Secrets: %w", secErr))
	}

	list, err := c.cfg.Client.ListResources(ctx, "v1", "Pod", c.cfg.Namespace, sleepdriver.WarmPoolStandbySelector)
	if err != nil {
		return res, fmt.Errorf("list warm pool standby pods: %w", err)
	}

	var current []kube.K8sObject
	for _, pod := range list.Items {
		if strings.TrimSpace(pod.Metadata.DeletionTimestamp) != "" {
			continue
		}
		if pod.Metadata.Labels[warmPoolStateLabelKey] != warmPoolStandbyState {
			continue
		}
		phase, _ := pod.Status["phase"].(string)
		slotID := warmPodSlotID(pod)
		if phase == "Failed" || phase == "Succeeded" || hasTerminatedContainer(pod) {
			if delErr := c.deleteStandbySlot(ctx, pod.Metadata.Name, pod.Metadata.UID, pod.Metadata.ResourceVersion, slotID); delErr != nil {
				errs = append(errs, delErr)
			} else {
				res.CleanedFailed++
			}
			continue
		}
		gotGW, gotEdge := warmPodImages(pod)
		gotSpecHash := ""
		if pod.Metadata.Annotations != nil {
			gotSpecHash = pod.Metadata.Annotations[warmPoolSpecHashAnnotationKey]
		}
		if gotGW != gwImg || gotEdge != edgeImg || gotSpecHash != desiredSpecHash || pod.Metadata.Labels["app"] != warmPoolAppLabel {
			if delErr := c.deleteStandbySlot(ctx, pod.Metadata.Name, pod.Metadata.UID, pod.Metadata.ResourceVersion, slotID); delErr != nil {
				errs = append(errs, delErr)
			} else {
				res.DrainedOutdated++
			}
			continue
		}
		current = append(current, pod)
	}

	sort.Slice(current, func(i, j int) bool {
		return current[i].Metadata.Name < current[j].Metadata.Name
	})

	for len(current) > c.cfg.TargetReplicas {
		victim := current[len(current)-1]
		current = current[:len(current)-1]
		if delErr := c.deleteStandbySlot(ctx, victim.Metadata.Name, victim.Metadata.UID, victim.Metadata.ResourceVersion, warmPodSlotID(victim)); delErr != nil {
			errs = append(errs, delErr)
		} else {
			res.TrimmedExcess++
		}
	}

	res.CurrentStandby = len(current)
	for res.CurrentStandby < c.cfg.TargetReplicas {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if createErr := c.createStandbySlot(ctx, gwImg, edgeImg); createErr != nil {
			errs = append(errs, createErr)
			break
		}
		res.Created++
		res.CurrentStandby++
	}

	return res, errors.Join(errs...)
}
