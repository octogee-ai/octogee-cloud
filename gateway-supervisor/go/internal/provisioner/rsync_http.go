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

const finalStagePrefix = ".migration-receive-"

type transferScope struct{ migration, slug, mode string }
type transferRequest struct {
	transferScope
	attemptID string
	body      map[string]any
}
type rsyncImportSession struct {
	transferScope
	attemptID, dir, stage string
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
	_ = os.RemoveAll(s.stage)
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
	return err == nil && permit == "permitted" && ctx.Err() == nil && m.Runtime.ActiveProvisioning() == 0 && !slices.Contains(m.Runtime.MountedUsers(), slug) && !HasMountedMarker(filepath.Join(m.OpenClawDir, "customers"), slug)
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
	if !m.transferMu.TryLock() {
		busyImport(w)
		return
	}
	defer m.transferMu.Unlock()
	if !m.untouchedTarget(r.Context(), p.slug) {
		busyImport(w)
		return
	}
	if m.receiving != nil && m.receiving.transferScope != p.transferScope {
		busyImport(w)
		return
	}
	if status := m.admitAttempt(p); status != 0 {
		writeJSON(w, status, map[string]string{"error": "invalid or superseded transfer attempt"})
		return
	}
	// A newer signed attempt supersedes even an incomplete listener.
	if m.receiving != nil {
		m.receiving.close()
		m.receiving = nil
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
			claim, err = m.transferClaim(r.Context(), p.transferScope, false)
		}
		if err == nil && m.Lifecycle.Isolated && surge == nil {
			_, err = m.checkBuilder(r.Context(), p.transferScope, claim, true)
		}
		if err != nil || !m.Lifecycle.Isolated && !m.targetTransferAllowed(r.Context(), p.transferScope, claim) {
			m.syncFailure("prepare", errRefuseStage)
			busyImport(w)
			return
		}
		final = &claim
	}
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	addr, err := transferBind(local, m.LookupEnv("MIGRATION_RSYNC_PORT"))
	if err == nil {
		err = m.startReceive(p, addr, source)
	}
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "prepare-rsync-import failed"})
		return
	}
	m.receiving.finalClaim = final
	m.receiving.surge = surge
	if err := m.noteIncoming(r.Context(), m.receiving, "", nil, nil); err != nil {
		m.receiving.close()
		m.receiving = nil
		busyImport(w)
		return
	}
	l := m.receiving.listener
	writeJSON(w, 200, map[string]any{"migrationId": p.migration, "slug": p.slug, "imported": true, "module": "state", "certificatePem": l.cert, "host": l.addr.Addr().String(), "port": l.addr.Port()})
}

func (m *MigrationHTTPState) startReceive(p transferRequest, bind netip.AddrPort, source netip.Addr) error {
	tmp, err := os.MkdirTemp("", "migration-rsync-")
	if err != nil {
		return err
	}
	stage := filepath.Join(tmp, "stage")
	if p.mode == "final" {
		stage, err = m.finalStage(p.transferScope)
	} else {
		err = os.Mkdir(stage, 0700)
	}
	var listener *transferListener
	if err == nil {
		listener, err = openTransfer(tmp, stage, bind, source, p.credentials())
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		if p.mode == "final" && stage != "" {
			_ = os.RemoveAll(stage)
		}
		return err
	}
	session := &rsyncImportSession{transferScope: p.transferScope, attemptID: p.attemptID, dir: tmp, stage: stage, listener: listener}
	m.receiving = session
	session.cleanup = time.AfterFunc(migrationTransferTimeout+time.Minute, func() {
		m.transferMu.Lock()
		defer m.transferMu.Unlock()
		if m.receiving == session {
			m.receiving = nil
			session.close()
		}
	})
	return nil
}

