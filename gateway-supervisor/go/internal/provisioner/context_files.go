package provisioner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
)

const (
	maxContextReadBytes          = 4 << 20
	maxPreservedNotesUTF16Units  = 4000
	bootstrapWarnThresholdUTF16  = 18000
	userMdWarnThresholdUTF16     = 3800
	contextMaintenanceIntervalMs = int64(30 * time.Minute / time.Millisecond)
	trimmedNotesNotice           = "_(trimmed to 4,000 chars)_"
)

var (
	errWorkspaceMutationLeaseBusy = errors.New("workspace mutation lease is held")
	errUnsafeContextFileTarget    = errors.New("unsafe context file target")

	contextTemplateKeyRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
	timeZoneTokenRe      = regexp.MustCompile(`^[A-Za-z0-9_+-]+(?:/[A-Za-z0-9_+-]+)*$`)
	userMdTimeZoneLineRe = regexp.MustCompile(`(?im)^(- \*\*Time ?zone:\*\*)[^\n]*$`)
	userMdNameLineRe     = regexp.MustCompile(`(?m)^(- \*\*Name:\*\*[^\n]*\n)`)

	// Personal workspace files must never be deleted by platform policy.
	userOwnedContextFiles = map[string]bool{
		"SOUL.md":     true,
		"USER.md":     true,
		"MEMORY.md":   true,
		"IDENTITY.md": true,
		"BRIEF.md":    true,
	}

	// Only explicitly allowlisted transient platform context files may be removed via wire policy.
	removableContextFiles = map[string]bool{
		"BOOTSTRAP.md": true,
	}

	knownLegacyToolsHeadings = map[string]bool{
		"tools.md — technical reference": true,
		"tools.md - local notes":         true,
		"tools.md - user tool notes":     true,
		"workspace layout":               true,
		"user storage":                   true,
		"storage":                        true,
		"git on an isolated gateway":     true,
		"technical notes":                true,
		"mattermost":                     true,
		"media":                          true,
		"chat identity":                  true,
		"desktop":                        true,
		"omarchy desktop cheat sheet":    true,
		"connections in chat":            true,
		"your kit":                       true,
		"what goes here":                 true,
		"examples":                       true,
		"why separate?":                  true,
		"related":                        true,
	}
)

func (l *LifecycleService) resolveContextTemplatesDir() (dir string, explicit bool) {
	if l != nil && l.LookupEnv != nil {
		if v := strings.TrimSpace(l.LookupEnv("OCTOGEE_TEMPLATES_DIR")); v != "" {
			return filepath.Clean(v), true
		}
	}
	const defaultDir = "/octogee/templates"
	if info, err := os.Stat(defaultDir); err == nil && info.IsDir() {
		return defaultDir, false
	}
	return "", false
}

func resolveSnapshotTemplateKey(snap *BrokerUserSnapshot) string {
	if snap == nil {
		return ""
	}
	if pol, ok := snap.ContextFilePolicy.(map[string]any); ok {
		if k, ok := pol["templateKey"].(string); ok && strings.TrimSpace(k) != "" {
			return strings.TrimSpace(k)
		}
	}
	return strings.TrimSpace(snap.ContextTemplateKey)
}

func isHouseOnlySnapshot(snap *BrokerUserSnapshot) bool {
	if snap == nil {
		return false
	}
	rp, ok := snap.ResolvedPolicy.(map[string]any)
	if !ok || rp == nil {
		return false
	}
	access, _ := rp["modelAccess"].(string)
	return access == "house_only"
}

func parseValidTimeZone(raw *string) string {
	if raw == nil {
		return ""
	}
	tz := strings.TrimSpace(*raw)
	if tz == "" || len(tz) > 128 || strings.HasPrefix(tz, "/") || strings.Contains(tz, "..") || !timeZoneTokenRe.MatchString(tz) {
		return ""
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return ""
	}
	return tz
}

func readTemplateFromRoot(templatesDir string, relParts ...string) (string, bool, error) {
	if templatesDir == "" {
		return "", false, nil
	}
	root, err := os.OpenRoot(templatesDir)
	if err != nil {
		return "", false, err
	}
	defer root.Close()

	rel := filepath.Join(relParts...)
	f, err := root.Open(rel)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxContextReadBytes {
		return "", false, fmt.Errorf("invalid template file %s", rel)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxContextReadBytes+1))
	if err != nil || int64(len(data)) > maxContextReadBytes || !utf8.Valid(data) {
		return "", false, fmt.Errorf("unreadable template file %s", rel)
	}
	return string(data), true, nil
}

