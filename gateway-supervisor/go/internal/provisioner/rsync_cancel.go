package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

// A migration rollback before final publication owns only the directories
// that this receiver installed. It can never evict a user or detach agents.
type incomingReceipt struct {
	Retained                             *retainedCheckout `json:",omitempty"`
	Migration, Gateway, Pod, Slug, Owner string
	ClaimedAt                            int64
	Trees                                map[string]incomingTree
}

type incomingTree struct {
	Key    directoryKey
	Digest string
}

func (m *MigrationHTTPState) incomingScope(scope transferScope, claim *transferClaim) (incomingReceipt, error) {
	var state incomingReceipt
	if m.LookupEnv == nil || m.GatewayID == "" || scope.migration == "" || m.LookupEnv("POD_UID") == "" || m.Lifecycle == nil {
		return state, errRefuseStage
	}
	state = incomingReceipt{Migration: scope.migration, Gateway: m.GatewayID, Pod: m.LookupEnv("POD_UID"), Slug: scope.slug}
	if m.Lifecycle.Isolated {
		if claim == nil || claim.builderClaimedAt <= 0 || claim.custody.UID == "" {
			return state, errRefuseStage
		}
		state.Owner, state.ClaimedAt = claim.custody.UID, claim.builderClaimedAt
	}
	return state, nil
}

func (r incomingReceipt) matches(other incomingReceipt) bool {
	return r.Migration == other.Migration && r.Gateway == other.Gateway && r.Pod == other.Pod && r.Slug == other.Slug && r.Owner == other.Owner && r.ClaimedAt == other.ClaimedAt
}

