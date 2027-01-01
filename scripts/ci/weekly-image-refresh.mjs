#!/usr/bin/env node
// Weekly image refresh: weekly-image-refresh.mjs check|apply [--cooldown-days=7] [--date=YYYY-MM-DD] [--only=a,b]
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const ROOT = fileURLToPath(new URL("../../", import.meta.url));
const TOOLCHAIN = "gateway/isolated-toolchain";
const GROUPS = `${TOOLCHAIN}/groups.json`;
const TOOLCHAIN_PACKAGE = `${TOOLCHAIN}/package.json`;
const BASE = "gateway/Dockerfile.base";
const HYDRATOR = "gateway-supervisor/go/internal/toolchainhydrator/hydrator.go";
const HYDRATOR_TEST = "gateway-supervisor/go/internal/toolchainhydrator/hydrator_test.go";
const FLEET = "fleet-controller/Dockerfile";
const WORKFLOWS = [".github/workflows/*.yml"];
const DOCKERFILES = ["*Dockerfile*", ":!tests/fixtures"];
const V = "\\d+\\.\\d+\\.\\d+";
const HEX = "[a-f0-9]{64}";

export const escapeRegExp = value => value.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&");
export const parseVersion = value => value.replace(/^v/, "").split(".").map(Number);
export function compareVersions(left, right) {
  const a = parseVersion(left);
  const b = parseVersion(right);
  for (let index = 0; index < Math.max(a.length, b.length); index += 1) {
    if ((a[index] ?? 0) !== (b[index] ?? 0)) return (a[index] ?? 0) - (b[index] ?? 0);
  }
  return 0;
}

// Newest release in the current line that has been public for the whole cooldown.
export function pickCooled(releases, { current, cutoff, sameLine = 1 }) {
  const line = parseVersion(current).slice(0, sameLine).join(".");
  const stable = releases.filter(release => /^\d+(\.\d+){1,2}$/.test(release.version));
  const inLine = stable.filter(release => parseVersion(release.version).slice(0, sameLine).join(".") === line);
  const cooled = inLine
    .filter(release => new Date(release.date) <= cutoff && compareVersions(release.version, current) >= 0)
    .sort((a, b) => compareVersions(b.version, a.version));
  const newest = [...stable].sort((a, b) => compareVersions(b.version, a.version))[0];
  return { target: cooled[0]?.version ?? current, newest: newest?.version ?? current };
}

// eslint-disable-next-line security/detect-non-literal-regexp -- patterns come from the pin table in this file, never from input.
const compile = source => new RegExp(source, "gm");

// Replaces the single capture group of every match; a site with no pattern replaces the bounded literal.
export function rewrite(text, site, current, next) {
  const source = site.pattern ?? `(?<![\\d.])(${escapeRegExp(current)})(?![\\d.])`;
  let count = 0;
  const mismatched = [];
  const updated = text.replace(compile(source), (match, value) => {
    count += 1;
    if (value !== current) mismatched.push(value);
    return match.replace(value, next);
  });
  return { updated, count, mismatched };
}

function git(...args) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- git is the operator's own tool.
  return execFileSync("git", args, { cwd: ROOT, encoding: "utf8" });
}
const tracked = pathspecs => git("ls-files", "--", ...pathspecs).split("\n").filter(Boolean);
const read = file => readFileSync(join(ROOT, file), "utf8");
const siteFiles = site => (site.files.some(file => /[*:]/.test(file)) ? tracked(site.files) : site.files);

let githubToken;
async function github(path) {
  githubToken ??= process.env.GH_TOKEN ?? process.env.GITHUB_TOKEN
    // eslint-disable-next-line sonarjs/no-os-command-from-path -- gh is the operator's own tool.
    ?? execFileSync("gh", ["auth", "token"], { encoding: "utf8" }).trim();
  const response = await fetch(`https://api.github.com/${path}`, {
    headers: { authorization: `Bearer ${githubToken}`, accept: "application/vnd.github+json" },
  });
  if (!response.ok) throw new Error(`GitHub ${path}: ${response.status}`);
  return response.json();
}
async function text(url) {
  const response = await fetch(url);
  if (!response.ok) throw new Error(`${url}: ${response.status}`);
  return response.text();
}
const json = async url => JSON.parse(await text(url));
async function sha256Of(url) {
  const response = await fetch(url);
  if (!response.ok) throw new Error(`${url}: ${response.status}`);
  const hash = createHash("sha256");
  for await (const chunk of response.body) hash.update(chunk);
  return hash.digest("hex");
}