func (l *LifecycleService) currentContextTemplatesDigest(snap *BrokerUserSnapshot) string {
	templatesDir, _ := l.resolveContextTemplatesDir()
	if templatesDir == "" {
		return "no-templates"
	}
	h := sha256.New()
	key := resolveSnapshotTemplateKey(snap)
	h.Write([]byte("key:" + key + "\n"))
	if contextTemplateKeyRe.MatchString(key) {
		if body, ok, err := readTemplateFromRoot(templatesDir, "tiers", key, "AGENTS.md"); err == nil && ok {
			h.Write([]byte(body))
		}
	}
	h.Write([]byte("\n---project---\n"))
	if body, ok, err := readTemplateFromRoot(templatesDir, "claws", "project", "workspace", "AGENTS.md"); err == nil && ok {
		h.Write([]byte(body))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (l *LifecycleService) applyContextFilePolicy(snap *BrokerUserSnapshot) error {
	return l.convergeWorkspaceContextFiles(context.Background(), snap)
}

func (l *LifecycleService) convergeWorkspaceContextFiles(ctx context.Context, snap *BrokerUserSnapshot) error {
	if snap == nil {
		return nil
	}
	removedFiles, err := parseContextFilePolicyRemovedFiles(snap.ContextFilePolicy)
	if err != nil {
		return fmt.Errorf("[context-files] %s: %w", snap.Slug, err)
	}

	templatesDir, explicitTemplates := l.resolveContextTemplatesDir()
	templateKey := resolveSnapshotTemplateKey(snap)
	var desiredTemplate string
	hasTemplate := false
	if templatesDir != "" && templateKey != "" {
		if !contextTemplateKeyRe.MatchString(templateKey) {
			return fmt.Errorf("[context-files] %s: invalid templateKey %q", snap.Slug, templateKey)
		}
		body, ok, tErr := readTemplateFromRoot(templatesDir, "tiers", templateKey, "AGENTS.md")
		if tErr != nil {
			return fmt.Errorf("[context-files] %s: %w", snap.Slug, tErr)
		}
		if !ok && explicitTemplates {
			return fmt.Errorf("[context-files] %s: missing tiers/%s/AGENTS.md in %s", snap.Slug, templateKey, templatesDir)
		}
		if ok {
			desiredTemplate = strings.ReplaceAll(body, "{{slug}}", snap.Slug)
			hasTemplate = true
		}
	}
	tz := parseValidTimeZone(snap.TimeZone)

	if !hasTemplate && tz == "" && len(removedFiles) == 0 {
		return nil
	}
	if !identity.IsValidUsername(snap.Slug) {
		return fmt.Errorf("[context-files] invalid workspace slug %q", snap.Slug)
	}
	if l.CustomersDir == "" {
		return fmt.Errorf("[context-files] %s: customers directory is empty", snap.Slug)
	}

	cleanCustomers := filepath.Clean(l.CustomersDir)
	baseInfo, err := os.Lstat(cleanCustomers)
	if err != nil {
		return fmt.Errorf("[context-files] %s: stat customers directory: %w", snap.Slug, err)
	}
	if baseInfo.Mode()&os.ModeSymlink != 0 || !baseInfo.IsDir() {
		return fmt.Errorf("[context-files] %s: refusing symlink or non-directory customers root", snap.Slug)
	}
	customerDir := filepath.Join(cleanCustomers, snap.Slug)
	dirInfo, err := os.Lstat(customerDir)
	if err != nil {
		return fmt.Errorf("[context-files] %s: stat customer directory: %w", snap.Slug, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return fmt.Errorf("[context-files] %s: refusing symlink or non-directory %s", snap.Slug, customerDir)
	}

	lease, err := workspacelease.Acquire(customerDir, cleanCustomers)
	if err != nil {
		return fmt.Errorf("[context-files] %s: acquire workspace mutation lease: %w", snap.Slug, err)
	}
	if lease == nil {
		return fmt.Errorf("[context-files] %s: %w", snap.Slug, errWorkspaceMutationLeaseBusy)
	}
	defer func() { _ = lease.Release() }()

	customersRoot, err := os.OpenRoot(cleanCustomers)
	if err != nil {
		return fmt.Errorf("[context-files] %s: open customers root: %w", snap.Slug, err)
	}
	defer customersRoot.Close()

	beforeDir, err := customersRoot.Lstat(snap.Slug)
	if err != nil {
		return fmt.Errorf("[context-files] %s: stat customer directory: %w", snap.Slug, err)
	}
	if beforeDir.Mode()&os.ModeSymlink != 0 || !beforeDir.IsDir() {
		return fmt.Errorf("[context-files] %s: refusing symlink or non-directory %s", snap.Slug, customerDir)
	}
	dir, err := customersRoot.OpenRoot(snap.Slug)
	if err != nil {
		return fmt.Errorf("[context-files] %s: open customer directory: %w", snap.Slug, err)
	}
	defer dir.Close()

	afterDir, err := dir.Stat(".")
	if err != nil || !os.SameFile(beforeDir, afterDir) {
		return fmt.Errorf("[context-files] %s: customer directory changed during open", snap.Slug)
	}

	// On isolated Builder gateways, workspace.git must remain clean & synced with origin/main
	// on branch main so ObserveBuilderWorkspaceCheckpoint and Agent Import never see a dirty checkout.
	isolatedGitManaged := l.Isolated && l.hasWorkspaceGitDir(snap.Slug) && l.Gitea != nil && l.LookupEnv != nil
	origHEAD := ""
	allowTemplateMutations := hasTemplate || tz != ""
	if isolatedGitManaged {
		clean, headSHA := l.checkIsolatedWorkspaceCleanAndSynced(ctx, snap.Slug, customerDir)
		if clean {
			origHEAD = headSHA
		} else {
			allowTemplateMutations = false
		}
	}

	var templateTouchedPaths []string
	var removedTouchedPaths []string
	var unsafeErrs []error

	if allowTemplateMutations && tz != "" {
		changed, uErr := convergeUserTimeZoneInRoot(dir, tz)
		if uErr != nil {
			if errors.Is(uErr, errUnsafeContextFileTarget) {
				unsafeErrs = append(unsafeErrs, uErr)
			} else {
				return fmt.Errorf("[context-files] %s: %w", snap.Slug, uErr)
			}
		} else if changed {
			templateTouchedPaths = append(templateTouchedPaths, "USER.md")
			if l.Log != nil {
				l.Log(fmt.Sprintf("[context-files] %s: USER.md timezone converged to %s", snap.Slug, tz))
			}
		}
	}

	if allowTemplateMutations && hasTemplate {
		changed, retiredTools, beforeBytes, afterBytes, aErr := convergeWorkspaceAgentsInRoot(dir, desiredTemplate, isHouseOnlySnapshot(snap))
		if aErr != nil {
			if errors.Is(aErr, errUnsafeContextFileTarget) {
				unsafeErrs = append(unsafeErrs, aErr)
			} else {
				return fmt.Errorf("[context-files] %s: %w", snap.Slug, aErr)
			}
		} else {
			if changed {
				templateTouchedPaths = append(templateTouchedPaths, "AGENTS.md")
				if l.Log != nil {
					l.Log(fmt.Sprintf("[context-files] %s: converged AGENTS.md to %s (%d -> %d bytes)", snap.Slug, templateKey, beforeBytes, afterBytes))
				}
			}
			if retiredTools {
				templateTouchedPaths = append(templateTouchedPaths, "TOOLS.md")
				if l.Log != nil {
					l.Log(fmt.Sprintf("[context-files] %s: retired legacy TOOLS.md", snap.Slug))
				}
			}
		}
	}

	for _, name := range removedFiles {
		didRemove, rErr := removeConfinedRegularFile(dir, name)
		if rErr != nil {
			if errors.Is(rErr, errUnsafeContextFileTarget) {
				unsafeErrs = append(unsafeErrs, rErr)
				continue
			}
			return fmt.Errorf("[context-files] %s: %w", snap.Slug, rErr)
		}
		if didRemove {
			removedTouchedPaths = append(removedTouchedPaths, name)
		}
	}
	if len(removedTouchedPaths) > 0 && l.Log != nil {
		l.Log(fmt.Sprintf("[context-files] %s: removed %s", snap.Slug, strings.Join(removedTouchedPaths, ", ")))
	}

	allTouched := append(append([]string(nil), templateTouchedPaths...), removedTouchedPaths...)
	if isolatedGitManaged && len(allTouched) > 0 && origHEAD != "" {
		rollbackOnFail := len(templateTouchedPaths) > 0
		if pushErr := l.commitAndPushIsolatedContextPaths(ctx, snap.Slug, customerDir, origHEAD, allTouched, rollbackOnFail); pushErr != nil {
			if l.Log != nil {
				l.Log(fmt.Sprintf("[context-files] %s: isolated workspace push deferred: %v", snap.Slug, pushErr))
			}
		}
	}

	auditWorkspaceContextSizes(dir, snap.Slug, l.Log)

	if len(unsafeErrs) > 0 {
		if l.Log != nil {
			l.Log(fmt.Sprintf("[context-files] %s: skipping unsafe workspace removal target (non-fatal): %v", snap.Slug, errors.Join(unsafeErrs...)))
		}
	}
	return nil
}

// convergeMountedProjectCoachInstructions converges .system/project-coaches/<project>/AGENTS.md
// strictly after restoreMountedProjectAgents has hydrated existing state from project_coaches.git,
// and only for GithubBacked && Active() private project agents.
func (l *LifecycleService) convergeMountedProjectCoachInstructions(snap *BrokerUserSnapshot) error {
	if l == nil || snap == nil || !identity.IsValidUsername(snap.Slug) {
		return nil
	}
	if l.OpenClawDir == "" || l.CustomersDir != filepath.Join(l.OpenClawDir, "customers") {
		return nil
	}
	openclawRoot, err := os.OpenRoot(l.OpenClawDir)
	if err != nil {
		return nil
	}
	defer openclawRoot.Close()

	// Read-only size observation on builder-owned project source checkouts needs no mutation lease.
	auditProjectRepoAgentsSizes(openclawRoot, snap.Slug, l.Log)

	var activeGithubProjects []string
	for _, pa := range snap.ProjectAgents {
		if pa.GithubBacked && pa.Active() && identity.IsValidProjectID(pa.ProjectID) {
			activeGithubProjects = append(activeGithubProjects, pa.ProjectID)
		}
	}
	if len(activeGithubProjects) == 0 {
		return nil
	}

	templatesDir, _ := l.resolveContextTemplatesDir()
	if templatesDir == "" {
		return nil
	}
	projectTemplate, ok, err := readTemplateFromRoot(templatesDir, "claws", "project", "workspace", "AGENTS.md")
	if err != nil || !ok {
		return err
	}

	cleanCustomers := filepath.Clean(l.CustomersDir)
	customerDir := filepath.Join(cleanCustomers, snap.Slug)
	if info, err := os.Lstat(customerDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	lease, err := workspacelease.Acquire(customerDir, cleanCustomers)
	if err != nil {
		if errors.Is(err, workspacelease.ErrMetadataMissing) {
			return nil
		}
		return err
	}
	if lease == nil {
		return errWorkspaceMutationLeaseBusy
	}
	defer func() { _ = lease.Release() }()

	for _, project := range activeGithubProjects {
		coachDir, cErr := coachDirectory(openclawRoot, coachParts(snap.Slug, project), false)
		if errors.Is(cErr, os.ErrNotExist) {
			continue
		}
		if cErr != nil {
			if l.Log != nil {
				l.Log(fmt.Sprintf("[context-files] %s/%s: skipping unsafe project coach directory: %v", snap.Slug, project, cErr))
			}
			continue
		}
		changed, retiredTools, beforeBytes, afterBytes, pErr := convergeProjectCoachInRoot(coachDir, projectTemplate)
		coachDir.Close()
		if pErr != nil {
			if errors.Is(pErr, errUnsafeContextFileTarget) {
				if l.Log != nil {
					l.Log(fmt.Sprintf("[context-files] %s/%s: skipping unsafe project coach target (non-fatal): %v", snap.Slug, project, pErr))
				}
				continue
			}
			return fmt.Errorf("[context-files] %s/%s: %w", snap.Slug, project, pErr)
		}
		if changed && l.Log != nil {
			l.Log(fmt.Sprintf("[context-files] %s/%s: converged project agent AGENTS.md (%d -> %d bytes)", snap.Slug, project, beforeBytes, afterBytes))
		}
		if retiredTools && l.Log != nil {
			l.Log(fmt.Sprintf("[context-files] %s/%s: retired legacy project agent TOOLS.md", snap.Slug, project))
		}
	}
	return nil
}

func (l *LifecycleService) maintainMountedContextFiles(ctx context.Context, desiredList []string, mountedSet, staleSet map[string]bool) {
	if l == nil || len(desiredList) == 0 {
		return
	}
	templatesDir, _ := l.resolveContextTemplatesDir()
	if templatesDir == "" {
		return
	}
	nowMs := time.Now().UnixMilli()

	for _, slug := range desiredList {
		if ctx.Err() != nil {
			return
		}
		if !mountedSet[slug] || staleSet[slug] {
			continue
		}
		if !HasMountedMarker(l.CustomersDir, slug) || IsMigratingInPinned(l.CustomersDir, slug, MigratingInPinTTLMs, nowMs) {
			continue
		}
		l.mu.Lock()
		du, ok := l.desiredUsers[slug]
		snap := l.snapshotsBySlug[slug]
		busy := l.inFlightSlugs[slug] || (ok && l.inFlightUIDs[du.UID])
		lastDigest := l.contextTemplateDigest[slug]
		lastAt := l.contextMaintainedAt[slug]
		l.mu.Unlock()

		if !ok || !du.EnsureAllowed || busy || snap == nil {
			continue
		}
		digest := l.currentContextTemplatesDigest(snap)
		if lastDigest == digest && lastAt > 0 && nowMs-lastAt < contextMaintenanceIntervalMs {
			continue
		}
		if err := l.convergeWorkspaceContextFiles(ctx, snap); err != nil {
			if !errors.Is(err, errWorkspaceMutationLeaseBusy) && l.Log != nil {
				l.Log(fmt.Sprintf("[context-files] %s: periodic workspace maintenance skipped: %v", slug, err))
			}
			continue
		}
		if err := l.convergeMountedProjectCoachInstructions(snap); err != nil {
			if !errors.Is(err, errWorkspaceMutationLeaseBusy) && l.Log != nil {
				l.Log(fmt.Sprintf("[context-files] %s: periodic project-agent maintenance skipped: %v", slug, err))
			}
			continue
		}
		l.mu.Lock()
		if l.contextTemplateDigest == nil {
			l.contextTemplateDigest = make(map[string]string)
		}
		if l.contextMaintainedAt == nil {
			l.contextMaintainedAt = make(map[string]int64)
		}
		l.contextTemplateDigest[slug] = digest
		l.contextMaintainedAt[slug] = nowMs
		l.mu.Unlock()
	}
}

func convergeUserTimeZoneInRoot(dir *os.Root, timeZone string) (bool, error) {
	existing, exists, err := readConfinedRegularUTF8(dir, "USER.md")
	if err != nil || !exists {
		return false, err
	}
	var desired string
	if userMdTimeZoneLineRe.MatchString(existing) {
		desired = userMdTimeZoneLineRe.ReplaceAllString(existing, "$1 "+timeZone)
	} else if userMdNameLineRe.MatchString(existing) {
		desired = userMdNameLineRe.ReplaceAllString(existing, "${1}- **Timezone:** "+timeZone+"\n")
	} else {
		return false, nil
	}
	if desired == existing {
		return false, nil
	}
	if err := writeConfinedRegularAtomic(dir, "USER.md", []byte(desired)); err != nil {
		return false, err
	}
	return true, nil
}

func convergeWorkspaceAgentsInRoot(dir *os.Root, desiredTemplate string, forceConverge bool) (changed, retiredTools bool, beforeBytes, afterBytes int, err error) {
	existingAgents, hasAgents, err := readConfinedRegularUTF8(dir, "AGENTS.md")
	if err != nil {
		return false, false, 0, 0, err
	}
	existingTools, hasTools, err := readConfinedRegularUTF8(dir, "TOOLS.md")
	if err != nil && !errors.Is(err, errUnsafeContextFileTarget) {
		return false, false, 0, 0, err
	}
	unsafeToolsErr := err

	beforeBytes = len(existingAgents)
	eligible := !hasAgents || forceConverge || isPlatformOrDefaultWorkspaceAgents(existingAgents)

	if !eligible {
		cleaned := stripLegacyMigratedPlatformTools(existingAgents)
		if cleaned != existingAgents {
			if wErr := writeConfinedRegularAtomic(dir, "AGENTS.md", []byte(cleaned)); wErr != nil {
				return false, false, beforeBytes, len(existingAgents), wErr
			}
			changed = true
			existingAgents = cleaned
		}
		if hasTools && unsafeToolsErr == nil && isKnownPlatformToolsMd(existingTools) {
			if r, rErr := removeConfinedRegularFile(dir, "TOOLS.md"); rErr == nil && r {
				retiredTools = true
			}
		}
		return changed, retiredTools, beforeBytes, len(existingAgents), unsafeToolsErr
	}

	notes := extractPreservedNotes(existingAgents, existingTools, hasTools && unsafeToolsErr == nil, "Builder Notes")
	rendered := composeTemplateWithNotes(desiredTemplate, "Builder Notes", notes)
	afterBytes = len(rendered)

	if !hasAgents || existingAgents != rendered {
		if wErr := writeConfinedRegularAtomic(dir, "AGENTS.md", []byte(rendered)); wErr != nil {
			return false, false, beforeBytes, beforeBytes, wErr
		}
		changed = true
	}
	if hasTools && unsafeToolsErr == nil {
		didRemove, rErr := removeConfinedRegularFile(dir, "TOOLS.md")
		if rErr != nil {
			return changed, false, beforeBytes, afterBytes, rErr
		}
		retiredTools = didRemove
	}
	return changed, retiredTools, beforeBytes, afterBytes, unsafeToolsErr
}

func convergeProjectCoachInRoot(dir *os.Root, projectTemplate string) (changed, retiredTools bool, beforeBytes, afterBytes int, err error) {
	// Never touch an unhydrated project coach directory lacking IDENTITY.md.
	if _, hasIdentity, idErr := readConfinedRegularUTF8(dir, "IDENTITY.md"); idErr != nil || !hasIdentity {
		return false, false, 0, 0, nil
	}
	existingAgents, hasAgents, err := readConfinedRegularUTF8(dir, "AGENTS.md")
	if err != nil {
		return false, false, 0, 0, err
	}
	existingTools, hasTools, tErr := readConfinedRegularUTF8(dir, "TOOLS.md")
	if tErr != nil && !errors.Is(tErr, errUnsafeContextFileTarget) {
		return false, false, 0, 0, tErr
	}

	beforeBytes = len(existingAgents)
	if hasAgents && !isPlatformOrStubProjectAgents(existingAgents) {
		cleaned := stripLegacyMigratedPlatformTools(existingAgents)
		if cleaned != existingAgents {
			if wErr := writeConfinedRegularAtomic(dir, "AGENTS.md", []byte(cleaned)); wErr != nil {
				return false, false, beforeBytes, beforeBytes, wErr
			}
			changed = true
			existingAgents = cleaned
		}
		if hasTools && tErr == nil && isKnownPlatformToolsMd(existingTools) {
			if r, rErr := removeConfinedRegularFile(dir, "TOOLS.md"); rErr == nil && r {
				retiredTools = true
			}
		}
		return changed, retiredTools, beforeBytes, len(existingAgents), tErr
	}

	notes := extractPreservedNotes(existingAgents, existingTools, hasTools && tErr == nil, "Project Notes")
	rendered := composeTemplateWithNotes(projectTemplate, "Project Notes", notes)
	afterBytes = len(rendered)

	if !hasAgents || existingAgents != rendered {
		if wErr := writeConfinedRegularAtomic(dir, "AGENTS.md", []byte(rendered)); wErr != nil {
			return false, false, beforeBytes, beforeBytes, wErr
		}
		changed = true
	}
	if hasTools && tErr == nil {
		didRemove, rErr := removeConfinedRegularFile(dir, "TOOLS.md")
		if rErr != nil {
			return changed, false, beforeBytes, afterBytes, rErr
		}
		retiredTools = didRemove
	}
	return changed, retiredTools, beforeBytes, afterBytes, tErr
}

func isPlatformOrDefaultWorkspaceAgents(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return true
	}
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSpace(firstLine)
	switch firstLine {
	case "# AGENTS.md — Coach Operating Manual",
		"# AGENTS.md — Operating Manual",
		"# AGENTS.md - Your Workspace",
		"# Working together":
		return true
	}
	return strings.Contains(trimmed, "<!-- octogee:managed -->")
}

func isPlatformOrStubProjectAgents(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return true
	}
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSpace(firstLine)
	switch firstLine {
	case "# Project agent",
		"# Project workflow",
		"# Project Agent Operating Manual",
		"# AGENTS.md - Your Workspace":
		return true
	}
	return strings.Contains(trimmed, "<!-- octogee:managed -->")
}

func isKnownPlatformToolsMd(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return true
	}
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSpace(firstLine)
	if firstLine == "# TOOLS.md — Technical Reference" ||
		firstLine == "# Free TOOLS" ||
		firstLine == "# Default TOOLS" ||
		firstLine == "# Octogee TOOLS" {
		return true
	}
	if firstLine == "# TOOLS.md - Local Notes" {
		if strings.Contains(trimmed, "living-room → Main area") || strings.Contains(trimmed, "## Omarchy Desktop Cheat Sheet") {
			return true
		}
	}
	return false
}

// stripLegacyMigratedPlatformTools strips only a fence-verified OpenClaw-migrated
// platform TOOLS.md subsection while preserving any trailing custom ## sections.
func stripLegacyMigratedPlatformTools(content string) string {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var fenceChar byte
	fenceLen := 0
	migratedLine := -1

	for i, line := range lines {
		trimmedLeft := strings.TrimLeft(line, " \t")
		if len(line)-len(trimmedLeft) <= 3 {
			if c, n := parseFenceMarker(trimmedLeft); n >= 3 {
				if fenceLen == 0 {
					fenceChar, fenceLen = c, n
					continue
				} else if c == fenceChar && n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
					fenceChar, fenceLen = 0, 0
					continue
				}
			}
		}
		if fenceLen == 0 && strings.TrimSpace(line) == "### Local notes (migrated from TOOLS.md)" {
			migratedLine = i
			break
		}
	}
	if migratedLine < 0 {
		return content
	}

	tailPayload := strings.TrimLeft(strings.Join(lines[migratedLine+1:], "\n"), " \t\n")
	if !strings.HasPrefix(tailPayload, "# TOOLS.md — Technical Reference") &&
		!(strings.HasPrefix(tailPayload, "# TOOLS.md - Local Notes") &&
			(strings.Contains(tailPayload, "living-room → Main area") || strings.Contains(tailPayload, "## Omarchy Desktop Cheat Sheet"))) {
		return content
	}

	// Scan forward from migratedLine+1 (tracking fences) until the first non-legacy top-level # or ## heading.
	fenceChar, fenceLen = 0, 0
	endLine := len(lines)
	sawToolsRoot := false
	for i := migratedLine + 1; i < len(lines); i++ {
		line := lines[i]
		trimmedLeft := strings.TrimLeft(line, " \t")
		if len(line)-len(trimmedLeft) <= 3 {
			if c, n := parseFenceMarker(trimmedLeft); n >= 3 {
				if fenceLen == 0 {
					fenceChar, fenceLen = c, n
					continue
				} else if c == fenceChar && n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
					fenceChar, fenceLen = 0, 0
					continue
				}
			}
			if fenceLen == 0 && strings.HasPrefix(trimmedLeft, "#") {
				level, title, ok := parseATXHeading(trimmedLeft)
				if ok && level <= 2 {
					lowerTitle := strings.ToLower(title)
					if !sawToolsRoot && level == 1 && knownLegacyToolsHeadings[lowerTitle] {
						sawToolsRoot = true
						continue
					}
					if knownLegacyToolsHeadings[lowerTitle] {
						continue
					}
					endLine = i
					break
				}
			}
		}
	}

	// If a standalone `## Tools` heading immediately precedes `### Local notes (migrated from TOOLS.md)`
	// and nothing else stays in `## Tools`, remove `## Tools` too.
	startLine := migratedLine
	for j := migratedLine - 1; j >= 0; j-- {
		t := strings.TrimSpace(lines[j])
		if t == "" {
			continue
		}
		if t == "## Tools" {
			startLine = j
		}
		break
	}

	before := strings.TrimRight(strings.Join(lines[:startLine], "\n"), " \t\n")
	after := strings.TrimLeft(strings.Join(lines[endLine:], "\n"), " \t\n")
	if after == "" {
		if before == "" {
			return ""
		}
		return before + "\n"
	}
	if before == "" {
		return strings.TrimRight(after, " \t\n") + "\n"
	}
	return before + "\n\n" + strings.TrimRight(after, " \t\n") + "\n"
}

