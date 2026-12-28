import { spawnSync } from 'node:child_process';
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';

const repoRoot = path.resolve(__dirname, '../..');
const buildScript = path.join(repoRoot, 'desktop/image/build.sh');
const fingerprintScript = path.join(repoRoot, 'desktop/image/base-fingerprint.py');
const registry = 'us-central1-docker.pkg.dev/octogee/octogee';
const gatewayImage = `${registry}/octogee-gateway-builder@sha256:${'a'.repeat(64)}`;
const edgeImage = `${registry}/gateway-edge@sha256:${'b'.repeat(64)}`;

const tempDirs: string[] = [];
afterEach(() => {
  for (const dir of tempDirs.splice(0)) rmSync(dir, { recursive: true, force: true });
});

function expectedBaseFingerprint(): string {
  const result = spawnSync(
    'bash',
    [
      '-c',
      `set -euo pipefail
repo_root="$1"
fingerprint_script="$2"
payload="$(mktemp -d)"
trap 'rm -rf "$payload"' EXIT
cp "$repo_root/desktop/image/pipeline.sh" "$repo_root/desktop/image/customize.sh" "$repo_root/desktop/image/registry.sh" "$payload/"
cp -R "$repo_root/desktop/image/cidata" "$repo_root/desktop/image/rootfs" "$payload/"
cp -R "$repo_root/desktop/rootfs" "$payload/desktop-rootfs"
# The helper ships even when the service is disabled. Include the binary's
# actual bytes and mode in the independently assembled cache fixture.
(cd "$repo_root/desktop/image/openshell-quota" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOWORK=off go build -trimpath -buildvcs=false -o "$payload/rootfs/usr/local/bin/octo-openshell-quota" .)
test -x "$payload/rootfs/usr/local/bin/octo-openshell-quota"
python3 "$fingerprint_script" "$payload" "4.6.0" "84fcde71310d0e121099653788a5e36f7d46658fcbfbb94fa7fbf4462f1b1c55" "40"`,
      'expected-base-fingerprint',
      repoRoot,
      fingerprintScript,
    ],
    { encoding: 'utf8' },
  );
  expect(result.status, result.stderr).toBe(0);
  return result.stdout.trim();
}

interface RunOptions {
  baseStatus?: 'absent' | 'ready' | 'pending' | 'mismatched';
  baseCreateRace?: 'none' | 'already-exists-ready' | 'hard-fail';
  extraArgs?: string[];
  registry?: string;
  versionRef?: string;
  envOverrides?: Record<string, string>;
}

function runBuild(options: RunOptions) {
  const buildRegistry = options.registry ?? registry;
  const dir = mkdtempSync(path.join(tmpdir(), 'desktop-base-cache-'));
  tempDirs.push(dir);
  const gcloudLog = path.join(dir, 'gcloud.log');
  const sshKey = path.join(dir, 'key');
  const fp = expectedBaseFingerprint();
  writeFileSync(sshKey, 'private');
  writeFileSync(`${sshKey}.pub`, 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest test@example');
  writeFileSync(gcloudLog, '');
  writeFileSync(path.join(dir, 'base-fp'), fp);

  const gcloud = path.join(dir, 'gcloud');
  writeFileSync(
    gcloud,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >> "${gcloudLog}"
if [[ "$*" == *"storage ls"* ]]; then exit 0; fi
if [[ "$*" == *"compute images describe octogee-computer-base-"* ]]; then
  fp="$(cat "${dir}/base-fp")"
  if [[ -f "${dir}/base-created" ]]; then
    printf 'READY\\t%s\\t%s\\n' "\${fp:0:32}" "\${fp:32:32}"
    exit 0
  fi
  case "${options.baseStatus ?? 'absent'}" in
    ready)
      printf 'READY\\t%s\\t%s\\n' "\${fp:0:32}" "\${fp:32:32}"
      exit 0
      ;;
    pending)
      printf 'PENDING\\t%s\\t%s\\n' "\${fp:0:32}" "\${fp:32:32}"
      exit 0
      ;;
    mismatched)
      printf 'READY\\t%s\\t%s\\n' "00000000000000000000000000000000" "\${fp:32:32}"
      exit 0
      ;;
    *) exit 1 ;;
  esac
fi
if [[ "$*" == *"compute images create octogee-computer-base-"* ]]; then
  case "${options.baseCreateRace ?? 'none'}" in
    already-exists-ready)
      touch "${dir}/base-created"
      echo "ERROR: already exists" >&2
      exit 1
      ;;
    hard-fail)
      echo "ERROR: permission denied" >&2
      exit 1
      ;;
    *)
      touch "${dir}/base-created"
      echo "base READY 40"
      exit 0
      ;;
  esac
fi
if [[ "$*" == *"compute images create "* ]]; then
  echo "candidate READY 40"
  exit 0
