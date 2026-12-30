package provisioner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

// A returned computer keeps its former checkout. Neither the pre-copy nor
// cancellation owns these files. The authoritative final transfer includes
// the entire workspace, so leave this baseline in place until publication.
type retainedCheckout struct {
	Source         string
	Generation     int64
	Workspace, Git incomingTree
	Rebind         operatorRebind   `json:",omitzero"`
	First          firstBuilderHome `json:",omitzero"`
}

// An operator can attach a returned disk to a new generation-one VM
// allocation. The claim alone cannot distinguish it from a fresh VM.
// Only Fleet's signed finish requests carry the checked rebind. Require
// identical proof at pre-copy and publication, plus the live broker claim.
type operatorRebind struct {
	Generation                                  int64
	ReturnMigrationID                           string
	UID, LeaseID, SourceGatewayID, TargetPodUID string
	SourceEpoch, ClaimStartedAt                 int64
}

func (p transferRequest) rebind() (operatorRebind, error) {
	var proof operatorRebind
	raw, exists := p.body["operatorRebind"]
	if !exists {
		return proof, nil
	}
	v, ok := raw.(map[string]any)
	if !ok || len(v) != 6 && len(v) != 8 || p.body["preserveSource"] != true || p.attemptID == "" || p.mode != "pre" && p.mode != "final" {
		return proof, errRefuseStage
	}
	if len(v) == 8 {
		generation, valid := jsonNumberFloat(v["generation"])
		prior, _ := v["returnMigrationId"].(string)
		if !valid || generation < 2 || generation > 9007199254740991 || float64(int64(generation)) != generation || !strings.HasPrefix(prior, "mig-") || len(prior) <= 4 {
			return proof, errRefuseStage
		}
		proof.Generation, proof.ReturnMigrationID = int64(generation), prior
	}
	proof.UID, _ = v["uid"].(string)
	proof.LeaseID, _ = v["leaseId"].(string)
	proof.SourceGatewayID, _ = v["sourceGatewayId"].(string)
	proof.TargetPodUID, _ = v["targetPodUid"].(string)
	epoch, e := jsonNumberFloat(v["sourceEpoch"])
	started, t := jsonNumberFloat(v["claimStartedAt"])
	if !e || !t || epoch < 0 || started < 1 || epoch > 9007199254740991 || started > 9007199254740991 ||
		float64(int64(epoch)) != epoch || float64(int64(started)) != started ||
		proof.UID == "" || !strings.HasPrefix(proof.LeaseID, "operator-") || proof.SourceGatewayID == "" || proof.TargetPodUID == "" {
		return proof, errRefuseStage
	}
	proof.SourceEpoch, proof.ClaimStartedAt = int64(epoch), int64(started)
	return proof, nil
}

// An older Shared account may request its first paid lease without a
// prior placement lease. VM init has already created the projects mount.
// Only the empty generated layout qualifies, never an existing checkout.
type firstBuilderHome struct {
	LeaseID, ProjectGeneration string
}

var firstBuilderUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
var retainedHeldArchiveDirRe = regexp.MustCompile(`^held-([a-zA-Z0-9]{6}|[0-9]{1,10})$`)

func (m *MigrationHTTPState) firstBuilderHome(slug, lease string) (firstBuilderHome, bool) {
	root := m.OpenClawDir
	marker := filepath.Join(root, "project-storage", slug+".json")
	var generation string
	if !firstBuilderUUID.MatchString(lease) || runtimerestore.AssertUserStorePath(root, marker) != nil ||
		readReceipt(marker, &generation) != nil || !firstBuilderUUID.MatchString(generation) {
		return firstBuilderHome{}, false
	}
	for _, path := range []string{
		filepath.Join(root, "git-metadata", slug),
		filepath.Join(root, "project-imports", slug),
		filepath.Join(root, publicationRoot, slug, "retired.json"),
	} {
		if runtimerestore.AssertUserStorePath(root, path) != nil {
			return firstBuilderHome{}, false
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return firstBuilderHome{}, false
		}
	}
	workspace := filepath.Join(root, "customers", slug)
	if runtimerestore.AssertUserStorePath(root, workspace) != nil {
		return firstBuilderHome{}, false
	}
	entries, err := os.ReadDir(workspace)
	if err != nil || len(entries) != 1 || entries[0].Name() != "projects" || !entries[0].IsDir() {
		return firstBuilderHome{}, false
	}
	entries, err = os.ReadDir(filepath.Join(workspace, "projects"))
	if err != nil || len(entries) != 0 {
		return firstBuilderHome{}, false
	}
	return firstBuilderHome{LeaseID: lease, ProjectGeneration: generation}, true
}

