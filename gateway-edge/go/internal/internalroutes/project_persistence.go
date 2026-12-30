package internalroutes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const (
	persistenceQueueWait         = 60 * time.Second
	sharedPersistenceConc        = 5
	autosaveRemoteVerifyInterval = 30 * time.Minute
)

type PersistenceProject struct {
	ProjectSlug       string `json:"projectSlug"`
	GiteaRepoName     string `json:"giteaRepoName"`
	GiteaRepoID       *int64 `json:"giteaRepoId,omitempty"`
	CheckoutEnabled   *bool  `json:"checkoutEnabled,omitempty"`
	ProvisioningState string `json:"provisioningState,omitempty"`
	RepoSource        *struct {
		Provider    string `json:"provider"`
		WorkingCopy *struct {
			Ready bool `json:"ready"`
		} `json:"workingCopy,omitempty"`
	} `json:"repoSource,omitempty"`
}

type PersistenceProjectAgent struct {
	ProjectID    string `json:"projectId"`
	GithubBacked bool   `json:"githubBacked"`
	Enabled      bool   `json:"enabled"`
	Status       string `json:"status"`
	Token        string `json:"token"`
}

type PersistenceUser struct {
	UID             string                    `json:"uid"`
	Slug            string                    `json:"slug"`
	GatewayID       string                    `json:"gatewayId"`
	Status          string                    `json:"status"`
	Projects        []PersistenceProject      `json:"projects"`
	ProjectAgents   []PersistenceProjectAgent `json:"projectAgents,omitempty"`
	CheckpointEpoch int64                     `json:"checkpointEpoch"`
	CheckpointState string                    `json:"checkpointState,omitempty"`
}

type PersistResult struct {
	Projects            int  `json:"projects"`
	Deferred            bool `json:"deferred,omitempty"`
	WorkspaceCheckpoint bool `json:"workspaceCheckpoint,omitempty"`
	committed           int
	pushed              int
}

type CheckpointRecordInput struct {
	UID             string            `json:"uid"`
	GatewayID       string            `json:"gatewayId"`
	AssignmentEpoch int64             `json:"assignmentEpoch"`
	Commits         map[string]string `json:"commits"`
	ObservedAt      int64             `json:"observedAt,omitempty"`
}

type projectRepository struct {
	repo     string
	checkout workspace.CheckoutRepository
}

type ProjectPersistenceDeps struct {
	Getenv                  func(string) string
	Logger                  *logging.Logger
	Client                  *http.Client
	Runner                  workspace.GitRunner
	AuthMW                  func(http.Handler) http.Handler
	ClaimedOwnerSlug        func() string
	ReadUser                func(ctx context.Context, slug string) (PersistenceUser, error)
	ResolveUser             func(root, slug string) (string, bool)
	ResolveProject          func(root, slug, project string) (string, bool)
	CommitAndPush           func(ctx context.Context, dir string, opts workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError)
	TrustedGitea            func(dir, repo string) bool
	DivertBinaries          func(ctx context.Context, dir string, target workspace.BlobTarget, retainLocal bool, excludePaths []string) workspace.DivertResult
	RecordCheckpoint        func(ctx context.Context, input CheckpointRecordInput) error
	ReadWorkspaceCommit     func(ctx context.Context, dir string) (string, bool)
	VerifyProjectHead       func(ctx context.Context, dir, repo, commit string) bool
	VerifyPinnedBlobs       func(ctx context.Context, slug, project, manifestContents string) error
	PersistProjectsOverride func(ctx context.Context, root, slug string) (PersistResult, error)
	PersistManagedOverride  func(ctx context.Context, root, slug string, autosave bool) (PersistResult, error)
	ObserveBuilderOverride  func(ctx context.Context, root, slug string) (PersistResult, error)
	CheckpointOverride      func(ctx context.Context, root, slug string) (PersistResult, error)
	ProjectAgentTransport   func(ctx context.Context, slug string, write bool) (remote string, env []string, err error)
}

type autosaveState struct {
	sig        string
	uid        string
	gwID       string
	epoch      int64
	commits    map[string]string
	verifiedAt time.Time
}

type PersistenceService struct {
	deps   ProjectPersistenceDeps
	getenv func(string) string

	queueMu sync.Mutex
	tails   map[string]chan struct{}

	sigMu        sync.Mutex
	lastAutosave map[string]autosaveState

	uidMu    sync.Mutex
	uidCache map[string]string

	agentMu          sync.Mutex
	agentFingerprint map[string]string

	pendingPushMu sync.Mutex
	pendingPush   map[string]bool
}

func NewPersistenceService(deps ProjectPersistenceDeps) *PersistenceService {
	getenv := deps.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	s := &PersistenceService{
		deps:             deps,
		getenv:           getenv,
		tails:            make(map[string]chan struct{}),
		lastAutosave:     make(map[string]autosaveState),
		uidCache:         make(map[string]string),
		agentFingerprint: make(map[string]string),
		pendingPush:      make(map[string]bool),
	}
	if s.deps.Runner == nil {
		s.deps.Runner = workspace.DefaultGitRunner
	}
	if s.deps.ReadUser == nil {
		s.deps.ReadUser = s.defaultReadUser
	}
	if s.deps.ResolveUser == nil {
		s.deps.ResolveUser = workspace.ResolveUserDir
	}
	if s.deps.ResolveProject == nil {
		s.deps.ResolveProject = workspace.ResolveProjectDir
	}
	if s.deps.CommitAndPush == nil {
		s.deps.CommitAndPush = func(ctx context.Context, dir string, opts workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			return workspace.CommitAndPushWorkspace(ctx, s.deps.Runner, dir, opts)
		}
	}
	if s.deps.TrustedGitea == nil {
		s.deps.TrustedGitea = workspace.IsTrustedGiteaUserCheckout
	}
	if s.deps.DivertBinaries == nil {
		s.deps.DivertBinaries = s.defaultDivert
	}
	if s.deps.RecordCheckpoint == nil {
		s.deps.RecordCheckpoint = s.defaultRecordCheckpoint
	}
	if s.deps.ReadWorkspaceCommit == nil {
		s.deps.ReadWorkspaceCommit = s.defaultReadWorkspaceCommit
	}
	if s.deps.VerifyProjectHead == nil {
		s.deps.VerifyProjectHead = func(ctx context.Context, dir, repo, commit string) bool {
			return workspace.WorkspaceCommitIsRemoteHead(ctx, s.deps.Runner, dir, repo, commit)
		}
	}
	if s.deps.ProjectAgentTransport == nil {
		s.deps.ProjectAgentTransport = workspace.DefaultProjectAgentTransport
	}
	if s.deps.VerifyPinnedBlobs == nil {
		s.deps.VerifyPinnedBlobs = s.defaultVerifyPinnedBlobs
	}
	return s
}

