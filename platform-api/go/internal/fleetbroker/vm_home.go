package fleetbroker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type vmHomeScope struct {
	bound                 middleware.BoundTenant
	parkAt                int64
	owner, slug, promoted string
	restore               *VmHomeCheckpoint
	now                   time.Time
}

func requestedPark(root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) int64 {
	if root.DesiredStatus != "paused" || root.RetireAfter != nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return 0
	}
	at, valid := integer(rt.VMHome["parkRequestedAt"])
	if !valid || at <= 0 || !sameInt(rt.VMHome["checkpointRequestedAt"], at) || rt.VM["status"] != "RUNNING" || rt.VMInstance["ownerUid"] != str(root.OwnerUID) || rt.VMInstance["builderSlug"] != str(root.BuilderSlug) || rt.VMHome["durableRebuildCandidate"] != nil {
		return 0
	}
	return at
}

func loadHomeScope(w http.ResponseWriter, r *http.Request, d FleetDeps, download bool) (vmHomeScope, map[string]any, bool) {
	var s vmHomeScope
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return s, nil, false
	}
	fail := func(code int, reason string) (vmHomeScope, map[string]any, bool) {
		server.WriteError(w, code, reason)
		return s, nil, false
	}
	slug, _ := body["slug"].(string)
	if !isValidSlug(slug) {
		return fail(400, "invalid_slug")
	}
	root, err := d.Store.GetGatewayRoot(r.Context(), b.GatewayID)
	if err != nil {
		return fail(503, "store_unavailable")
	}
	if root == nil || root.GatewayClass != "isolated" || str(root.BuilderSlug) != slug || str(root.OwnerUID) == "" || b.OwnerUID != "" && b.OwnerUID != str(root.OwnerUID) || !numericID.MatchString(b.PodUID) {
		return fail(403, "forbidden")
	}
	normal := root.DesiredStatus == "running" && root.RetireAfter == nil && root.RetirementClaim == nil
	parking := !download && root.DesiredStatus == "paused"
	if b.FinalHomeCheckpoint {
		if download || root.DesiredStatus != "retired" {
			return fail(403, "forbidden")
		}
	} else if !normal && !parking {
		return fail(403, "forbidden")
	}
	rt, err := d.Store.GetFleetRegistry(r.Context(), b.GatewayID)
	if err != nil {
		return fail(503, "store_unavailable")
	}
	if rt == nil || str(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != b.PodUID {
		return fail(403, "forbidden")
	}
	s = vmHomeScope{bound: b, owner: str(root.OwnerUID), slug: slug, now: time.Now()}
	if parking {
		// The guest stays up just long enough to acknowledge Fleet's park request.
		s.parkAt = requestedPark(root, rt)
		if s.parkAt == 0 {
			return fail(403, "forbidden")
		}
		acked := sameInt(rt.VMHome["checkpointAcknowledgedAt"], s.parkAt)
		switch r.URL.Path {
		case "/computer-home/checkpoint-url":
			if acked {
				return fail(409, "checkpoint_already_complete")
			}
		case "/computer-home/commit":
			if !sameInt(body["requestedAt"], s.parkAt) || acked && body["name"] != asObject(rt.VMHome["lastCheckpoint"])["name"] {
				return fail(409, "checkpoint_request_changed")
			}
		case "/computer-home/prune":
			if !acked {
				return fail(403, "forbidden")
			}
		default:
			return fail(403, "forbidden")
		}
	}
	if d.Now != nil {
		s.now = d.Now()
	}
	if raw, set := rt.VMHome["restoreCheckpoint"]; set {
		encoded, _ := json.Marshal(raw)
		if !disposableCheckpoint(raw) || json.Unmarshal(encoded, &s.restore) != nil {
			return fail(409, "home_restore_checkpoint_invalid")
		}
	}
	if raw, set := rt.VMHome["durableRebuildCandidate"]; set {
		candidate := asObject(raw)
		if !validCandidateHome(candidate) {
			return fail(403, "forbidden")
		}
		if candidate["uid"] != s.owner || candidate["sourceGatewayId"] == b.GatewayID {
			return fail(403, "forbidden")
		}
		switch candidate["phase"] {
		case "promoted":
			s.promoted = stringField(candidate, "instanceId")
			if s.promoted == "" {
				return fail(403, "forbidden")
			}
		case "preparing":
			if !download || candidate["home"] == nil || candidate["instanceId"] != b.PodUID || root.RuntimeRestartFence != nil || !sameInt(asObject(candidate["targetRelease"])["release"], int64(root.DesiredRelease)) {
				return fail(403, "forbidden")
			}
			if s.restore != nil {
				return fail(409, "unexpected_rebuild_home_restore_checkpoint")
			}
			return fail(404, "no_checkpoint")
		default:
			return fail(403, "forbidden")
		}
	}
	if d.VmHome == nil || download && d.Blobs == nil {
		return fail(503, "vm_home_unavailable")
	}
	return s, body, true
}