func (m *MigrationHTTPState) noteIncoming(ctx context.Context, s *rsyncImportSession, scratch string, paths []string, proof *preCopyProof) error {
	if m.finalCandidate == nil || s.surge != nil || strings.HasPrefix(s.migration, "surge-") {
		return nil
	}
	file, err := publicationFile(m.OpenClawDir, s.slug, "incoming.json")
	if err != nil {
		return err
	}
	state, err := m.incomingScope(s.transferScope, s.finalClaim)
	if err != nil {
		return err
	}
	var old incomingReceipt
	done, err := publicationFile(m.OpenClawDir, s.slug, "cancelled.json")
	if err != nil {
		return err
	}
	if err := readReceipt(done, &old); err == nil && old.Migration == state.Migration || err != nil && !errors.Is(err, os.ErrNotExist) {
		return errRefuseStage
	}
	old = incomingReceipt{}
	if err := readReceipt(file, &old); err == nil {
		if !state.matches(old) && !m.matchesRolledBuilderIncoming(ctx, state, old) {
			return errRefuseStage
		}
		if len(paths) == 0 {
			return nil
		}
		if old.Retained != nil {
			return errRefuseStage
		}
		state.Trees = old.Trees
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if state.Trees == nil {
		state.Trees = make(map[string]incomingTree)
	}
	// Record identity before the first rename, so an interrupted install
	// can be distinguished from a directory created by another process.
	for _, rel := range paths {
		dir := filepath.Join(scratch, rel)
		key, err := dirKey(scratch, dir)
		if err != nil || key.Inode == 0 {
			return errRefuseStage
		}
		var digest string
		switch rel {
		case filepath.Join("customer-keys", s.slug):
			digest, err = treeDigest(ctx, scratch, dir)
		case filepath.Join("customers", s.slug):
			if proof != nil {
				digest = proof.Workspace
			}
		case filepath.Join("git-metadata", s.slug):
			if proof != nil {
				digest = proof.Git
			}
		}
		if err != nil || digest == "" {
			return errRefuseStage
		}
		state.Trees[rel] = incomingTree{key, digest}
	}
	return writeReceipt(file, state)
}

func (m *MigrationHTTPState) incomingCurrent(ctx context.Context, state incomingReceipt) (bool, error) {
	slug := state.Slug
	l := m.Lifecycle
	if l == nil || l.Broker == nil || l.Broker.Base == nil || !m.untouchedTarget(ctx, slug) {
		m.syncFailure("rollback-untouched", errRefuseStage)
		return false, errRefuseStage
	}
	if m.LookupEnv == nil || m.LookupEnv("POD_UID") != state.Pod || m.GatewayID != state.Gateway || state.Pod == "" || state.Gateway == "" {
		m.syncFailure("rollback-pod-mismatch", errRefuseStage)
		return false, errRefuseStage
	}
	if src, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, slug); !errors.Is(err, os.ErrNotExist) {
		targetCapture := err == nil &&
			(src.GatewayID != m.GatewayID || src.PodUID != state.Pod) &&
			src.MigrationID == state.Migration
		if targetCapture {
			target, tErr := sourcetransferstage.TargetReceipt(m.OpenClawDir, slug)
			targetCapture = tErr == nil && target.MigrationID == state.Migration && target.GatewayID == m.GatewayID && target.PodUID == state.Pod && (state.Owner == "" || target.UID == state.Owner)
		}
		staleRetained := l.Isolated && state.Retained != nil && (err != nil || src.MigrationID != state.Migration)
		if !targetCapture && !staleRetained {
			m.syncFailure("rollback-source-receipt", errRefuseStage)
			return false, errRefuseStage
		}
	}
	slot, err := publicationFile(m.OpenClawDir, slug, "publishing")
	if err != nil {
		m.syncFailure("rollback-publishing", err)
		return false, err
	}
	if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
		m.syncFailure("rollback-publishing", errRefuseStage)
		return false, errRefuseStage
	}
	if !l.Isolated {
		uid, err := l.Broker.Base.UIDForSlug(ctx, slug)
		if err != nil || uid != "" || state.Owner != "" || state.ClaimedAt != 0 {
			m.syncFailure("rollback-claim-mismatch", errRefuseStage)
			return false, errRefuseStage
		}
		return false, nil
	}
	scope := transferScope{state.Migration, slug, "pre"}
	claim, err := m.transferClaim(ctx, scope, false)
	if err != nil {
		m.syncFailure("rollback-transfer-claim", err)
		return false, err
	}
	current, err := m.incomingScope(scope, &claim)
	if err != nil || (!state.matches(current) && !m.matchesRolledBuilderIncoming(ctx, current, state)) {
		m.syncFailure("rollback-claim-mismatch", errRefuseStage)
		return false, errRefuseStage
	}
	gate, err := m.ProcessGate.Read()
	if err != nil || gate == nil || gate.PodUID != state.Pod {
		m.syncFailure("rollback-gate-read", errRefuseStage)
		return false, errRefuseStage
	}
	if gate.Role == "normal" && gate.Mode == "held" && gate.Phase == "held" {
		// A lost unreserve response can leave the terminal marker behind.
		end := gate.TerminalTarget
		if end == nil || end.MigrationID != state.Migration || end.Slug != slug || end.TargetPodUID != state.Pod {
			m.syncFailure("rollback-gate-terminal", errRefuseStage)
			return false, errRefuseStage
		}
		rows, err := l.Broker.Base.AssignmentRoster(ctx)
		if err != nil || slices.ContainsFunc(rows, func(row fleetbroker.AssignmentRosterEntry) bool { return row.UID == state.Owner }) {
			m.syncFailure("rollback-gate-roster", errRefuseStage)
			return false, errRefuseStage
		}
		return false, nil
	}
	b, err := m.builderAdmission(ctx, scope, claim)
	if err != nil || !b.held && gate.Role != "normal" {
		m.syncFailure("rollback-builder-admission", errRefuseStage)
		return false, errRefuseStage
	}
	return b.held, nil
}

