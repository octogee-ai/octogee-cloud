package provisioner

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

type transferScope struct{ migration, slug, mode string }
type transferRequest struct {
	transferScope
	attemptID string
	body      map[string]any
}
type rsyncImportSession struct {
	transferScope
	attemptID, dir, stage string
	basisSeeded           bool
	listener              *transferListener
	finalClaim            *transferClaim
	surge                 *configuredSurge
	cleanup               *time.Timer
}

func (s *rsyncImportSession) close() {
	if s.cleanup != nil {
		s.cleanup.Stop()
	}
	s.listener.stop()
	_ = os.RemoveAll(s.dir)
}

func (m *MigrationHTTPState) transferRequest(w http.ResponseWriter, r *http.Request, gw, phase string) (transferRequest, bool) {
	env, ok := m.verifyMigration(w, r, gw, nil, 0)
	if !ok {
		return transferRequest{}, false
	}
	b := env.Parsed
	mode, _ := b["mode"].(string)
	a, _ := b["transferAttemptId"].(string)
	if v, exists := b["configTransferMode"]; exists {
		cfg, _ := v.(string)
		if mode != "final" || cfg != ActivationManifestTransfer && cfg != UserSystemConfigTransfer {
			writeJSON(w, 400, map[string]string{"error": "invalid configTransferMode"})
			return transferRequest{}, false
		}
	}
	_, hasID := b["transferAttemptId"]
	if b["rpcPhase"] != phase || !slices.Contains([]string{"keys", "pre", "final"}, mode) || hasID && !rsyncCredentialRe.MatchString(a) {
		writeJSON(w, 400, map[string]string{"error": "invalid rsync phase, mode or attempt"})
		return transferRequest{}, false
	}
	return transferRequest{transferScope{env.MigrationID, env.Slug, mode}, a, b}, true
}

func (p transferRequest) credentials() transferCredentials {
	user, _ := p.body["transferUser"].(string)
	key, _ := p.body["transferKey"].(string)
	return transferCredentials{user, key}
}

func (p transferRequest) reply(w http.ResponseWriter, imported bool) {
	writeJSON(w, 200, map[string]any{"migrationId": p.migration, "slug": p.slug, "imported": imported})
}

func (m *MigrationHTTPState) admitAttempt(p transferRequest) int {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	prior, found := m.rsyncAttempts[p.transferScope]
	raw, hasSeq := p.body["transferAttempt"]
	if p.attemptID == "" && !hasSeq && !found {
		return 0
	}
	if p.attemptID == "" && found {
		return 409
	}
	seq, _ := raw.(float64)
	if p.attemptID == "" || seq < 1 || seq > 9007199254740991 || math.Trunc(seq) != seq {
		return 400
	}
	if int64(seq) <= prior.Attempt || prior.ID == p.attemptID {
		return 409
	}
	if m.rsyncAttempts == nil {
		m.rsyncAttempts = make(map[transferScope]rsyncAttempt)
	}
	m.rsyncAttempts[p.transferScope] = rsyncAttempt{Attempt: int64(seq), ID: p.attemptID}
	return 0
}

func (m *MigrationHTTPState) attemptIDFor(scope transferScope) string {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	return m.rsyncAttempts[scope].ID
}

func (m *MigrationHTTPState) untouchedTarget(ctx context.Context, slug string) bool {
	if m.Runtime == nil || m.Lifecycle == nil {
		return false
	}
	if m.Lifecycle.Isolated {
		return m.finalCandidate != nil && m.Lifecycle.IsConfiguredUser(slug) && m.Runtime.ActiveProvisioning() == 0 && !slices.Contains(m.Runtime.MountedUsers(), slug) && !HasMountedMarker(filepath.Join(m.OpenClawDir, "customers"), slug)
	}
	if m.ReadImportPermit == nil {
		return false
	}
	permit, err := m.ReadImportPermit(ctx, slug)
	return err == nil && permit == "permitted" && ctx.Err() == nil && m.Runtime.ActiveProvisioningFor(slug) == 0 && !slices.Contains(m.Runtime.MountedUsers(), slug) && !HasMountedMarker(filepath.Join(m.OpenClawDir, "customers"), slug)
}

