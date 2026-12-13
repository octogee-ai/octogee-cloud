package heldnativeoffline

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const maxConfigBytes = 8 * 1024 * 1024

type MaintainedNativeWorkspace interface {
	StateDirectory() string
	ControlDirectory() string
	OriginalConfig() string
	OriginalOwnerAnchor() string
	StageEnvironment() map[string]string
	AssertReadOnlyOriginal(ctx context.Context) error
	AssertIsolatedRuntime(ctx context.Context) error
	ReadStage() (StageReadResult, error)
	AssertOwnerAnchorsAndRoster(value any) error
}

type OfflineWorkspaceOptions struct {
	Expected              OfflineNativeRecoveryIdentity
	FleetPublicKey        string
	MaintenancePrivateKey string
	Workspace             MaintainedNativeWorkspace
	Compose               ProjectionComposer
	AssertCurrent         func(ctx context.Context, req OfflineNativeRequest) error
	RunNative             OpenClawRunner
	NowMs                 func() int64
}

func protectedDirectory(dirPath string) (*os.File, error) {
	resolved, err := filepath.EvalSymlinks(dirPath)
	if err != nil || resolved != dirPath {
		return nil, errors.New("Held Native offline directory is not canonical")
	}
	f, err := os.OpenFile(dirPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() || info.Mode().Perm() != 0o700 {
		_ = f.Close()
		return nil, errors.New("Held Native offline directory is not private")
	}
	return f, nil
}

func readRegularFile(filePath string, maxBytes int64) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil || resolved != filePath {
		return nil, errors.New("Held Native offline input is not a canonical file")
	}
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, errors.New("Held Native offline input is not an eligible file")
	}
	return io.ReadAll(io.LimitReader(f, maxBytes+1))
}

func readStableFile(filePath string, maxBytes int64, rootTrusted bool) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil || resolved != filePath {
		return nil, errors.New("Held Native maintenance file is not canonical")
	}
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes ||
		(rootTrusted && (!ok || st.Uid != 0 || (info.Mode().Perm()&0o022) != 0)) {
		return nil, errors.New("Held Native maintenance file is not eligible")
	}
	bytes, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(bytes)) != info.Size() {
		return nil, errors.New("Held Native maintenance file size changed")
	}
	return bytes, nil
}