func handleComputerHomeCheckpointURL(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	s, body, ok := loadHomeScope(w, r, d, false)
	if !ok {
		return
	}
	size, ok := integer(body["size"])
	if !ok || size < 1 || size > 4<<30 {
		server.WriteError(w, 400, "invalid_size")
		return
	}
	if d.Blobs == nil {
		server.WriteError(w, 503, "vm_home_unavailable")
		return
	}
	name := s.now.UTC().Format("20060102T150405Z") + ".tar.gz"
	upload, err := d.Blobs.SignedURL(r.Context(), BlobSignedURLInput{Action: "write", GCSPath: VmHomeCheckpointPath(s.slug, name), ContentType: "application/gzip", ContentLength: &size, IfGenerationMatch: "0"}, s.now.Add(15*time.Minute))
	if err != nil {
		server.WriteError(w, 503, "signed_url_failed")
		return
	}
	server.WriteJSON(w, 200, map[string]any{"name": name, "upload": upload})
}

func checkpointMap(cp VmHomeCheckpoint) map[string]any {
	m := map[string]any{"name": cp.Name, "generation": cp.Generation, "size": cp.Size, "sha256": cp.Sha256, "instanceId": cp.InstanceID, "completedAt": cp.CompletedAt}
	if cp.Generation == "" {
		delete(m, "generation")
	}
	if cp.WriterProtocol != 0 {
		m["writerProtocol"] = cp.WriterProtocol
	}
	if cp.Coverage != "" {
		m["coverage"] = cp.Coverage
	}
	return m
}