// A retry of an already-applied or already-mounted final import may resume its
// own durable publication slot instead of failing untouchedTarget. Cross-user,
// cross-migration, foreign-pod, and tampered-receipt requests are still refused.
func (m *MigrationHTTPState) resumableFinalPublication(ctx context.Context, p transferRequest) bool {
	if p.mode != "final" || m.configuredSurgeRequest(p) || m.finalCandidate == nil || m.Runtime == nil || m.Lifecycle == nil || m.LookupEnv == nil || m.GatewayID == "" || p.migration == "" {
		return false
	}
	if m.Lifecycle.Isolated {
		if !m.Lifecycle.IsConfiguredUser(p.slug) || m.Runtime.ActiveProvisioning() != 0 {
			return false
		}
	} else {
		if m.ReadImportPermit == nil {
			return false
		}
		permit, err := m.ReadImportPermit(ctx, p.slug)
		if err != nil || permit != "permitted" || ctx.Err() != nil || m.Runtime.ActiveProvisioningFor(p.slug) != 0 {
			return false
		}
	}
	slot, err := publicationFile(m.OpenClawDir, p.slug, "publishing")
	if err != nil {
		return false
	}
	if info, err := os.Lstat(slot); err != nil || !info.IsDir() {
		return false
	}
	var intent stageReceipt
	if err := readReceipt(filepath.Join(slot, "intent.json"), &intent); err != nil {
		return false
	}
	c := intent.Custody
	if (intent.Phase != "applied" && intent.Phase != "mounted") || intent.Slug != p.slug ||
		intent.Manifest == [32]byte{} || intent.Authority == [32]byte{} ||
		!c.Valid() || c.Epoch != nil || c.MigrationID != p.migration || c.GatewayID != m.GatewayID || c.PodUID != m.LookupEnv("POD_UID") {
		return false
	}
	claim, err := m.transferClaim(ctx, p.transferScope, false)
	if err != nil || !m.targetTransferAllowed(ctx, p.transferScope, claim) {
		return false
	}
	receipt, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, p.slug)
	migration := claim.roster.Migration
	if err != nil || migration == nil || receipt.PodUID == claim.custody.PodUID || receipt.UID != claim.custody.UID ||
		receipt.GatewayID != migration.SourceGatewayID || receipt.MigrationID != p.migration ||
		receipt.Epoch == nil || *receipt.Epoch != migration.SourceEpoch {
		return false
	}
	current := func(ctx context.Context) error { return ctx.Err() }
	tx, err := m.pendingPublication(ctx, p.transferScope, claim, current)
	if err != nil || tx == nil || tx.Phase != intent.Phase {
		return false
	}
	for _, move := range tx.Moves {
		key, err := dirKey(m.OpenClawDir, filepath.Join(m.OpenClawDir, move.Relative))
		if err != nil || move.After != key {
			return false
		}
	}
	_, plan := m.handoff(p.transferScope, claim, m.OpenClawDir)
	a, err := sourcetransferstage.RecoverSharedActivation(ctx, plan)
	return err == nil && tx.Manifest == a.Digest()
}

func busyImport(w http.ResponseWriter) {
	writeJSON(w, 409, map[string]string{"error": "migration import busy or held"})
}

func incompleteImport(w http.ResponseWriter) {
	writeJSON(w, 409, map[string]string{"error": "native migration activation is unavailable"})
}