func (m *MigrationHTTPState) retainedActivation(owner *identity.UserClaimRecord, in incomingReceipt, source string, rebind operatorRebind) (firstBuilderHome, bool) {
	var none firstBuilderHome
	if owner == nil || owner.Generation == nil || owner.LeaseID == nil || *owner.LeaseID == "" ||
		owner.OverlayAppliedAt == nil || owner.ClaimedAt != in.ClaimedAt || owner.OwnerUID != in.Owner || owner.GatewayID != in.Gateway || owner.BuilderSlug != in.Slug ||
		!strings.HasPrefix(source, "shared-") || source == in.Gateway {
		return none, false
	}
	if strings.HasPrefix(*owner.LeaseID, "operator-") {
		if *owner.Generation != 1 {
			// A reused allocation must still hold the exact release receipt
			// written by this VM when it unmounted the returning owner.
			file, err := publicationFile(m.OpenClawDir, in.Slug, "retired.json")
			var retired retirement
			if *owner.Generation < 2 || rebind.Generation != *owner.Generation || err != nil ||
				readReceipt(file, &retired) != nil || !retired.Valid() || retired.UID != in.Owner ||
				retired.GatewayID != in.Gateway || retired.PodUID != in.Pod || retired.MigrationID != rebind.ReturnMigrationID ||
				retired.MigrationID == in.Migration || retired.Epoch == nil || *retired.Epoch >= rebind.SourceEpoch {
				return none, false
			}
		} else if rebind.Generation != 0 || rebind.ReturnMigrationID != "" {
			return none, false
		}
		return none, rebind.UID == in.Owner && rebind.LeaseID == *owner.LeaseID &&
			rebind.SourceGatewayID == source && rebind.TargetPodUID == in.Pod && rebind.ClaimStartedAt > 0 &&
			strings.HasPrefix(in.Migration, "mig-") && len(in.Migration) > len("mig-")
	}
	if rebind != (operatorRebind{}) || *owner.Generation < 1 ||
		in.Migration != fmt.Sprintf("mig-builder-activate-%s-g%d", in.Gateway, *owner.Generation) {
		return none, false
	}
	if *owner.Generation == 1 {
		return m.firstBuilderHome(in.Slug, *owner.LeaseID)
	}
	return none, true
}

func checkoutTrees(ctx context.Context, root, base, slug string) (retainedCheckout, error) {
	return checkoutTreesWith(ctx, root, base, slug, func(ctx context.Context, dir string) (string, error) {
		return treeDigest(ctx, root, dir)
	})
}

func checkoutTreesWith(ctx context.Context, root, base, slug string, digestFn func(context.Context, string) (string, error)) (retainedCheckout, error) {
	var out retainedCheckout
	for parent, dst := range map[string]*incomingTree{"customers": &out.Workspace, "git-metadata": &out.Git} {
		dir := filepath.Join(base, parent, slug)
		key, err := dirKey(root, dir)
		if err != nil {
			return out, err
		}
		if key.Inode == 0 {
			continue
		}
		if parent == "customers" {
			for _, marker := range []string{MountedMarkerFile, MigratingInPinFile, ".mounted", ".migrating-in.json"} {
				if _, err := os.Lstat(filepath.Join(dir, marker)); !errors.Is(err, os.ErrNotExist) {
					return out, errRefuseStage
				}
			}
		}
		digest, err := digestFn(ctx, dir)
		if err != nil {
			return out, err
		}
		*dst = incomingTree{key, digest}
	}
	return out, nil
}

func (m *MigrationHTTPState) retainedIdentity(ctx context.Context, owner *identity.UserClaimRecord, in incomingReceipt) bool {
	live, err := m.Lifecycle.Broker.Base.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{})
	return err == nil && live != nil && live.State == "claimed" && live.GatewayID == in.Gateway &&
		live.BuilderSlug == in.Slug && live.OwnerUID == in.Owner && live.Generation != nil && *live.Generation == *owner.Generation &&
		live.LeaseID != nil && *live.LeaseID == *owner.LeaseID
}

