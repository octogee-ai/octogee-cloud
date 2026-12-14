package helm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const (
	ReleasePrefix    = kube.GatewayReleasePrefix
	SharedPlatformSA = "octogee-gateway"
)

type ImageSpec struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
}

type SharedRuntimeIntentReceipt struct {
	Fingerprint  string `json:"fingerprint"`
	HelmRevision int    `json:"helmRevision"`
}

type GatewayEdgeImageSpec struct {
	ImageRepository string `json:"imageRepository"`
	ImageTag        string `json:"imageTag"`
}

type RuntimeUserIdentity struct {
	UID  string `json:"uid"`
	Slug string `json:"slug"`
}

type HobbyCheckpointLivePod struct {
	PodName               string `json:"podName"`
	PodUID                string `json:"podUid"`
	DeploymentUID         string `json:"deploymentUid"`
	RetainedImageRecovery bool   `json:"retainedImageRecovery,omitempty"`
}

type HobbyCheckpointPod struct {
	SlotID          string                  `json:"slotId"`
	Mode            string                  `json:"mode,omitempty"`
	ColdDesktop     string                  `json:"coldDesktop,omitempty"`
	LivePod         *HobbyCheckpointLivePod `json:"livePod,omitempty"`
	ReleaseNumber   *int                    `json:"releaseNumber,omitempty"`
	RestoreSnapshot string                  `json:"restoreSnapshot,omitempty"`
	Zone            string                  `json:"zone"`
	MachineFamily   string                  `json:"machineFamily"`
}

type HelmInstance struct {
	Enabled                         bool                            `json:"enabled"`
	Image                           ImageSpec                       `json:"image"`
	GatewayID                       string                          `json:"gatewayId"`
	ChartFingerprint                string                          `json:"chartFingerprint,omitempty"`
	DeploymentIntentFingerprint     string                          `json:"deploymentIntentFingerprint,omitempty"`
	SharedRuntimeIntent             *SharedRuntimeIntentReceipt     `json:"sharedRuntimeIntent,omitempty"`
	GatewayEdgeImage                *GatewayEdgeImageSpec           `json:"gatewayEdgeImage,omitempty"`
	ServiceAccountName              string                          `json:"serviceAccountName,omitempty"`
	ServiceAccount                  *kube.GatewayServiceAccountSpec `json:"serviceAccount,omitempty"`
	GatewayContainerSecurityContext map[string]any                  `json:"gatewayContainerSecurityContext,omitempty"`
	UserAccess                      map[string]any                  `json:"builderAccess,omitempty"`
	Profile                         string                          `json:"profile,omitempty"`
	GatewayClass                    string                          `json:"gatewayClass,omitempty"`
	ImageProfile                    string                          `json:"imageProfile,omitempty"`
	SizingTier                      string                          `json:"sizingTier,omitempty"`
	Replicas                        *int                            `json:"replicas,omitempty"`
}

type SharedInstallationObservation struct {
	Instance        HelmInstance `json:"instance"`
	ManifestDigest  string       `json:"manifestDigest"`
	SoftwareMatches *bool        `json:"softwareMatches,omitempty"`
}

type UpsertInstanceOpts struct {
	Namespace                       string
	GatewayID                       string
	RevisionID                      string
	UserIdentity                    *RuntimeUserIdentity
	ImageRepository                 string
	ImageTag                        string
	GatewayEdgeImageRepository      string
	GatewayEdgeImageTag             string
	ServiceAccountName              string
	ServiceAccount                  *kube.GatewayServiceAccountSpec
	GatewayContainerSecurityContext map[string]any
	UserAccess                      map[string]any
	ChartPath                       string
	ValuesFile                      string
	ChartFingerprint                string
	DeploymentIntentFingerprint     string
	Profile                         string
	GatewayClass                    string
	ImageProfile                    string
	SizingTier                      string
	Replicas                        *int
	GCPProject                      string
	KMSKeyName                      string
	DeploymentTargetID              string
	DeploymentProjectID             string
	GatewayServiceAccount           string
	RollStrategy                    string
	WaitForReady                    *bool
	HobbyCheckpoint                 *HobbyCheckpointPod
	EphemeralHomeGiB                *int
	DeferVMPause                    bool
}

type Runner interface {
	ReadDeployedInstances(ctx context.Context, namespace string) (map[string]HelmInstance, error)
	ReadDeployedInstance(ctx context.Context, namespace, gatewayID string) (*HelmInstance, error)
	UpsertInstance(ctx context.Context, opts UpsertInstanceOpts) error
	RemoveInstance(ctx context.Context, namespace, gatewayID string) error
	ListPendingReleases(ctx context.Context, namespace string) ([]string, error)
	RecoverRelease(ctx context.Context, namespace, gatewayID string) (string, error)
	ReadSharedInstallation(ctx context.Context, namespace, gatewayID string, verifySoftware bool) (*SharedInstallationObservation, error)
	MatchesDeployedManifest(ctx context.Context, opts UpsertInstanceOpts, revision int) (bool, error)
}

type SubprocessResult struct {
	Stdout string
	Stderr string
	Code   int
}

type HelmSubprocess func(ctx context.Context, args []string, timeoutMs int) (SubprocessResult, error)

type RunnerDeps struct {
	RunHelm                HelmSubprocess
	RunKubectl             kube.CommandRunner
	K8sClient              *kube.Client
	K8sCache               *kube.FleetInformerCache
	AuthEnsurer            *kube.AuthSecretEnsurer
	SAEnsurer              *kube.ServiceAccountEnsurer
	Logger                 *servicelogger.Logger
	UpgradeTimeout         string
	UninstallTimeout       string
	ApplyViaServerSide     bool
	FieldManager           string
	Now                    func() time.Time
	Wait                   func(ctx context.Context, d time.Duration) error
	WorkloadDrainTimeoutMs int
	WorkloadDrainPollMs    int
}