func (m *MigrationHTTPState) HandlePrepareRsyncImport(w http.ResponseWriter, r *http.Request, gw string) {
	p, ok := m.transferRequest(w, r, gw, "prepare-rsync-import")
	if !ok {
		return
	}
	if !p.credentials().valid() {
		writeJSON(w, 400, map[string]string{"error": "invalid transfer credentials"})
		return
	}
	if p.mode == "final" && !m.sharedCandidate(p) {
		incompleteImport(w)
		return
	}
	var source netip.Addr
	if v, has := p.body["sourcePodIp"]; has {
		address, _ := v.(string)
		source, _ = netip.ParseAddr(address)
		if !source.IsValid() || source.Zone() != "" {
			writeJSON(w, 400, map[string]string{"error": "invalid sourcePodIp"})
			return
		}
	}
	podWide := m.isIsolatedGateway() || m.configuredSurgeRequest(p)
	if !m.tryLockOperation(p.slug, podWide) {
		busyImport(w)
		return
	}
	defer m.unlockOperation(p.slug, podWide)
	finished := m.importFinished(r.Context(), p)
	if !finished && !m.untouchedTarget(r.Context(), p.slug) && !m.resumableFinalPublication(r.Context(), p) {
		busyImport(w)
		return
	}
	prev := m.getReceiving(p.slug)
	if podWide && prev == nil && m.hasAnyReceiving() {
		busyImport(w)
		return
	}
	if prev != nil && prev.transferScope != p.transferScope {
		busyImport(w)
		return
	}
	if status := m.admitAttempt(p); status != 0 {
		writeJSON(w, status, map[string]string{"error": "invalid or superseded transfer attempt"})
		return
	}
	if prev != nil {
		m.clearReceivingIf(p.slug, prev)
		prev.close()
	}
	if finished {
		if err := WriteMigratingInPin(filepath.Join(m.OpenClawDir, "customers"), p.slug, time.Now().UnixMilli()); err != nil {
			busyImport(w)
			return
		}
		writeJSON(w, 200, map[string]any{"migrationId": p.migration, "slug": p.slug, "imported": true, "finished": true})
		return
	}
	var final *transferClaim
	var surge *configuredSurge
	if p.mode == "final" || m.Lifecycle.Isolated {
		var claim transferClaim
		var err error
		if m.configuredSurgeRequest(p) {
			surge, err = m.surgeAuthority(r.Context(), p.transferScope, false, true)
			if err == nil {
				claim = surge.claim
			}
		} else {
			claim, err = m.awaitClaim(r.Context(), p.transferScope, false)
		}
		if err == nil && m.Lifecycle.Isolated && surge == nil {
			_, err = m.checkBuilder(r.Context(), p.transferScope, claim, true)
		}
		if err != nil || !m.Lifecycle.Isolated && !m.targetTransferAllowed(r.Context(), p.transferScope, claim) {
			m.syncPrepareFailure(err)
			busyImport(w)
			return
		}
		final = &claim
	}
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	addr, err := transferBind(local, m.LookupEnv("MIGRATION_RSYNC_PORT"))
	var session *rsyncImportSession
	if err == nil {
		session, err = m.startReceive(p, addr, source)
	}
	if err != nil {
		// These errors name only the pod's own address and temporary files.
		if m.Log != nil {
			m.Log("[native-sync] prepare-listener failed: " + err.Error())
		}
		writeJSON(w, 500, map[string]string{"error": "prepare-rsync-import failed"})
		return
	}
	session.finalClaim = final
	session.surge = surge
	if err := m.noteIncoming(r.Context(), session, "", nil, nil); err != nil {
		m.clearReceivingIf(p.slug, session)
		session.close()
		busyImport(w)
		return
	}
	l := session.listener
	writeJSON(w, 200, map[string]any{"migrationId": p.migration, "slug": p.slug, "imported": true, "module": "state", "certificatePem": l.cert, "host": l.addr.Addr().String(), "port": l.addr.Port(), "basisSeeded": session.basisSeeded})
}

func (m *MigrationHTTPState) startReceive(p transferRequest, bind netip.AddrPort, source netip.Addr) (*rsyncImportSession, error) {
	tmp, err := os.MkdirTemp("", "migration-rsync-")
	if err != nil {
		return nil, err
	}
	stage := filepath.Join(tmp, "stage")
	if err = os.Mkdir(stage, 0700); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	basisSeeded := false
	if p.mode == "final" && !m.configuredSurgeRequest(p) {
		if m.seedFinalStage(p.transferScope, stage) {
			basisSeeded = true
		} else {
			_ = os.RemoveAll(stage)
			if err = os.Mkdir(stage, 0700); err != nil {
				_ = os.RemoveAll(tmp)
				return nil, err
			}
		}
	}
	listener, err := m.openTransferSession(tmp, stage, bind, source, p.credentials())
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	session := &rsyncImportSession{transferScope: p.transferScope, attemptID: p.attemptID, dir: tmp, stage: stage, basisSeeded: basisSeeded, listener: listener}
	m.setReceiving(p.slug, session)
	session.cleanup = time.AfterFunc(migrationTransferTimeout+time.Minute, func() {
		if m.clearReceivingIf(p.slug, session) {
			session.close()
		}
	})
	return session, nil
}