export function githubReleases(releases, tagPrefix = "") {
  return releases
    .filter(release => !release.draft && !release.prerelease && release.tag_name.startsWith(tagPrefix))
    .map(release => ({ version: release.tag_name.slice(tagPrefix.length).replace(/^v/, ""), date: release.published_at }));
}

const resolvers = {
  async npm({ name }) {
    const doc = await json(`https://registry.npmjs.org/${name.replaceAll("/", "%2f")}`);
    return Object.keys(doc.versions)
      .filter(version => !doc.versions[version].deprecated && compareVersions(version, doc["dist-tags"].latest) <= 0)
      .map(version => ({ version, date: doc.time[version] }));
  },
  async pypi({ name }) {
    const doc = await json(`https://pypi.org/pypi/${name}/json`);
    return Object.entries(doc.releases)
      .filter(([, files]) => files.length > 0 && files.every(file => !file.yanked))
      .map(([version, files]) => ({ version, date: `${files.map(file => file.upload_time).sort()[0]}Z` }));
  },
  async github({ repo, tagPrefix }) {
    return githubReleases(await github(`repos/${repo}/releases?per_page=100`), tagPrefix);
  },
  async go() {
    const releases = await json("https://go.dev/dl/?mode=json&include=all");
    const stable = releases.filter(release => release.stable).slice(0, 12);
    return Promise.all(stable.map(async release => {
      const ref = await github(`repos/golang/go/git/refs/tags/${release.version}`);
      const commit = await github(`repos/golang/go/git/commits/${ref.object.sha}`);
      return { version: release.version.replace(/^go/, ""), date: commit.committer.date };
    }));
  },
  async node() {
    const releases = await json("https://nodejs.org/dist/index.json");
    return releases.map(release => ({ version: release.version.replace(/^v/, ""), date: release.date }));
  },
  async gcloud() {
    const { version } = await json("https://dl.google.com/dl/cloudsdk/channels/rapid/components-2.json");
    const major = parseVersion(version)[0];
    const candidates = [...new Set([version, ...[0, 1, 2, 3].map(back => `${major - back}.0.0`)])];
    const found = await Promise.all(candidates.map(async candidate => {
      const response = await fetch(gcloudUrl(candidate), { method: "HEAD" });
      return response.ok ? { version: candidate, date: new Date(response.headers.get("last-modified")).toISOString() } : null;
    }));
    return found.filter(Boolean);
  },
};
const gcloudUrl = version =>
  `https://dl.google.com/dl/cloudsdk/channels/rapid/downloads/google-cloud-cli-${version}-linux-x86_64.tar.gz`;

const toolchainNpm = (name, extra = []) => ({
  name,
  resolver: "npm",
  toolchain: true,
  sites: [
    { files: [TOOLCHAIN_PACKAGE, GROUPS], pattern: `"${escapeRegExp(name)}": "(${V})"` },
    ...extra,
  ],
});
const installScript = name => [
  { files: [TOOLCHAIN_PACKAGE, HYDRATOR, HYDRATOR_TEST], pattern: `"${escapeRegExp(name)}@(${V})"` },
  { files: [HYDRATOR_TEST], optional: true },
];
const standalone = (name, repo, extra = {}) => ({
  name,
  resolver: "github",
  repo,
  sameLine: 1,
  sites: [{ files: [GROUPS], pattern: `"${name}": \\{ "version": "(${V})" \\}` }],
  ...extra,
});
const helmSha = async (version, arch) =>
  (await text(`https://get.helm.sh/helm-v${version}-linux-${arch}.tar.gz.sha256sum`)).split(/\s+/)[0];
const kubectlSha = async (version, arch) =>
  (await text(`https://dl.k8s.io/release/v${version}/bin/linux/${arch}/kubectl.sha256`)).trim();