func extractPreservedNotes(existingAgents, existingTools string, hasTools bool, sectionHeading string) string {
	notes := extractTopLevelSection(existingAgents, sectionHeading)
	if hasTools && !isKnownPlatformToolsMd(existingTools) {
		customTools := demoteTopLevelHeadingsInNotes(strings.TrimSpace(strings.ReplaceAll(existingTools, "\r\n", "\n")))
		if customTools != "" && !strings.Contains(notes, customTools) {
			if notes == "" {
				notes = customTools
			} else {
				notes = notes + "\n\n" + customTools
			}
		}
	}
	return demoteTopLevelHeadingsInNotes(notes)
}

// demoteTopLevelHeadingsInNotes demotes `#` and `##` ATX headings (outside fenced
// code blocks) inside preserved notes to `###` so a subsequent convergence pass
// never stops early when re-extracting `## Builder Notes` / `## Project Notes`.
func demoteTopLevelHeadingsInNotes(markdown string) string {
	if markdown == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var fenceChar byte
	fenceLen := 0
	for i, line := range lines {
		trimmedLeft := strings.TrimLeft(line, " \t")
		indentLen := len(line) - len(trimmedLeft)
		if indentLen <= 3 {
			if c, n := parseFenceMarker(trimmedLeft); n >= 3 {
				if fenceLen == 0 {
					fenceChar, fenceLen = c, n
					continue
				} else if c == fenceChar && n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
					fenceChar, fenceLen = 0, 0
					continue
				}
			}
			if fenceLen == 0 && strings.HasPrefix(trimmedLeft, "#") {
				level, _, ok := parseATXHeading(trimmedLeft)
				if ok && level <= 2 {
					lines[i] = line[:indentLen] + "###" + trimmedLeft[level:]
				}
			}
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func composeTemplateWithNotes(templateBody, sectionHeading, rawNotes string) string {
	base := strings.TrimRight(strings.ReplaceAll(templateBody, "\r\n", "\n"), " \t\n") + "\n"
	bounded := boundCustomNotesSection(sectionHeading, rawNotes, maxPreservedNotesUTF16Units)
	if bounded == "" {
		return base
	}
	return base + "\n" + bounded
}

func boundCustomNotesSection(heading, rawBody string, maxUTF16 int) string {
	body := demoteTopLevelHeadingsInNotes(strings.TrimSpace(strings.ReplaceAll(rawBody, "\r\n", "\n")))
	if body == "" {
		return ""
	}
	header := "## " + heading + "\n\n"
	closing := unclosedCodeFence(body)
	closedBody := body
	if closing != "" {
		closedBody = body + "\n" + closing
	}
	candidate := header + closedBody + "\n"
	if jstext.Length(candidate) <= maxUTF16 {
		return candidate
	}

	noticeBlock := "\n\n" + trimmedNotesNotice + "\n"
	cleanBody := strings.TrimSpace(strings.TrimSuffix(body, trimmedNotesNotice))
	budget := maxUTF16 - jstext.Length(header) - jstext.Length(noticeBlock)
	if budget <= 0 {
		return ""
	}
	for budget > 0 {
		truncated := jstext.Truncate(cleanBody, budget)
		if lastNL := strings.LastIndexByte(truncated, '\n'); lastNL > len(truncated)/2 {
			truncated = truncated[:lastNL]
		}
		truncated = strings.TrimRight(truncated, " \t\n")
		fence := unclosedCodeFence(truncated)
		withFence := truncated
		if fence != "" {
			withFence = truncated + "\n" + fence
		}
		out := header + withFence + noticeBlock
		excess := jstext.Length(out) - maxUTF16
		if excess <= 0 {
			return out
		}
		budget -= max(excess, 1)
	}
	return ""
}

// extractTopLevelSection extracts the body under a top-level `## <heading>` while
// tracking CommonMark fenced code blocks so headings inside code examples are ignored.
func extractTopLevelSection(markdown, targetHeading string) string {
	normalized := strings.ReplaceAll(markdown, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var fenceChar byte
	fenceLen := 0
	inSection := false
	var collected []string

	for _, line := range lines {
		trimmedLeft := strings.TrimLeft(line, " \t")
		leadingSpaces := len(line) - len(trimmedLeft)

		if leadingSpaces <= 3 {
			if c, n := parseFenceMarker(trimmedLeft); n >= 3 {
				if fenceLen == 0 {
					fenceChar = c
					fenceLen = n
					if inSection {
						collected = append(collected, line)
					}
					continue
				} else if c == fenceChar && n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
					fenceChar = 0
					fenceLen = 0
					if inSection {
						collected = append(collected, line)
					}
					continue
				}
			}
		}

		if fenceLen == 0 && leadingSpaces <= 3 && strings.HasPrefix(trimmedLeft, "#") {
			level, title, ok := parseATXHeading(trimmedLeft)
			if ok && level <= 2 {
				if inSection {
					break
				}
				if level == 2 && strings.EqualFold(title, targetHeading) {
					inSection = true
					continue
				}
			}
		}

		if inSection {
			collected = append(collected, line)
		}
	}

	return strings.TrimSpace(strings.Join(collected, "\n"))
}

func parseFenceMarker(s string) (byte, int) {
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}
	ch := s[0]
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if ch == '`' && strings.ContainsRune(s[n:], '`') {
		return 0, 0
	}
	return ch, n
}

func parseATXHeading(s string) (int, string, bool) {
	level := 0
	for level < len(s) && s[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || (level < len(s) && s[level] != ' ' && s[level] != '\t') {
		return 0, "", false
	}
	title := strings.TrimSpace(s[level:])
	title = strings.TrimRight(title, "#")
	return level, strings.TrimSpace(title), true
}

func unclosedCodeFence(markdown string) string {
	var fenceChar byte
	fenceLen := 0
	for _, line := range strings.Split(markdown, "\n") {
		trimmedLeft := strings.TrimLeft(line, " \t")
		if len(line)-len(trimmedLeft) > 3 {
			continue
		}
		if c, n := parseFenceMarker(trimmedLeft); n >= 3 {
			if fenceLen == 0 {
				fenceChar = c
				fenceLen = n
			} else if c == fenceChar && n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
				fenceChar = 0
				fenceLen = 0
			}
		}
	}
	if fenceLen == 0 {
		return ""
	}
	return strings.Repeat(string(fenceChar), fenceLen)
}

func readConfinedRegularUTF8(dir *os.Root, name string) (string, bool, error) {
	lstat, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if err := assertRemovableRegularFile(name, lstat); err != nil {
		return "", false, err
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", false, fmt.Errorf("%w: refusing symlink %q", errUnsafeContextFileTarget, name)
		}
		return "", false, err
	}
	defer f.Close()

	fstat, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if err := assertRemovableRegularFile(name, fstat); err != nil {
		return "", false, err
	}
	if !os.SameFile(lstat, fstat) || fstat.Size() > maxContextReadBytes {
		return "", false, fmt.Errorf("%w: unsafe or oversized file %q", errUnsafeContextFileTarget, name)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxContextReadBytes+1))
	if err != nil {
		return "", false, err
	}
	if int64(len(data)) > maxContextReadBytes || !utf8.Valid(data) {
		return "", false, fmt.Errorf("%w: non-utf8 or oversized file %q", errUnsafeContextFileTarget, name)
	}
	return string(data), true, nil
}