// Legacy VM agent rollouts rewrote builder-claim.json with a newer ClaimedAt
// while keeping the exact same active Builder lease and generation. Admit the
// monotonic ClaimedAt advance only when the live broker confirms the lease.
func (m *MigrationHTTPState) matchesRolledBuilderIncoming(ctx context.Context, state, old incomingReceipt) bool {
	if m.Lifecycle == nil || !m.Lifecycle.Isolated || m.LookupEnv == nil || m.LookupEnv("GATEWAY_RUNTIME_KIND") != "gce-vm" {
		return false
	}
	if state.Migration == "" || state.Migration != old.Migration ||
		state.Gateway == "" || state.Gateway != old.Gateway ||
		state.Pod == "" || state.Pod != old.Pod ||
		state.Slug == "" || state.Slug != old.Slug ||
		state.Owner == "" || state.Owner != old.Owner {
		return false
	}
	if old.ClaimedAt <= 0 || state.ClaimedAt <= old.ClaimedAt {
		return false
	}
	owner, err := m.freshClaim(state.Slug)
	if err != nil || owner == nil || owner.OverlayAppliedAt == nil || owner.ClaimedAt != state.ClaimedAt ||
		owner.OwnerUID != state.Owner || owner.GatewayID != state.Gateway || owner.BuilderSlug != state.Slug ||
		owner.Generation == nil || *owner.Generation < 1 ||
		owner.LeaseID == nil || *owner.LeaseID == "" || strings.HasPrefix(*owner.LeaseID, "operator-") {
		return false
	}
	if state.Migration != fmt.Sprintf("mig-builder-activate-%s-g%d", state.Gateway, *owner.Generation) {
		return false
	}
	if m.Lifecycle.Broker == nil || m.Lifecycle.Broker.Base == nil {
		return false
	}
	return m.retainedIdentity(ctx, owner, old)
}

func (m *MigrationHTTPState) retainCheckout(ctx context.Context, s *rsyncImportSession, phase *string) (bool, error) {
	if s.mode != "pre" || s.surge != nil || m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(s.slug) {
		return false, nil
	}
	root := m.OpenClawDir
	existing := false
	for _, parent := range []string{"customers", "git-metadata"} {
		key, err := dirKey(root, filepath.Join(root, parent, s.slug))
		if err != nil {
			return false, err
		}
		existing = existing || key.Inode != 0
	}
	if !existing {
		return false, nil
	}
	if s.finalClaim == nil || m.finalCandidate == nil || s.finalClaim.sameGateway || m.LookupEnv == nil || m.LookupEnv("GATEWAY_RUNTIME_KIND") != "gce-vm" {
		return false, errRefuseStage
	}
	*phase = "precopy-receipt"
	expected, err := m.incomingScope(s.transferScope, s.finalClaim)
	if err != nil {
		return false, err
	}
	file, err := publicationFile(root, s.slug, "incoming.json")
	if err != nil {
		return false, err
	}
	var in incomingReceipt
	if readReceipt(file, &in) != nil {
		return false, errRefuseStage
	}
	if !in.matches(expected) {
		if !m.matchesRolledBuilderIncoming(ctx, expected, in) {
			return false, errRefuseStage
		}
		in.ClaimedAt = expected.ClaimedAt
	}
	for _, parent := range []string{"customers", "git-metadata"} {
		if _, ok := in.Trees[filepath.Join(parent, s.slug)]; ok {
			return false, errRefuseStage
		}
	}
	for _, name := range []string{"publishing", "pre.json"} {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(file), name)); !errors.Is(err, os.ErrNotExist) {
			return false, errRefuseStage
		}
	}
	if !m.untouchedTarget(ctx, s.slug) || !m.sessionCurrent(ctx, s) {
		return false, errRefuseStage
	}
	*phase = "precopy-tree"
	old, err := checkoutTrees(ctx, root, root, s.slug)
	if err != nil || old.Workspace.Key.Inode == 0 && old.Git.Key.Inode == 0 {
		return false, errRefuseStage
	}
	*phase = "precopy-claim"
	owner, err := m.freshClaim(s.slug)
	first, ok := m.retainedActivation(owner, in, s.finalClaim.preSource, s.finalClaim.operatorRebind)
	if err != nil || !ok {
		return false, errRefuseStage
	}
	*phase = "precopy-identity"
	if !m.retainedIdentity(ctx, owner, in) {
		return false, errRefuseStage
	}
	*phase = "precopy-owner"
	rows, err := m.Lifecycle.Broker.Base.AssignmentRoster(ctx)
	if err != nil || len(rows) != 0 || !m.untouchedTarget(ctx, s.slug) || !m.sessionCurrent(ctx, s) {
		return false, errRefuseStage
	}
	*phase = "precopy-baseline"
	old.First = first
	old.Rebind = s.finalClaim.operatorRebind
	old.Source, old.Generation = s.finalClaim.preSource, *owner.Generation
	if in.Retained != nil && *in.Retained != old {
		return false, errRefuseStage
	}
	in.Retained = &old
	return true, writeReceipt(file, in)
}

