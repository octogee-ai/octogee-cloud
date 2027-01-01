package projectstorage

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

var uuidV4Re = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func anchoredDirectory(fd int, location string) string {
	if runtime.GOOS == "linux" {
		return fmt.Sprintf("/proc/self/fd/%d", fd)
	}
	return location
}

func openNoFollowDir(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func hasProjectState(root string, name string) (bool, error) {
	marked := false
	for _, suffix := range []string{".json", ".assets.json"} {
		_, err := os.Lstat(filepath.Join(root, ".octogee-state", name+suffix))
		if err == nil {
			marked = true
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return marked, nil
}

func removeEmptyGitPlaceholder(gitPath string) (bool, error) {
	gitDir, err := openNoFollowDir(gitPath)
	if err != nil {
		if errors.Is(err, syscall.ENOTDIR) {
			info, statErr := os.Lstat(gitPath)
			if statErr != nil {
				return false, statErr
			}
			if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
				return false, err
			}
			return false, nil
		}
		return false, err
	}
	defer gitDir.Close()

	entries, err := os.ReadDir(anchoredDirectory(int(gitDir.Fd()), gitPath))
	runtime.KeepAlive(gitDir)
	if err != nil {
		return false, err
	}
	if len(entries) > 0 {
		return false, nil
	}
	if err := syscall.Rmdir(gitPath); err != nil {
		return false, &os.PathError{Op: "rmdir", Path: gitPath, Err: err}
	}
	return true, nil
}

func removeEmptyProjectPlaceholder(root string, name string) error {
	location := root + "/" + name
	projectDir, err := openNoFollowDir(location)
	if err != nil {
		return err
	}
	defer projectDir.Close()

	marked, err := hasProjectState(root, name)
	if err != nil {
		return err
	}
	if marked {
		return nil
	}
	projectRoot := anchoredDirectory(int(projectDir.Fd()), location)
	contents, err := os.ReadDir(projectRoot)
	if err != nil {
		runtime.KeepAlive(projectDir)
		return err
	}
	if len(contents) == 1 && contents[0].Name() == ".git" {
		removed, err := removeEmptyGitPlaceholder(projectRoot + "/.git")
		runtime.KeepAlive(projectDir)
		if err != nil || !removed {
			return err
		}
	} else if len(contents) > 0 {
		runtime.KeepAlive(projectDir)
		return nil
	}
	runtime.KeepAlive(projectDir)
	if err := syscall.Rmdir(location); err != nil {
		return &os.PathError{Op: "rmdir", Path: location, Err: err}
	}
	return nil
}

func RemoveEmptyProjectPlaceholders(projects string) error {
	parent, err := openNoFollowDir(projects)
	if err != nil {
		return err
	}
	defer parent.Close()

	root := anchoredDirectory(int(parent.Fd()), projects)
	entries, err := os.ReadDir(root)
	if err != nil {
		runtime.KeepAlive(parent)
		return err
	}
	for _, entry := range entries {
		if identity.IsValidProjectID(entry.Name()) {
			if err := removeEmptyProjectPlaceholder(root, entry.Name()); err != nil {
				runtime.KeepAlive(parent)
				return err
			}
		}
	}
	runtime.KeepAlive(parent)
	return nil
}

func CleanUserProjectPlaceholders(openclawDir string, slug string) error {
	if !identity.IsValidUsername(slug) || !filepath.IsAbs(openclawDir) {
		return errors.New("invalid project storage owner/root")
	}
	var handles []*os.File
	defer func() {
		for i := len(handles) - 1; i >= 0; i-- {
			_ = handles[i].Close()
		}
	}()

	location := openclawDir
	for _, segment := range []string{"", "customers", slug, "projects"} {
		if segment != "" {
			location = location + "/" + segment
		}
		handle, err := openNoFollowDir(location)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		handles = append(handles, handle)
		location = anchoredDirectory(int(handle.Fd()), location)
	}
	err := RemoveEmptyProjectPlaceholders(location + "/.")
	runtime.KeepAlive(handles)
	return err
}

func RunCleanPlaceholdersWithEnv(lookup func(string) string) int {
	if lookup == nil {
		lookup = os.Getenv
	}
	logger := servicelogger.New("user-project-cleanup")
	if !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		logger.Error("User project cleanup failed: project cleanup requires an isolated runtime")
		return 1
	}
	openclawDir := lookup("OPENCLAW_DIR")
	if openclawDir == "" {
		openclawDir = identity.DefaultOpenClawDir
	}
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil {
		logger.Error(fmt.Sprintf("User project cleanup failed: %s", err.Error()))
		return 1
	}
	if err := CleanUserProjectPlaceholders(openclawDir, slug); err != nil {
		logger.Error(fmt.Sprintf("User project cleanup failed: %s", err.Error()))
		return 1
	}
	return 0
}

func RunCleanPlaceholders(_ []string) int {
	return RunCleanPlaceholdersWithEnv(os.Getenv)
}

type storageState struct {
	Version            int    `json:"version"`
	Slug               string `json:"slug"`
	Status             string `json:"status"`
	Generation         string `json:"generation"`
	PreviousGeneration string `json:"previousGeneration,omitempty"`
	RefreshMetadata    *bool  `json:"refreshMetadata,omitempty"`
}

func assertProjectMount(home string, projects string) error {
	homeStat, err := os.Lstat(home)
	if err != nil {
		return err
	}
	projectStat, err := os.Lstat(projects)
	if err != nil {
		return err
	}
	if !homeStat.IsDir() || !projectStat.IsDir() {
		return errors.New("projects require a separate filesystem from home")
	}
	hSys, hOk := homeStat.Sys().(*syscall.Stat_t)
	pSys, pOk := projectStat.Sys().(*syscall.Stat_t)
	if !hOk || !pOk || uint64(hSys.Dev) == uint64(pSys.Dev) {
		return errors.New("projects require a separate filesystem from home")
	}
	return nil
}

func assertUninitializedMount(projects string) error {
	entries, err := os.ReadDir(projects)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != "lost+found" || !entry.IsDir() {
			return errors.New("uninitialized project mount contains existing work")
		}
	}
	return nil
}