func (s *PersistenceService) recordPendingPush(dir string) {
	key := filepath.Clean(dir)
	s.pendingPushMu.Lock()
	if s.pendingPush == nil {
		s.pendingPush = make(map[string]bool)
	}
	s.pendingPush[key] = true
	s.pendingPushMu.Unlock()
}

func (s *PersistenceService) consumePushOutcome(dir string, res workspace.CommitAndPushResult) bool {
	key := filepath.Clean(dir)
	s.pendingPushMu.Lock()
	hadPending := s.pendingPush[key]
	delete(s.pendingPush, key)
	s.pendingPushMu.Unlock()
	return res.Committed || res.RemoteUpdated || hadPending
}

func (s *PersistenceService) brokerBase() string {
	b := strings.TrimSpace(s.getenv("FLEET_BROKER_URL"))
	if b == "" {
		b = strings.TrimSpace(s.getenv("OCTOGEE_API_URL"))
	}
	return strings.TrimRight(b, "/")
}

func (s *PersistenceService) defaultDivert(ctx context.Context, dir string, target workspace.BlobTarget, retainLocal bool, excludePaths []string) workspace.DivertResult {
	base := s.brokerBase()
	blobClient := &workspace.HTTPBrokerBlobClient{BaseURL: base, Client: s.deps.Client, Getenv: s.getenv}
	storeFn := func(c context.Context, t workspace.BlobTarget, relPath string, contents []byte, mimeType string, immutable bool) (workspace.StoredBlob, error) {
		if immutable {
			return blobClient.UploadProjectBlob(c, t, contents, mimeType)
		}
		return blobClient.UploadWorkspaceBlob(c, t, relPath, contents, mimeType)
	}
	return workspace.DivertWorktreeBinaries(ctx, s.deps.Runner, storeFn, dir, target, retainLocal, excludePaths)
}

func (s *PersistenceService) defaultReadWorkspaceCommit(ctx context.Context, dir string) (string, bool) {
	if !workspace.IsTrustedGiteaUserCheckout(dir, "workspace") {
		return "", false
	}
	synced, commit, gerr := workspace.CheckCleanAndSyncedWithOrigin(ctx, s.deps.Runner, dir, workspace.CheckoutRepository{Kind: "workspace"})
	if gerr != nil || !synced {
		return "", false
	}
	return commit, true
}

func (s *PersistenceService) defaultVerifyPinnedBlobs(ctx context.Context, slug, project, manifestContents string) error {
	base := s.brokerBase()
	if base == "" {
		return errors.New("Workspace checkpoint requires its fleet broker")
	}
	blobClient := &workspace.HTTPBrokerBlobClient{BaseURL: base, Client: s.deps.Client, Getenv: s.getenv}
	return workspace.VerifyPinnedWorkspaceBlobs(ctx, blobClient, s.deps.Client, slug, project, manifestContents)
}