func (m *MigrationHTTPState) HandleAbortRsyncImport(w http.ResponseWriter, r *http.Request, gw string) {
	p, ok := m.transferRequest(w, r, gw, "abort-rsync-import")
	if !ok {
		return
	}
	podWide := m.isIsolatedGateway()
	if !m.tryLockOperation(p.slug, podWide) {
		busyImport(w)
		return
	}
	defer m.unlockOperation(p.slug, podWide)
	if oldID := m.attemptIDFor(p.transferScope); oldID != "" && oldID != p.attemptID {
		busyImport(w)
		return
	}
	if s := m.getReceiving(p.slug); s != nil {
		if s.transferScope != p.transferScope || s.attemptID != p.attemptID {
			busyImport(w)
			return
		}
		m.clearReceivingIf(p.slug, s)
		s.close()
	}
	p.reply(w, false)
}

func (m *MigrationHTTPState) HandleFinishRsyncImport(w http.ResponseWriter, r *http.Request, gw string) {
	p, ok := m.transferRequest(w, r, gw, "finish-rsync-import")
	if !ok {
		return
	}
	if m.finalCandidate != nil && m.builderControl(w, r, p) {
		return
	}
	if p.mode == "final" && !m.sharedCandidate(p) {
		incompleteImport(w)
		return
	}
	podWide := m.isIsolatedGateway() || m.configuredSurgeRequest(p)
	if !m.tryLockOperation(p.slug, podWide) {
		busyImport(w)
		return
	}
	defer m.unlockOperation(p.slug, podWide)
	s := m.getReceiving(p.slug)
	if s == nil && p.mode == "final" && m.Lifecycle.Isolated && !m.configuredSurgeRequest(p) {
		ack, e := m.retryBuilder(r.Context(), p)
		if e != nil {
			failedImport(w, e)
			return
		}
		p.ack(w, ack)
		return
	}
	if s == nil || s.transferScope != p.transferScope {
		writeJSON(w, 404, map[string]string{"error": "rsync import session not found"})
		return
	}
	if s.attemptID != p.attemptID || (s.surge != nil) != m.configuredSurgeRequest(p) {
		busyImport(w)
		return
	}
	if p.body["preserveSource"] == true && m.Lifecycle.Isolated {
		if s.finalClaim == nil {
			busyImport(w)
			return
		}
		b, err := m.builderAdmission(r.Context(), p.transferScope, *s.finalClaim)
		rebind, rebindErr := p.rebind()
		if err != nil || b.held || rebindErr != nil {
			m.syncFailure("admission", errRefuseStage)
			busyImport(w)
			return
		}
		s.finalClaim.operatorRebind = rebind
	}
	if p.mode == "keys" && !s.listener.contacted.Load() {
		s.listener.stop()
		if !s.listener.contacted.Load() {
			m.clearReceivingIf(p.slug, s)
			defer s.close()
			entries, err := os.ReadDir(s.stage)
			if err != nil || len(entries) != 0 || !m.untouchedTarget(r.Context(), p.slug) || !m.sessionCurrent(r.Context(), s) {
				busyImport(w)
				return
			}
			p.reply(w, true)
			return
		}
	}
	select {
	case <-s.listener.done:
	case <-time.After(2 * time.Second):
		busyImport(w)
		return
	case <-r.Context().Done():
		return
	}
	m.clearReceivingIf(p.slug, s)
	defer s.close()
	if s.listener.err != nil && !(p.mode == "pre" && filesVanished(s.listener.err)) {
		writeJSON(w, 409, map[string]string{"error": "transfer did not complete"})
		return
	}
	if !m.untouchedTarget(r.Context(), p.slug) && !m.resumableFinalPublication(r.Context(), p) {
		busyImport(w)
		return
	}
	if !m.sessionCurrent(r.Context(), s) {
		busyImport(w)
		return
	}
	if p.mode == "final" {
		if s.surge != nil {
			if err := m.finishConfiguredSurge(r.Context(), s); err != nil {
				busyImport(w)
				return
			}
			p.reply(w, true)
			return
		}
		if err := m.finishShared(r.Context(), p, s); err != nil {
			failedImport(w, err)
			return
		}
		if m.Lifecycle.Isolated {
			ack, err := m.replayBuilderHandoff(r.Context(), p)
			if err != nil {
				m.syncFailure("ack", err)
				busyImport(w)
				return
			}
			p.ack(w, ack)
			return
		}
		p.reply(w, true)
		return
	}
	if err := m.installReceived(r.Context(), s); err != nil {
		writeJSON(w, 409, map[string]string{"error": "staged import refused"})
		return
	}
	p.reply(w, true)
}