func assertStorageState(raw []byte, slug string) (*storageState, error) {
	if raw == nil {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("project mount owner/state differs")
	}
	ver, ok := m["version"].(float64)
	if !ok || ver != 2 {
		return nil, errors.New("project mount owner/state differs")
	}
	sSlug, ok := m["slug"].(string)
	if !ok || sSlug != slug {
		return nil, errors.New("project mount owner/state differs")
	}
	status, ok := m["status"].(string)
	if !ok || (status != "preparing" && status != "ready") {
		return nil, errors.New("project mount owner/state differs")
	}
	gen, ok := m["generation"].(string)
	if !ok || !uuidV4Re.MatchString(gen) {
		return nil, errors.New("project mount owner/state differs")
	}
	var prevGen string
	if rawPrev, exists := m["previousGeneration"]; exists {
		p, ok := rawPrev.(string)
		if !ok || !uuidV4Re.MatchString(p) {
			return nil, errors.New("project mount owner/state differs")
		}
		prevGen = p
	}
	var refreshMeta *bool
	if rawRef, exists := m["refreshMetadata"]; exists {
		b, ok := rawRef.(bool)
		if !ok {
			return nil, errors.New("project mount owner/state differs")
		}
		refreshMeta = &b
	}
	return &storageState{
		Version:            2,
		Slug:               sSlug,
		Status:             status,
		Generation:         gen,
		PreviousGeneration: prevGen,
		RefreshMetadata:    refreshMeta,
	}, nil
}

func writeStorageState(marker string, state *storageState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	next := marker + ".next"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	return os.Rename(next, marker)
}

