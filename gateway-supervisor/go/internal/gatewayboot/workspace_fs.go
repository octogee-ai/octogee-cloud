package gatewayboot

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const defaultGitSSHHost = "octogee-gitea-ssh.octogee.svc.cluster.local"

var (
	validSlugRe           = regexp.MustCompile(`^[a-z0-9-]+$`)
	workspaceSubdirs      = []string{"customers", "identity", "secrets", "agents"}
	canonicalRuntimeRoots = []string{"npm", "extensions"}
)

func EnsureWorkspaceStructure(deps *BootDeps, openclawDir string) (string, error) {
	if err := deps.FS.Mkdir(openclawDir); err != nil {
		return "", err
	}
	if err := deps.FS.Chmod(openclawDir, 0o700); err != nil {
		return "", err
	}
	for _, subdir := range workspaceSubdirs {
		if err := deps.FS.Mkdir(filepath.Join(openclawDir, subdir)); err != nil {
			return "", err
		}
	}

	mmSecretsPath := filepath.Join(openclawDir, "secrets", "mattermost-accounts.json")
	if !deps.FS.IsFile(mmSecretsPath) {
		if err := deps.FS.WriteFile(mmSecretsPath, "{}\n", 0o600); err != nil {
			return "", err
		}
	}
	if err := deps.FS.Chmod(mmSecretsPath, 0o600); err != nil {
		return "", err
	}

	gatewayID := deps.Env["GATEWAY_ID"]
	if gatewayID == "" {
		deps.Stderr("GATEWAY_ID env var is required (set via Helm values.env.gatewayId)\n")
		return "", &BootExitError{ExitCode: 1}
	}
	deps.Env["GATEWAY_ID"] = gatewayID
	return gatewayID, nil
}

func WriteGiteaSshConfig(deps *BootDeps, gatewayClass GatewayClass, openclawDir string, builderSlug string) error {
	gitSSHHost := deps.Env["GIT_SSH_HOST"]
	if gitSSHHost == "" {
		gitSSHHost = defaultGitSSHHost
	}
	if gatewayClass == GatewayClassIsolated && !validSlugRe.MatchString(builderSlug) {
		deps.Log("FATAL: a valid user slug is required for user SSH")
		return &BootExitError{ExitCode: 1}
	}

	sshDir := filepath.Join(deps.Paths.HomeDir, ".ssh")
	if err := deps.FS.Mkdir(sshDir); err != nil {
		return err
	}

	lines := []string{
		"Host gitea",
		"  HostName " + gitSSHHost,
		"  Port 2222",
		"  User git",
		"  StrictHostKeyChecking no",
		"  UserKnownHostsFile /dev/null",
		"  LogLevel ERROR",
	}
	if gatewayClass == GatewayClassIsolated {
		lines = append(lines,
			fmt.Sprintf("  IdentityFile %s/customer-keys/%s/id_ed25519", openclawDir, builderSlug),
			"  IdentitiesOnly yes",
		)
	}

	sshConfigPath := filepath.Join(sshDir, "config")
	if err := deps.FS.WriteFile(sshConfigPath, strings.Join(lines, "\n")+"\n", 0o600); err != nil {
		return err
	}
	if err := deps.FS.Chmod(sshConfigPath, 0o600); err != nil {
		return err
	}
	deps.Log(fmt.Sprintf("SSH config written for Gitea (host: %s, class: %s)", gitSSHHost, gatewayClass))
	return nil
}

func ensureGitExcludeEntry(fsAPI BootFS, configDir string, runtimeName string) error {
	excludePath := filepath.Join(configDir, ".git", "info", "exclude")
	entry := "/" + runtimeName
	if fsAPI.IsFile(excludePath) {
		existing, err := fsAPI.ReadFile(excludePath)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(existing, "\n") {
			if line == entry {
				return nil
			}
		}
	}
	return fsAPI.AppendFile(excludePath, entry+"\n")
}

