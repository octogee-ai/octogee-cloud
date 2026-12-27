package controller

import (
	"context"
	_ "embed"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

//go:embed openclaw-launch.cjs
var launchProbe string

//go:embed openclaw-fingerprint.cjs
var runtimeProbe string

var runtimeProof = regexp.MustCompile("^[0-9a-f]{64}$")

func compareProbes(ctx context.Context, run kube.CommandRunner, ns string, src, dst surge.SurgePod, full bool) error {
	return compareProbesInNamespaces(ctx, run, ns, ns, src, dst, full)
}

func compareProbesInNamespaces(ctx context.Context, run kube.CommandRunner, srcNS, dstNS string, src, dst surge.SurgePod, full bool) error {
	script := launchProbe
	timeout := 5 * time.Second
	if full {
		script = runtimeProbe
		timeout = 240 * time.Second
	}
	type measurement struct {
		value string
		err   error
	}
	results := make(chan measurement, 2)
	for _, target := range []struct {
		ns  string
		pod surge.SurgePod
	}{{srcNS, src}, {dstNS, dst}} {
		go func() {
			attempt, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			args := []string{"-n", target.ns, "exec", "pod/" + target.pod.Name, "-c", "gateway", "--"}
			if full {
				args = append(args, "nice", "-n", "15")
			}
			out, _, err := run.Run(attempt, "kubectl", append(args, "/usr/local/bin/node", "-e", script, target.pod.UID)...)
			results <- measurement{strings.TrimSpace(out), err}
		}()
	}
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || !runtimeProof.MatchString(a.value) || !runtimeProof.MatchString(b.value) {
		return errors.New("shared OpenClaw runtime or launch comparison unavailable")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if a.value != b.value {
		return migration.ErrRuntimeDifferent
	}
	return nil
}
func (a *registryAuthority) compareGatewayImages(ctx context.Context, src, dst surge.SurgePod) error {
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	sourceName, left, ok := a.projectGatewayImage(src)
	if !ok {
		return errors.New("unexpected source image repository")
	}
	targetName, right, ok := a.projectGatewayImage(dst)
	if !ok {
		return errors.New("unexpected target image repository")
	}
	token, err := a.tokens.AccessToken(ctx)
	if err != nil {
		return err
	}
	read := func(name string) migration.ReadArtifact {
		return func(ctx context.Context, kind, digest string, limit int64) ([]byte, error) {
			if kind != "blobs" && kind != "manifests" || !digestPattern.MatchString(digest) || limit < 1 || limit > 48<<20 {
				return nil, errors.New("unsupported runtime descriptor")
			}
			req, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			return a.readLimited(req, "https://"+a.host()+"/v2/"+name+"/"+kind+"/"+digest, token, digest, limit)
		}
	}
	return migration.CompareRuntime(ctx, read(sourceName), read(targetName), left, right)
}

func (a *registryAuthority) host() string { return a.cfg.Location + "-docker.pkg.dev" }

// projectGatewayImage accepts any repository of the configured project, because
// a release can move the gateway image to another repository between two pods.
func (a *registryAuthority) projectGatewayImage(pod surge.SurgePod) (name, digest string, ok bool) {
	path, ok := strings.CutPrefix(surge.ImmutableImage(pod.ObservedGatewayImage), a.host()+"/"+a.cfg.ProjectID+"/")
	if !ok {
		return "", "", false
	}
	repository, digest, ok := strings.Cut(path, "/octogee-gateway@")
	if !ok || !registryPart.MatchString(repository) || !digestPattern.MatchString(digest) {
		return "", "", false
	}
	return a.cfg.ProjectID + "/" + repository + "/octogee-gateway", digest, true
}
func nestedMap(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

var errUnpaired = errors.New("paired shared recovery authority missing")

func (d *deploymentReconciler) pairedReceipt(ctx context.Context, s migration.MoveState) error {
	denied := errUnpaired
	return d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "placement.paired-shared-native-runtime"}, func(tx *platformstate.Store) error {
		source, err := tx.Gateways.GetRoot(ctx, s.Request.From)
		if err != nil {
			return err
		}
		if source == nil || !migration.SameGateway(*source, s.Source) || source.DesiredStatus != "draining" || source.LatestRelease != s.Request.FromRelease {
			return denied
		}
		target, err := tx.Gateways.GetRoot(ctx, s.Request.To)
		if err != nil {
			return err
		}
		rt, err := tx.FleetRegistry.Get(ctx, s.Request.To)
		if err != nil {
			return err
		}
		if target == nil || !migration.SameGateway(*target, s.Target) || !adminapi.ReadyForPlacement(target, rt, d.now().UnixMilli()) {
			return denied
		}
		scaler, err := tx.ControllerState.GetSharedPoolScaler(ctx)
		if err != nil {
			return err
		}
		if scaler == nil {
			return denied
		}
		count := 0
		for _, p := range scaler.Replacements {
			if p["sourceGatewayId"] == s.Request.From {
				count++
				if p["targetGatewayId"] != s.Request.To {
					return denied
				}
			}
		}
		if count != 1 {
			return denied
		}
		left, err := tx.Gateways.GetRelease(ctx, s.Request.From, s.Request.FromRelease)
		if err != nil {
			return err
		}
		right, err := tx.Gateways.GetRelease(ctx, s.Request.To, s.Request.ToRelease)
		if err != nil {
			return err
		}
		if left == nil || left.CreatedBy == "" || right == nil {
			return denied
		}
		recovery, err := tx.Journal.GetOperation(ctx, left.CreatedBy)
		if err != nil {
			return err
		}
		if recovery == nil || recovery.Kind != "restart-gateway" || recovery.Status != "succeeded" || recovery.Input["gatewayId"] != s.Request.From {
			return denied
		}
		proof := recovery.SourceRuntimeRecovery
		request := nestedMap(recovery.Input, "sourceRecovery")
		paired := nestedMap(nestedMap(request, "pairedRelease"), "payload")
		if proof["gatewayId"] != s.Request.From || number(nestedMap(proof, "release")["release"]) != int64(s.Request.FromRelease) || nestedMap(proof, "managementHealth")["health"] != true || helm.CanonicalFingerprint(request["payload"]) != left.PayloadHash || helm.CanonicalFingerprint(paired) != right.PayloadHash || paired["openclawSourceSha"] != left.Payload["openclawSourceSha"] {
			return denied
		}
		return nil
	})
}

const maxSharedPairCacheEntries = 256

type sharedPairCacheEntry struct {
	err error
}

func sharedPairCacheKey(src, dst surge.SurgePod) string {
	if surge.ImmutableImage(src.ObservedGatewayImage) == "" || surge.ImmutableImage(dst.ObservedGatewayImage) == "" {
		return ""
	}
	return src.ObservedGatewayImage + "\x00" + dst.ObservedGatewayImage
}

func (d *deploymentReconciler) cachedSharedPair(key string) (error, bool) {
	if key == "" {
		return nil, false
	}
	d.sharedPairMu.Lock()
	defer d.sharedPairMu.Unlock()
	entry, ok := d.sharedPairCache[key]
	if !ok {
		return nil, false
	}
	return entry.err, true
}

func (d *deploymentReconciler) storeSharedPair(key string, err error) {
	if key == "" {
		return
	}
	var cached error
	switch {
	case err == nil:
		cached = nil
	case errors.Is(err, migration.ErrRuntimeDifferent):
		cached = migration.ErrRuntimeDifferent
	case errors.Is(err, migration.ErrRuntimeBudget):
		cached = migration.ErrRuntimeBudget
	default:
		return
	}
	d.sharedPairMu.Lock()
	defer d.sharedPairMu.Unlock()
	if d.sharedPairCache == nil {
		d.sharedPairCache = make(map[string]sharedPairCacheEntry)
	}
	if _, exists := d.sharedPairCache[key]; !exists {
		if len(d.sharedPairOrder) >= maxSharedPairCacheEntries {
			evict := d.sharedPairOrder[0]
			d.sharedPairOrder = d.sharedPairOrder[1:]
			delete(d.sharedPairCache, evict)
		}
		d.sharedPairOrder = append(d.sharedPairOrder, key)
	}
	d.sharedPairCache[key] = sharedPairCacheEntry{err: cached}
}

func (d *deploymentReconciler) measureSharedPair(ctx context.Context, s migration.MoveState, src, dst surge.SurgePod) error {
	if d.registry == nil {
		return errors.New("gateway registry unavailable")
	}
	key := sharedPairCacheKey(src, dst)
	if cached, ok := d.cachedSharedPair(key); ok {
		return cached
	}
	runner := d.probeRunner
	if runner == nil {
		runner = &kube.ExecCommandRunner{}
	}
	srcNS, err := d.resolveGatewayNamespaceForMove(ctx, s.Request.From)
	if err != nil {
		return err
	}
	dstNS, err := d.resolveGatewayNamespaceForMove(ctx, s.Request.To)
	if err != nil {
		return err
	}
	err = d.registry.compareGatewayImages(ctx, src, dst)
	if errors.Is(err, migration.ErrRuntimeBudget) {
		if err = d.pairedReceipt(ctx, s); err != nil {
			if errors.Is(err, errUnpaired) {
				d.storeSharedPair(key, migration.ErrRuntimeBudget)
				return migration.ErrRuntimeBudget
			}
			return err
		}
		if err = compareProbesInNamespaces(ctx, runner, srcNS, dstNS, src, dst, true); err != nil {
			d.storeSharedPair(key, err)
			return err
		}
		if err = d.pairedReceipt(ctx, s); err != nil {
			return err
		}
	}
	if err != nil {
		d.storeSharedPair(key, err)
		return err
	}
	if err = compareProbesInNamespaces(ctx, runner, srcNS, dstNS, src, dst, false); err != nil {
		d.storeSharedPair(key, err)
		return err
	}
	if _, err = d.freshPods(ctx, s.Request.From, []surge.SurgePod{src}); err != nil {
		return err
	}
	if _, err = d.freshPods(ctx, s.Request.To, []surge.SurgePod{dst}); err != nil {
		return err
	}
	d.storeSharedPair(key, nil)
	return nil
}