func (s *PersistenceService) defaultReadUser(ctx context.Context, slug string) (PersistenceUser, error) {
	gwID := strings.TrimSpace(s.getenv("GATEWAY_ID"))
	base := s.brokerBase()
	if !auth.IsValidGatewayID(gwID) || base == "" {
		return PersistenceUser{}, errors.New("Project persistence requires its gateway and fleet broker")
	}
	credHdrs, err := auth.GatewayCredentialHeaders("", s.getenv)
	if err != nil {
		return PersistenceUser{}, err
	}
	post := func(route string, body map[string]any, out any) error {
		payloadMap := map[string]any{"gatewayId": gwID}
		for k, v := range body {
			payloadMap[k] = v
		}
		raw, _ := json.Marshal(payloadMap)
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json")
		for k, vals := range credHdrs {
			for _, v := range vals {
				hdr.Add(k, v)
			}
		}
		resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/fleet/"+route, hdr, raw, auth.InternalFetchOptions{
			Client:  s.deps.Client,
			Timeout: 15 * time.Second,
			Getenv:  s.getenv,
		})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("Project checkpoint admission failed: HTTP %d", resp.StatusCode)
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
	}
	cacheKey := gwID + "\x00" + slug
	lookupUID := func() (string, error) {
		var uidRes struct {
			UID string `json:"uid"`
		}
		if err := post("uid-for-slug", map[string]any{"slug": slug}, &uidRes); err != nil {
			return "", err
		}
		if uidRes.UID == "" {
			return "", errors.New("Project checkpoint owner is unavailable")
		}
		return uidRes.UID, nil
	}
	readSnapshot := func(candidate string) (*PersistenceUser, error) {
		var userRes struct {
			User *PersistenceUser `json:"user"`
		}
		if err := post("user-snapshot", map[string]any{"uid": candidate}, &userRes); err != nil {
			return nil, err
		}
		u := userRes.User
		if u == nil || u.UID != candidate || u.Slug != slug || u.GatewayID != gwID || u.Status != "complete" {
			return nil, errors.New("Project checkpoint owner is no longer assigned and ready here")
		}
		return u, nil
	}
	evictUID := func() {
		s.uidMu.Lock()
		delete(s.uidCache, cacheKey)
		s.uidMu.Unlock()
	}

	s.uidMu.Lock()
	uid, fromCache := s.uidCache[cacheKey]
	s.uidMu.Unlock()
	if !fromCache {
		uid, err = lookupUID()
		if err != nil {
			return PersistenceUser{}, err
		}
	}
	admit := func(candidate string) (*PersistenceUser, error) {
		u, err := readSnapshot(candidate)
		if err != nil {
			return nil, err
		}
		var rosterRes struct {
			Assignments []struct {
				UID   string `json:"uid"`
				Epoch int64  `json:"epoch"`
				State string `json:"state"`
			} `json:"assignments"`
		}
		if err := post("assignment-roster", map[string]any{"revisionId": gwID}, &rosterRes); err != nil {
			return nil, err
		}
		var foundCount int
		for _, row := range rosterRes.Assignments {
			if row.UID == candidate {
				foundCount++
				u.CheckpointEpoch = row.Epoch
				u.CheckpointState = row.State
			}
		}
		if foundCount != 1 || (u.CheckpointState != "serving" && u.CheckpointState != "quiescing") || u.CheckpointEpoch < 0 {
			return nil, errors.New("Project checkpoint canonical assignment is unavailable")
		}
		return u, nil
	}
	u, err := admit(uid)
	if err != nil {
		evictUID()
		if !fromCache {
			return PersistenceUser{}, err
		}
		freshUID, lookupErr := lookupUID()
		if lookupErr != nil || freshUID == uid {
			return PersistenceUser{}, err
		}
		uid = freshUID
		if u, err = admit(uid); err != nil {
			return PersistenceUser{}, err
		}
	}
	s.uidMu.Lock()
	s.uidCache[cacheKey] = uid
	s.uidMu.Unlock()
	return *u, nil
}

func (s *PersistenceService) defaultRecordCheckpoint(ctx context.Context, input CheckpointRecordInput) error {
	base := s.brokerBase()
	if base == "" {
		return errors.New("Workspace checkpoint requires its fleet broker")
	}
	credHdrs, err := auth.GatewayCredentialHeaders("", s.getenv)
	if err != nil {
		return err
	}
	input.ObservedAt = time.Now().UnixMilli()
	raw, _ := json.Marshal(input)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	for k, vals := range credHdrs {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/fleet/workspace-checkpoint", hdr, raw, auth.InternalFetchOptions{
		Client:  s.deps.Client,
		Timeout: 15 * time.Second,
		Getenv:  s.getenv,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Workspace checkpoint was not acknowledged: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *PersistenceService) publishWorkspaceCheckpoint(ctx context.Context, input CheckpointRecordInput) (bool, error) {
	err := s.deps.RecordCheckpoint(ctx, input)
	if err != nil {
		if s.getenv("GATEWAY_EPHEMERAL_HOME") == "true" {
			return false, err
		}
		if s.deps.Logger != nil {
			s.deps.Logger.Warn("Git revisions were saved but the Fleet checkpoint was not acknowledged", map[string]any{"error": err.Error()})
		}
		return false, nil
	}
	return true, nil
}

func (s *PersistenceService) IsIdle(root, slug string) bool {
	key := filepath.Clean(filepath.Join(root, slug))
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	_, busy := s.tails[key]
	return !busy
}

func (s *PersistenceService) serialize(ctx context.Context, root, slug string, fn func() (PersistResult, error)) (PersistResult, error) {
	if !workspace.IsValidUsername(slug) {
		return PersistResult{}, errors.New("invalid project owner")
	}
	key := filepath.Clean(filepath.Join(root, slug))
	mine := make(chan struct{})
	s.queueMu.Lock()
	prev := s.tails[key]
	s.tails[key] = mine
	s.queueMu.Unlock()

	prevDone := prev == nil
	defer func() {
		finish := func() {
			close(mine)
			s.queueMu.Lock()
			if s.tails[key] == mine {
				delete(s.tails, key)
			}
			s.queueMu.Unlock()
		}
		if prevDone {
			finish()
			return
		}
		go func() {
			<-prev
			finish()
		}()
	}()

	if prev != nil {
		timer := time.NewTimer(persistenceQueueWait)
		select {
		case <-prev:
			prevDone = true
			timer.Stop()
		case <-timer.C:
			return PersistResult{}, errors.New("project persistence queue timeout; local work retained")
		case <-ctx.Done():
			timer.Stop()
			return PersistResult{}, ctx.Err()
		}
	}
	return fn()
}

func buildProjectRepo(p PersistenceProject) projectRepository {
	if p.GiteaRepoID != nil {
		id := *p.GiteaRepoID
		return projectRepository{
			repo:     p.GiteaRepoName,
			checkout: workspace.CheckoutRepository{Kind: "repository", ID: &id},
		}
	}
	kind := "unrecorded-project"
	if workspace.GithubCheckpointBranch(p.GiteaRepoName) != "" {
		kind = "project-checkpoint"
	}
	return projectRepository{
		repo:     p.GiteaRepoName,
		checkout: workspace.CheckoutRepository{Kind: kind},
	}
}

func sameProjectRepo(a, b projectRepository, ok bool) bool {
	if !ok || a.repo != b.repo || a.checkout.Kind != b.checkout.Kind {
		return false
	}
	if (a.checkout.ID == nil) != (b.checkout.ID == nil) {
		return false
	}
	return a.checkout.ID == nil || *a.checkout.ID == *b.checkout.ID
}

func sharedGiteaProjects(user PersistenceUser) (map[string]projectRepository, error) {
	projects := make(map[string]projectRepository)
	for _, p := range user.Projects {
		if p.CheckoutEnabled != nil && !*p.CheckoutEnabled {
			continue
		}
		if p.RepoSource != nil && p.RepoSource.Provider == "github" && (p.RepoSource.WorkingCopy == nil || !p.RepoSource.WorkingCopy.Ready) {
			continue
		}
		if p.ProvisioningState != "" && p.ProvisioningState != "active" {
			continue
		}
		if !workspace.IsValidProjectID(p.ProjectSlug) || p.GiteaRepoName == "" ||
			(!workspace.IsValidProjectID(p.GiteaRepoName) && workspace.GithubCheckpointBranch(p.GiteaRepoName) == "") {
			return nil, errors.New("Shared checkpoint project source is invalid")
		}
		if _, dup := projects[p.ProjectSlug]; dup {
			return nil, errors.New("Shared checkpoint project source is invalid")
		}
		projects[p.ProjectSlug] = buildProjectRepo(p)
	}
	return projects, nil
}

func userProjectCheckouts(user PersistenceUser) (map[string]projectRepository, error) {
	projects := make(map[string]projectRepository)
	for _, p := range user.Projects {
		if p.CheckoutEnabled != nil && !*p.CheckoutEnabled {
			continue
		}
		if p.ProvisioningState != "" && p.ProvisioningState != "active" {
			continue
		}
		if !workspace.IsValidProjectID(p.ProjectSlug) {
			return nil, errors.New("User project checkout source is invalid")
		}
		if _, dup := projects[p.ProjectSlug]; dup {
			return nil, errors.New("User project checkout source is invalid")
		}
		if p.RepoSource != nil && p.RepoSource.Provider == "github" && (p.RepoSource.WorkingCopy == nil || !p.RepoSource.WorkingCopy.Ready) {
			continue
		}
		if p.GiteaRepoName == "" {
			return nil, errors.New("User project checkout repository is missing")
		}
		projects[p.ProjectSlug] = buildProjectRepo(p)
	}
	return projects, nil
}

func assertCheckpointDir(root, slug, project string) error {
	errDir := errors.New("Project checkpoint directory is not confined")
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return errDir
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return errDir
	}
	defer dir.Close()
	parts := []string{slug}
	if project != "" {
		parts = append(parts, "projects", project)
	}
	rel := "."
	for _, part := range parts {
		if !filepath.IsLocal(part) || filepath.Base(part) != part || part == "." {
			return errDir
		}
		rel = filepath.Join(rel, part)
		st, err := dir.Lstat(rel)
		if err != nil || !st.IsDir() {
			return errDir
		}
	}
	return nil
}