func checkTrackedRuntimeRootConflict(deps *BootDeps, configDir string, runtimeName string) error {
	res, err := deps.Spawn.Run(deps.Paths.GitBinary, []string{"-C", configDir, "ls-files", "--", runtimeName, runtimeName + "/**"}, SpawnRunOptions{
		Env:           cloneEnv(deps.Env),
		CaptureStdout: true,
	})
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.Stdout) != "" {
		deps.Log("FATAL: tracked system_config path conflicts with OpenClaw runtime root: " + runtimeName)
		return &BootExitError{ExitCode: 1}
	}
	return nil
}

func PrepareCanonicalPluginRoots(deps *BootDeps, gatewayClass GatewayClass, openclawDir string, openclawConfigPath string, durableRebuildHeld bool) error {
	if gatewayClass == GatewayClassShared {
		return nil
	}
	configDir := filepath.Dir(openclawConfigPath)
	if configDir == openclawDir {
		return nil
	}

	unversionedHeldConfig := durableRebuildHeld && deps.FS.Lstat(filepath.Join(configDir, ".git")) == nil
	quarantineDir := ""
	for _, runtimeName := range canonicalRuntimeRoots {
		runtimeRoot := filepath.Join(configDir, runtimeName)
		if gatewayClass == GatewayClassIsolated && !unversionedHeldConfig {
			if err := checkTrackedRuntimeRootConflict(deps, configDir, runtimeName); err != nil {
				return err
			}
			if err := ensureGitExcludeEntry(deps.FS, configDir, runtimeName); err != nil {
				return err
			}
		}

		stat := deps.FS.Lstat(runtimeRoot)
		if stat != nil && stat.IsSymbolicLink {
			target, err := deps.FS.Readlink(runtimeRoot)
			if err != nil {
				return err
			}
			if target != filepath.Join(openclawDir, runtimeName) {
				deps.Log("FATAL: unrecognized system_config runtime alias: " + runtimeName)
				return &BootExitError{ExitCode: 1}
			}
			if err := deps.FS.Unlink(runtimeRoot); err != nil {
				return err
			}
		} else if stat != nil {
			if quarantineDir == "" {
				tmpBase := deps.Env["TMPDIR"]
				if tmpBase == "" {
					tmpBase = os.TempDir()
				}
				qd, err := deps.FS.Mkdtemp(tmpBase, "openclaw-system-config.")
				if err != nil {
					return err
				}
				quarantineDir = qd
			}
			if err := deps.FS.Rename(runtimeRoot, filepath.Join(quarantineDir, runtimeName)); err != nil {
				return err
			}
			deps.Log("Existing system_config runtime root quarantined: " + runtimeName)
		}
	}
	deps.Log("Config-adjacent plugin aliases retired")
	return nil
}

func replaceWithSymlink(fsAPI BootFS, source string, destination string) error {
	existing := fsAPI.Lstat(destination)
	if existing != nil && existing.IsSymbolicLink {
		target, err := fsAPI.Readlink(destination)
		if err == nil && target == source {
			return nil
		}
		if err := fsAPI.Unlink(destination); err != nil {
			return err
		}
	} else if existing != nil {
		if err := fsAPI.RmAll(destination); err != nil {
			return err
		}
	}
	return fsAPI.Symlink(source, destination)
}

func ProjectImagePlugins(deps *BootDeps, openclawDir string) error {
	if deps.FS.IsDirectory(deps.Paths.ImageExtensionsDir) {
		if err := replaceWithSymlink(deps.FS, deps.Paths.ImageExtensionsDir, filepath.Join(openclawDir, "extensions")); err != nil {
			return err
		}
		deps.Log("Plugin extensions projected from image")
	}

	if deps.FS.IsDirectory(deps.Paths.RuntimeDepsNpmDir) {
		if err := replaceWithSymlink(deps.FS, deps.Paths.RuntimeDepsNpmDir, filepath.Join(openclawDir, "npm")); err != nil {
			return err
		}
		deps.Log("OpenClaw runtime plugins projected from /opt/openclaw-runtime-deps/npm")
		return nil
	}

	deps.Log("FATAL: /opt/openclaw-runtime-deps absent — required runtime plugins unavailable")
	return &BootExitError{ExitCode: 1}
}