func clearProjectReadiness(projects string) error {
	state := filepath.Join(projects, ".octogee-state")
	info, err := os.Lstat(state)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return errors.New("project restore state is not a directory")
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".json") && identity.IsValidProjectID(strings.TrimSuffix(name, ".json")) {
			if err := os.Remove(filepath.Join(state, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func loadAndDeleteAppliedFingerprint(fingerprintFile, slug string) error {
	raw, err := os.ReadFile(fingerprintFile)
	if err != nil {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return nil
	}
	clean := make(map[string]string)
	hadSlug := false
	for k, v := range parsed {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		if k == slug {
			hadSlug = true
			continue
		}
		clean[k] = s
	}
	if !hadSlug {
		return nil
	}
	data, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	return atomicfile.ReplaceFileAtomically(fingerprintFile, data, 0o600)
}

func readHomeGeneration(marker string) (string, bool, error) {
	raw, err := os.ReadFile(marker)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false, err
	}
	generation, _ := value.(string)
	return generation, true, nil
}

func retainPreviousWorkingSet(projects, destination, generation string) error {
	retained := filepath.Join(projects, ".octogee-retained", generation)
	if err := os.MkdirAll(filepath.Dir(retained), 0o755); err != nil {
		return err
	}
	info, err := os.Lstat(retained)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(destination, retained); err != nil {
			return err
		}
	} else if !info.IsDir() {
		return errors.New("retained project working set is not a directory")
	}
	return os.MkdirAll(destination, 0o755)
}

func retainProjectMetadata(home, slug, generation string) error {
	source := filepath.Join(home, ".openclaw/git-metadata", slug, "projects")
	info, err := os.Lstat(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return errors.New("project Git metadata is not a directory")
	}
	retained := filepath.Join(home, ".openclaw/project-storage-history", slug, generation)
	if err := os.MkdirAll(filepath.Dir(retained), 0o755); err != nil {
		return err
	}
	return os.Rename(source, retained)
}

func copyTreePreserve(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	if info.IsDir() {
		if err := os.Mkdir(dst, info.Mode().Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyTreePreserve(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
				return err
			}
		}
		return os.Chtimes(dst, info.ModTime(), info.ModTime())
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

func importProjectTree(source, destination, projects string) error {
	installed := false
	if info, err := os.Lstat(destination); err == nil {
		installed = info.IsDir()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if installed {
		return nil
	}
	staging := filepath.Join(projects, ".octogee-import")
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := copyTreePreserve(source, staging); err != nil {
		return err
	}
	return os.Rename(staging, destination)
}

func preserveHomeProjects(source, preserved string) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(preserved), 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(preserved); err == nil {
		return errors.New("project home import already exists; both copies retained")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(source, preserved); err != nil {
		return err
	}
	return os.Mkdir(source, 0o755)
}

func PrepareUserProjectStorage(home, projects, slug string, checkMount func(string, string) error) error {
	if !identity.IsValidUsername(slug) {
		return errors.New("invalid project storage owner")
	}
	if checkMount == nil {
		checkMount = assertProjectMount
	}
	if err := checkMount(home, projects); err != nil {
		return err
	}
	source := filepath.Join(home, ".openclaw/customers", slug, "projects")
	destination := filepath.Join(projects, "projects")
	marker := filepath.Join(projects, ".octogee-storage.json")
	homeMarker := filepath.Join(home, ".openclaw/project-storage", slug+".json")
	preserved := filepath.Join(home, ".openclaw/project-imports", slug)

	var rawMarker []byte
	if b, err := os.ReadFile(marker); err == nil {
		rawMarker = b
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	state, err := assertStorageState(rawMarker, slug)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(source, 0o755); err != nil {
		return err
	}
	srcInfo, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !srcInfo.IsDir() {
		return errors.New("home projects are not a directory")
	}
	if err := loadAndDeleteAppliedFingerprint(filepath.Join(home, ".openclaw/applied-fingerprints.json"), slug); err != nil {
		return err
	}

	if state != nil && state.Status == "ready" {
		dstInfo, err := os.Lstat(destination)
		if err != nil {
			return err
		}
		if !dstInfo.IsDir() {
			return errors.New("project mount is not a directory")
		}
		hg, hasHg, err := readHomeGeneration(homeMarker)
		if err != nil {
			return err
		}
		if hasHg && hg == state.Generation {
			if err := RemoveEmptyProjectPlaceholders(destination); err != nil {
				return err
			}
			return clearProjectReadiness(destination)
		}
		newGen, err := newUUIDv4()
		if err != nil {
			return err
		}
		refresh := true
		state = &storageState{
			Version:            2,
			Slug:               slug,
			Status:             "preparing",
			Generation:         newGen,
			PreviousGeneration: state.Generation,
			RefreshMetadata:    &refresh,
		}
		if err := writeStorageState(marker, state); err != nil {
			return err
		}
	}

	if state == nil {
		if err := assertUninitializedMount(projects); err != nil {
			return err
		}
		_, hasHg, err := readHomeGeneration(homeMarker)
		if err != nil {
			return err
		}
		newGen, err := newUUIDv4()
		if err != nil {
			return err
		}
		refresh := hasHg
		state = &storageState{
			Version:         2,
			Slug:            slug,
			Status:          "preparing",
			Generation:      newGen,
			RefreshMetadata: &refresh,
		}
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, wErr := f.Write(data)
		cErr := f.Close()
		if wErr != nil {
			return wErr
		}
		if cErr != nil {
			return cErr
		}
	}

	if state.PreviousGeneration != "" {
		if err := retainPreviousWorkingSet(projects, destination, state.PreviousGeneration); err != nil {
			return err
		}
	} else {
		if err := importProjectTree(source, destination, projects); err != nil {
			return err
		}
		if err := preserveHomeProjects(source, preserved); err != nil {
			return err
		}
	}

	if err := RemoveEmptyProjectPlaceholders(destination); err != nil {
		return err
	}
	if state.RefreshMetadata != nil && *state.RefreshMetadata {
		if err := retainProjectMetadata(home, slug, state.Generation); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(homeMarker), 0o755); err != nil {
		return err
	}
	genBytes, err := json.Marshal(state.Generation)
	if err != nil {
		return err
	}
	if err := os.WriteFile(homeMarker+".next", genBytes, 0o600); err != nil {
		return err
	}
	if err := os.Rename(homeMarker+".next", homeMarker); err != nil {
		return err
	}
	if err := writeStorageState(marker, &storageState{
		Version:    2,
		Slug:       slug,
		Status:     "ready",
		Generation: state.Generation,
	}); err != nil {
		return err
	}
	return clearProjectReadiness(destination)
}

func RunPrepareProjectStorage(_ []string) int {
	slug, err := identity.UserClaimSlug(func(key string) string {
		switch key {
		case "OPENCLAW_DIR":
			return "/home/node/.openclaw"
		case "GATEWAY_ID":
			return os.Getenv("GATEWAY_ID")
		default:
			return ""
		}
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if slug == "" {
		fmt.Fprintln(os.Stderr, "project storage preparation requires the user claim the VM agent writes before init")
		return 1
	}
	if err := PrepareUserProjectStorage("/home/node", "/work/materialized", slug, nil); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}