func writeConfinedRegularAtomic(dir *os.Root, name string, content []byte) error {
	var existingInfo os.FileInfo
	if lstat, err := dir.Lstat(name); err == nil {
		if aErr := assertRemovableRegularFile(name, lstat); aErr != nil {
			return aErr
		}
		existingInfo = lstat
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var nonce [12]byte
	_, _ = rand.Read(nonce[:])
	tmp := fmt.Sprintf(".%s.%x.tmp", name, nonce)
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	removed := false
	defer func() {
		if !removed {
			_ = dir.Remove(tmp)
		}
	}()
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	if existingInfo != nil {
		cur, err := dir.Lstat(name)
		if err != nil {
			return err
		}
		if aErr := assertRemovableRegularFile(name, cur); aErr != nil {
			return aErr
		}
		if !os.SameFile(existingInfo, cur) {
			return fmt.Errorf("file %q changed before atomic rename", name)
		}
	} else {
		if _, err := dir.Lstat(name); err == nil {
			return fmt.Errorf("file %q appeared before atomic rename", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	if err := dir.Rename(tmp, name); err != nil {
		return err
	}
	removed = true
	return nil
}

func auditWorkspaceContextSizes(dir *os.Root, slug string, logFn func(string)) {
	if logFn == nil {
		return
	}
	for _, item := range []struct {
		file  string
		limit int
	}{
		{"AGENTS.md", bootstrapWarnThresholdUTF16},
		{"SOUL.md", bootstrapWarnThresholdUTF16},
		{"MEMORY.md", bootstrapWarnThresholdUTF16},
		{"USER.md", userMdWarnThresholdUTF16},
	} {
		body, ok, err := readConfinedRegularUTF8(dir, item.file)
		if err != nil || !ok {
			continue
		}
		if units := jstext.Length(body); units > item.limit {
			logFn(fmt.Sprintf("[context-files] ⚠ %s: %s is %d UTF-16 chars (approaching OpenClaw truncation threshold %d)", slug, item.file, units, item.limit))
		}
	}
}

func auditProjectRepoAgentsSizes(openclawRoot *os.Root, slug string, logFn func(string)) {
	if logFn == nil {
		return
	}
	projectsDir, err := coachDirectory(openclawRoot, []string{"customers", slug, "projects"}, false)
	if err != nil {
		return
	}
	defer projectsDir.Close()
	listing, err := projectsDir.Open(".")
	if err != nil {
		return
	}
	defer listing.Close()
	entries, err := listing.ReadDir(-1)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !identity.IsValidProjectID(entry.Name()) {
			continue
		}
		projRoot, pErr := coachDirectory(projectsDir, []string{entry.Name()}, false)
		if pErr != nil {
			continue
		}
		body, ok, rErr := readConfinedRegularUTF8(projRoot, "AGENTS.md")
		projRoot.Close()
		if rErr == nil && ok {
			if units := jstext.Length(body); units > bootstrapWarnThresholdUTF16 {
				logFn(fmt.Sprintf("[context-files] ⚠ %s/projects/%s: repo AGENTS.md is %d UTF-16 chars (approaching 20000-char bootstrap limit)", slug, entry.Name(), units))
			}
		}
	}
}

func (l *LifecycleService) runIsolatedWorkspaceGit(ctx context.Context, slug, customerDir string, token *giteabroker.HTTPToken, args ...string) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	emptyHome, err := os.MkdirTemp("", "octogee-context-git-home-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(emptyHome)

	gitDir := l.metadataPath(slug, "")
	baseArgs := []string{
		"--git-dir=" + gitDir,
		"--work-tree=" + customerDir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "http.followRedirects=false",
		"-c", "protocol.ext.allow=never",
	}
	cmd := exec.CommandContext(bounded, "git", append(baseArgs, args...)...)
	cmd.Dir = customerDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + emptyHome,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	if token != nil && l.LookupEnv != nil {
		for _, v := range sysconfig.GiteaGitEnvironment(l.LookupEnv, token) {
			if strings.HasPrefix(v, "GIT_CONFIG_") || strings.HasPrefix(v, "GIT_TERMINAL_PROMPT=") {
				cmd.Env = append(cmd.Env, v)
			}
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (l *LifecycleService) checkIsolatedWorkspaceCleanAndSynced(ctx context.Context, slug, customerDir string) (bool, string) {
	branch, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "symbolic-ref", "--short", "HEAD")
	if err != nil || branch != "main" {
		return false, ""
	}
	status, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "status", "--porcelain", "--untracked-files=all")
	if err != nil || status != "" {
		return false, ""
	}
	head, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "rev-parse", "HEAD")
	if err != nil || len(head) < 40 {
		return false, ""
	}
	remoteMain, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "rev-parse", "refs/remotes/origin/main")
	if err != nil || remoteMain != head {
		return false, ""
	}
	return true, head
}

func (l *LifecycleService) stageableIsolatedContextPaths(ctx context.Context, slug, customerDir string, candidates []string) []string {
	var stageable []string
	seen := make(map[string]bool, len(candidates))
	for _, p := range candidates {
		if seen[p] {
			continue
		}
		seen[p] = true
		if _, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "ls-files", "--error-unmatch", "--", p); err == nil {
			stageable = append(stageable, p)
			continue
		}
		if _, statErr := os.Lstat(filepath.Join(customerDir, p)); statErr == nil {
			if _, ignErr := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "check-ignore", "-q", "--", p); ignErr != nil {
				stageable = append(stageable, p)
			}
		}
	}
	return stageable
}