fi
if [[ "$*" == *"compute instances describe "* ]]; then
  exit 1
fi
if [[ "$*" == *"compute ssh "* ]]; then
  if [[ "$*" == *"/root/.docker/config.json"* ]]; then cat > "${dir}/docker-config"; exit 0; fi
  if [[ "$*" == *"/etc/octogee-registry-credentials"* ]]; then cat > "${dir}/providers"; exit 0; fi
  if [[ "$*" == *"octogee-image-stage/stepup"* ]]; then tar -tf - > "${dir}/stepup-files"; cat > /dev/null; exit 0; fi
  if [[ "$*" == *"cat ~/image-build/omarchy-version"* ]]; then echo "4.6.0-1"; exit 0; fi
  if [[ "$*" == *"omarchy version"* ]]; then echo "4.6.0-1"; exit 0; fi
  if [[ "$*" == *"tail -n +"* ]]; then echo "PIPELINE_DONE"; exit 0; fi
  if [[ "$*" == *"kill -0"* ]]; then echo "done"; exit 0; fi
  exit 0
fi
if [[ "$*" == *"auth print-access-token"* ]]; then
  echo "fake-token"
  exit 0
fi
exit 0
`,
  );
  chmodSync(gcloud, 0o755);

  const result = spawnSync(
    'bash',
    [
      buildScript,
      '--candidate',
      '--base-cache',
      '--project',
      'octogee-test',
      '--zone',
      'us-central1-a',
      '--builder-name',
      'octogee-image-ci-1-1',
      '--image-name',
      'octogee-computer-candidate',
      ...(options.extraArgs ?? []),
    ],
    {
      encoding: 'utf8',
      env: {
        ...process.env,
        PATH: `${dir}:${process.env.PATH}`,
        OCTOGEE_GCE_SSH_KEY: sshKey,
        OCTOGEE_DESKTOP_REGISTRY: buildRegistry,
        OCTOGEE_DESKTOP_REGISTRY_SECRET: options.versionRef ?? '',
        OCTOGEE_DESKTOP_GATEWAY_IMAGE: gatewayImage.replace(registry, buildRegistry),
        OCTOGEE_DESKTOP_EDGE_IMAGE: edgeImage.replace(registry, buildRegistry),
        OCTOGEE_IMAGE_RUN_ID: '1-1',
        ...(options.envOverrides ?? {}),
      },
    },
  );

  const written = (name: string) => (existsSync(path.join(dir, name)) ? readFileSync(path.join(dir, name), 'utf8') : '');
  return {
    fp,
    result,
    gcloudCalls: readFileSync(gcloudLog, 'utf8').trim().split('\n').filter(Boolean),
    dockerConfig: written('docker-config'),
    providers: written('providers'),
    stepupFiles: written('stepup-files').split('\n').filter(Boolean),
  };
}

describe('desktop image two-stage base cache', () => {
  it('reuses a READY cached base image via gcloud compute ssh and skips nested virtualization', () => {
    const { fp, result, gcloudCalls, stepupFiles } = runBuild({ baseStatus: 'ready' });
    expect(result.status, result.stderr).toBe(0);
    expect(stepupFiles).toContain('usr/local/bin/octo-pam-stepup');
    expect(stepupFiles).toContain('etc/sudoers.d/octo-desktop');
    expect(gcloudCalls.some(line => line.includes('--enable-nested-virtualization'))).toBe(false);
    expect(gcloudCalls.some(line => line.includes('compute instances create octogee-image-ci-1-1') && line.includes(`--image octogee-computer-base-${fp.slice(0, 24)}`))).toBe(true);
    expect(gcloudCalls.some(line => line.includes('compute ssh octo@octogee-image-ci-1-1') && line.includes(`docker pull --quiet ${gatewayImage}`) && line.includes(`docker pull --quiet ${edgeImage}`))).toBe(true);
    expect(gcloudCalls.some(line => line.includes('compute images create octogee-computer-candidate') && line.includes('--source-disk octogee-image-ci-1-1'))).toBe(true);
  });

  it.each(['absent', 'pending', 'mismatched'] as const)(
    'rebuilds the cached base image with BASE_ONLY=1 when base is %s, then preloads from it',
    baseStatus => {
      const { fp, result, gcloudCalls } = runBuild({ baseStatus });
      expect(result.status, result.stderr).toBe(0);
      expect(gcloudCalls.some(line => line.includes('--enable-nested-virtualization') && line.includes('octogee-image-ci-1-1-base'))).toBe(true);
      expect(gcloudCalls.some(line => line.includes("BASE_ONLY='1'"))).toBe(true);
      expect(gcloudCalls.some(line => line.includes(`compute images create octogee-computer-base-${fp.slice(0, 24)}`) && line.includes(`base-a=${fp.slice(0, 32)},base-b=${fp.slice(32)}`))).toBe(true);
      expect(gcloudCalls.some(line => line.includes('compute instances delete octogee-image-ci-1-1-base'))).toBe(true);
      expect(gcloudCalls.some(line => line.includes('compute instances create octogee-image-ci-1-1') && line.includes(`--image octogee-computer-base-${fp.slice(0, 24)}`))).toBe(true);
    },
  );

  it('preloads a Google registry through the VM identity provider', () => {
    const { result, dockerConfig, providers } = runBuild({ baseStatus: 'ready' });
    expect(result.status, result.stderr).toBe(0);
    expect(dockerConfig).toBe('{"credHelpers": {"us-central1-docker.pkg.dev": "octogee"}}\n');
    expect(providers).toBe('us-central1-docker.pkg.dev google-identity\n');
  });

  it('preloads a private registry through its scoped secret-ref provider', () => {
    const versionRef = 'projects/octogee-test/secrets/registry-pull/versions/2';
    const { result, gcloudCalls, dockerConfig, providers } = runBuild({ baseStatus: 'ready', registry: 'registry.example:5000/operator', versionRef });
    expect(result.status, result.stderr).toBe(0);
    expect(dockerConfig).toBe('{"credHelpers": {"registry.example:5000": "octogee"}}\n');
    expect(providers).toBe(`registry.example:5000 secret-ref ${versionRef}\n`);
    const configWrite = gcloudCalls.findIndex(line => line.includes('/etc/octogee-registry-credentials'));
    const pull = gcloudCalls.findIndex(line => line.includes('docker pull --quiet registry.example:5000/operator/gateway-edge@sha256:'));
    expect(configWrite).toBeGreaterThan(-1);
    expect(pull).toBeGreaterThan(configWrite);
    expect(gcloudCalls.some(line => line.includes('secrets versions access'))).toBe(false);
  });

  it('preloads an unconfigured registry anonymously', () => {
    const { result, dockerConfig, providers } = runBuild({ baseStatus: 'ready', registry: 'ghcr.io/operator/images' });
    expect(result.status, result.stderr).toBe(0);
    expect(dockerConfig).toBe('{}\n');
    expect(providers).toBe('ghcr.io anonymous\n');
  });

  it('tolerates a concurrent base image creation race when the image becomes READY with matching labels', () => {
    const { result, gcloudCalls } = runBuild({ baseStatus: 'absent', baseCreateRace: 'already-exists-ready' });
    expect(result.status, result.stderr).toBe(0);
    expect(gcloudCalls.some(line => line.includes('compute images create octogee-computer-candidate'))).toBe(true);
  });

  it('cleans up the -base builder VM when base image registration fails permanently', () => {
    const { result, gcloudCalls } = runBuild({ baseStatus: 'absent', baseCreateRace: 'hard-fail' });
    expect(result.status).not.toBe(0);
    expect(gcloudCalls.at(-1)).toContain('compute instances delete octogee-image-ci-1-1-base');
  });

  it('supports --no-base-cache to run the single-stage nested build directly', () => {
    const { result, gcloudCalls } = runBuild({ baseStatus: 'ready', extraArgs: ['--no-base-cache'] });
    expect(result.status, result.stderr).toBe(0);
    expect(gcloudCalls.some(line => line.includes('--enable-nested-virtualization') && line.includes('compute instances create octogee-image-ci-1-1 '))).toBe(true);
    expect(gcloudCalls.some(line => line.includes("BASE_ONLY='0'"))).toBe(true);
  });

  it('keeps OCTOGEE_INSTALL_OPENSHELL=0 on the same cached base fingerprint as unset, while salting OCTOGEE_INSTALL_OPENSHELL=1', () => {
    const optOut = runBuild({ baseStatus: 'ready', envOverrides: { OCTOGEE_INSTALL_OPENSHELL: '0' } });
    expect(optOut.result.status, optOut.result.stderr).toBe(0);
    expect(optOut.gcloudCalls.some(line => line.includes('--enable-nested-virtualization'))).toBe(false);
    expect(
      optOut.gcloudCalls.some(
        line => line.includes('compute instances create octogee-image-ci-1-1') && line.includes(`--image octogee-computer-base-${optOut.fp.slice(0, 24)}`),
      ),
    ).toBe(true);

    const optIn = runBuild({ baseStatus: 'absent', envOverrides: { OCTOGEE_INSTALL_OPENSHELL: '1' } });
    expect(optIn.result.status, optIn.result.stderr).toBe(0);
    const createdBaseCall = optIn.gcloudCalls.find(line => line.includes('compute images create octogee-computer-base-'));
    expect(createdBaseCall).toBeDefined();
    expect(createdBaseCall).not.toContain(`octogee-computer-base-${optIn.fp.slice(0, 24)}`);
    expect(optIn.gcloudCalls.some(line => line.includes("OCTOGEE_INSTALL_OPENSHELL='1'"))).toBe(true);
  });
});