export const PINS = [
  {
    name: "os-packages",
    today: true,
    sites: [{ files: DOCKERFILES, pattern: "ARG OS_PACKAGE_REFRESH=(\\d{4}-\\d{2}-\\d{2})" }],
  },
  {
    name: "go",
    resolver: "go",
    sameLine: 2,
    sites: [
      { files: [...DOCKERFILES, "fleet-controller/README.md"], pattern: `golang:(${V})-alpine` },
      { files: ["*go.mod"], pattern: `^go (${V})$` },
      { files: WORKFLOWS, pattern: `go-version: ["'](${V})["']` },
    ],
  },
  toolchainNpm("@anthropic-ai/claude-code", [
    { files: [BASE], pattern: `ARG CLAUDE_CODE_VERSION=(${V})` },
    ...installScript("@anthropic-ai/claude-code"),
  ]),
  toolchainNpm("@openai/codex", [{ files: [BASE], pattern: `ARG CODEX_VERSION=(${V})` }]),
  toolchainNpm("@sparticuz/chromium"),
  toolchainNpm("firebase-tools"),
  toolchainNpm("npm-check-updates"),
  toolchainNpm("pnpm", installScript("pnpm")),
  toolchainNpm("tsx"),
  toolchainNpm("typescript"),
  ...["PyYAML", "beautifulsoup4", "pandas", "matplotlib"].map(name => ({
    name,
    resolver: "pypi",
    sites: [{ files: [GROUPS], pattern: `"${name}==(${V})"` }],
  })),
  {
    name: "gcloud",
    resolver: "gcloud",
    sameLine: 0,
    sites: [{ files: [GROUPS], pattern: `"gcloud": \\{\\s+"version": "(${V})"` }],
    derived: async version => [{
      value: await sha256Of(gcloudUrl(version)),
      site: { files: [GROUPS], pattern: `"gcloud": \\{\\s+"version": "${V}",\\s+"sha256": "(${HEX})"` },
    }],
  },
  standalone("gh", "cli/cli"),
  standalone("helm", "helm/helm", {
    sites: [
      { files: [GROUPS], pattern: `"helm": \\{ "version": "(${V})" \\}` },
      { files: [FLEET], pattern: `ARG HELM_VERSION=v(${V})` },
      { files: WORKFLOWS, pattern: `Install Helm (${V})` },
      { files: WORKFLOWS, pattern: `helm-v(${V})-linux-amd64` },
    ],
    derived: async version => [
      { value: await helmSha(version, "amd64"), site: { files: [FLEET], pattern: `amd64\\) HELM_SHA256=(${HEX})` } },
      { value: await helmSha(version, "arm64"), site: { files: [FLEET], pattern: `arm64\\) HELM_SHA256=(${HEX})` } },
      { value: await helmSha(version, "amd64"), site: { files: WORKFLOWS, pattern: `echo "(${HEX})  \\$RUNNER_TEMP/helm\\.tar\\.gz"` } },
    ],
  }),
  standalone("terraform", "hashicorp/terraform"),
  standalone("yq", "mikefarah/yq"),
  {
    name: "kubectl",
    resolver: "github",
    repo: "kubernetes/kubernetes",
    sameLine: 2,
    sites: [{ files: [FLEET], pattern: `ARG KUBECTL_VERSION=v(${V})` }],
    derived: async version => [
      { value: await kubectlSha(version, "amd64"), site: { files: [FLEET], pattern: `amd64\\) HELM_SHA256=${HEX}; KUBECTL_SHA256=(${HEX})` } },
      { value: await kubectlSha(version, "arm64"), site: { files: [FLEET], pattern: `arm64\\) HELM_SHA256=${HEX}; KUBECTL_SHA256=(${HEX})` } },
    ],
  },
  {
    name: "bun",
    resolver: "github",
    repo: "oven-sh/bun",
    tagPrefix: "bun-v",
    manual: "verify the Linux x64 archive checksum and revision, reassess carry patches and qualify both images",
    sites: [{ files: ["gateway/openclaw-tarball/aot/build-aot-archive.sh"], pattern: `^BUN_VERSION="(${V})"` }],
  },
  {
    name: "gitea",
    resolver: "github",
    repo: "go-gitea/gitea",
    manual: "review migrations and the Helm chart, then verify the rootless digest",
    sites: [{ files: ["charts/octogee/values.yaml"], pattern: `^gitea:\n  image:\n    tag: "(${V})"` }],
  },
  {
    name: "mattermost",
    resolver: "github",
    repo: "mattermost/mattermost",
    manual: "review migrations and qualify stock and hosted builds from the same release",
    sites: [
      { files: ["charts/octogee/values.yaml", "charts/octogee/charts/mattermost/values.yaml"], pattern: `repository: mattermost/mattermost-team-edition\n +tag: "(${V})"` },
      { files: ["charts/octogee/charts/mattermost/Chart.yaml"], pattern: `^appVersion: "(${V})"` },
    ],
  },
  {
    name: "node",
    resolver: "node",
    manual: "moves Dockerfiles, CI images and specs together; follow commit 31d8f262a",
    sites: [{ files: [BASE], pattern: `FROM node:(${V})-trixie-slim` }],
  },
  {
    name: "npm",
    resolver: "npm",
    manual: "ships inside the OpenClaw package; moves with the Gateway refresh packer and its distribution patch",
    sites: [{ files: [BASE], pattern: `ARG NPM_VERSION=(${V})` }],
  },
  {
    name: "openshell (gateway)",
    resolver: "github",
    repo: "ai-openshell/openshell",
    sameLine: 0,
    manual: "version and both architecture checksums in gateway/Dockerfile.base, plus the OpenClaw sandbox plugin it must match",
    sites: [{ files: [BASE], pattern: `ARG OPENSHELL_VERSION=(${V})` }],
  },
  {
    name: "openshell (Builder VM)",
    resolver: "github",
    repo: "ai-openshell/openshell",
    sameLine: 0,
    manual: "needs a release that ships openshell-driver-docker; eight checksums in desktop/image/customize.sh and a VM build",
    sites: [{ files: ["desktop/image/customize.sh"], pattern: `OPENSHELL_PINNED_VERSION="(${V})"` }],
  },
  {
    name: "fd",
    resolver: "github",
    repo: "sharkdp/fd",
    manual: "version and both .deb checksums in gateway/Dockerfile.base",
    sites: [{ files: [BASE], pattern: `ARG FD_VERSION=(${V})` }],
  },
  {
    name: "gitleaks",
    resolver: "github",
    repo: "gitleaks/gitleaks",
    manual: "gateway-edge/Dockerfile",
    sites: [{ files: ["gateway-edge/Dockerfile"], pattern: `ARG GITLEAKS_VERSION=(${V})` }],
  },
  {
    name: "noVNC",
    resolver: "github",
    repo: "novnc/noVNC",
    manual: "version and archive checksum in desktop/image/customize.sh and desktop/Dockerfile, then a VM build",
    sites: [{ files: ["desktop/image/customize.sh"], pattern: `NOVNC_VERSION="\\$\\{NOVNC_VERSION:-(${V})\\}"` }],
  },
  {
    name: "websockify",
    resolver: "pypi",
    manual: "desktop/image/customize.sh and desktop/Dockerfile, then a VM build",
    sites: [{ files: ["desktop/image/customize.sh"], pattern: `WEBSOCKIFY_VERSION="\\$\\{WEBSOCKIFY_VERSION:-(${V})\\}"` }],
  },
  {
    name: "omarchy",
    resolver: "github",
    repo: "basecamp/omarchy",
    sameLine: 0,
    manual: "ISO checksum, package pin and Arch snapshot in desktop/image; needs a candidate VM build and acceptance before merge",
    sites: [{ files: ["desktop/image/build.sh"], pattern: `^OMARCHY_VERSION="(${V})"` }],
  },
];

