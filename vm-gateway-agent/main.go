package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type osAgentFs struct{}

func (osAgentFs) Mkdir(path string) error {
	return os.MkdirAll(path, 0o755)
}

func (osAgentFs) WriteFile(path, content string, mode os.FileMode) error {
	return os.WriteFile(path, []byte(content), mode)
}

func (osAgentFs) ReadFile(path string) (*string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	s := string(raw)
	return &s, nil
}

func (osAgentFs) ReadDir(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, nil
}

func (osAgentFs) Lstat(path string) (os.FileInfo, error) {
	return os.Lstat(path)
}

func (osAgentFs) Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (osAgentFs) RemoveAll(path string) error {
	return os.RemoveAll(path)
}

func (osAgentFs) Chown(path string, uid, gid int) error {
	return os.Chown(path, uid, gid)
}

func (osAgentFs) Chmod(path string, mode os.FileMode) error {
	return os.Chmod(path, mode)
}

func (osAgentFs) Rename(oldPath, newPath string) error {
	return os.Rename(oldPath, newPath)
}

func (osAgentFs) DiskUsage(path string) (GatewayVmDiskSample, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return GatewayVmDiskSample{}, err
	}
	return GatewayVmDiskSample{
		SizeBytes: int64(st.Blocks) * int64(st.Bsize),
		FreeBytes: int64(st.Bavail) * int64(st.Bsize),
	}, nil
}

func requireEnv(name string) string {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		fmt.Fprintf(os.Stderr, "%s is required\n", name)
		os.Exit(1)
	}
	return v
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--migrate-scratch" {
		if err := RunScratchMigrationCLI(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "migrate-scratch: %v\n", err)
			os.Exit(1)
		}
		return
	}
	runtimeLogger := CreateServiceLogger("vm-gateway-agent")
	stateRoot := strings.TrimSpace(os.Getenv("VM_STATE_ROOT"))
	if stateRoot == "" {
		stateRoot = "/srv/octogee"
	}
	dockerSocket := strings.TrimSpace(os.Getenv("DOCKER_SOCKET"))
	if dockerSocket == "" {
		dockerSocket = "/var/run/docker.sock"
	}
	creds, err := ParseRegistryCredentials(os.Getenv("OCTOGEE_REGISTRY_CREDENTIALS"))
	if err != nil {
		runtimeLogger.Fatal(err.Error())
		os.Exit(1)
	}
	intervalMs := int64(30_000)
	if raw := strings.TrimSpace(os.Getenv("VM_AGENT_INTERVAL_MS")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			runtimeLogger.Fatal("invalid VM_AGENT_INTERVAL_MS: " + raw)
			os.Exit(1)
		}
		intervalMs = parsed
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	httpTransport := http.DefaultTransport.(*http.Transport).Clone()
	httpTransport.MaxIdleConnsPerHost = 32
	httpTransport.IdleConnTimeout = 90 * time.Second

	deps := &VmAgentDeps{
		CheckOpenShell: checkLocalOpenShell,
		GatewayID:      requireEnv("GATEWAY_ID"),
		APIUrl:         strings.TrimRight(requireEnv("OCTOGEE_API_URL"), "/"),
		StateRoot:      stateRoot,
		Engine:         CreateDockerEngine(dockerSocket),
		HoldOpenClaw: func(holdCtx context.Context, openclawDir string) error {
			return HoldNormalOpenClaw(holdCtx, openclawDir)
		},
		Metadata:            CreateMetadataClient(),
		HTTPClient:          &http.Client{Transport: httpTransport},
		RegistryCredentials: creds,
		Fs:                  osAgentFs{},
		Home: HomeBundle{
			Shell:   DefaultHomeShell,
			Fs:      CreateHomeFs(stateRoot),
			Desktop: CreateDesktopControl(),
		},
		Now:                     func() int64 { return time.Now().UnixMilli() },
		Log:                     runtimeLogger.Info,
		LogError:                runtimeLogger.Error,
		SudoModeFile:            defaultSudoModeFile,
		BuilderIdentityFile:     defaultBuilderIdentityFile,
		DesktopVNCAuthSourceDir: GatewayDesktopRuntimeDir + "/octogee-openclaw-vnc",
		DesktopVNCAuthTargetDir: GatewayMirroredDesktopAuthDir,
	}

	RunVmGatewayAgent(ctx, deps, RunAgentOptions{
		Interval: time.Duration(intervalMs) * time.Millisecond,
	})
}