func (m *MigrationHTTPState) HandleAbortRsyncImport(w http.ResponseWriter, r *http.Request, gw string) {
	p, ok := m.transferRequest(w, r, gw, "abort-rsync-import")
	if !ok {
		return
	}
	if !m.transferMu.TryLock() {
		busyImport(w)
		return
	}
	defer m.transferMu.Unlock()
	if old := m.rsyncAttempts[p.transferScope]; old.ID != "" && old.ID != p.attemptID {
		busyImport(w)
		return
	}
	if s := m.receiving; s != nil {
		if s.transferScope != p.transferScope || s.attemptID != p.attemptID {
			busyImport(w)
			return
		}
		m.receiving = nil
		s.close()
	}
	// Abort owns only this receiver, never the current tenant's mount or markers.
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
	if !m.transferMu.TryLock() {
		busyImport(w)
		return
	}
	defer m.transferMu.Unlock()
	s := m.receiving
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
		if err != nil || b.held {
			m.syncFailure("admission", errRefuseStage)
			// The retained-source transfer is only legal on a target that
			// finished normal startup. No live files or roster are touched.
			busyImport(w)
			return
		}
	}
	// With optional SSH keys, fleet also finishes a signed transfer when
	// the source has no keys at all. Cancel an untouched listener and join
	// it before checking for a concurrent client or unexpected staged data.
	if p.mode == "keys" && !s.listener.contacted.Load() {
		s.listener.stop()
		if !s.listener.contacted.Load() {
			m.receiving = nil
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
	m.receiving = nil
	defer s.close()
	if s.listener.err != nil || os.RemoveAll(filepath.Join(s.stage, sourcetransferstage.ReceiveBasis)) != nil {
		writeJSON(w, 409, map[string]string{"error": "transfer did not complete"})
		return
	}
	if !m.untouchedTarget(r.Context(), p.slug) {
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
		if !m.transferMu.TryLock() {
			busyImport(w)
			return
		}
		defer m.transferMu.Unlock()
		if m.receiving != nil {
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
		m.syncFailure("source-authority", err)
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
	if err != nil || uid == "" {
		return result, staleSource
	}
	snap, err := b.UserSnapshot(ctx, uid)
	if err != nil || snap == nil || snap.Slug != slug || snap.UID != uid || snap.GatewayID != m.GatewayID || snap.Status != "complete" {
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
		return nil, err
	}
	sources, err := m.transferPaths(p.transferScope, claim)
	if err != nil {
		return nil, err
	}
	if err := m.stillCurrent(p.transferScope, true, claim)(ctx); err != nil {
		return nil, staleSource
	}
	return sources, nil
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
	if _, _, err := sourcetransferstage.AdmitSourceTree(m.OpenClawDir, p.slug, sources); err != nil {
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
	return s.finalClaim != nil && m.targetTransferAllowed(ctx, s.transferScope, *s.finalClaim) && m.stillCurrent(s.transferScope, false, *s.finalClaim)(ctx) == nil
}

func (m *MigrationHTTPState) finalStage(scope transferScope) (string, error) {
	stale, err := filepath.Glob(filepath.Join(m.OpenClawDir, finalStagePrefix+"*"))
	if err != nil {
		return "", err
	}
	for _, dir := range stale {
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
	}
	stage, err := os.MkdirTemp(m.OpenClawDir, finalStagePrefix)
	if err != nil {
		return "", err
	}
	basis := filepath.Join(stage, sourcetransferstage.ReceiveBasis)
	if err := os.Mkdir(basis, 0700); err != nil {
		return stage, err
	}
	m.syncFailure("basis", m.linkPreCopy(scope, basis))
	return stage, nil
}

func (m *MigrationHTTPState) linkPreCopy(scope transferScope, basis string) error {
	file, err := publicationFile(m.OpenClawDir, scope.slug, "pre.json")
	if err != nil {
		return err
	}
	var proof preCopyProof
	if err := readReceipt(file, &proof); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if proof.Migration != scope.migration || proof.Gateway != m.GatewayID || proof.Pod != m.LookupEnv("POD_UID") || proof.Slug != scope.slug {
		return nil
	}
	for _, parent := range []string{"customers", "git-metadata"} {
		rel := filepath.Join(parent, scope.slug)
		root := filepath.Join(m.OpenClawDir, rel)
		if info, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			continue
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			sub, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			dst := filepath.Join(basis, rel, sub)
			if d.IsDir() {
				return os.MkdirAll(dst, 0700)
			}
			if d.Type().IsRegular() {
				return os.Link(path, dst)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