func (l *LifecycleService) commitAndPushIsolatedContextPaths(ctx context.Context, slug, customerDir, origHEAD string, paths []string, rollbackOnFail bool) error {
	rollback := func(cause error) error {
		if rollbackOnFail {
			_, _ = l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "reset", "--hard", origHEAD)
		}
		return cause
	}
	origin, err := giteabroker.GiteaHTTPOrigin(l.LookupEnv)
	if err != nil {
		return rollback(err)
	}
	canonicalRemote, err := giteabroker.GiteaHTTPRemoteURL(l.LookupEnv, giteabroker.WorkspaceGiteaOrg(slug), giteabroker.WorkspaceRepo)
	if err != nil {
		return rollback(err)
	}
	token, err := l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{RequireWrite: true})
	if err != nil || token == nil || token.RemoteBaseURL != origin {
		if err == nil {
			err = errors.New("workspace git origin mismatch")
		}
		return rollback(err)
	}

	stageable := l.stageableIsolatedContextPaths(ctx, slug, customerDir, paths)
	if len(stageable) == 0 {
		return nil
	}
	addArgs := append([]string{"add", "-A", "--"}, stageable...)
	if _, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, addArgs...); err != nil {
		return rollback(err)
	}
	status, err := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "status", "--porcelain")
	if err != nil {
		return rollback(err)
	}
	if status == "" {
		return nil
	}
	if _, err := l.runIsolatedWorkspaceGit(
		ctx, slug, customerDir, nil,
		"-c", "user.name=Octogee autosave",
		"-c", "user.email="+slug+"@octogee.com",
		"commit", "-m", "autosave: converge platform instructions", "--",
	); err != nil {
		return rollback(err)
	}
	pushOnce := func(tok *giteabroker.HTTPToken) error {
		if _, pErr := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, tok, "push", canonicalRemote, "HEAD:refs/heads/main"); pErr != nil {
			return pErr
		}
		newHead, hErr := l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "rev-parse", "HEAD")
		if hErr == nil && len(newHead) >= 40 {
			_, _ = l.runIsolatedWorkspaceGit(ctx, slug, customerDir, nil, "update-ref", "refs/remotes/origin/main", newHead)
		}
		return nil
	}
	if pErr := pushOnce(token); pErr != nil {
		fresh, refreshErr := l.Gitea.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{ForceRefresh: true, RequireWrite: true})
		if refreshErr != nil || fresh == nil || fresh.RemoteBaseURL != origin || fresh.Token == token.Token {
			return rollback(pErr)
		}
		if retryErr := pushOnce(fresh); retryErr != nil {
			return rollback(retryErr)
		}
	}
	return nil
}