func (m *MigrationHTTPState) HandlePushRsyncState(w http.ResponseWriter, r *http.Request, gw string) {
	p, ok := m.transferRequest(w, r, gw, "push-rsync-state")
	if !ok {
		return
	}
	host, _ := p.body["targetHost"].(string)
	port, _ := p.body["targetPort"].(float64)
	cert, _ := p.body["targetCertificatePem"].(string)
	d := transferDestination{host, int(port), cert, p.credentials()}
	if math.Trunc(port) != port || !d.valid() {
		writeJSON(w, 400, map[string]string{"error": "invalid rsync destination"})
		return
	}
	if p.mode == "final" && !m.sharedCandidate(p) {
		incompleteImport(w)
		return
	}
	if p.mode == "final" {
		podWide := m.isIsolatedGateway() || m.configuredSurgeRequest(p)
		if !m.tryLockOperation(p.slug, podWide) {
			busyImport(w)
			return
		}
		defer m.unlockOperation(p.slug, podWide)
		if m.hasReceivingFor(p.slug, podWide) {
			busyImport(w)
			return
		}
		if m.configuredSurgeRequest(p) {
			if m.pushConfiguredSurge(r.Context(), p, d) != nil {
				busyImport(w)
				return
			}
		} else if p.body["includeActivationManifest"] != true || m.pushShared(r.Context(), p, d) != nil {
			busyImport(w)
			return
		}
		p.reply(w, true)
		return
	}
	sources, err := m.exportSources(r.Context(), p)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": "source ownership or inventory unavailable"})
		return
	}
	if len(sources) == 0 && p.mode == "keys" {
		p.reply(w, true)
		return
	}
	if len(sources) == 0 {
		writeJSON(w, 404, map[string]string{"error": "no export paths"})
		return
	}
	if err = d.push(r.Context(), p.mode, sources); err != nil {
		m.syncFailure("send", err)
		writeJSON(w, 500, map[string]string{"error": "push-rsync-state failed"})
		return
	}
	p.reply(w, true)
}

type transferCustody struct {
	snapshot        *BrokerUserSnapshot
	sole            bool
	archived        map[string]bool
	uid, pod, state string
	epoch           int64
}

var staleSource = errors.New("source assignment unavailable")