export function pinnedValues(pin) {
  const values = new Set();
  for (const site of pin.sites) {
    if (!site.pattern) continue;
    for (const file of siteFiles(site)) {
      for (const match of read(file).matchAll(compile(site.pattern))) values.add(match[1]);
    }
  }
  if (values.size === 0) throw new Error(`${pin.name}: no pinned value found`);
  return [...values].sort(compareVersions);
}

function applySite(site, current, next, label) {
  let total = 0;
  for (const file of siteFiles(site)) {
    const before = read(file);
    const { updated, count } = rewrite(before, site, current, next);
    total += count;
    if (updated !== before) writeFileSync(join(ROOT, file), updated);
  }
  if (total === 0 && !site.optional) throw new Error(`${label}: nothing matched ${site.pattern ?? current} in ${site.files.join(", ")}`);
}

const REGISTRIES = new Set(["registry-1.docker.io", "gcr.io", "ghcr.io", "mirror.gcr.io", "registry.k8s.io"]);

async function registryDigest(image, tag) {
  const [host, repository] = image.includes(".") && image.includes("/")
    ? [image.slice(0, image.indexOf("/")), image.slice(image.indexOf("/") + 1)]
    : ["registry-1.docker.io", image.includes("/") ? image : `library/${image}`];
  if (!REGISTRIES.has(host)) throw new Error(`${image}: add ${host} to REGISTRIES before following its digests`);
  const url = `https://${host}/v2/${repository}/manifests/${tag}`;
  const accept = [
    "application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json",
  ].join(", ");
  let response = await fetch(url, { method: "HEAD", headers: { accept }, redirect: "error" });
  if (response.status === 401) {
    const challenge = Object.fromEntries(
      response.headers.get("www-authenticate").replace(/^Bearer /, "").split(",").map(part => {
        const at = part.indexOf("=");
        return [part.slice(0, at).trim(), part.slice(at + 1).trim().replaceAll('"', "")];
      }),
    );
    const { token } = await json(`${challenge.realm}?service=${challenge.service}&scope=${challenge.scope}`);
    response = await fetch(url, { method: "HEAD", headers: { accept, authorization: `Bearer ${token}` }, redirect: "error" });
  }
  const digest = response.headers.get("docker-content-digest");
  if (!response.ok || !digest) throw new Error(`${image}:${tag}: no digest (${response.status})`);
  return digest;
}

