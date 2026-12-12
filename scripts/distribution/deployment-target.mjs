// Resolve through the core package itself, including during a filtered install
// before any dependencies have been installed at the product root.
import { createRequire } from 'node:module';

const core = createRequire(new URL('../../core/package.json', import.meta.url));
const args = process.argv.slice(2);
try {
  const resolver = core('@octogee/core/resolve-deployment-target');
  if (args[0] === '--helm') {
    const { renderDeploymentTargetHelmValues } = core('@octogee/core/render-deployment-target-helm-values');
    const { requireHostedDeploymentSettings } = core('@octogee/core/deployment-environment');
    const target = resolver.resolveDeploymentTargetArguments(args.slice(1));
    process.stdout.write(renderDeploymentTargetHelmValues(requireHostedDeploymentSettings(target)));
  } else if (args.length !== 1 || args[0] !== '--check') {
    process.stdout.write(resolver.runDeploymentTargetResolver(args));
  }
} catch (error) {
  process.stderr.write((error instanceof Error ? error.message : String(error)) + '\n');
  process.exitCode = 1;
}