func ReleaseNameForGateway(gatewayID string) string {
	return ReleasePrefix + gatewayID
}

func GatewayIDFromRelease(releaseName string) (string, bool) {
	if !strings.HasPrefix(releaseName, ReleasePrefix) {
		return "", false
	}
	return strings.TrimPrefix(releaseName, ReleasePrefix), true
}

func EffectiveGatewayServiceAccountName(gatewayID, requested string) string {
	if requested == "" || requested == SharedPlatformSA {
		return ReleaseNameForGateway(gatewayID)
	}
	return requested
}

var (
	notFoundPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)release:\s*not found`),
		regexp.MustCompile(`(?i)no release named`),
		regexp.MustCompile(`(?i)no deployed releases`),
	}
	inProgressPattern           = regexp.MustCompile(`(?i)another operation \(install/upgrade/rollback\) is in progress`)
	uninstallCompletedErrorsRe  = regexp.MustCompile(`uninstallation completed with \d+ error\(s\):([\s\S]*)$`)
	terminatingResourceErrorRe  = regexp.MustCompile(`resource \S+ still exists\. status: Terminating, message: [^;\n]*`)
	failedUninstallReleaseRe    = regexp.MustCompile(`helm uninstall (\S+) failed`)
	missingReleaseRecordErrorRe = regexp.MustCompile(`uninstall: Failed to purge the release: secrets "sh\.helm\.release\.v1\.(\S+?)\.v\d+" not found`)
	hobbySlotRe                 = regexp.MustCompile(`^hobby-slot-[a-f0-9]{12}$`)
	hobbyZoneRe                 = regexp.MustCompile(`^us-central1-[a-z]$`)
	snapshotUUIDRe              = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	sharedIntentRe              = regexp.MustCompile(`^v1:[a-f0-9]{64}$`)
	pendingStatuses             = map[string]bool{
		"pending-install":  true,
		"pending-upgrade":  true,
		"pending-rollback": true,
	}
	goodRollbackStatuses = map[string]bool{
		"deployed":   true,
		"superseded": true,
	}
)

func PendingStatus(status string) bool { return pendingStatuses[status] }

func isReleaseNotFound(stderr string) bool {
	for _, p := range notFoundPatterns {
		if p.MatchString(stderr) {
			return true
		}
	}
	return false
}

type benignUninstallCounts struct {
	terminating   int
	missingRecord int
}

func classifyBenignUninstallErrors(output, release string) *benignUninstallCounts {
	m := uninstallCompletedErrorsRe.FindStringSubmatch(output)
	if len(m) < 2 {
		return nil
	}
	counts := &benignUninstallCounts{}
	residue := terminatingResourceErrorRe.ReplaceAllStringFunc(m[1], func(_ string) string {
		counts.terminating++
		return ""
	})
	residue = missingReleaseRecordErrorRe.ReplaceAllStringFunc(residue, func(full string) string {
		sub := missingReleaseRecordErrorRe.FindStringSubmatch(full)
		if len(sub) >= 2 && sub[1] != release {
			return full
		}
		counts.missingRecord++
		return ""
	})
	if counts.terminating+counts.missingRecord == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(strings.ReplaceAll(residue, ";", ""))
	if trimmed != "" {
		return nil
	}
	return counts
}

func IsRetryableUninstallFailure(message string) bool {
	if strings.Contains(message, "gateway workload still terminating") {
		return true
	}
	release := ""
	if m := failedUninstallReleaseRe.FindStringSubmatch(message); len(m) >= 2 {
		release = m[1]
	}
	return classifyBenignUninstallErrors(message, release) != nil
}

func BuildChartArgs(opts UpsertInstanceOpts, release, upgradeTimeout, sharedRuntimeIntent, command string) ([]string, error) {
	prefix := []string{"upgrade", "--install"}
	if command == "template" {
		prefix = []string{"template"}
	}
	mmURL := (&url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("mattermost.%s.svc.cluster.local:8065", opts.Namespace),
	}).String()
	args := append(prefix,
		release,
		opts.ChartPath,
		"-n", opts.Namespace,
		"--set-string", "gatewayId="+opts.GatewayID,
		"--set-string", "imageTag="+opts.ImageTag,
		"--set-string", "image.repository="+opts.ImageRepository,
		"--set-string", "env.mmInternalUrl="+mmURL,
	)
	if opts.RevisionID != "" {
		args = append(args, "--set-string", "revisionId="+opts.RevisionID)
	}
	stringOpts := []struct {
		val string
		key string
		hob bool
	}{
		{opts.ChartFingerprint, "chartFingerprint", false},
		{opts.DeploymentIntentFingerprint, "deploymentIntentFingerprint", false},
		{opts.Profile, "profile", false},
		{opts.GatewayClass, "gatewayClass", false},
		{opts.ImageProfile, "imageProfile", false},
		{opts.SizingTier, "sizingTier", false},
		{opts.ServiceAccountName, "serviceAccountName", false},
		{opts.DeploymentTargetID, "gatewayEdge.env.DEPLOYMENT_TARGET_ID", false},
		{opts.DeploymentProjectID, "env.gcloudProject", false},
		{opts.DeploymentProjectID, "env.firebaseProjectId", false},
		{opts.DeploymentProjectID, "gatewayEdge.env.FIREBASE_PROJECT_ID", false},
		{opts.DeploymentProjectID, "gatewayEdge.env.GCLOUD_PROJECT", false},
		{opts.DeploymentProjectID, "gatewayEdge.env.GCP_PROJECT_ID", false},
		{opts.GCPProject, "gatewayEdge.env.GCP_PROJECT_ID", false},
		{opts.KMSKeyName, "gatewayEdge.env.OCTOGEE_KMS_KEY_NAME", false},
		{opts.GatewayServiceAccount, "gatewayEdge.env.GATEWAY_SERVICE_ACCOUNT", false},
		{opts.GatewayEdgeImageRepository, "gatewayEdge.image.repository", false},
		{opts.GatewayEdgeImageTag, "gatewayEdge.image.tag", false},
		{opts.RollStrategy, "rollStrategy", true},
	}
	for _, item := range stringOpts {
		if item.hob && opts.HobbyCheckpoint != nil {
			continue
		}
		if item.val != "" {
			args = append(args, "--set-string", item.key+"="+item.val)
		}
	}
	if opts.GatewayClass == "shared" {
		args = append(args, "--set-string", "sharedRuntimeIntent="+sharedRuntimeIntent)
	}
	if opts.Replicas != nil {
		args = append(args, "--set", fmt.Sprintf("replicas=%d", *opts.Replicas))
	}
	if opts.EphemeralHomeGiB != nil {
		args = append(args, "--set", fmt.Sprintf("ephemeralHomeGiB=%d", *opts.EphemeralHomeGiB))
	}
	if opts.ServiceAccount != nil {
		b, _ := json.Marshal(opts.ServiceAccount)
		args = append(args, "--set-json", "serviceAccount="+string(b))
	}
	if opts.GatewayContainerSecurityContext != nil {
		b, _ := json.Marshal(opts.GatewayContainerSecurityContext)
		args = append(args, "--set-json", "gatewayContainerSecurityContext="+string(b))
	}
	if opts.UserAccess != nil {
		b, _ := json.Marshal(opts.UserAccess)
		args = append(args, "--set-json", "builderAccess="+string(b))
	}
	if opts.ValuesFile != "" {
		args = append(args, "-f", opts.ValuesFile)
	}
	if err := appendHobbyCheckpointArgs(&args, opts); err != nil {
		return nil, err
	}
	if command == "upgrade" {
		args = append(args, "--server-side=true", "--force-conflicts", "--take-ownership")
		waitReady := true
		if opts.WaitForReady != nil {
			waitReady = *opts.WaitForReady
		}
		if waitReady && opts.HobbyCheckpoint == nil {
			args = append(args, "--wait")
		}
		args = append(args, "--timeout="+upgradeTimeout)
	}
	return args, nil
}

func appendHobbyCheckpointArgs(args *[]string, opts UpsertInstanceOpts) error {
	cp := opts.HobbyCheckpoint
	if cp == nil {
		return nil
	}
	if opts.GatewayClass != "isolated" {
		return errors.New("Hobby checkpoints require an isolated gateway")
	}
	if opts.GatewayID != cp.SlotID ||
		!hobbySlotRe.MatchString(cp.SlotID) ||
		!hobbyZoneRe.MatchString(cp.Zone) ||
		cp.MachineFamily != "n2" ||
		(cp.RestoreSnapshot != "" && !snapshotUUIDRe.MatchString(cp.RestoreSnapshot)) {
		return errors.New("Invalid Hobby checkpoint slot, snapshot or node")
	}
	if cp.Mode == "cold" {
		if cp.RestoreSnapshot != "" {
			return errors.New("Cold checkpoint continuation cannot restore a snapshot")
		}
		if cp.ReleaseNumber == nil || *cp.ReleaseNumber < 1 {
			return errors.New("Cold checkpoint continuation requires the exact desired release number")
		}
	}
	cpJSON, _ := json.Marshal(map[string]any{
		"slotId":          cp.SlotID,
		"mode":            cp.Mode,
		"restoreSnapshot": nonEmptyOrNil(cp.RestoreSnapshot),
		"releaseNumber":   cp.ReleaseNumber,
	})
	nsJSON, _ := json.Marshal(map[string]string{
		"topology.kubernetes.io/zone":                            cp.Zone,
		"supported-cpu-platform.cloud.google.com/Intel_Ice_Lake": "true",
	})
	desktop := "x11"
	if cp.Mode == "live" || (cp.Mode == "cold" && cp.ColdDesktop == "none") {
		desktop = "none"
	}
	roll := "recreate"
	if cp.Mode == "cold" {
		roll = "surge"
	}
	*args = append(*args,
		"--set-json", "hobbyCheckpoint="+string(cpJSON),
		"--set-json", "nodeSelector="+string(nsJSON),
		"--set-string", "runtimeKind=cluster",
		"--set-string", "runtimeClassName=gvisor",
		"--set-string", "computerDesktop="+desktop,
		"--set-string", "computeClass=Balanced",
		"--set-string", "rollStrategy="+roll,
	)
	return nil
}

func nonEmptyOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func BuildUpgradeArgs(opts UpsertInstanceOpts, release, upgradeTimeout, sharedRuntimeIntent string) ([]string, error) {
	return BuildChartArgs(opts, release, upgradeTimeout, sharedRuntimeIntent, "upgrade")
}

func BuildTemplateArgs(opts UpsertInstanceOpts, release, sharedRuntimeIntent string) ([]string, error) {
	return BuildChartArgs(opts, release, "", sharedRuntimeIntent, "template")
}

type SubprocessRunner struct {
	deps             RunnerDeps
	upgradeTimeout   string
	uninstallTimeout string
	drainTimeout     time.Duration
	drainPoll        time.Duration
}

// A nonzero Helm exit is a result: status, install and uninstall distinguish
// missing releases and recoverable conflicts using the CLI diagnostics.
func runHelm(ctx context.Context, args []string, timeoutMs int) (SubprocessResult, error) {
	bin := os.Getenv("HELM_BIN")
	if bin == "" {
		bin = "/usr/local/bin/helm"
	}
	if timeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
		defer cancel()
	}
	var runner kube.ExecCommandRunner
	stdout, stderr, err := runner.Run(ctx, bin, args...)
	if ctx.Err() != nil {
		return SubprocessResult{}, ctx.Err()
	}
	result := SubprocessResult{Stdout: stdout, Stderr: stderr}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		result.Code = exit.ExitCode()
		return result, nil
	}
	return result, err
}

func NewSubprocessRunner(deps RunnerDeps) *SubprocessRunner {
	if deps.RunHelm == nil {
		deps.RunHelm = runHelm
	}
	up := deps.UpgradeTimeout
	if up == "" {
		up = "10m"
	}
	un := deps.UninstallTimeout
	if un == "" {
		un = "5m"
	}
	dt := time.Duration(deps.WorkloadDrainTimeoutMs) * time.Millisecond
	if dt <= 0 {
		dt = 180 * time.Second
	}
	dp := time.Duration(deps.WorkloadDrainPollMs) * time.Millisecond
	if dp <= 0 {
		dp = 5 * time.Second
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Wait == nil {
		deps.Wait = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if deps.FieldManager == "" {
		deps.FieldManager = kube.DefaultHelmFieldManager
	}
	return &SubprocessRunner{
		deps:             deps,
		upgradeTimeout:   up,
		uninstallTimeout: un,
		drainTimeout:     dt,
		drainPoll:        dp,
	}
}

func (r *SubprocessRunner) syncedCache(namespace string) *kube.FleetInformerCache {
	if r.deps.K8sCache == nil {
		return nil
	}
	if r.deps.K8sCache.NamespaceName() != namespace || !r.deps.K8sCache.HasSynced() {
		return nil
	}
	return r.deps.K8sCache
}

func (r *SubprocessRunner) instanceFromConfig(v map[string]any, releaseName string, deployedRev int) *HelmInstance {
	gatewayID := coerceStr(v["gatewayId"])
	imageTag := coerceStr(v["imageTag"])
	imgMap, _ := v["image"].(map[string]any)
	imageRepo := coerceStr(imgMap["repository"])
	if gatewayID == "" || imageTag == "" || imageRepo == "" {
		return nil
	}
	inst := &HelmInstance{
		Enabled:   true,
		Image:     ImageSpec{Repository: imageRepo, Tag: imageTag},
		GatewayID: gatewayID,
	}
	if cf, ok := v["chartFingerprint"].(string); ok {
		inst.ChartFingerprint = cf
	}
	if dif, ok := v["deploymentIntentFingerprint"].(string); ok {
		inst.DeploymentIntentFingerprint = dif
	}
	if gc, ok := v["gatewayClass"].(string); ok {
		inst.GatewayClass = gc
	}
	if pr, ok := v["profile"].(string); ok {
		inst.Profile = pr
	}
	if ip, ok := v["imageProfile"].(string); ok {
		inst.ImageProfile = ip
	}
	if st, ok := v["sizingTier"].(string); ok {
		inst.SizingTier = st
	}
	if saName, ok := v["serviceAccountName"].(string); ok {
		inst.ServiceAccountName = saName
	}
	if rep, ok := asInt(v["replicas"]); ok && rep >= 0 {
		inst.Replicas = &rep
	}
	if sri, ok := v["sharedRuntimeIntent"].(string); ok && deployedRev > 0 && inst.GatewayClass == "shared" &&
		releaseName == ReleaseNameForGateway(gatewayID) && sharedIntentRe.MatchString(sri) {
		inst.SharedRuntimeIntent = &SharedRuntimeIntentReceipt{
			Fingerprint:  sri,
			HelmRevision: deployedRev,
		}
		if edge, ok := v["gatewayEdge"].(map[string]any); ok {
			if edgeImg, ok := edge["image"].(map[string]any); ok {
				repo := coerceStr(edgeImg["repository"])
				tag := coerceStr(edgeImg["tag"])
				if repo != "" && tag != "" {
					inst.GatewayEdgeImage = &GatewayEdgeImageSpec{
						ImageRepository: repo,
						ImageTag:        tag,
					}
				}
			}
		}
	}
	return inst
}

func (r *SubprocessRunner) ReadDeployedInstances(ctx context.Context, namespace string) (map[string]HelmInstance, error) {
	if cache := r.syncedCache(namespace); cache != nil {
		out := map[string]HelmInstance{}
		for _, rel := range cache.ListHelmReleases() {
			if rel.Status == "uninstalled" {
				continue
			}
			gwID, ok := GatewayIDFromRelease(rel.Name)
			if !ok {
				continue
			}
			rev := 0
			if rel.Status == "deployed" && rel.Version > 0 {
				rev = rel.Version
			}
			if inst := r.instanceFromConfig(rel.Config, rel.Name, rev); inst != nil {
				out[gwID] = *inst
			}
		}
		return out, nil
	}
	res, err := r.deps.RunHelm(ctx, []string{"list", "-n", namespace, "--filter", "^" + ReleasePrefix, "-o", "json"}, 0)
	if err != nil {
		return nil, err
	}
	if res.Code != 0 {
		return nil, fmt.Errorf("helm list failed (code=%d): %s", res.Code, strings.TrimSpace(res.Stderr))
	}
	var items []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if strings.TrimSpace(res.Stdout) != "" {
		if err := json.Unmarshal([]byte(res.Stdout), &items); err != nil {
			return nil, err
		}
	}
	out := map[string]HelmInstance{}
	for _, item := range items {
		gwID, ok := GatewayIDFromRelease(item.Name)
		if !ok {
			continue
		}
		inst, err := r.readInstanceValues(ctx, namespace, item.Name, 0)
		if err != nil {
			return nil, err
		}
		if inst != nil {
			out[gwID] = *inst
		}
	}
	return out, nil
}

func (r *SubprocessRunner) readInstanceValues(ctx context.Context, namespace, releaseName string, revision int) (*HelmInstance, error) {
	args := []string{"get", "values", releaseName, "-n", namespace, "-o", "json"}
	if revision > 0 {
		args = append(args, "--revision", strconv.Itoa(revision))
	}
	res, err := r.deps.RunHelm(ctx, args, 0)
	if err != nil {
		return nil, err
	}
	if res.Code != 0 {
		if isReleaseNotFound(res.Stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("helm get values %s failed (code=%d): %s", releaseName, res.Code, strings.TrimSpace(res.Stderr))
	}
	var v map[string]any
	if strings.TrimSpace(res.Stdout) != "" {
		if err := json.Unmarshal([]byte(res.Stdout), &v); err != nil {
			return nil, err
		}
	}
	return r.instanceFromConfig(v, releaseName, revision), nil
}

type releaseObservation struct {
	Status           string
	DeployedRevision int
	Manifest         string
	Config           map[string]any
}

func (r *SubprocessRunner) observeRelease(ctx context.Context, namespace, release string, timeoutMs int) (*releaseObservation, error) {
	res, err := r.deps.RunHelm(ctx, []string{"status", release, "-n", namespace, "-o", "json"}, timeoutMs)
	if err != nil {
		return nil, err
	}
	if res.Code != 0 {
		if isReleaseNotFound(res.Stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("helm status %s failed (code=%d): %s", release, res.Code, strings.TrimSpace(res.Stderr))
	}
	var parsed struct {
		Info *struct {
			Status string `json:"status"`
		} `json:"info"`
		Version  int            `json:"version"`
		Manifest string         `json:"manifest"`
		Config   map[string]any `json:"config"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &parsed); err != nil {
		return nil, fmt.Errorf("parse helm status %s: %w", release, err)
	}
	status := ""
	if parsed.Info != nil {
		status = parsed.Info.Status
	}
	if status == "" {
		return nil, fmt.Errorf("helm status %s missing info.status", release)
	}
	depRev := 0
	if status == "deployed" && parsed.Version > 0 {
		depRev = parsed.Version
	}
	return &releaseObservation{
		Status:           status,
		DeployedRevision: depRev,
		Manifest:         parsed.Manifest,
		Config:           parsed.Config,
	}, nil
}

