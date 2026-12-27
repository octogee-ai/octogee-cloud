package surge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

func (c *SurgeRuntimeClient) ReadPrivateCoach(ctx context.Context, pod SurgePod, gatewayID, slug string) (*bool, error) {
	reader := heartbeat.FleetStateClient{PrivateKey: c.PrivateKey, Now: c.Now, Transport: c.Transport}
	return reader.ReadPrivateProjectAgentWorkspace(ctx, c.podBaseURL(pod), gatewayID, pod.UID, slug)
}

func (c *SurgeRuntimeClient) ReadPodHealth(ctx context.Context, pod SurgePod, gatewayID string) (*SurgePodHealth, error) {
	return c.readPodHealthMode(ctx, MoveEndpoint{Pod: pod, GatewayID: gatewayID}, 0, false)
}

// ReadReleasedOwnerHealth allows the completed receipt left by the exact
// isolated handoff. Ordinary readiness and prelaunch still reject terminals.
func (c *SurgeRuntimeClient) ReadReleasedOwnerHealth(ctx context.Context, at MoveEndpoint, generation int) (*SurgePodHealth, error) {
	if at.GatewayID == "" || at.Slug == "" || generation < 1 || at.MigrationID == "" {
		return nil, errors.New("missing isolated release authority")
	}
	return c.readPodHealthMode(ctx, at, generation, false)
}

// ReadUnreservedHeldOwnerHealth verifies a held isolated guest either before
// target reservation or after rollback unreserved the exact migration without
// ever starting target completion or OpenClaw.
func (c *SurgeRuntimeClient) ReadUnreservedHeldOwnerHealth(ctx context.Context, at MoveEndpoint, generation int) (*SurgePodHealth, error) {
	if at.GatewayID == "" || at.Slug == "" || generation < 1 || at.MigrationID == "" {
		return nil, errors.New("missing isolated rollback authority")
	}
	return c.readPodHealthMode(ctx, at, generation, true)
}

// ReadReturningOwnerHealth also reports an earlier activation receipt on
// a guest that has not restarted. The caller must prove that activation
// committed the current assignment in the return transaction.
func (c *SurgeRuntimeClient) ReadReturningOwnerHealth(ctx context.Context, pod SurgePod, id, slug string, generation int) (*SurgePodHealth, error) {
	if id == "" || slug == "" || generation < 1 {
		return nil, errors.New("missing isolated return authority")
	}
	return c.readPodHealthMode(ctx, MoveEndpoint{Pod: pod, GatewayID: id, Slug: slug}, generation, false)
}