func hasProjectAssetManifestEntries(dir string) bool {
	p := filepath.Join(dir, ".files", "manifest.json")
	st, err := os.Lstat(p)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return true
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return true
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return true
	}
	return len(m) > 0
}

func checkpointSignature(uid, gatewayID string, epoch int64, commits map[string]string) string {
	keys := make([]string, 0, len(commits))
	for k := range commits {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(uid)
	sb.WriteByte(0)
	sb.WriteString(gatewayID)
	sb.WriteByte(0)
	sb.WriteString(fmt.Sprintf("%d", epoch))
	for _, k := range keys {
		sb.WriteByte(0)
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(commits[k])
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

func githubAgentProjects(user PersistenceUser) []string {
	var projects []string
	for _, a := range user.ProjectAgents {
		if a.GithubBacked && a.Enabled && a.Status != "error" && a.Token != "" {
			projects = append(projects, a.ProjectID)
		}
	}
	sort.Strings(projects)
	return projects
}

func (s *PersistenceService) saveGithubProjectAgents(ctx context.Context, root, slug string, user PersistenceUser) error {
	projects := githubAgentProjects(user)
	key := filepath.Clean(filepath.Join(root, slug))
	s.agentMu.Lock()
	previous := s.agentFingerprint[key]
	s.agentMu.Unlock()
	fingerprint, err := workspace.SaveProjectAgentWorkspaces(ctx, workspace.ProjectAgentSave{
		CustomerDir:     filepath.Join(root, slug),
		Slug:            slug,
		Projects:        projects,
		CheckpointEpoch: user.CheckpointEpoch,
		Transport:       s.deps.ProjectAgentTransport,
		AssertCurrent: func() error {
			cur, err := s.deps.ReadUser(ctx, slug)
			if err != nil {
				return err
			}
			if cur.UID != user.UID || cur.GatewayID != user.GatewayID || cur.CheckpointEpoch != user.CheckpointEpoch ||
				strings.Join(githubAgentProjects(cur), "\x00") != strings.Join(projects, "\x00") {
				return errors.New("Project agent checkpoint authority changed")
			}
			return nil
		},
	}, previous)
	if err != nil {
		return err
	}
	if len(projects) > 0 {
		s.agentMu.Lock()
		s.agentFingerprint[key] = fingerprint
		s.agentMu.Unlock()
	}
	return nil
}

func (s *PersistenceService) PersistSharedUserFiles(ctx context.Context, root, slug string, autosave bool) (PersistResult, error) {
	if s.deps.PersistManagedOverride != nil {
		return s.deps.PersistManagedOverride(ctx, root, slug, autosave)
	}
	return s.serialize(ctx, root, slug, func() (_ PersistResult, err error) {
		user, err := s.deps.ReadUser(ctx, slug)
		if err != nil {
			return PersistResult{}, err
		}
		if autosave && user.CheckpointState != "serving" {
			return PersistResult{Projects: 0, Deferred: true}, nil
		}
		agentErr := s.saveGithubProjectAgents(ctx, root, slug, user)
		defer func() { err = errors.Join(err, agentErr) }()
		projects, err := sharedGiteaProjects(user)
		if err != nil {
			return PersistResult{}, err
		}
		type targetEntry struct {
			project       string
			repo          projectRepository
			dir           string
			skipWhenClean bool
		}
		entries := []targetEntry{{project: "", repo: projectRepository{repo: "workspace", checkout: workspace.CheckoutRepository{Kind: "workspace"}}}}
		for proj, repo := range projects {
			entries = append(entries, targetEntry{project: proj, repo: repo})
		}
		targets := make([]targetEntry, len(entries))
		for i, e := range entries {
			if err := assertCheckpointDir(root, slug, e.project); err != nil {
				return PersistResult{}, err
			}
			var dir string
			var ok bool
			if e.project == "" {
				dir, ok = s.deps.ResolveUser(root, slug)
			} else {
				dir, ok = s.deps.ResolveProject(root, slug, e.project)
			}
			if !ok || !s.deps.TrustedGitea(dir, e.repo.repo) {
				return PersistResult{}, errors.New("Shared checkpoint canonical Gitea checkout is unavailable")
			}
			e.dir = dir
			e.skipWhenClean = e.project == "" || workspace.GithubCheckpointBranch(e.repo.repo) != "" || !hasProjectAssetManifestEntries(dir)
			targets[i] = e
		}

		sigKey := filepath.Clean(filepath.Join(root, slug))
		s.sigMu.Lock()
		prevAutosave, hasPrevAutosave := s.lastAutosave[sigKey]
		s.sigMu.Unlock()
		canSkipRemoteLsRemote := autosave && hasPrevAutosave &&
			prevAutosave.uid == user.UID &&
			prevAutosave.gwID == user.GatewayID &&
			prevAutosave.epoch == user.CheckpointEpoch &&
			len(prevAutosave.commits) == len(targets) &&
			time.Since(prevAutosave.verifiedAt) < autosaveRemoteVerifyInterval

		type saveOutcome struct {
			repoName        string
			commit          string
			nothingToCommit bool
			committed       bool
			pushed          bool
			err             error
		}
		outcomes := make([]saveOutcome, len(targets))
		sem := make(chan struct{}, sharedPersistenceConc)
		var wg sync.WaitGroup
		for i, t := range targets {
			wg.Add(1)
			go func(idx int, tgt targetEntry) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				assertCurrent := func() error {
					if err := assertCheckpointDir(root, slug, tgt.project); err != nil {
						return err
					}
					cur, err := s.deps.ReadUser(ctx, slug)
					if err != nil {
						return err
					}
					if cur.UID != user.UID || cur.GatewayID != user.GatewayID || cur.CheckpointEpoch != user.CheckpointEpoch {
						return errors.New("Shared checkpoint authority changed")
					}
					if tgt.project != "" {
						curProjs, err := sharedGiteaProjects(cur)
						if err != nil {
							return err
						}
						found, exists := curProjs[tgt.project]
						if !sameProjectRepo(found, tgt.repo, exists) {
							return errors.New("Shared checkpoint authority changed")
						}
					}
					return nil
				}

				expectedCleanCommit := ""
				if canSkipRemoteLsRemote && tgt.skipWhenClean {
					expectedCleanCommit = prevAutosave.commits[tgt.repo.repo]
				}
				res, gerr := s.deps.CommitAndPush(ctx, tgt.dir, workspace.CommitAndPushOptions{
					Message:                   "autosave: workspace changes",
					Author:                    workspace.CommitAuthor{Name: "Octogee autosave", Email: slug + "@octogee.com"},
					AssertCurrent:             assertCurrent,
					Repository:                tgt.repo.checkout,
					SkipRemoteSyncWhenClean:   tgt.skipWhenClean,
					ExpectedCleanRemoteCommit: expectedCleanCommit,
					BeforeCommit: func() workspace.CommitPreparation {
						if workspace.GithubCheckpointBranch(tgt.repo.repo) != "" {
							return workspace.CommitPreparation{}
						}
						if err := assertCurrent(); err != nil {
							return workspace.CommitPreparation{Err: &workspace.GitError{Code: workspace.ErrInternal, Message: err.Error()}}
						}
						gcsPrefix := "customers/" + slug
						var projPtr *string
						if tgt.project != "" {
							p := tgt.project
							projPtr = &p
							gcsPrefix = fmt.Sprintf("customers/%s/projects/%s", slug, tgt.project)
						}
						div := s.deps.DivertBinaries(ctx, tgt.dir, workspace.BlobTarget{
							Slug:        slug,
							ProjectSlug: projPtr,
							GCSPrefix:   gcsPrefix,
						}, tgt.project != "", nil)
						if len(div.Failures) > 0 {
							return workspace.CommitPreparation{Err: &workspace.GitError{
								Code:  workspace.ErrBlobDiversion,
								Cwd:   tgt.dir,
								Paths: div.FailedPaths,
							}}
						}
						var ex []string
						for _, b := range div.Diverted {
							ex = append(ex, b.Path)
						}
						return workspace.CommitPreparation{ExcludePaths: ex}
					},
				})
				if gerr != nil {
					outcomes[idx] = saveOutcome{err: fmt.Errorf("Shared checkpoint failed: %s", gerr.Code)}
					return
				}
				if !res.Pushed || res.Commit == "" {
					if res.Committed {
						s.recordPendingPush(tgt.dir)
					}
					reason := res.PushError
					if reason == "" {
						reason = tgt.repo.repo
					}
					outcomes[idx] = saveOutcome{err: fmt.Errorf("Workspace checkpoint remote push unconfirmed: %s", reason)}
					return
				}
				outcomes[idx] = saveOutcome{
					repoName:        tgt.repo.repo,
					commit:          res.Commit,
					nothingToCommit: res.NothingToCommit,
					committed:       res.Committed,
					pushed:          s.consumePushOutcome(tgt.dir, res),
				}
			}(i, t)
		}
		wg.Wait()

		commits := make(map[string]string, len(outcomes))
		allClean := true
		committed := 0
		pushed := 0
		for _, o := range outcomes {
			if o.err != nil {
				return PersistResult{}, o.err
			}
			commits[o.repoName] = o.commit
			if o.committed {
				committed++
			}
			if o.pushed {
				pushed++
			}
			if !o.nothingToCommit || o.committed || o.pushed {
				allClean = false
			}
		}

		sig := checkpointSignature(user.UID, user.GatewayID, user.CheckpointEpoch, commits)
		if autosave && allClean && hasPrevAutosave && prevAutosave.sig == sig {
			if !canSkipRemoteLsRemote {
				s.sigMu.Lock()
				if curState, ok := s.lastAutosave[sigKey]; ok && curState.sig == sig {
					curState.verifiedAt = time.Now()
					s.lastAutosave[sigKey] = curState
				}
				s.sigMu.Unlock()
			}
			return PersistResult{Projects: len(projects)}, nil
		}

		for _, t := range targets {
			if err := assertCheckpointDir(root, slug, t.project); err != nil {
				return PersistResult{}, err
			}
		}
		cur, err := s.deps.ReadUser(ctx, slug)
		if err != nil {
			return PersistResult{}, err
		}
		if cur.UID != user.UID || cur.GatewayID != user.GatewayID || cur.CheckpointEpoch != user.CheckpointEpoch {
			return PersistResult{}, errors.New("Shared checkpoint authority changed")
		}
		curProjs, err := sharedGiteaProjects(cur)
		if err != nil {
			return PersistResult{}, err
		}
		for _, t := range targets {
			if t.project != "" {
				found, exists := curProjs[t.project]
				if !sameProjectRepo(found, t.repo, exists) {
					return PersistResult{}, errors.New("Shared checkpoint authority changed")
				}
			}
		}
		acknowledged, err := s.publishWorkspaceCheckpoint(ctx, CheckpointRecordInput{
			UID:             user.UID,
			GatewayID:       user.GatewayID,
			AssignmentEpoch: user.CheckpointEpoch,
			Commits:         commits,
		})
		s.sigMu.Lock()
		if acknowledged {
			s.lastAutosave[sigKey] = autosaveState{
				sig:        sig,
				uid:        user.UID,
				gwID:       user.GatewayID,
				epoch:      user.CheckpointEpoch,
				commits:    commits,
				verifiedAt: time.Now(),
			}
		} else {
			delete(s.lastAutosave, sigKey)
		}
		s.sigMu.Unlock()
		if err != nil {
			return PersistResult{}, err
		}
		return PersistResult{Projects: len(projects), committed: committed, pushed: pushed}, nil
	})
}

func (s *PersistenceService) PersistUserProjects(ctx context.Context, root, slug string) (PersistResult, error) {
	if s.deps.PersistProjectsOverride != nil {
		return s.deps.PersistProjectsOverride(ctx, root, slug)
	}
	return s.serialize(ctx, root, slug, func() (PersistResult, error) {
		_, n, committed, pushed, err := s.persistProjectsOnce(ctx, root, slug, false)
		return PersistResult{Projects: n, committed: committed, pushed: pushed}, err
	})
}

func (s *PersistenceService) ObserveBuilderWorkspaceCheckpoint(ctx context.Context, root, slug string) (PersistResult, error) {
	if s.deps.ObserveBuilderOverride != nil {
		return s.deps.ObserveBuilderOverride(ctx, root, slug)
	}
	return s.serialize(ctx, root, slug, func() (PersistResult, error) {
		_, n, committed, pushed, err := s.persistProjectsOnce(ctx, root, slug, true)
		return PersistResult{Projects: n, committed: committed, pushed: pushed}, err
	})
}

func (s *PersistenceService) PersistBuilderWorkspaceCheckpoint(ctx context.Context, root, slug string) (PersistResult, error) {
	if s.deps.CheckpointOverride != nil {
		return s.deps.CheckpointOverride(ctx, root, slug)
	}
	res, err := s.serialize(ctx, root, slug, func() (PersistResult, error) {
		_, n, committed, pushed, err := s.persistProjectsOnceStrict(ctx, root, slug)
		return PersistResult{Projects: n, WorkspaceCheckpoint: true, committed: committed, pushed: pushed}, err
	})
	return res, err
}

func (s *PersistenceService) persistProjectsOnce(ctx context.Context, root, slug string, observe bool) (PersistenceUser, int, int, int, error) {
	return s.runProjectSave(ctx, root, slug, observe, false)
}

func (s *PersistenceService) persistProjectsOnceStrict(ctx context.Context, root, slug string) (PersistenceUser, int, int, int, error) {
	return s.runProjectSave(ctx, root, slug, true, true)
}

func (s *PersistenceService) runProjectSave(ctx context.Context, root, slug string, withCheckpoint, requireCheckpoint bool) (_ PersistenceUser, _ int, _ int, _ int, err error) {
	user, err := s.deps.ReadUser(ctx, slug)
	if err != nil {
		return PersistenceUser{}, 0, 0, 0, err
	}
	if user.Slug != slug {
		return PersistenceUser{}, 0, 0, 0, errors.New("Project persistence owner differs")
	}
	agentErr := s.saveGithubProjectAgents(ctx, root, slug, user)
	defer func() { err = errors.Join(err, agentErr) }()
	projects, err := userProjectCheckouts(user)
	if err != nil {
		return PersistenceUser{}, 0, 0, 0, err
	}
	commits := make(map[string]string)
	committed := 0
	pushed := 0
	type projCheckout struct {
		repo    string
		dir     string
		commit  string
		project string
	}
	var checkouts []projCheckout
	invalidProjectCheckpoint := false

	for project, repo := range projects {
		assertCurrent := func() error {
			if err := assertCheckpointDir(root, slug, project); err != nil {
				return err
			}
			cur, err := s.deps.ReadUser(ctx, slug)
			if err != nil {
				return err
			}
			curProjs, err := userProjectCheckouts(cur)
			if err != nil {
				return err
			}
			found, exists := curProjs[project]
			if cur.UID != user.UID || cur.Slug != user.Slug || cur.GatewayID != user.GatewayID ||
				cur.CheckpointEpoch != user.CheckpointEpoch || !sameProjectRepo(found, repo, exists) {
				return errors.New("Project persistence authority changed")
			}
			return nil
		}
		if err := assertCurrent(); err != nil {
			return PersistenceUser{}, 0, 0, 0, err
		}
		dir, ok := s.deps.ResolveProject(root, slug, project)
		if !ok {
			return PersistenceUser{}, 0, 0, 0, fmt.Errorf("project repository unavailable: %s", project)
		}
		isCP := workspace.GithubCheckpointBranch(repo.repo) != ""
		if !isCP {
			state, err := workspace.ReadProjectRestoreState(dir, slug, project)
			if err != nil {
				return PersistenceUser{}, 0, 0, 0, err
			}
			if state == "unrestored" {
				return PersistenceUser{}, 0, 0, 0, fmt.Errorf("project restore is incomplete: %s", project)
			}
		}
		res, gerr := s.deps.CommitAndPush(ctx, dir, workspace.CommitAndPushOptions{
			Message:       "autosave: project changes",
			Author:        workspace.CommitAuthor{Name: "Octogee autosave", Email: slug + "@octogee.com"},
			AssertCurrent: assertCurrent,
			Repository:    repo.checkout,
			BeforeCommit: func() workspace.CommitPreparation {
				if err := assertCurrent(); err != nil {
					return workspace.CommitPreparation{Err: &workspace.GitError{Code: workspace.ErrInternal, Message: err.Error()}}
				}
				if isCP {
					if !s.deps.TrustedGitea(dir, repo.repo) {
						return workspace.CommitPreparation{Err: &workspace.GitError{Code: workspace.ErrInternal, Message: "Canonical private project checkout is unavailable"}}
					}
					return workspace.CommitPreparation{}
				}
				p := project
				div := s.deps.DivertBinaries(ctx, dir, workspace.BlobTarget{
					Slug:        slug,
					ProjectSlug: &p,
					GCSPrefix:   fmt.Sprintf("customers/%s/projects/%s", slug, project),
				}, true, nil)
				if len(div.Failures) > 0 {
					return workspace.CommitPreparation{Err: &workspace.GitError{
						Code:  workspace.ErrBlobDiversion,
						Cwd:   dir,
						Paths: div.FailedPaths,
					}}
				}
				var ex []string
				for _, b := range div.Diverted {
					ex = append(ex, b.Path)
				}
				return workspace.CommitPreparation{ExcludePaths: ex}
			},
		})
		if gerr != nil {
			return PersistenceUser{}, 0, 0, 0, fmt.Errorf("project %s: %s", project, gerr.Code)
		}
		if !res.Pushed {
			if res.Committed {
				s.recordPendingPush(dir)
			}
			msg := res.PushError
			if msg == "" {
				msg = "remote push unconfirmed"
			}
			return PersistenceUser{}, 0, 0, 0, fmt.Errorf("project %s: %s", project, msg)
		}
		if err := assertCurrent(); err != nil {
			return PersistenceUser{}, 0, 0, 0, err
		}
		if res.Committed {
			committed++
		}
		if s.consumePushOutcome(dir, res) {
			pushed++
		}
		if withCheckpoint {
			trusted := s.deps.TrustedGitea(dir, repo.repo)
			if !trusted || res.Commit == "" || repo.repo == "workspace" {
				invalidProjectCheckpoint = true
			} else if _, dup := commits[repo.repo]; dup {
				invalidProjectCheckpoint = true
			} else {
				commits[repo.repo] = res.Commit
				checkouts = append(checkouts, projCheckout{repo: repo.repo, dir: dir, commit: res.Commit, project: project})
			}
		}
	}

	if withCheckpoint {
		pubErr := func() error {
			if invalidProjectCheckpoint {
				return errors.New("Project checkpoint lacks a unique confirmed remote revision")
			}
			if err := assertCheckpointDir(root, slug, ""); err != nil {
				return err
			}
			wsDir, ok := s.deps.ResolveUser(root, slug)
			if !ok {
				return errors.New("Workspace has pending changes or its canonical remote revision could not be confirmed")
			}
			wsCommit, ok := s.deps.ReadWorkspaceCommit(ctx, wsDir)
			if !ok || wsCommit == "" {
				return errors.New("Workspace has pending changes or its canonical remote revision could not be confirmed")
			}
			if requireCheckpoint {
				if rawManifest, found, err := workspace.ReadWorkspaceManifestAtCommit(ctx, s.deps.Runner, wsDir, wsCommit); err != nil {
					return err
				} else if found {
					if err := s.deps.VerifyPinnedBlobs(ctx, slug, "", rawManifest); err != nil {
						return err
					}
				}
				for _, pc := range checkouts {
					if rawManifest, found, err := workspace.ReadWorkspaceManifestAtCommit(ctx, s.deps.Runner, pc.dir, pc.commit); err != nil {
						return err
					} else if found {
						if err := s.deps.VerifyPinnedBlobs(ctx, slug, pc.project, rawManifest); err != nil {
							return err
						}
					}
				}
			}
			cur, err := s.deps.ReadUser(ctx, slug)
			if err != nil {
				return err
			}
			curProjs, err := userProjectCheckouts(cur)
			if err != nil {
				return err
			}
			if cur.UID != user.UID || cur.Slug != user.Slug || cur.GatewayID != user.GatewayID ||
				cur.CheckpointEpoch != user.CheckpointEpoch || len(curProjs) != len(projects) {
				return errors.New("Workspace checkpoint authority changed")
			}
			for k, v := range projects {
				if !sameProjectRepo(curProjs[k], v, true) {
					return errors.New("Workspace checkpoint authority changed")
				}
			}
			if requireCheckpoint {
				again, ok := s.deps.ReadWorkspaceCommit(ctx, wsDir)
				if !ok || again != wsCommit {
					return errors.New("Workspace changed during checkpoint verification")
				}
				for _, pc := range checkouts {
					if !s.deps.VerifyProjectHead(ctx, pc.dir, pc.repo, pc.commit) {
						return errors.New("Project changed during checkpoint verification")
					}
				}
			}
			allCommits := make(map[string]string, len(commits)+1)
			for k, v := range commits {
				allCommits[k] = v
			}
			allCommits["workspace"] = wsCommit
			return s.deps.RecordCheckpoint(ctx, CheckpointRecordInput{
				UID:             user.UID,
				GatewayID:       user.GatewayID,
				AssignmentEpoch: user.CheckpointEpoch,
				Commits:         allCommits,
			})
		}()
		if pubErr != nil {
			if requireCheckpoint {
				return PersistenceUser{}, 0, 0, 0, pubErr
			}
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("Builder workspace checkpoint unavailable after project save", map[string]any{"error": pubErr.Error()})
			}
		}
	}
	return user, len(projects), committed, pushed, nil
}

func NewProjectPersistenceHandler(svc *PersistenceService) http.Handler {
	getenv := svc.getenv
	authMW := svc.deps.AuthMW
	if authMW == nil {
		authMW = func(next http.Handler) http.Handler {
			return auth.RequireGatewayInternalAuth(auth.InternalAuthOptions{AllowSharedGateway: true, Getenv: getenv}, next)
		}
	}
	limiter := auth.NewRateLimiter(600, time.Minute)
	persistenceRoot := func() string {
		if d := strings.TrimSpace(getenv("CUSTOMERS_DIR")); d != "" {
			return d
		}
		return "/home/node/.openclaw/customers"
	}
	persistentBuilderRuntime := func(shared bool) bool {
		return !shared && getenv("GATEWAY_EPHEMERAL_HOME") != "true" && getenv("GATEWAY_RUNTIME_KIND") == "gce-vm"
	}
	authorizeOwner := func(w http.ResponseWriter, slug string, shared bool) bool {
		if shared {
			if workspace.IsValidUsername(slug) {
				return true
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid project owner"})
			return false
		}
		claimed := ""
		if svc.deps.ClaimedOwnerSlug != nil {
			claimed = svc.deps.ClaimedOwnerSlug()
		}
		if auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) && slug != "" && slug == claimed {
			return true
		}
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "project owner differs from this user"})
		return false
	}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
			return
		}
		var body map[string]any
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		slug, _ := body["slug"].(string)
		shared := getenv("GATEWAY_CLASS") == "shared"

		switch r.URL.Path {
		case "/idle":
			if !shared {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Shared persistence status is unavailable on this gateway"})
				return
			}
			if !authorizeOwner(w, slug, true) {
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"idle": svc.IsIdle(persistenceRoot(), slug)})
		case "/flush":
			if !authorizeOwner(w, slug, shared) {
				return
			}
			managed := shared || getenv("GATEWAY_EPHEMERAL_HOME") == "true"
			autosave, _ := body["autosave"].(bool)
			var res PersistResult
			var err error
			switch {
			case shared && autosave:
				res, err = svc.PersistSharedUserFiles(r.Context(), persistenceRoot(), slug, true)
			case persistentBuilderRuntime(shared):
				res, err = svc.ObserveBuilderWorkspaceCheckpoint(r.Context(), persistenceRoot(), slug)
			case managed:
				res, err = svc.PersistSharedUserFiles(r.Context(), persistenceRoot(), slug, false)
			default:
				res, err = svc.PersistUserProjects(r.Context(), persistenceRoot(), slug)
			}
			if err != nil {
				if svc.deps.Logger != nil {
					svc.deps.Logger.Error("workspace checkpoint failed; local work must be retained", map[string]any{"slug": slug, "error": err.Error()})
				}
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Workspace remote save failed; local work retained"})
				return
			}
			if svc.deps.Logger != nil && (res.committed > 0 || res.pushed > 0) {
				svc.deps.Logger.Info("project flush persisted changes", logging.Fields{
					"slug":      slug,
					"projects":  res.Projects,
					"committed": res.committed,
					"pushed":    res.pushed,
				})
			}
			writeJSON(w, http.StatusOK, res)
		case "/checkpoint":
			if !authorizeOwner(w, slug, shared) {
				return
			}
			if !persistentBuilderRuntime(shared) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Workspace checkpoint is unavailable on this gateway"})
				return
			}
			res, err := svc.PersistBuilderWorkspaceCheckpoint(r.Context(), persistenceRoot(), slug)
			if err != nil {
				if svc.deps.Logger != nil {
					svc.deps.Logger.Error("workspace checkpoint failed; local work must be retained", map[string]any{"slug": slug, "error": err.Error()})
				}
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Workspace checkpoint could not be verified. Save pending workspace changes before retrying."})
				return
			}
			res.WorkspaceCheckpoint = true
			writeJSON(w, http.StatusOK, res)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
		}
	})
	return limiter.Middleware(func(r *http.Request) string { return auth.ClientAddressKey(r, 0) }, authMW(inner))
}