func (m *MigrationHTTPState) sourceCustody(ctx context.Context, slug string) (transferCustody, error) {
	var result transferCustody
	if m.Lifecycle == nil || m.Lifecycle.Broker == nil || m.LookupEnv == nil {
		return result, staleSource
	}
	b := m.Lifecycle.Broker
	uid, err := b.Base.UIDForSlug(ctx, slug)
	if err != nil {
		return result, err
	}
	if uid == "" {
		return result, staleSource
	}
	snap, err := b.UserSnapshot(ctx, uid)
	if err != nil {
		return result, err
	}
	if snap == nil || snap.Slug != slug || snap.UID != uid || snap.GatewayID != m.GatewayID || snap.Status != "complete" {
		return result, staleSource
	}
	// Ordinary assigned reads do not carry migration metadata. Reuse
	// the already authenticated snapshot for a rolling upgrade or resume.
	result.archived = map[string]bool{}
	for _, id := range snap.ArchivedProjectIDs {
		if !identity.IsValidProjectID(id) {
			return result, staleSource
		}
		result.archived["octogee-"+slug+"-proj-"+id+"-coach"] = true
	}
	for _, agent := range snap.ProjectAgents {
		if agent.Enabled && result.archived["octogee-"+slug+"-proj-"+agent.ProjectID+"-coach"] {
			return result, staleSource
		}
	}
	assignments, err := b.Base.AssignmentRoster(ctx)
	if err != nil {
		return result, err
	}
	result.pod = m.LookupEnv("POD_UID")
	result.snapshot, result.sole = snap, len(assignments) == 1
	for _, a := range assignments {
		if a.UID != uid {
			continue
		}
		if result.uid != "" || a.State != "serving" && a.State != "quiescing" || a.Epoch < 0 || a.RestorePending {
			return result, staleSource
		}
		result.uid, result.epoch, result.state = uid, a.Epoch, a.State
	}
	if result.uid == "" || result.pod == "" {
		return result, staleSource
	}
	return result, nil
}

func (m *MigrationHTTPState) exportSources(ctx context.Context, p transferRequest) ([]sourcetransferstage.TransferSource, error) {
	claim, err := m.initialExportClaim(ctx, p.transferScope)
	if err != nil {
		m.syncFailure(authorityRefusal(err, "source-authority-refused"), err)
		return nil, err
	}
	sources, err := m.transferPaths(p.transferScope, claim)
	if err != nil {
		m.syncFailure(inventoryRefusal(err), err)
		return nil, err
	}
	now, err := m.awaitClaim(ctx, p.transferScope, true)
	if err == nil {
		err = claim.unchanged(now)
	}
	if err != nil {
		m.syncFailure(authorityRefusal(err, "source-authority-changed"), err)
		return nil, staleSource
	}
	return sources, nil
}

func authorityRefusal(err error, refused string) string {
	var busy *provisioningBuilder
	switch {
	case errors.As(err, &busy):
		return "source-authority-busy"
	case platformUnavailable(err):
		return "source-authority-unavailable"
	default:
		return refused
	}
}

func inventoryRefusal(err error) string {
	var refusal sourcetransferstage.TreeRefusal
	switch {
	case errors.As(err, &refusal):
		return "source-inventory-" + refusal.Code
	case errors.Is(err, fs.ErrNotExist):
		return "source-inventory-missing"
	default:
		return "source-inventory-unreadable"
	}
}

func (m *MigrationHTTPState) transferPaths(p transferScope, claim transferClaim) ([]sourcetransferstage.TransferSource, error) {
	var sources []sourcetransferstage.TransferSource
	for _, a := range claim.roster.Anchors {
		sources = append(sources, sourcetransferstage.TransferSource{Cwd: m.OpenClawDir, Path: filepath.Join("agents", a.AgentID)})
	}
	parents := []string{"customers", "git-metadata"}
	if p.mode == "keys" {
		parents = []string{"customer-keys"}
	}
	for _, parent := range parents {
		path := filepath.Join(parent, p.slug)
		if _, err := os.Lstat(filepath.Join(m.OpenClawDir, path)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		sources = append(sources, sourcetransferstage.TransferSource{Cwd: m.OpenClawDir, Path: path})
	}
	admit := sourcetransferstage.AdmitSourceTree
	if p.mode == "pre" {
		admit = sourcetransferstage.AdmitLiveSourceTree
	}
	if _, _, err := admit(m.OpenClawDir, p.slug, sources); err != nil {
		return nil, err
	}

	return sources, nil
}

func (m *MigrationHTTPState) sessionCurrent(ctx context.Context, s *rsyncImportSession) bool {
	if !m.Lifecycle.Isolated {
		return true
	}
	if s.surge != nil {
		return s.surge.current(ctx) == nil
	}
	if s.finalClaim == nil || !m.targetTransferAllowed(ctx, s.transferScope, *s.finalClaim) {
		return false
	}
	now, err := m.awaitClaim(ctx, s.transferScope, false)
	return err == nil && s.finalClaim.unchanged(now) == nil
}