func (c *SurgeRuntimeClient) readPodHealthMode(ctx context.Context, at MoveEndpoint, generation int, allowUnreservedHeld bool) (*SurgePodHealth, error) {
	pod, gatewayID := at.Pod, at.GatewayID
	if net.ParseIP(pod.PodIP) == nil || pod.UID == "" || pod.Terminating || pod.CrashLooping || !pod.GatewayContainerRunning {
		return nil, errors.New("pod identity unavailable")
	}
	base := c.podBaseURL(pod)
	httpClient := &http.Client{Transport: c.Transport, Timeout: 5 * time.Second}
	get := func(path string, dst any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 && !(path == "/surge-ready" && resp.StatusCode == 503) {
			return fmt.Errorf("%s returned HTTP %d", path, resp.StatusCode)
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(dst)
	}
	var health struct {
		PodUID              string
		RsyncAttemptFencing bool
		Status              string
		Customers           []string
	}
	if err := get("/health", &health); err != nil {
		return nil, err
	}
	if health.Customers != nil || health.Status != "booting" && health.Status != "ready" {
		return nil, errors.New("gateway-scoped health unavailable")
	}
	var ready struct {
		HandoffReleased, OpenclawUp *bool
		PrelaunchState              string
		TerminalTarget              json.RawMessage
	}
	if err := get("/surge-ready", &ready); err != nil {
		return nil, err
	}
	if ready.PrelaunchState == "" {
		ready.PrelaunchState = "none"
	}
	if ready.OpenclawUp == nil || ready.HandoffReleased == nil || ready.TerminalTarget != nil && generation == 0 || !slices.Contains([]string{"none", "held", "hydrated", "starting", "serving"}, ready.PrelaunchState) {
		return nil, errors.New("target readiness unavailable")
	}
	reader := heartbeat.FleetStateClient{PrivateKey: c.PrivateKey, Now: c.Now, Transport: c.Transport}
	status, body, err := reader.RequestFleetState(ctx, base, gatewayID, "")
	if err != nil {
		return nil, err
	}
	var raw struct {
		PodUID          string
		GatewayID       string
		Customers       []string
		MigratingIn     []string
		FinishedImports map[string]string
	}
	state := heartbeat.ParseFleetStateResponse(body)
	if status != 200 || state == nil || state.Version == "" || json.Unmarshal(body, &raw) != nil || raw.GatewayID != "" && raw.GatewayID != gatewayID || len(raw.Customers) != len(state.Users) || len(raw.MigratingIn) != len(state.MigratingIn) {
		return nil, errors.New("pod roster unavailable")
	}
	result := &SurgePodHealth{AttemptFencing: health.RsyncAttemptFencing, Status: "booting", Version: state.Version, FleetSignatureCapability: "gateway-scoped", HandoffReleased: *ready.HandoffReleased, PrelaunchState: ready.PrelaunchState, MountedCustomers: state.Users, MigratingIn: state.MigratingIn, FinishedImports: raw.FinishedImports}
	result.boundToPod = raw.GatewayID == gatewayID && raw.PodUID == pod.UID && health.PodUID == pod.UID && raw.MigratingIn != nil && state.StartedAt != nil && *state.StartedAt > 0 && (state.Status == "booting" || state.Status == "ready")
	if result.boundToPod && raw.Customers != nil && state.Status == "ready" && health.Status == "ready" {
		result.StartedAt = *state.StartedAt
	}
	if allowUnreservedHeld {
		if !result.boundToPod || *ready.OpenclawUp || result.HandoffReleased || ready.PrelaunchState != "held" ||
			state.Status != "booting" || state.ConfiguredUser == nil || state.ConfiguredUser.Generation == nil || *state.ConfiguredUser.Generation != generation ||
			state.OpenClawProcess == nil || state.OpenClawProcess.State != "held" || state.OpenClawProcess.MigrationID != nil ||
			len(result.MountedCustomers) != 0 || len(result.MigratingIn) != 0 {
			return nil, errors.New("isolated held guest is not unreserved")
		}
		if ready.TerminalTarget != nil {
			var receipt struct {
				MigrationID, Slug, TargetPodUID string
				CompletionStarted, ProcessHeld  *bool
			}
			if json.Unmarshal(ready.TerminalTarget, &receipt) != nil || receipt.MigrationID != at.MigrationID ||
				receipt.Slug != at.Slug || receipt.TargetPodUID != pod.UID ||
				receipt.ProcessHeld == nil || !*receipt.ProcessHeld ||
				receipt.CompletionStarted == nil || *receipt.CompletionStarted {
				return nil, errors.New("isolated unreserved receipt does not match the rolled-back migration")
			}
		}
		result.HeldGeneration = generation
		return result, nil
	}
	if ready.TerminalTarget != nil {
		var receipt struct {
			MigrationID, Slug, TargetPodUID string
			CompletionStarted, ProcessHeld  *bool
		}
		if json.Unmarshal(ready.TerminalTarget, &receipt) != nil || receipt.Slug != at.Slug || receipt.TargetPodUID != pod.UID ||
			receipt.ProcessHeld == nil || *receipt.ProcessHeld || receipt.CompletionStarted == nil || !*receipt.CompletionStarted {
			return nil, errors.New("isolated terminal receipt does not match the released handoff")
		}
		if at.MigrationID == "" {
			if receipt.MigrationID != "surge-"+gatewayID+"-"+pod.UID && !strings.HasPrefix(receipt.MigrationID, "mig-") {
				return nil, errors.New("unknown isolated return receipt")
			}
		} else if receipt.MigrationID != at.MigrationID {
			return nil, errors.New("isolated terminal migration changed")
		}
		if !result.boundToPod || !*ready.OpenclawUp || !result.HandoffReleased || result.PrelaunchState != "serving" ||
			state.ConfiguredUser == nil || state.ConfiguredUser.Generation == nil || *state.ConfiguredUser.Generation != generation ||
			state.OpenClawProcess == nil || state.OpenClawProcess.State != "serving" || state.OpenClawProcess.MigrationID != nil ||
			!slices.Equal(result.MountedCustomers, []string{at.Slug}) || !result.OnlyOwnerImportPin(at.Slug) {
			return nil, errors.New("isolated terminal receipt lacks current serving owner proof")
		}
		result.TerminalTarget = &receipt.MigrationID
	}
	if result.boundToPod && !*ready.OpenclawUp && (ready.PrelaunchState == "held" || ready.PrelaunchState == "hydrated") && state.OpenClawProcess != nil && state.OpenClawProcess.State == ready.PrelaunchState && state.ConfiguredUser != nil && state.ConfiguredUser.Generation != nil {
		result.HeldGeneration = *state.ConfiguredUser.Generation
		if state.OpenClawProcess.MigrationID != nil {
			result.HeldMigrationID = *state.OpenClawProcess.MigrationID
		}
	}
	if *ready.OpenclawUp {
		result.Status = "ready"
	}
	return result, nil
}

// A replacement Shared pod has an emptyDir. Its local reconcile loop only
// restores the assigned checkouts after handoff release. Never use this path
// to finish a partially mounted roster or supersede an active writer.
func canRebuildShared(h *SurgePodHealth, after int64, assignments []platformstate.GatewayAssignment) bool {
	if h == nil || !h.boundToPod || after <= 0 || h.StartedAt <= after || h.Status != "ready" ||
		h.PrelaunchState != "none" || h.TerminalTarget != nil || h.HandoffReleased ||
		len(h.MountedCustomers) != 0 || len(h.MigratingIn) != 0 {
		return false
	}
	for _, a := range assignments {
		if a.State != "serving" || a.SharedSurgeForwardRecovery != nil {
			return false
		}
	}
	return true
}

func (c *SurgeRuntimeClient) ReleaseSharedIfSettled(ctx context.Context, id string, target SurgePod, source *SurgePod, tag string, check func(context.Context) ([]platformstate.GatewayAssignment, int64, error)) error {
	th, err := c.ReadPodHealth(ctx, target, id)
	if err != nil {
		return err
	}
	if th.HandoffReleased {
		return nil
	}
	version, _, _ := strings.Cut(tag, "@")
	if target.Ready || len(th.MigratingIn) > 0 || th.Version != tag && th.Version != version {
		return errors.New("standby version or migration state changed")
	}
	if source != nil {
		if source.UID == target.UID || !source.Ready {
			return errors.New("invalid surge source")
		}
		sh, err := c.ReadPodHealth(ctx, *source, id)
		if err != nil {
			return err
		}
		if !sh.HandoffReleased || sh.Status != "ready" || len(sh.MountedCustomers) > 0 || len(sh.MigratingIn) > 0 {
			return errors.New("source requires assigned migration")
		}
	}
	assignments, expiredAt, err := check(ctx)
	if err != nil {
		return err
	}
	if source != nil && len(assignments) > 0 {
		return errors.New("source custody requires a live handoff")
	}
	mounted := map[string]bool{}
	for _, slug := range th.MountedCustomers {
		if slug == "" || mounted[slug] {
			return errors.New("ambiguous mounted roster")
		}
		mounted[slug] = true
	}
	rebuild := source == nil && canRebuildShared(th, expiredAt, assignments)
	for _, a := range assignments {
		if a.GatewayID != id || a.UID == "" || a.State != "serving" || a.SharedSurgeForwardRecovery != nil || a.Slug == "" || (!rebuild && !mounted[a.Slug]) {
			return errors.New("standby missing assigned users")
		}
		delete(mounted, a.Slug)
	}
	if len(mounted) != 0 {
		return errors.New("unassigned users mounted on target")
	}
	if err := c.CompleteSurgeHandoff(ctx, target, id, "surge-"+id+"-"+target.UID); err != nil {
		current, confirmErr := c.ReadPodHealth(ctx, target, id)
		if confirmErr != nil || !current.HandoffReleased {
			return err
		}
	}
	return nil
}

// OnlyOwnerImportPin permits a single evict-protection marker left in the
// owner's home after import. It is not transfer authority. Callers must
// separately prove a sole committed owner and exclude any active transfer.
func (h *SurgePodHealth) OnlyOwnerImportPin(slug string) bool {
	return slug != "" && (len(h.MigratingIn) == 0 || h.boundToPod && len(h.MigratingIn) == 1 && h.MigratingIn[0] == slug)
}

// ResumeOwnedPod performs the same reservation and release as a sourceless
// isolated handoff. The reservation drains in-flight provisioning, so the
// controller must observe the exact pod and assignment again afterwards.
func (c *SurgeRuntimeClient) ResumeOwnedPod(ctx context.Context, at MoveEndpoint, generation int, verify func() error) error {
	pod, id, mig := at.Pod, at.GatewayID, at.MigrationID
	if verify == nil || generation < 1 || id == "" || at.Slug == "" || pod.UID == "" || mig != "surge-"+id+"-"+pod.UID {
		return errors.New("invalid isolated resume scope")
	}
	client := *c
	client.Timeout = 25 * time.Minute // SURGE_OPENCLAW_COMPLETE_TIMEOUT_MS
	body := map[string]any{"migrationId": mig, "slug": at.Slug, "targetPodUid": pod.UID, "receivingPodUid": pod.UID, "reserveTarget": true}
	var hold struct {
		MigrationID, Slug, TargetPodUID, Operation, Role, Mode, Phase string
		CompletionStarted                                             bool
	}
	if _, err := client.signedPost(ctx, pod, id, "/hold-surge-openclaw/"+id, mig, body, &hold); err != nil {
		return err
	}
	if hold.MigrationID != mig || hold.Slug != at.Slug || hold.TargetPodUID != pod.UID || hold.Operation != "hold" || hold.Role != "target" || hold.Mode != "held" || hold.Phase != "held" || hold.CompletionStarted {
		return errors.New("invalid isolated reservation acknowledgement")
	}
	if err := verify(); err != nil {
		return err
	}
	var ack struct {
		Released     bool
		TargetPodUID string
	}
	if _, err := client.signedPost(ctx, pod, id, "/complete-surge-handoff/"+id, mig, map[string]any{"migrationId": mig, "targetPodUid": pod.UID}, &ack); err != nil {
		// A released marker by itself may be left over from rollback.
		health, readErr := c.ReadReleasedOwnerHealth(ctx, at, generation)
		if readErr == nil && health.HandoffReleased && health.Status == "ready" && health.PrelaunchState == "serving" && slices.Equal(health.MountedCustomers, []string{at.Slug}) && health.OnlyOwnerImportPin(at.Slug) && verify() == nil {
			return nil
		}
		return err
	}
	if !ack.Released || ack.TargetPodUID != pod.UID {
		return errors.New("invalid isolated release acknowledgement")
	}
	return nil
}

func (h *SurgePodHealth) BoundReady() bool {
	return h.boundToPod && h.Status == "ready" && h.HandoffReleased && h.TerminalTarget == nil
}

// BoundImportPins requires a matching pod identity on both health responses.
// Callers must independently prove each receipt and assignment.
func (h *SurgePodHealth) BoundImportPins() bool {
	return h.BoundReady() && len(h.MigratingIn) > 0
}