func (m *MigrationHTTPState) bindRetained(ctx context.Context, tx *publication, scope transferScope, claim transferClaim) error {
	if !tx.prelaunch {
		return nil
	}
	file, err := publicationFile(tx.root, scope.slug, "incoming.json")
	if err != nil {
		return err
	}
	var in incomingReceipt
	if err := readReceipt(file, &in); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if in.Retained == nil {
		return nil
	}
	expected, err := m.incomingScope(scope, &claim)
	if err != nil {
		return errRefuseStage
	}
	rolledClaim := false
	if !in.matches(expected) {
		if !m.matchesRolledBuilderIncoming(ctx, expected, in) {
			return errRefuseStage
		}
		rolledClaim = true
	}
	if claim.roster.Migration.SourceGatewayID != in.Retained.Source || m.LookupEnv("GATEWAY_RUNTIME_KIND") != "gce-vm" {
		return errRefuseStage
	}
	proof := claim.operatorRebind
	if proof != in.Retained.Rebind || proof != (operatorRebind{}) && (proof.SourceEpoch != claim.roster.Migration.SourceEpoch || proof.ClaimStartedAt != claim.roster.Migration.ClaimStartedAt) {
		return errRefuseStage
	}
	owner, err := m.freshClaim(scope.slug)
	checkIn := in
	if rolledClaim && owner != nil {
		checkIn.ClaimedAt = owner.ClaimedAt
	}
	first, ok := m.retainedActivation(owner, checkIn, in.Retained.Source, proof)
	if err != nil || !ok || first != in.Retained.First || *owner.Generation != in.Retained.Generation {
		return errRefuseStage
	}
	if rolledClaim || proof != (operatorRebind{}) || first != (firstBuilderHome{}) {
		rows, err := m.Lifecycle.Broker.Base.AssignmentRoster(ctx)
		if err != nil || len(rows) != 0 || !m.retainedIdentity(ctx, owner, checkIn) {
			return errRefuseStage
		}
	}
	tx.Retained = in.Retained
	return tx.checkRetained(ctx, tx.root)
}

func (tx *publication) checkRetained(ctx context.Context, base string) error {
	if tx.Retained == nil {
		return nil
	}
	r := tx.Retained
	if !tx.prelaunch || len(tx.Moves) < 2 || r.Git.Key != tx.Moves[0].Before || r.Workspace.Key != tx.Moves[1].Before || r.Workspace.Key.Inode == 0 && r.Git.Key.Inode == 0 {
		return errRefuseStage
	}
	actual, err := checkoutTreesWith(ctx, tx.root, base, tx.Slug, tx.treeDigest)
	if err != nil || actual.Git != r.Git || actual.Workspace != r.Workspace {
		return errRefuseStage
	}
	return nil
}

// Keep all originals, including metadata, in one atomic directory rename.
// A failure leaves the existing publication journal available for retry.
func (tx *publication) finishFiles(ctx context.Context) error {
	if tx.Retained == nil {
		return os.RemoveAll(tx.dir)
	}
	if tx.Phase != "mounted" || tx.checkRetained(ctx, filepath.Join(tx.dir, "previous")) != nil {
		return errRefuseStage
	}
	backup, err := publicationFile(tx.root, tx.Slug, fmt.Sprintf("retained-%x", sha256.Sum256([]byte(tx.Custody.MigrationID))))
	if err != nil {
		return err
	}
	if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		return errRefuseStage
	}
	if err := tx.journalHeldAnchors(); err != nil {
		return err
	}
	return os.Rename(tx.dir, backup)
}