func parseContextFilePolicyRemovedFiles(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	policy, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("invalid contextFilePolicy: expected object")
	}
	rawFiles, exists := policy["removedFiles"]
	if !exists || rawFiles == nil {
		return nil, nil
	}

	var candidates []string
	switch v := rawFiles.(type) {
	case []any:
		candidates = make([]string, 0, len(v))
		for _, item := range v {
			name, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid contextFilePolicy.removedFiles entry: expected string")
			}
			candidates = append(candidates, name)
		}
	case []string:
		candidates = v
	default:
		return nil, errors.New("invalid contextFilePolicy.removedFiles: expected array")
	}

	out := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, name := range candidates {
		if err := validateRemovableContextFile(name); err != nil {
			return nil, err
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func validateRemovableContextFile(name string) error {
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`+"\x00") ||
		filepath.Base(name) != name ||
		filepath.Clean(name) != name {
		return fmt.Errorf("invalid context filename %q", name)
	}
	for owned := range userOwnedContextFiles {
		if strings.EqualFold(name, owned) {
			return fmt.Errorf("refusing to remove user-owned context file %q", name)
		}
	}
	if !removableContextFiles[name] {
		return fmt.Errorf("refusing to remove non-allowlisted context file %q", name)
	}
	return nil
}

func applyContextFilePolicy(customersDir, slug string, rawPolicy any, logFn func(string)) ([]string, error) {
	removedFiles, err := parseContextFilePolicyRemovedFiles(rawPolicy)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: %w", slug, err)
	}
	if len(removedFiles) == 0 {
		return nil, nil
	}
	if !identity.IsValidUsername(slug) {
		return nil, fmt.Errorf("[context-files] invalid workspace slug %q", slug)
	}
	if customersDir == "" {
		return nil, fmt.Errorf("[context-files] %s: customers directory is empty", slug)
	}

	cleanCustomers := filepath.Clean(customersDir)
	baseInfo, err := os.Lstat(cleanCustomers)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: stat customers directory: %w", slug, err)
	}
	if baseInfo.Mode()&os.ModeSymlink != 0 || !baseInfo.IsDir() {
		return nil, fmt.Errorf("[context-files] %s: refusing symlink or non-directory customers root", slug)
	}

	customerDir := filepath.Join(cleanCustomers, slug)
	dirInfo, err := os.Lstat(customerDir)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: stat customer directory: %w", slug, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, fmt.Errorf("[context-files] %s: refusing symlink or non-directory %s", slug, customerDir)
	}

	lease, err := workspacelease.Acquire(customerDir, cleanCustomers)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: acquire workspace mutation lease: %w", slug, err)
	}
	if lease == nil {
		return nil, fmt.Errorf("[context-files] %s: %w", slug, errWorkspaceMutationLeaseBusy)
	}
	defer func() { _ = lease.Release() }()

	customersRoot, err := os.OpenRoot(cleanCustomers)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: open customers root: %w", slug, err)
	}
	defer customersRoot.Close()

	beforeDir, err := customersRoot.Lstat(slug)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: stat customer directory: %w", slug, err)
	}
	if beforeDir.Mode()&os.ModeSymlink != 0 || !beforeDir.IsDir() {
		return nil, fmt.Errorf("[context-files] %s: refusing symlink or non-directory %s", slug, customerDir)
	}
	dir, err := customersRoot.OpenRoot(slug)
	if err != nil {
		return nil, fmt.Errorf("[context-files] %s: open customer directory: %w", slug, err)
	}
	defer dir.Close()

	afterDir, err := dir.Stat(".")
	if err != nil || !os.SameFile(beforeDir, afterDir) {
		return nil, fmt.Errorf("[context-files] %s: customer directory changed during open", slug)
	}

	var removed []string
	var unsafeErrs []error
	for _, name := range removedFiles {
		didRemove, err := removeConfinedRegularFile(dir, name)
		if err != nil {
			if errors.Is(err, errUnsafeContextFileTarget) {
				unsafeErrs = append(unsafeErrs, err)
				continue
			}
			return removed, fmt.Errorf("[context-files] %s: %w", slug, err)
		}
		if didRemove {
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 && logFn != nil {
		logFn(fmt.Sprintf("[context-files] %s: removed %s", slug, strings.Join(removed, ", ")))
	}
	if len(unsafeErrs) > 0 {
		return removed, fmt.Errorf("[context-files] %s: %w", slug, errors.Join(unsafeErrs...))
	}
	return removed, nil
}

func removeConfinedRegularFile(dir *os.Root, name string) (bool, error) {
	lstat, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := assertRemovableRegularFile(name, lstat); err != nil {
		return false, err
	}

	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return false, fmt.Errorf("%w: refusing symlink %q", errUnsafeContextFileTarget, name)
		}
		return false, err
	}
	defer f.Close()

	fstat, err := f.Stat()
	if err != nil {
		return false, err
	}
	if err := assertRemovableRegularFile(name, fstat); err != nil {
		return false, err
	}
	if !os.SameFile(lstat, fstat) {
		return false, fmt.Errorf("file %q changed during verification", name)
	}

	again, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := assertRemovableRegularFile(name, again); err != nil {
		return false, err
	}
	if !os.SameFile(fstat, again) {
		return false, fmt.Errorf("file %q changed before unlink", name)
	}

	if err := dir.Remove(name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func assertRemovableRegularFile(name string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing symlink %q", errUnsafeContextFileTarget, name)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: refusing directory %q", errUnsafeContextFileTarget, name)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: refusing non-regular file %q", errUnsafeContextFileTarget, name)
	}
	nlink, ok := fileNlink(info)
	if !ok || nlink != 1 {
		return fmt.Errorf("%w: refusing hardlinked file %q (nlink=%d)", errUnsafeContextFileTarget, name, nlink)
	}
	return nil
}

func fileNlink(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return uint64(st.Nlink), true
}