func writeDurableFile(filePath string, data []byte) error {
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func activateStagedConfig(stateDir string, nonce string, contents []byte) error {
	pending := filepath.Join(stateDir, "offline-config-"+nonce+".pending")
	if err := writeDurableFile(pending, contents); err != nil {
		return err
	}
	if err := os.Rename(pending, filepath.Join(stateDir, "openclaw.json")); err != nil {
		_ = os.Remove(pending)
		return err
	}
	return nil
}

func takeFileLock(control *os.File) error {
	if err := syscall.Flock(int(control.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("Held Native offline source already has an active maintenance command")
	}
	return nil
}

func stageBootEnvironment(workspace MaintainedNativeWorkspace) map[string]string {
	dir := workspace.StateDirectory()
	base := workspace.StageEnvironment()
	out := make(map[string]string, len(base)+4)
	for k, v := range base {
		out[k] = v
	}
	out["HOME"] = dir
	out["OPENCLAW_HOME"] = dir
	out["OPENCLAW_STATE_DIR"] = dir
	out["OPENCLAW_CONFIG_PATH"] = filepath.Join(dir, "openclaw.json")
	return out
}

type workspaceStageAdapter struct {
	ws  MaintainedNativeWorkspace
	env map[string]string
}

func (a *workspaceStageAdapter) Environment() map[string]string { return a.env }
func (a *workspaceStageAdapter) Read() (StageReadResult, error) { return a.ws.ReadStage() }
func (a *workspaceStageAdapter) AssertPrivateStaging(ctx context.Context) error {
	return a.ws.AssertIsolatedRuntime(ctx)
}
func (a *workspaceStageAdapter) AssertOwnerAnchorsAndRoster(value any) error {
	return a.ws.AssertOwnerAnchorsAndRoster(value)
}

func ExecuteOfflineWorkspaceActor(ctx context.Context, opts OfflineWorkspaceOptions, signed SignedEnvelope) (SignedEnvelope, error) {
	nowMs := opts.NowMs
	if nowMs == nil {
		nowMs = func() int64 { return timeNowUnixMilli() }
	}
	req, err := VerifyOfflineNativeRequest(signed.Raw, signed.Signature, opts.FleetPublicKey, opts.Expected, nowMs())
	if err != nil {
		return SignedEnvelope{}, err
	}
	ws := opts.Workspace
	assertHeld := func(c context.Context) error {
		if nowMs() > req.ExpiresAt {
			return errors.New("Held Native offline maintenance expired")
		}
		if opts.AssertCurrent != nil {
			if err := opts.AssertCurrent(c, req); err != nil {
				return err
			}
		}
		if err := ws.AssertIsolatedRuntime(c); err != nil {
			return err
		}
		return ws.AssertReadOnlyOriginal(c)
	}

	if err := assertHeld(ctx); err != nil {
		return SignedEnvelope{}, err
	}
	stage, err := protectedDirectory(ws.StateDirectory())
	if err != nil {
		return SignedEnvelope{}, err
	}
	defer stage.Close()

	control, err := protectedDirectory(ws.ControlDirectory())
	if err != nil {
		return SignedEnvelope{}, err
	}
	defer control.Close()

	stageInfo, err := stage.Stat()
	if err != nil {
		return SignedEnvelope{}, err
	}
	controlInfo, err := control.Stat()
	if err != nil {
		return SignedEnvelope{}, err
	}
	stStage, okS := stageInfo.Sys().(*syscall.Stat_t)
	stControl, okC := controlInfo.Sys().(*syscall.Stat_t)
	if okS && okC && stStage.Dev == stControl.Dev && stStage.Ino == stControl.Ino {
		return SignedEnvelope{}, errors.New("Held Native offline lock cannot share its mutable config root")
	}

	if err := takeFileLock(control); err != nil {
		return SignedEnvelope{}, err
	}
	if err := assertHeld(ctx); err != nil {
		return SignedEnvelope{}, err
	}

	restoredConfig, err := readRegularFile(ws.OriginalConfig(), maxConfigBytes)
	if err != nil {
		return SignedEnvelope{}, err
	}
	anchorBytes, err := readRegularFile(ws.OriginalOwnerAnchor(), maxConfigBytes)
	if err != nil {
		return SignedEnvelope{}, err
	}
	anchorSha256 := sha256HexBytes(anchorBytes)
	if sha256HexBytes(restoredConfig) != opts.Expected.CleanFileSha256 || anchorSha256 != opts.Expected.OwnerAnchorSha256 {
		return SignedEnvelope{}, errors.New("Held Native offline source copy differs from its authenticated retained bytes")
	}

	if err := writeDurableFile(filepath.Join(ws.ControlDirectory(), req.Nonce), []byte(req.Action)); err != nil {
		return SignedEnvelope{}, err
	}
	if err := control.Sync(); err != nil {
		return SignedEnvelope{}, err
	}

	stageConfigPath := filepath.Join(ws.StateDirectory(), "openclaw.json")
	readStageDigest := func() (string, error) {
		b, err := readRegularFile(stageConfigPath, maxConfigBytes)
		if err != nil {
			return "", err
		}
		return sha256HexBytes(b), nil
	}

	var stagedSha256 string
	if req.Action == "rollback" {
		if err := activateStagedConfig(ws.StateDirectory(), req.Nonce, restoredConfig); err != nil {
			return SignedEnvelope{}, err
		}
		restored, err := readStageDigest()
		if err != nil {
			return SignedEnvelope{}, err
		}
		if restored != req.Identity.CleanFileSha256 {
			return SignedEnvelope{}, errors.New("Held Native offline rollback did not restore exact bytes")
		}
		stagedSha256 = restored
	} else {
		if err := writeDurableFile(stageConfigPath, restoredConfig); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return SignedEnvelope{}, err
			}
			if _, readErr := readRegularFile(stageConfigPath, maxConfigBytes); readErr != nil {
				return SignedEnvelope{}, readErr
			}
		}
		adapter := &workspaceStageAdapter{
			ws:  ws,
			env: stageBootEnvironment(ws),
		}
		_, stagedSha256, _, err = ApplyHeldNativeStagedConfig(ctx, adapter, opts.Compose, assertHeld, opts.RunNative)
		if err != nil {
			return SignedEnvelope{}, err
		}
	}

	if err := stage.Sync(); err != nil {
		return SignedEnvelope{}, err
	}
	if err := assertHeld(ctx); err != nil {
		return SignedEnvelope{}, err
	}
	currentDigest, err := readStageDigest()
	if err != nil {
		return SignedEnvelope{}, err
	}
	if currentDigest != stagedSha256 {
		return SignedEnvelope{}, errors.New("Held Native staged file changed before proof")
	}
	outcome := "staged"
	if req.Action == "rollback" {
		outcome = "restored"
	}
	return SignOfflineNativeResult(OfflineNativeResult{
		Request:           req,
		Outcome:           outcome,
		FileSha256:        stagedSha256,
		OwnerAnchorSha256: anchorSha256,
	}, opts.MaintenancePrivateKey)
}
