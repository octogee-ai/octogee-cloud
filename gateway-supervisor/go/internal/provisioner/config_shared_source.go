package provisioner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/openclawboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

func (p configPreflight) mountedSharedSource() bool {
	m := p.m
	l := m.Lifecycle
	return l != nil && !l.Isolated && l.GatewayClass == "shared" && l.BuilderSlug == "" &&
		strings.HasPrefix(m.GatewayID, "shared-") && l.GatewayID == m.GatewayID && l.RPC != nil &&
		p.pod != "" && p.input["sourcePodUid"] == p.pod && m.LookupEnv("POD_UID") == p.pod &&
		l.LookupEnv != nil && l.LookupEnv("POD_UID") == p.pod && l.sharedUnmountRoot() == p.dir &&
		m.Runtime != nil && l.Runtime == m.Runtime && slices.Contains(m.Runtime.MountedUsers(), p.slug)
}

// Before Fleet quiesces the source, attest that eraseShared can record its
// durable receipt. Don't create a directory or a receipt during preflight.
func (p configPreflight) attestSharedSource() (map[string]any, error) {
	if !p.mountedSharedSource() {
		return nil, errPreflight
	}
	build, err := p.installed(openclawboot.PlatformOpenClawBinary)
	if err != nil || build != p.build {
		return nil, errPreflight
	}
	dir := filepath.Join(p.dir, sharedReceiptDir)
	if err := runtimerestore.AssertUserStorePath(p.dir, dir); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		dir = p.dir
		info, err = os.Lstat(dir)
	}
	const writeAndSearch = 0x2 | 0x1 // POSIX W_OK | X_OK
	if err != nil || !info.IsDir() || syscall.Access(dir, writeAndSearch) != nil || !p.mountedSharedSource() {
		return nil, errPreflight
	}
	return map[string]any{"sourcePodUid": p.pod, "sourceOpenClawSourceSha": build, "durableExclusionReceipts": true}, nil
}