func (s vmHomeScope) record(ctx context.Context, store FleetBrokerStore, cp VmHomeCheckpoint, ack any) error {
	gw := s.bound.GatewayID
	return store.Transaction(ctx, "computer-runtime.home-checkpoint", func(tx FleetBrokerStore) error {
		rt, err := tx.GetFleetRegistry(ctx, gw)
		if err != nil {
			return err
		}
		root, err := tx.GetGatewayRoot(ctx, gw)
		if err != nil {
			return err
		}
		user, err := tx.GetUser(ctx, s.owner)
		if err != nil {
			return err
		}
		if user == nil || root == nil || str(root.OwnerUID) != s.owner || str(root.BuilderSlug) != s.slug || rt == nil || str(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != s.bound.PodUID || candidatePreparing(rt) {
			return errors.New("vm home owner changed")
		}
		if s.parkAt != 0 && requestedPark(root, rt) != s.parkAt {
			return errors.New("park checkpoint changed")
		}
		previous := stringField(asObject(rt.VMHome["lastCheckpoint"]), "name")
		current, accepted := integer(rt.VMHome["checkpointAcknowledgedAt"])
		requested, requestedOK := integer(ack)
		if previous > cp.Name || previous == cp.Name && (!requestedOK || accepted && current >= requested) {
			return nil
		}
		m := checkpointMap(cp)
		recovery := user.Home.HomeCheckpoint
		if recovery != nil && !disposableCheckpoint(recovery) {
			return errors.New("invalid previous home recovery")
		}
		home := map[string]any{}
		maps.Copy(home, rt.VMHome)
		home["lastCheckpoint"] = m
		if ack != nil {
			home["checkpointAcknowledgedAt"] = ack
		} else if !accepted {
			home["checkpointAcknowledgedAt"] = nil
		}
		if err := tx.PatchFleetRegistry(ctx, gw, map[string]any{"vmHome": home}, rt.Revision); err != nil {
			return err
		}
		if disposableCheckpoint(m) && stringField(recovery, "name") <= cp.Name {
			return tx.PatchUser(ctx, s.owner, map[string]any{"home": map[string]any{"homeCheckpoint": m}}, &platformstate.UserFence{Revision: user.Revision})
		}
		return nil
	})
}

func handleComputerHomeCommit(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	s, body, ok := loadHomeScope(w, r, d, false)
	if !ok {
		return
	}
	name, validName := ValidVmHomeCheckpointName(body["name"])
	sha, validSha := ValidSha256(body["sha256"])
	size, sizeOK := integer(body["size"])
	ack, present := body["requestedAt"]
	when, valid := integer(ack)
	coverage, hasCoverage := body["coverage"]
	protocol, hasProtocol := body["writerProtocol"]
	if !validName || !validSha || !sizeOK || size < 1 || size > 4<<30 || !present || ack != nil && (!valid || when < 0 || when > s.now.UnixMilli()) || hasCoverage && coverage != "builder-home-v2" || hasProtocol && !sameInt(protocol, 2) {
		server.WriteError(w, 400, "invalid_checkpoint")
		return
	}
	cp := VmHomeCheckpoint{Name: name, Size: size, Sha256: sha, InstanceID: s.bound.PodUID, CompletedAt: s.now.UnixMilli()}
	if hasCoverage {
		cp.Coverage = "builder-home-v2"
	}
	if hasProtocol {
		cp.WriterProtocol = 2
	}
	cp, err := d.VmHome.Commit(r.Context(), VmHomeCheckpointPath(s.slug, name), VmHomeCurrentPath(s.slug), cp)
	if err != nil {
		var vmErr *VmHomeCheckpointError
		if errors.As(err, &vmErr) {
			server.WriteError(w, 409, vmErr.Code)
			return
		}
		server.WriteError(w, 503, "checkpoint_commit_failed")
		return
	}
	if ack != nil {
		ack = when
	}
	if err := s.record(r.Context(), d.Store, cp, ack); err != nil {
		server.WriteError(w, 503, "checkpoint_observation_failed")
		return
	}
	server.WriteJSON(w, 200, map[string]any{"name": name, "size": size, "sha256": sha, "completedAt": cp.CompletedAt})
}

func handleComputerHomeDownloadURL(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	s, _, ok := loadHomeScope(w, r, d, true)
	if !ok {
		return
	}
	cur, err := d.VmHome.ReadCurrent(r.Context(), VmHomeCurrentPath(s.slug))
	if err != nil {
		server.WriteError(w, 503, "read_current_failed")
		return
	}
	if s.restore != nil {
		if cur == nil {
			server.WriteError(w, 409, "home_restore_checkpoint_unavailable")
			return
		}
		if *cur != *s.restore {
			server.WriteError(w, 409, "home_restore_checkpoint_mismatch")
			return
		}
	} else if cur == nil || s.promoted != "" && (s.promoted != s.bound.PodUID || cur.InstanceID != s.bound.PodUID) {
		server.WriteError(w, 404, "no_checkpoint")
		return
	}
	signed, err := d.Blobs.SignedURL(r.Context(), BlobSignedURLInput{Action: "read", GCSPath: VmHomeCheckpointPath(s.slug, cur.Name), Generation: cur.Generation}, s.now.Add(15*time.Minute))
	if err != nil {
		server.WriteError(w, 503, "signed_url_failed")
		return
	}
	out := checkpointMap(*cur)
	out["download"] = signed
	server.WriteJSON(w, 200, out)
}

func handleComputerHomePrune(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	s, _, ok := loadHomeScope(w, r, d, false)
	if !ok {
		return
	}
	if s.parkAt != 0 {
		// The agent asks to prune after every commit. Defer maintenance until
		// a running checkpoint rather than deleting objects during suspension.
		server.WriteJSON(w, 200, map[string]any{"deleted": 0})
		return
	}
	cur, err := d.VmHome.ReadCurrent(r.Context(), VmHomeCurrentPath(s.slug))
	if err != nil {
		server.WriteError(w, 503, "read_current_failed")
		return
	}
	current := ""
	if cur != nil {
		current = cur.Name
	}
	deleted, err := d.VmHome.Prune(r.Context(), VmHomeCheckpointsPrefix(s.slug), current, 5)
	if err != nil {
		server.WriteError(w, 503, "prune_failed")
		return
	}
	server.WriteJSON(w, 200, map[string]any{"deleted": deleted})
}

var diskName = regexp.MustCompile("^[a-z][a-z0-9-]{0,62}$")

func validCandidateHome(v map[string]any) bool {
	release := asObject(v["targetRelease"])
	epoch, hasEpoch := integer(v["sourceAssignmentEpoch"])
	version, hasVersion := integer(release["release"])
	if stringField(v, "uid") == "" || stringField(v, "sourceGatewayId") == "" || !hasEpoch || epoch < 0 || !hasVersion || version <= 0 || !commitSHA.MatchString(stringField(release, "openclawSourceSha")) || !sha256HexRe.MatchString(stringField(release, "payloadHash")) {
		return false
	}
	disk := asObject(v["home"])
	project, zone, name := stringField(disk, "projectId"), stringField(disk, "zone"), stringField(disk, "name")
	size, hasSize := integer(disk["sizeGb"])
	return hasSize && size >= 10 && numericID.MatchString(stringField(v, "instanceId")) && numericID.MatchString(stringField(disk, "id")) && diskName.MatchString(project) && diskName.MatchString(zone) && diskName.MatchString(name) && disk["source"] == "projects/"+project+"/zones/"+zone+"/disks/"+name && (disk["diskType"] == "pd-balanced" || disk["diskType"] == "pd-ssd")
}
