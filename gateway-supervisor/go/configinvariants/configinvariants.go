package configinvariants

import "github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"

func Violations(config map[string]any, lookup func(string) string) ([]string, error) {
	return sysconfig.PlatformInvariantViolations(config, lookup)
}

func Reconcile(config map[string]any, lookup func(string) string) error {
	_, err := sysconfig.ReconcilePlatformInvariants(config, lookup)
	return err
}