// With --only, digests still follow their tags in every file a selected pin lives in: a moved tag with its old digest builds the old image.
export function filesHolding(rows) {
  const files = new Set();
  for (const { pin, current, target } of rows) {
    for (const site of pin.sites) {
      for (const file of siteFiles(site)) {
        const text = read(file);
        if ([current, target].some(value => rewrite(text, site, value, value).count > 0)) files.add(file);
      }
    }
  }
  return files;
}

async function refreshDigests(apply, files) {
  const pattern = /^FROM (?:--platform=\S+ )?([^\s:@$]+):([^\s@$]+)@(sha256:[a-f0-9]{64})/gm;
  const cache = new Map();
  const rows = [];
  for (const file of tracked(DOCKERFILES).filter(candidate => !files || files.has(candidate))) {
    const before = read(file);
    let updated = before;
    for (const [, image, tag, pinned] of before.matchAll(pattern)) {
      const key = `${image}:${tag}`;
      if (!cache.has(key)) cache.set(key, await registryDigest(image, tag));
      const live = cache.get(key);
      if (live === pinned) continue;
      if (!updated.includes(`${key}@${pinned}`)) continue;
      rows.push({ name: key, current: pinned.slice(7, 19), target: live.slice(7, 19), file });
      updated = updated.replaceAll(`${key}@${pinned}`, `${key}@${live}`);
    }
    if (apply && updated !== before) writeFileSync(join(ROOT, file), updated);
  }
  return rows;
}

function relockToolchain(cutoff) {
  const npmVersion = read(BASE).match(/^ARG NPM_VERSION=(.+)$/m)[1];
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- npx is the operator's own tool.
  execFileSync("npx", [
    "--yes", `npm@${npmVersion}`, "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund",
    `--before=${cutoff.toISOString()}`,
  ], { cwd: join(ROOT, TOOLCHAIN), stdio: "inherit" });
  const manifest = JSON.parse(read(TOOLCHAIN_PACKAGE));
  const lock = JSON.parse(read(`${TOOLCHAIN}/package-lock.json`));
  const undecided = installScriptChanges(Object.keys(manifest.allowScripts), lock.packages);
  for (const { name, current, next } of undecided.moved) {
    for (const site of installScript(name)) applySite(site, current, next, name);
  }
  return undecided.review;
}

const platformAllows = (list, value) => !Array.isArray(list)
  || (!list.includes(`!${value}`) && (list.every(entry => entry.startsWith("!")) || list.includes(value)));

// Mirrors the hydrator: only install scripts that can run on linux/x64 need an allowance.
export function installScriptChanges(allowances, lockPackages) {
  const scripted = new Map();
  for (const [path, entry] of Object.entries(lockPackages)) {
    if (!entry.hasInstallScript || !platformAllows(entry.os, "linux") || !platformAllows(entry.cpu, "x64")) continue;
    const name = path.slice(path.lastIndexOf("node_modules/") + "node_modules/".length);
    scripted.set(name, [...(scripted.get(name) ?? []), entry.version]);
  }
  const moved = [];
  const review = [];
  for (const allowance of allowances) {
    const at = allowance.lastIndexOf("@");
    const [name, current] = [allowance.slice(0, at), allowance.slice(at + 1)];
    const versions = scripted.get(name) ?? [];
    scripted.delete(name);
    if (versions.length === 1 && versions[0] !== current) moved.push({ name, current, next: versions[0] });
    else if (versions.length !== 1) review.push(`${allowance}: lock has ${versions.join(", ") || "no install script for it"}`);
  }
  for (const [name, versions] of scripted) review.push(`${name}@${versions.join(", ")}: new install script`);
  return { moved, review };
}