// Held identities are the only record of the store the archived files came from.
// They join the journal before its rename, so a retry finishes an interrupted move.
func (tx *publication) journalHeldAnchors() error {
	if len(tx.Moves) <= 2 {
		return nil
	}
	base := filepath.Join(tx.root, ".octogee-prelaunch-anchors")
	if runtimerestore.AssertUserStorePath(tx.root, base) != nil {
		return nil
	}
	var files []string
	for _, move := range tx.Moves[2:] {
		if filepath.Dir(move.Relative) != "agents" {
			continue
		}
		agentID := filepath.Base(move.Relative)
		if agentID != "" && agentID != "." && agentID != ".." {
			files = append(files, agentID+".sqlite")
		}
	}
	if len(files) == 0 {
		return nil
	}
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !retainedHeldArchiveDirRe.MatchString(name) {
			continue
		}
		dirPath := filepath.Join(base, name)
		info, err := os.Lstat(dirPath)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		archive := filepath.Join(tx.dir, "held")
		for _, fn := range files {
			held := filepath.Join(dirPath, fn)
			if _, err := os.Lstat(held); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			// Never recreate a journal that another attempt already archived.
			for _, dir := range []string{archive, filepath.Join(archive, name)} {
				if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
					return err
				}
			}
			if err := os.Rename(held, filepath.Join(archive, name, fn)); err != nil {
				return err
			}
		}
		if rem, err := os.ReadDir(dirPath); err == nil && len(rem) == 0 {
			_ = os.Remove(dirPath)
		}
	}
	return nil
}

// A TypeScript warm return detached the agent but left the local PostgreSQL
// identity, catalog and sessions behind. They must all survive rollback, and
// successful mounts must keep them in the same archive as the old checkout.
func (m *MigrationHTTPState) retainedAgentDigest(ctx context.Context, tx *publication, claim transferClaim, rel, landing string) (string, error) {
	if tx.Retained == nil || !tx.prelaunch || m.finalCandidate == nil {
		return "", errRefuseStage
	}
	if tx.Retained.First != (firstBuilderHome{}) {
		// The ordinary retained path may admit verified historical identities
		// and sessions. A first activation may only have generated files.
		path := filepath.Join(tx.root, rel)
		if _, err := os.Lstat(runtimerestore.AgentStorePath(tx.root, filepath.Base(rel))); !errors.Is(err, os.ErrNotExist) {
			m.syncFailure("publish-agent-retained-first-store", errRefuseStage)
			return "", errRefuseStage
		}
		sessions := filepath.Join(path, "sessions")
		if runtimerestore.AssertUserStorePath(tx.root, sessions) != nil {
			m.syncFailure("publish-agent-retained-first-sessions", errRefuseStage)
			return "", errRefuseStage
		}
		if entries, err := os.ReadDir(sessions); !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
			m.syncFailure("publish-agent-retained-first-sessions", errRefuseStage)
			return "", errRefuseStage
		}
	}
	ops := m.finalCandidate.ops
	if ops == nil {
		ops = runtimerestore.NodeAnchorOps{LookupEnv: m.LookupEnv}
	}
	handoff := sourcetransferstage.PostgresHandoff{Slug: tx.Slug, Anchors: claim.roster.Anchors, Current: tx.current, Ops: ops, FirstActivation: tx.Retained.First != (firstBuilderHome{})}
	digest, err := tx.treeDigest(ctx, filepath.Join(tx.root, rel))
	if err != nil {
		m.syncFailure("publish-agent-retained-digest", err)
		return "", errRefuseStage
	}
	reason, err := handoff.VerifyRetainedAgentReason(ctx, tx.root, landing, filepath.Base(rel))
	if err != nil {
		var unrecognized *sourcetransferstage.UnrecognizedAgentFileError
		if errors.As(err, &unrecognized) {
			m.syncFailure("publish-agent-retained-unrecognized-"+unrecognized.Kind, err)
		}
		if reason != "" {
			m.syncFailure("publish-agent-retained-"+reason, err)
		}
		return "", errRefuseStage
	}
	if reason == sourcetransferstage.SupersededIdentity && m.Log != nil {
		m.Log("[native-sync] publish-agent-retained-superseded accepted")
	}
	return digest, nil
}