func (m *MigrationHTTPState) rollbackIncoming(ctx context.Context, slug, migration string) (bool, error) {
	root := m.OpenClawDir
	slot, err := publicationFile(root, slug, "publishing")
	if err != nil {
		m.syncFailure("rollback-publishing", err)
		return false, err
	}
	if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
		m.syncFailure("rollback-publishing", errRefuseStage)
		return false, errRefuseStage
	}
	file, err := publicationFile(root, slug, "incoming.json")
	if err != nil {
		m.syncFailure("rollback-incoming-read", err)
		return false, err
	}
	var state incomingReceipt
	if err := readReceipt(file, &state); errors.Is(err, os.ErrNotExist) {
		done, err := publicationFile(root, slug, "cancelled.json")
		if err != nil {
			m.syncFailure("rollback-cancelled-read", err)
			return false, err
		}
		if err := readReceipt(done, &state); errors.Is(err, os.ErrNotExist) || err == nil && state.Migration != migration {
			return false, nil
		} else if err != nil {
			m.syncFailure("rollback-cancelled-read", err)
			return false, err
		}
		if m.LookupEnv == nil || state.Pod != m.LookupEnv("POD_UID") || state.Gateway != m.GatewayID || state.Slug != slug {
			m.syncFailure("rollback-cancelled-read", errRefuseStage)
			return false, errRefuseStage
		}
		return true, nil
	} else if err != nil {
		m.syncFailure("rollback-incoming-read", err)
		return false, err
	}
	if state.Migration != migration || state.Slug != slug {
		m.syncFailure("rollback-scope", errRefuseStage)
		return false, errRefuseStage
	}
	if m.Lifecycle == nil || !m.Lifecycle.beginEviction(slug) {
		m.syncFailure("rollback-eviction-lock", errRefuseStage)
		return false, errRefuseStage
	}
	defer m.Lifecycle.endEviction(slug)
	current := func() (bool, error) { return m.incomingCurrent(ctx, state) }
	if _, err := current(); err != nil {
		return false, err
	}
	// Check all trees before moving any of them. Never use receipt-provided
	// paths to select files. Only these fixed paths can be installed by pre.
	tx := publication{root: root}
	verified := func(base string) ([]publishMove, error) {
		var moves []publishMove
		for _, parent := range []string{"git-metadata", "customers", "customer-keys"} {
			rel := filepath.Join(parent, slug)
			tree, ok := state.Trees[rel]
			if !ok {
				continue
			}
			if tree.Key.Inode == 0 || tree.Digest == "" {
				return nil, errRefuseStage
			}
			dir := filepath.Join(base, rel)
			key, err := dirKey(root, dir)
			if err != nil {
				return nil, err
			}
			if key.Inode == 0 {
				continue
			}
			digest, err := treeDigest(ctx, root, dir)
			if err != nil || key != tree.Key || digest != tree.Digest {
				return nil, errRefuseStage
			}
			moves = append(moves, publishMove{Relative: rel, Before: key})
		}
		return moves, nil
	}
	moves, err := verified(root)
	if err != nil {
		m.syncFailure("rollback-verify", err)
		return false, err
	}
	quarantine := filepath.Join(filepath.Dir(file), "cancel")
	for _, move := range moves {
		if _, err := current(); err != nil {
			return false, err
		}
		if err := tx.move(filepath.Join(root, move.Relative), filepath.Join(quarantine, move.Relative), move.Before); err != nil {
			m.syncFailure("rollback-move", err)
			return false, err
		}
	}
	// Validate again in our private directory before disposal, including
	// any trees moved before the previous process was interrupted.
	moved, err := verified(quarantine)
	if err != nil {
		m.syncFailure("rollback-verify", err)
		return false, err
	}
	for _, move := range moved {
		if _, err := current(); err != nil {
			return false, err
		}
		if err := os.RemoveAll(filepath.Join(quarantine, move.Relative)); err != nil {
			m.syncFailure("rollback-move", err)
			return false, err
		}
	}
	held, err := current()
	if err != nil {
		return false, err
	}
	if held {
		req := surgeopenclaw.MigrationRequest{MigrationID: migration, Slug: slug, TargetPodUID: state.Pod}
		gate, err := m.processCommand(ctx, req, "unreserve")
		if err != nil || gate.Role != "normal" || gate.Mode != "held" || gate.Phase != "held" {
			m.syncFailure("rollback-unreserve", errRefuseStage)
			return false, errRefuseStage
		}
		if _, err := current(); err != nil {
			return false, err
		}
	}
	if m.Lifecycle.Gitea != nil {
		m.Lifecycle.Gitea.ClearCachedHTTPToken(slug)
	}
	if _, ok := state.Trees[filepath.Join("customers", slug)]; ok {
		if err := os.Remove(filepath.Join(filepath.Dir(file), "pre.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.syncFailure("rollback-finalize", err)
			return false, err
		}
	}
	if target, tErr := sourcetransferstage.TargetReceipt(root, slug); tErr == nil && target.MigrationID == state.Migration && target.GatewayID == m.GatewayID && target.PodUID == state.Pod && (state.Owner == "" || target.UID == state.Owner) {
		if err := sourcetransferstage.RetireTarget(root, slug, target); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.syncFailure("rollback-finalize", err)
			return false, err
		}
	}
	done, err := publicationFile(root, slug, "cancelled.json")
	if err != nil {
		m.syncFailure("rollback-finalize", err)
		return false, err
	}
	if err := os.Rename(file, done); err != nil {
		m.syncFailure("rollback-finalize", err)
		return false, err
	}
	return true, nil
}