func (r *SubprocessRunner) ReadDeployedInstance(ctx context.Context, namespace, gatewayID string) (*HelmInstance, error) {
	release := ReleaseNameForGateway(gatewayID)
	if cache := r.syncedCache(namespace); cache != nil {
		rel, ok, err := cache.ReadHelmRelease(release)
		if err != nil {
			return nil, err
		}
		if !ok || rel.Status == "uninstalled" {
			return nil, nil
		}
		rev := 0
		if rel.Status == "deployed" && rel.Version > 0 {
			rev = rel.Version
		}
		return r.instanceFromConfig(rel.Config, release, rev), nil
	}
	obs, err := r.observeRelease(ctx, namespace, release, 0)
	if err != nil || obs == nil || obs.Status == "uninstalled" {
		return nil, err
	}
	return r.readInstanceValues(ctx, namespace, release, obs.DeployedRevision)
}

func (r *SubprocessRunner) recoverStuckRelease(ctx context.Context, namespace, release string) (string, error) {
	hist, err := r.deps.RunHelm(ctx, []string{"history", release, "-n", namespace, "-o", "json"}, 0)
	if err != nil {
		return "", err
	}
	if hist.Code != 0 {
		if isReleaseNotFound(hist.Stderr) {
			return fmt.Sprintf("%s no longer exists", release), nil
		}
		return "", fmt.Errorf("helm history %s failed: %s", release, strings.TrimSpace(hist.Stderr))
	}
	var items []struct {
		Revision int    `json:"revision"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal([]byte(hist.Stdout), &items); err != nil {
		return "", fmt.Errorf("parse helm history %s: %w", release, err)
	}
	latest, latestStatus := 0, ""
	bestRev := 0
	for _, h := range items {
		if h.Revision > latest {
			latest, latestStatus = h.Revision, h.Status
		}
		if goodRollbackStatuses[h.Status] && h.Revision > bestRev {
			bestRev = h.Revision
		}
	}
	if !PendingStatus(latestStatus) {
		return "", fmt.Errorf("helm %s no longer pending", release)
	}
	if cache := r.syncedCache(namespace); cache != nil {
		observed, ok, err := cache.ReadHelmRelease(release)
		if err != nil {
			return "", err
		}
		if !ok || observed == nil || observed.Version != latest || observed.Status != latestStatus {
			return "", fmt.Errorf("helm %s pending revision changed", release)
		}
	}
	if bestRev == 0 {
		un, err := r.deps.RunHelm(ctx, []string{"uninstall", release, "-n", namespace, "--wait", "--timeout=" + r.uninstallTimeout}, 0)
		if err != nil {
			return "", err
		}
		if un.Code != 0 && !isReleaseNotFound(un.Stderr) {
			return "", fmt.Errorf("helm uninstall %s failed during recovery: %s", release, strings.TrimSpace(un.Stderr))
		}
		return fmt.Sprintf("uninstalled stuck first-install %s", release), nil
	}
	rb, err := r.deps.RunHelm(ctx, []string{
		"rollback", release, strconv.Itoa(bestRev), "-n", namespace,
		"--server-side=true", "--force-conflicts", "--wait", "--timeout=" + r.upgradeTimeout,
	}, 0)
	if err != nil {
		return "", err
	}
	if rb.Code != 0 {
		return "", fmt.Errorf("helm rollback %s to revision %d failed: %s", release, bestRev, strings.TrimSpace(rb.Stderr))
	}
	return fmt.Sprintf("rolled back %s to revision %d", release, bestRev), nil
}

func (r *SubprocessRunner) UpsertInstance(ctx context.Context, opts UpsertInstanceOpts) error {
	revisionID := opts.RevisionID
	if revisionID == "" {
		revisionID = opts.GatewayID
	}
	release := ReleaseNameForGateway(revisionID)

	ensureSA := func() error {
		if r.deps.SAEnsurer == nil {
			return nil
		}
		saName := EffectiveGatewayServiceAccountName(opts.GatewayID, opts.ServiceAccountName)
		if saName != ReleaseNameForGateway(opts.GatewayID) {
			return nil
		}
		saSpec := &kube.GatewayServiceAccountSpec{Create: true, Name: saName}
		if opts.ServiceAccount != nil {
			saSpec.Annotations = opts.ServiceAccount.Annotations
		}
		_, err := r.deps.SAEnsurer.EnsureGatewayServiceAccount(ctx, opts.Namespace, opts.GatewayID, saSpec)
		return err
	}

	if err := ensureSA(); err != nil {
		return err
	}
	if r.deps.AuthEnsurer != nil {
		if _, err := r.deps.AuthEnsurer.EnsureGatewayAuthSecret(ctx, opts.Namespace, opts.GatewayID, "", ""); err != nil {
			return err
		}
	}

	if opts.HobbyCheckpoint != nil && opts.HobbyCheckpoint.Mode == "live" {
		return nil
	}

	preObs, err := r.observeRelease(ctx, opts.Namespace, release, 0)
	if err != nil {
		return err
	}
	if preObs != nil && pendingStatuses[preObs.Status] {
		if _, recErr := r.recoverStuckRelease(ctx, opts.Namespace, release); recErr != nil {
			return recErr
		}
	}

	sharedIntent := ""
	valuesPath := opts.ValuesFile
	tempDir := ""
	if opts.GatewayClass == "shared" {
		var rawValues []byte
		hasValues := false
		if opts.ValuesFile != "" {
			if data, readErr := os.ReadFile(opts.ValuesFile); readErr == nil {
				rawValues = data
				hasValues = true
				if d, mkErr := os.MkdirTemp("", "octogee-helm-values-"); mkErr == nil {
					tempDir = d
					snapPath := filepath.Join(d, "values.yaml")
					if writeErr := os.WriteFile(snapPath, data, 0o600); writeErr == nil {
						valuesPath = snapPath
					}
				}
			}
		}
		sharedIntent = SharedRuntimeIntentForValues(SharedRuntimeInputs{
			GatewayClass:                opts.GatewayClass,
			ImageTag:                    opts.ImageTag,
			GatewayEdgeImageTag:         opts.GatewayEdgeImageTag,
			ChartFingerprint:            opts.ChartFingerprint,
			DeploymentIntentFingerprint: opts.DeploymentIntentFingerprint,
			ValuesFile:                  opts.ValuesFile,
		}, rawValues, hasValues)
	}
	if tempDir != "" {
		defer os.RemoveAll(tempDir)
	}

	callOpts := opts
	callOpts.ValuesFile = valuesPath
	defer func() { _ = ensureSA() }()

	if r.deps.ApplyViaServerSide && r.deps.K8sClient != nil {
		tplArgs, err := BuildTemplateArgs(callOpts, release, sharedIntent)
		if err != nil {
			return err
		}
		tplRes, err := r.deps.RunHelm(ctx, tplArgs, 0)
		if err != nil {
			return err
		}
		if tplRes.Code != 0 {
			return fmt.Errorf("helm template %s failed (code=%d): %s", release, tplRes.Code, strings.TrimSpace(tplRes.Stderr))
		}
		_, err = r.deps.K8sClient.ApplyManifestsServerSide(ctx, tplRes.Stdout, r.deps.FieldManager)
		return err
	}

	upArgs, err := BuildUpgradeArgs(callOpts, release, r.upgradeTimeout, sharedIntent)
	if err != nil {
		return err
	}
	res, err := r.deps.RunHelm(ctx, upArgs, 0)
	if err != nil {
		return err
	}
	if res.Code != 0 && inProgressPattern.MatchString(res.Stderr+"\n"+res.Stdout) {
		if _, recErr := r.recoverStuckRelease(ctx, opts.Namespace, release); recErr != nil {
			return recErr
		}
		res, err = r.deps.RunHelm(ctx, upArgs, 0)
		if err != nil {
			return err
		}
	}
	if res.Code != 0 {
		return fmt.Errorf("helm upgrade --install %s failed (code=%d): %s", release, res.Code, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (r *SubprocessRunner) RemoveInstance(ctx context.Context, namespace, gatewayID string) error {
	release := ReleaseNameForGateway(gatewayID)
	args := []string{"uninstall", release, "-n", namespace, "--wait", "--cascade=foreground", "--timeout=" + r.uninstallTimeout}
	res, err := r.deps.RunHelm(ctx, args, 0)
	if err != nil {
		return err
	}
	if res.Code != 0 && !isReleaseNotFound(res.Stderr) && inProgressPattern.MatchString(res.Stderr+"\n"+res.Stdout) {
		if _, recErr := r.recoverStuckRelease(ctx, namespace, release); recErr != nil {
			return recErr
		}
		res, err = r.deps.RunHelm(ctx, args, 0)
		if err != nil {
			return err
		}
	}
	if res.Code != 0 {
		if isReleaseNotFound(res.Stderr) {
			return r.awaitGatewayWorkloadGone(ctx, namespace, gatewayID, release)
		}
		benign := classifyBenignUninstallErrors(res.Stderr, release)
		if benign != nil && benign.terminating == 0 {
			return r.awaitGatewayWorkloadGone(ctx, namespace, gatewayID, release)
		}
		if benign != nil {
			return r.awaitGatewayWorkloadGone(ctx, namespace, gatewayID, release)
		}
		return fmt.Errorf("helm uninstall %s failed (code=%d): %s", release, res.Code, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (r *SubprocessRunner) awaitGatewayWorkloadGone(ctx context.Context, namespace, gatewayID, release string) error {
	if r.syncedCache(namespace) == nil && r.deps.RunKubectl == nil && r.deps.K8sClient == nil {
		return nil
	}
	deadline := r.deps.Now().Add(r.drainTimeout)
	for {
		remaining, err := r.listRemainingWorkloads(ctx, namespace, gatewayID, release)
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			return nil
		}
		if !r.deps.Now().Before(deadline) {
			return fmt.Errorf("gateway workload still terminating: release %s uninstalled but %s remained", release, strings.Join(remaining, ", "))
		}
		if err := r.deps.Wait(ctx, r.drainPoll); err != nil {
			return err
		}
	}
}

func (r *SubprocessRunner) listRemainingWorkloads(ctx context.Context, namespace, gatewayID, release string) ([]string, error) {
	if cache := r.syncedCache(namespace); cache != nil {
		var out []string
		for _, p := range cache.ListGatewayPods(gatewayID) {
			out = append(out, "pod/"+p.Metadata.Name)
		}
		for _, d := range cache.ListGatewayDeployments(release) {
			out = append(out, "deployment.apps/"+d.Metadata.Name)
		}
		return out, nil
	}
	if r.deps.RunKubectl == nil {
		return nil, nil
	}
	var out []string
	for _, spec := range []struct {
		kind string
		sel  string
	}{
		{"pods", "app=octogee-gateway,gateway-id=" + gatewayID},
		{"deployments", "app.kubernetes.io/instance=" + release},
	} {
		stdout, stderr, err := r.deps.RunKubectl.Run(ctx, "kubectl", "-n", namespace, "get", spec.kind, "-l", spec.sel, "-o", "name")
		if err != nil {
			return nil, fmt.Errorf("kubectl get %s failed: %w (%s)", spec.kind, err, strings.TrimSpace(stderr))
		}
		for _, line := range strings.Split(stdout, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out, nil
}

func (r *SubprocessRunner) ListPendingReleases(ctx context.Context, namespace string) ([]string, error) {
	if cache := r.syncedCache(namespace); cache != nil {
		var out []string
		for _, rel := range cache.ListHelmReleases() {
			if pendingStatuses[rel.Status] {
				if id, ok := GatewayIDFromRelease(rel.Name); ok {
					out = append(out, id)
				}
			}
		}
		return out, nil
	}
	res, err := r.deps.RunHelm(ctx, []string{"list", "-n", namespace, "--filter", "^" + ReleasePrefix, "-o", "json"}, 0)
	if err != nil {
		return nil, err
	}
	if res.Code != 0 {
		return nil, fmt.Errorf("helm list failed (code=%d): %s", res.Code, strings.TrimSpace(res.Stderr))
	}
	var items []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &items); err != nil {
		return nil, err
	}
	var out []string
	for _, item := range items {
		if pendingStatuses[item.Status] {
			if id, ok := GatewayIDFromRelease(item.Name); ok {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

func (r *SubprocessRunner) RecoverRelease(ctx context.Context, namespace, gatewayID string) (string, error) {
	return r.recoverStuckRelease(ctx, namespace, ReleaseNameForGateway(gatewayID))
}

func (r *SubprocessRunner) ReadSharedInstallation(ctx context.Context, namespace, gatewayID string, verifySoftware bool) (*SharedInstallationObservation, error) {
	release := ReleaseNameForGateway(gatewayID)
	var cfg map[string]any
	var depRev int
	var manifest string
	if cache := r.syncedCache(namespace); cache != nil {
		rel, ok, err := cache.ReadHelmRelease(release)
		if err != nil {
			return nil, err
		}
		if !ok || rel.Status != "deployed" || rel.Version <= 0 {
			return nil, nil
		}
		cfg = rel.Config
		depRev = rel.Version
		manifest = rel.Manifest
	} else {
		obs, err := r.observeRelease(ctx, namespace, release, 10_000)
		if err != nil || obs == nil || obs.DeployedRevision == 0 || obs.Manifest == "" {
			return nil, err
		}
		cfg = obs.Config
		depRev = obs.DeployedRevision
		manifest = obs.Manifest
	}
	inst := r.instanceFromConfig(cfg, release, depRev)
	if inst == nil || inst.SharedRuntimeIntent == nil {
		return nil, nil
	}
	sum := sha256.Sum256([]byte(manifest))
	out := &SharedInstallationObservation{
		Instance:       *inst,
		ManifestDigest: hex.EncodeToString(sum[:]),
	}
	if verifySoftware {
		matches := verifySharedRenderedManifest(manifest, namespace, *inst)
		out.SoftwareMatches = &matches
	}
	return out, nil
}

func verifySharedRenderedManifest(manifest, namespace string, inst HelmInstance) bool {
	decoder := yaml.NewDecoder(strings.NewReader(manifest))
	found := false
	for {
		var node yaml.Node
		if err := decoder.Decode(&node); err == io.EOF {
			return found
		} else if err != nil {
			return false
		}
		if len(node.Content) == 0 || node.Content[0].Kind != yaml.MappingNode {
			continue
		}
		// Ignore unrelated resources, including legacy Service labels with duplicate keys.
		fields := node.Content[0].Content
		deployment := false
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i].Value == "kind" && fields[i+1].Value == "Deployment" {
				deployment = true
				break
			}
		}
		if !deployment {
			continue
		}
		var doc map[string]any
		if node.Decode(&doc) != nil {
			return false
		}
		meta, _ := doc["metadata"].(map[string]any)
		if doc["apiVersion"] != "apps/v1" || meta["name"] != "octogee-gateway-"+inst.GatewayID || meta["namespace"] != nil && meta["namespace"] != namespace {
			continue
		}
		spec, _ := doc["spec"].(map[string]any)
		if found || !SharedDeploymentImagesMatch(spec, inst) {
			return false
		}
		found = true
	}
}

func SharedDeploymentImagesMatch(spec map[string]any, inst HelmInstance) bool {
	edge := inst.GatewayEdgeImage
	if edge == nil {
		return false
	}
	tpl, _ := spec["template"].(map[string]any)
	meta, _ := tpl["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	if labels["gateway-id"] != inst.GatewayID || labels["gateway-class"] != "shared" {
		return false
	}
	pod, _ := tpl["spec"].(map[string]any)
	containers, _ := pod["containers"].([]any)
	images := map[string]string{"gateway": inst.Image.Repository + ":" + inst.Image.Tag, "gateway-edge": edge.ImageRepository + ":" + edge.ImageTag}
	seen := map[string]bool{}
	for _, entry := range containers {
		container, _ := entry.(map[string]any)
		name, _ := container["name"].(string)
		if want, ok := images[name]; ok {
			if seen[name] || container["image"] != want {
				return false
			}
			seen[name] = true
		}
	}
	return len(seen) == len(images)
}

func (r *SubprocessRunner) MatchesDeployedManifest(ctx context.Context, opts UpsertInstanceOpts, revision int) (bool, error) {
	release := ReleaseNameForGateway(opts.GatewayID)
	tplArgs, err := BuildTemplateArgs(opts, release, "")
	if err != nil {
		return false, err
	}
	rendered, err := r.deps.RunHelm(ctx, tplArgs, 10_000)
	if err != nil {
		return false, err
	}
	if rendered.Code != 0 {
		return false, fmt.Errorf("helm template for %s failed (code=%d)", release, rendered.Code)
	}
	var deployedManifest string
	deployedRev := 0
	if cache := r.syncedCache(opts.Namespace); cache != nil {
		rel, ok, err := cache.ReadHelmRelease(release)
		if err != nil {
			return false, err
		}
		if ok && rel.Status == "deployed" {
			deployedRev = rel.Version
			deployedManifest = rel.Manifest
		}
	} else {
		obs, err := r.observeRelease(ctx, opts.Namespace, release, 10_000)
		if err != nil {
			return false, err
		}
		if obs != nil {
			deployedRev = obs.DeployedRevision
			deployedManifest = obs.Manifest
		}
	}
	if deployedRev != revision {
		return false, nil
	}
	return strings.TrimSpace(rendered.Stdout) != "" && strings.TrimSpace(rendered.Stdout) == strings.TrimSpace(deployedManifest), nil
}

func coerceStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	default:
		return ""
	}
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		if t == float64(int(t)) {
			return int(t), true
		}
	}
	return 0, false
}

type LoggingRunner struct {
	Logger *servicelogger.Logger
}

func (l *LoggingRunner) ReadDeployedInstances(_ context.Context, _ string) (map[string]HelmInstance, error) {
	return map[string]HelmInstance{}, nil
}

func (l *LoggingRunner) ReadDeployedInstance(_ context.Context, _, _ string) (*HelmInstance, error) {
	return nil, nil
}

func (l *LoggingRunner) UpsertInstance(_ context.Context, opts UpsertInstanceOpts) error {
	if l.Logger != nil {
		l.Logger.Info("stub helm upsertInstance", servicelogger.Fields{"gatewayId": opts.GatewayID, "imageTag": opts.ImageTag})
	}
	return nil
}

func (l *LoggingRunner) RemoveInstance(_ context.Context, _, gatewayID string) error {
	if l.Logger != nil {
		l.Logger.Info("stub helm removeInstance", servicelogger.Fields{"gatewayId": gatewayID})
	}
	return nil
}

func (l *LoggingRunner) ListPendingReleases(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (l *LoggingRunner) RecoverRelease(_ context.Context, _, _ string) (string, error) {
	return "no-op (stub)", nil
}

func (l *LoggingRunner) ReadSharedInstallation(_ context.Context, _, _ string, _ bool) (*SharedInstallationObservation, error) {
	return nil, nil
}

func (l *LoggingRunner) MatchesDeployedManifest(_ context.Context, _ UpsertInstanceOpts, _ int) (bool, error) {
	return false, nil
}

func SortStrings(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}
