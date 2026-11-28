import { spawnSync } from 'node:child_process';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';

const repoRoot = path.resolve(__dirname, '../..');
const buildScript = path.join(repoRoot, 'desktop/image/build.sh');
const registry = 'us-central1-docker.pkg.dev/octogee/octogee';
const gatewayImage = `${registry}/octogee-gateway-builder@sha256:${'a'.repeat(64)}`;
const edgeImage = `${registry}/gateway-edge@sha256:${'b'.repeat(64)}`;

const tempDirs: string[] = [];
afterEach(() => {
  for (const dir of tempDirs.splice(0)) rmSync(dir, { recursive: true, force: true });
});

function runBuild(options: { baseCached: boolean; extraArgs?: string[] }) {
  const dir = mkdtempSync(path.join(tmpdir(), 'desktop-base-cache-'));
  tempDirs.push(dir);
  const gcloudLog = path.join(dir, 'gcloud.log');
  const sshLog = path.join(dir, 'ssh.log');
  const sshKey = path.join(dir, 'key');
  writeFileSync(sshKey, 'private');
  writeFileSync(`${sshKey}.pub`, 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest test@example');
  writeFileSync(gcloudLog, '');
  writeFileSync(sshLog, '');

  const gcloud = path.join(dir, 'gcloud');
  writeFileSync(
    gcloud,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >> "${gcloudLog}"
if [[ "$*" == *"storage ls"* ]]; then exit 0; fi
if [[ "$*" == *"compute images describe octogee-computer-base-"* ]]; then
  if [[ "${options.baseCached ? '1' : '0'}" == "1" || -f "${dir}/base-created" ]]; then
    fp="$(cat "${dir}/base-fp" 2>/dev/null || echo "")"
    if [[ -n "$fp" ]]; then
      printf 'READY\\t%s\\t%s\\n' "\${fp:0:32}" "\${fp:32:32}"
      exit 0
    fi
  fi
  exit 1
fi
if [[ "$*" == *"compute images create octogee-computer-base-"* ]]; then
  touch "${dir}/base-created"
  echo "base READY 40"
  exit 0
fi
if [[ "$*" == *"compute images create "* ]]; then
  echo "candidate READY 40"
  exit 0
fi
if [[ "$*" == *"compute instances describe "* && "$*" == *"natIP"* ]]; then
  echo "203.0.113.10"
  exit 0
fi
if [[ "$*" == *"compute instances describe "* ]]; then
  exit 1
fi
if [[ "$*" == *"compute ssh "* ]]; then
  if [[ "$*" == *"cat ~/image-build/omarchy-version"* ]]; then echo "4.5.0-1"; exit 0; fi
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

  const ssh = path.join(dir, 'ssh');
  writeFileSync(
    ssh,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >> "${sshLog}"
if [[ "$*" == *"omarchy version"* ]]; then
  echo "4.5.0-1"
fi
exit 0
`,
  );
  chmodSync(ssh, 0o755);

  if (options.baseCached) {
    const fpScript = spawnSync(
      'bash',
      [
        '-c',
        `set -euo pipefail
payload="$(mktemp -d)"
trap 'rm -rf "$payload"' EXIT
cp "${repoRoot}/desktop/image/pipeline.sh" "${repoRoot}/desktop/image/customize.sh" "${repoRoot}/desktop/image/registry.sh" "$payload/"
cp -R "${repoRoot}/desktop/image/cidata" "${repoRoot}/desktop/image/rootfs" "$payload/"
cp -R "${repoRoot}/desktop/rootfs" "$payload/desktop-rootfs"
python3 - "$payload" "4.5.0" "5d6288bc57f96f6231719830457582c846a2291985201c36a9a7d1216978b00f" "40" <<'PY'
import hashlib, os, stat, sys
root, omarchy, iso_sha, disk_gb = sys.argv[1:5]
h = hashlib.sha256()
for part in (omarchy, iso_sha, disk_gb):
    h.update(part.encode()); h.update(b"\\0")
files = []
for dirpath, _, filenames in os.walk(root):
    for name in filenames:
        full = os.path.join(dirpath, name)
        rel = os.path.relpath(full, root).replace(os.sep, "/")
        files.append((rel, full))
for rel, full in sorted(files):
    mode = stat.S_IMODE(os.lstat(full).st_mode) & 0o111
    h.update(rel.encode()); h.update(b"\\0")
    h.update(str(mode).encode()); h.update(b"\\0")
    if os.path.islink(full):
        h.update(b"L"); h.update(os.readlink(full).encode())
    else:
        with open(full, "rb") as f:
            h.update(f.read())
    h.update(b"\\0")
print(h.hexdigest())
PY`,
      ],
      { encoding: 'utf8' },
    );
    expect(fpScript.status, fpScript.stderr).toBe(0);
    writeFileSync(path.join(dir, 'base-fp'), fpScript.stdout.trim());
  }

  const result = spawnSync(
    'bash',
    [
      buildScript,
      '--candidate',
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
        OCTOGEE_DESKTOP_REGISTRY: registry,
        OCTOGEE_DESKTOP_GATEWAY_IMAGE: gatewayImage,
        OCTOGEE_DESKTOP_EDGE_IMAGE: edgeImage,
        OCTOGEE_IMAGE_RUN_ID: '1-1',
      },
    },
  );

  return {
    result,
    gcloudCalls: readFileSync(gcloudLog, 'utf8').trim().split('\n').filter(Boolean),
    sshCalls: readFileSync(sshLog, 'utf8').trim().split('\n').filter(Boolean),
  };
}

describe('desktop image two-stage base cache', () => {
  it('reuses a READY cached base image and skips nested virtualization completely', () => {
    const { result, gcloudCalls, sshCalls } = runBuild({ baseCached: true });
    expect(result.status, result.stderr).toBe(0);
    expect(gcloudCalls.some(line => line.includes('--enable-nested-virtualization'))).toBe(false);
    expect(gcloudCalls.some(line => line.includes('compute instances create octogee-image-ci-1-1') && line.includes('--image octogee-computer-base-'))).toBe(true);
    expect(gcloudCalls.some(line => line.includes('compute images create octogee-computer-candidate') && line.includes('--source-disk octogee-image-ci-1-1'))).toBe(true);
    expect(sshCalls.some(line => line.includes(`docker pull --quiet ${gatewayImage}`) && line.includes(`docker pull --quiet ${edgeImage}`))).toBe(true);
  });

  it('builds and registers the cached base image with BASE_ONLY=1 on a cache miss, then preloads from it', () => {
    const { result, gcloudCalls, sshCalls } = runBuild({ baseCached: false });
    expect(result.status, result.stderr).toBe(0);
    expect(gcloudCalls.some(line => line.includes('--enable-nested-virtualization') && line.includes('octogee-image-ci-1-1-base'))).toBe(true);
    expect(gcloudCalls.some(line => line.includes("BASE_ONLY='1'"))).toBe(true);
    expect(gcloudCalls.some(line => line.includes('compute images create octogee-computer-base-'))).toBe(true);
    expect(gcloudCalls.some(line => line.includes('compute instances create octogee-image-ci-1-1') && line.includes('--image octogee-computer-base-'))).toBe(true);
    expect(sshCalls.some(line => line.includes(`docker pull --quiet ${gatewayImage}`))).toBe(true);
  });

  it('supports --no-base-cache to run the single-stage nested build directly', () => {
    const { result, gcloudCalls, sshCalls } = runBuild({ baseCached: true, extraArgs: ['--no-base-cache'] });
    expect(result.status, result.stderr).toBe(0);
    expect(gcloudCalls.some(line => line.includes('--enable-nested-virtualization') && line.includes('compute instances create octogee-image-ci-1-1 '))).toBe(true);
    expect(gcloudCalls.some(line => line.includes("BASE_ONLY='0'"))).toBe(true);
    expect(sshCalls).toEqual([]);
  });
});
