package sysconfig

import (
	"errors"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

var errUnacceptedHead = errors.New("Builder handoff requires the accepted system config revision")

// EnsureBuilderHandoffSystemConfigCommit compares local HEAD to the
// canonical remote. On an empty remote only an exact committed standby seed
// may be published. Neither a dirty projection nor a competing writer can
// become the accepted revision through this operation.
func EnsureBuilderHandoffSystemConfigCommit(slug string, opts RestoreOptions) (string, error) {
	lookup := resolveEnvLookup(opts.LookupEnv)
	if !identity.IsValidUsername(slug) || !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		return "", errUnacceptedHead
	}
	root := opts.OpenClawDir
	if root == "" {
		root = OpenClawDir(lookup)
	}
	claim, err := identity.UserClaimSlug(lookup)
	if err != nil || claim != slug || root != OpenClawDir(lookup) {
		return "", errUnacceptedHead
	}
	repo := SystemConfigDir(root)
	remote := remoteURLForSlug(slug, lookup)
	if remote == "" {
		return "", errUnacceptedHead
	}
	broker := opts.Broker
	if broker == nil {
		broker = giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	}
	git := systemConfigGitRunner(slug, broker, lookup, opts.Log, opts.GitExec)
	read := func() (string, bool) { return git(root, []string{"ls-remote", remote, MainRef}, "") }
	out, ok := read()
	if ok && out == "" {
		projected, err := sysconfiglease.IsSystemConfigRuntimeProjection(root, slug)
		if err != nil || !projected {
			return "", errUnacceptedHead
		}
		seed := readInitialSystemConfigSeed(repo, git)
		template := opts.TemplatePath
		if template == "" {
			template = DefaultSystemConfigTemplatePath(lookup)
		}
		if seed == "" || !retainedSeedFilesMatch(repo, template, seed, lookup) {
			return "", errUnacceptedHead
		}
		// Read back even after a lost push response or a concurrent push.
		git(repo, []string{"push", "--force-with-lease=" + MainRef + ":", remote, seed + ":" + MainRef}, "")
		out, ok = read()
	}
	accepted := remoteHeadFromLsRemote(out, ok)
	local, ok := git(repo, []string{"rev-parse", "HEAD"}, "")
	if !ok || accepted == "" || accepted != local {
		return "", errUnacceptedHead
	}
	return accepted, nil
}

// ReadAcceptedUserConfig deliberately reads the committed file. The working
// projection keeps all side effects disabled until assignment cutover.
func ReadAcceptedUserConfig(root string, lookup func(string) string) (map[string]any, error) {
	data, ok := DefaultReadSystemConfigCommitBlob(SystemConfigDir(root), "HEAD", OpenClawConfigFilename)
	if !ok {
		return nil, errUnacceptedHead
	}
	config := readTrackedConfigObject(string(data))
	if config == nil {
		return nil, errUnacceptedHead
	}
	if _, err := ReconcilePlatformInvariants(config, lookup); err != nil {
		return nil, err
	}
	return config, nil
}