export function parseOptions(argv, now = new Date()) {
  const [mode, ...flags] = argv;
  if (mode !== "check" && mode !== "apply") {
    throw new Error("usage: weekly-image-refresh.mjs check|apply [--cooldown-days=7] [--date=YYYY-MM-DD] [--only=a,b]");
  }
  const option = name => {
    const prefix = `--${name}=`;
    return flags.find(flag => flag.startsWith(prefix))?.slice(prefix.length);
  };
  const today = option("date") ?? now.toISOString().slice(0, 10);
  const days = option("cooldown-days") ?? "7";
  const cooldownDays = Number(days);
  if (!/^\d+$/.test(days) || !Number.isSafeInteger(cooldownDays)) throw new Error("Invalid cooldown days");
  const endOfDay = Date.parse(`${today}T23:59:59.999Z`);
  if (!Number.isFinite(endOfDay) || new Date(endOfDay).toISOString().slice(0, 10) !== today) {
    throw new Error("Invalid refresh date");
  }
  const asOf = Math.min(endOfDay, now.getTime());
  const cutoff = new Date(asOf - cooldownDays * 86_400_000);
  return { apply: mode === "apply", today, cutoff, only: option("only")?.split(",") };
}

async function planPin(pin, { today, cutoff }) {
  const pinned = pinnedValues(pin);
  const current = pinned.at(-1);
  const { target, newest } = pin.today
    ? { target: today, newest: today }
    : pickCooled(await resolvers[pin.resolver](pin), { current, cutoff, sameLine: pin.sameLine ?? 1 });
  const notes = [];
  if (pinned.length > 1) notes.push(`out of step: ${pinned.join(", ")}`);
  if (newest !== target) notes.push(`${newest} is newer (in cooldown or another release line)`);
  if (pin.manual && target !== current) notes.push(`by hand: ${pin.manual}`);
  return { pin, pinned, current, target, notes: notes.join("; ") };
}

async function applyPin({ pin, pinned, target }) {
  if (pin.manual || pinned.every(value => value === target)) return false;
  for (const value of pinned.filter(candidate => candidate !== target)) {
    for (const site of pin.sites) applySite({ ...site, optional: site.optional || pinned.length > 1 }, value, target, pin.name);
  }
  for (const { site, value } of await pin.derived?.(target) ?? []) applySite(site, "", value, pin.name);
  return Boolean(pin.toolchain);
}

function report(rows, digests) {
  const width = Math.max(...[...rows.map(row => row.pin.name), ...digests.map(row => row.name)].map(name => name.length));
  for (const row of rows) {
    const change = row.current === row.target ? "current" : `${row.current} -> ${row.target}`;
    const notes = row.notes ? `  (${row.notes})` : "";
    console.log(`${row.pin.name.padEnd(width)}  ${change}${notes}`);
  }
  for (const row of digests) console.log(`${row.name.padEnd(width)}  digest ${row.current} -> ${row.target}  ${row.file}`);
}

async function main(argv) {
  const options = parseOptions(argv);
  const rows = [];
  let relock = false;
  for (const pin of PINS.filter(candidate => !options.only || options.only.includes(candidate.name))) {
    const row = await planPin(pin, options);
    rows.push(row);
    if (options.apply && await applyPin(row)) relock = true;
  }
  report(rows, await refreshDigests(options.apply, options.only && filesHolding(rows)));
  if (!options.apply) return;
  const undecided = relock ? relockToolchain(options.cutoff) : [];
  if (undecided.length > 0) {
    console.log("\nInstall scripts that need a decision (allowScripts and the hydrator allowlist move together):");
    for (const entry of undecided) console.log(`  ${entry}`);
  }
  console.log("\nApplied. Review the diff, then run the checks in docs/weekly-image-refresh.md.");
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  main(process.argv.slice(2)).catch(error => {
    console.error(error.message);
    process.exit(1);
  });
}
