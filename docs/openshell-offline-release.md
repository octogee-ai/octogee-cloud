# Offline TEST worker release checks

Run [release_kit.py](../desktop/image/openshell-worker/release_kit.py) from the worker recipe with a trusted isolated Python 3.13 environment and cryptography. No commands below publish images, contact a cluster, grant access, update the launcher or enable the pool. The [worker image approval](openshell-worker-image.md) and live qualification remain separate. Never point this utility at a running worker, untrusted input disk or shared writable directory.

## Compare reproducible packages

Use the reviewed source checkout, pinned gateway archive and exact hash-locked wheel and protobuf inputs. Follow the offline package recipe twice in two independent clean private work areas with no concurrent writers. Never execute anything from either output to validate it.

```sh
python3 -IB release_kit.py compare "$FIRST" "$SECOND" > candidate-manifest.json
sha256sum candidate-manifest.json
```

Require success before using the file. Independently verify the source revision, release archive, Python and base OS provenance and compare manifest hashes across trusted builders. The manifest covers the entry, runtime tree and staging recipe. Two matching copies alone establish neither origin nor the contents of a staged boot image. Supply the approved digest from a separate channel.

```sh
python3 -IB release_kit.py verify "$FIRST" "$REVIEWED_MANIFEST_SHA256"
```

A matching digest only checks integrity. Use normal Cloud PR review and verify the GitHub build attestation before proposing a launcher pin.

## Verify GitHub build provenance

The [December 26 package record](openshell-releases/workspace-entry-8f3991846.json) records two matching local assemblies of the workspace-only Linux amd64 runtime. Both used the following source and packaging environment on one host. Each ran as an unprivileged user in a separate network-disabled container with a fresh private working directory. Both used the same read-only inputs, including the pinned Linux 0.1.12 gateway archive, four locked wheels and six pinned protobuf files. No boot image was built. The JSON alone carries no approval.

```sh
SOURCE_REVISION=8f39918468649d42dbf03798c0966349613b7c58
PACKAGING_IMAGE_SHA256=e7eb637a371cde6969075753238611dfda78dc9eeea4b5790708ebf4f1addee7
```

The image is `python:3.13-slim-bookworm` (CPython 3.13.18), identified by the immutable digest above. Use a trusted clean checkout containing the review tool and the exact recipe from the source revision. Check the package inputs, launcher, staging files and systemd policy against that revision. The two identifiers above are operator declarations. The tool binds them to the request but cannot establish provenance.

```sh
python3 -IB release_kit.py request-review "$FIRST" "$SECOND" \
  "$SOURCE_REVISION" "$PACKAGING_IMAGE_SHA256" > candidate-review.json
sha256sum candidate-review.json
```

On the December 26 candidate the request SHA-256 was `e5ab226ec3b3054f9a8d497691a9cf01dc5c8108e9c6357713b22723799a4ed7`. Compare the exact bytes, including the final newline. Use the Cloud review of the recipe, release inputs and staging policy. The [reproduction workflow](../.github/workflows/openshell-package.yml) checks out the historical revision, runs two Linux amd64 builds without networking, exercises staging with simulated mounts and compares the record byte for byte. On a push to Cloud main, a separate GitHub-hosted job then attests the canonical record. That record binds the entry, payload, gateway archive and recipe hashes. Pull requests cannot publish a release attestation. The attestation proves build provenance. The launcher pin still gets a separate code review. Builders provide no release credentials or approval.

To repeat the proof on a separate trusted Linux amd64 host, use a checkout containing the source commit. Install Docker, curl, Git, sha256sum and a Python 3.13 environment with pip and cryptography. Run unprivileged from the repository root. The script streams only the archived recipe and hash-checked package inputs through standard input. Each build uses a nonzero container UID and a private 512 MiB temporary filesystem. Rootless Docker needs no host bind mounts or permission changes. The first form downloads pinned inputs before assembly. The second requires the exact packaging image in the local Docker cache and a dedicated directory containing the locked wheels, gateway archive and protobuf files.

```sh
bash desktop/image/openshell-worker/reproduce.sh .
bash desktop/image/openshell-worker/reproduce.sh . "$INPUTS"
```

On a trusted connected host, verify the reviewed Cloud merge and successful push run in GitHub. Set `CLOUD_BUILD_SHA` to that full commit, independently of the supplied bundle. It differs from the historical recipe revision. From the matching checkout root, use a trusted installation of the [GitHub CLI](https://cli.github.com/manual/gh_attestation_verify) with current public trust roots. Run in a private workspace.

```sh
record=docs/openshell-releases/workspace-entry-8f3991846.json
gh attestation verify "$record" --repo octogee-ai/octogee-cloud \
  --cert-identity https://github.com/octogee-ai/octogee-cloud/.github/workflows/openshell-package.yml@refs/heads/main \
  --source-ref refs/heads/main --source-digest "$CLOUD_BUILD_SHA" --deny-self-hosted-runners
gh attestation download "$record" --repo octogee-ai/octogee-cloud
```

Transfer the downloaded JSONL bundle as `BUNDLE`. Provision `TRUSTED_ROOT` independently on the verifier host using `gh attestation trusted-root` through the trusted administration channel. Never accept roots, verifier binaries, PATH entries or the approved build SHA from the package, bundle or mounted image. Check current repository ownership and refresh roots before each offline release. Offline verification cannot detect a repository transfer or a withdrawn approval by itself.

From the trusted recipe directory with GitHub CLI on a trusted PATH, verify the reconstructed record offline. Neither the package nor mounted files supply executable verifier code.

```sh
python3 -IB release_kit.py verify-review "$FIRST" "$SOURCE_REVISION" \
  "$PACKAGING_IMAGE_SHA256" "$CLOUD_BUILD_SHA" "$TRUSTED_ROOT" "$BUNDLE"
```

Stop on any mismatch, missing review, stale trust roots or ambiguous source. A successful verification cannot qualify the OS image, change the launcher or grant access. Never use a CI fixture digest as an approved release pin. Verify boot, recovery and withdrawal separately under the [worker image procedure](openshell-worker-image.md).

## Prepare a launcher proposal

The operator signed off on the proposed workspace-only package. [Hosted reproduction run 52115890505](https://github.com/octogee-ai/octogee-cloud/actions/runs/52115890505) independently matched the recorded request. That signoff covers this candidate only. Require verified GitHub provenance, a separately reviewed launcher change and boot qualification.

| December 26 candidate | SHA-256 |
| --- | --- |
| Gateway archive | `7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5` |
| Runtime payload | `39dcd9a1f127d938576a8ab8bea02a88c31c3a59d9b551f7cfd48fac5d7b1e1e` |
| Entry | `cf996d9369cc5d11cb164524a115d4320c3785cdccd1a932014aece342c56678` |
| Unpinned manifest | `3ca4c52dce3892319f08633a76de84fcf37ee07de38e8c27ca7142625bcc6d47` |
| Original request | `e5ab226ec3b3054f9a8d497691a9cf01dc5c8108e9c6357713b22723799a4ed7` |

After verifying the Cloud build, run the following command from the trusted unpinned recipe directory.

```sh
python3 -IB release_kit.py propose-pin "$FIRST" "$SECOND" "$SOURCE_REVISION" \
  "$PACKAGING_IMAGE_SHA256" "$CLOUD_BUILD_SHA" "$TRUSTED_ROOT" "$BUNDLE"
```

The command compares both packages and verifies GitHub provenance for the original canonical request. It writes a JSON proposal to standard output with the request digest, one-line launcher change, proposed manifest and proposed manifest digest. It leaves the checkout and packages unchanged. Compare the request digest with the independently verified original and review the proposed change. Never feed proposal output directly into staging as an approved digest.

## Verify the staged worker files after the pin review

The attested record binds the original **unpinned** launcher. The post-review manifest changes when the launcher is pinned. Keep both records. An unpinned launcher fails this check.

1. After package review and provenance verification, review a separate change replacing only the `QUALIFIED_SHA256 = None` line in `worker.py` with `QUALIFIED_SHA256 = "<approved entrySHA256>"`. Use the exact lowercase hex digest and double quotes. Require a new package review for any other recipe change.
2. From the trusted pinned checkout use `compare` on two clean assemblies again. Have the reviewer authenticate the final manifest digest independently. Supply that digest as `PINNED_MANIFEST_SHA256`. Keep the original source revision, toolchain digest, Cloud build SHA, independent trust roots and attestation bundle for the command below.
3. Follow the [worker staging procedure](openshell-worker-image.md#prepare-a-non-serving-image) from that pinned checkout, including the locked Debian service account after staging. Install the reviewed runtime tree preserving file modes. Unmount, then mount the dedicated offline filesystem read-only at its root in a private mount namespace with no nested mounts or concurrent writers. Never use the mounted volume as the verifier checkout or source of trust.
4. Run as root on the isolated Linux build host from the trusted pinned recipe directory.

```sh
python3 -IB release_kit.py verify-stage /mnt/worker-candidate \
  "$PINNED_MANIFEST_SHA256" "$SOURCE_REVISION" "$PACKAGING_IMAGE_SHA256" \
  "$CLOUD_BUILD_SHA" "$TRUSTED_ROOT" "$BUNDLE"
```

The check compares the staged runtime and pinned recipe with the independently supplied final digest. It reconstructs the original launcher by undoing only the entry pin in memory and verifies GitHub provenance for the resulting record. It also compares installed launcher, rollback module, units, service link and masks to the recipe. Nothing on the mounted volume is executed or updated. Quarantine any mismatch.

This is a check of the staged worker files only. Independently authenticate the base image, inspect effective systemd policy including overrides, and verify Secure Boot, identity, network isolation, recovery and withdrawal before release. No image label, route, publication or activation is authorized by this command.

## Assemble and verify a raw boot disk

[boot_image.py](../desktop/image/openshell-worker/boot_image.py) creates a **local candidate only**. It never boots the disk, publishes an image or supplies credentials. The installed worker can contact metadata on boot. Leave all disks offline, including the replay copy. Keep Shared exec, process and billing disabled.

Use disposable, network-disconnected Debian 13 preparation and verification VMs with private mount namespaces, no other users or concurrent writers, loop support and no external devices. Use root inside each VM. Install trusted Python 3.13 with cryptography, GitHub CLI, util-linux, dpkg and systemd-sysusers from the same reviewed toolchain. Use a trusted PATH. Run the commands in the pinned recipe checkout. Never feed an untrusted filesystem to the kernel.

1. Independently authenticate the clean [Debian base](openshell-worker-image.md#prepare-a-non-serving-image), signed boot chain, package list, service policy and OS configuration. Preserve the original provider image ID, preparation recipe and independently approved SHA-256 of the **complete prepared raw disk** as `BASE_SHA256`. Obtain this digest from the trusted OS release record. The tool checks the supplied digest. It cannot establish who approved the base.
2. Use a GPT disk with 512-byte sectors, EFI system partition first and an amd64 or generic Linux root second. Require clean journaled ext4, no pending recovery, no other partitions, a single Debian 13 amd64 package architecture plus architecture-independent packages, signed shim and GRUB, cloud kernel, systemd, Python 3.13, python3-cryptography 42 or newer and system CAs. Use ordinary directories, files and symlinks only. Check that the kernel and initrd resolve this root and that the EFI boot path uses the reviewed loader. Verify the numeric UID and GID reservation and the clean base requirements in the manual recipe.
3. Transfer regular, root-owned private input files and the reviewed runtime tree, preserving its exact modes. Use canonical absolute paths, a new root-owned 0700 output directory, no earlier loop associations and enough local storage for each full disk. Use a fresh independent runtime assembly and trusted roots on the verifier. Obtain all package pins and attestation inputs as in the staged verification procedure above. Never derive trust inputs from a candidate receipt.

```sh
python3 -IB boot_image.py assemble "$BASE_RAW" "$BASE_SHA256" "$RUNTIME" \
  "$PRIVATE/candidate.raw" "$PINNED_MANIFEST_SHA256" "$SOURCE_REVISION" \
  "$PACKAGING_IMAGE_SHA256" "$CLOUD_BUILD_SHA" "$TRUSTED_ROOT" "$BUNDLE" \
  > "$PRIVATE/assembly.json"
```

The command checks the reviewed manifest and original GitHub attestation before copying the base. It stages the launcher, masks and locked service identity on the new copy, installs the runtime and verifies the result from a read-only mount. The package list hash covers sorted tab-separated Debian package, version, architecture and installation status rows, each ending in LF. The tool sets a fixed creation day for the locked sysusers record so its bytes can be compared across builds.

Transfer the candidate read-only. Independently confirm its complete raw SHA-256 through the trusted build handoff as `CANDIDATE_SHA256` before mounting. Start with a fresh verifier VM and independent base copy. Use a new output path for the replay disk. Preserve both successful receipts and compare them byte for byte.

```sh
python3 -IB boot_image.py verify "$BASE_RAW" "$BASE_SHA256" "$RUNTIME" \
  "$PRIVATE/replay.raw" "$PINNED_MANIFEST_SHA256" "$SOURCE_REVISION" \
  "$PACKAGING_IMAGE_SHA256" "$CLOUD_BUILD_SHA" "$TRUSTED_ROOT" "$BUNDLE" \
  "$CANDIDATE_RAW" "$CANDIDATE_SHA256" > "$PRIVATE/verification.json"
cmp "$ASSEMBLY_RECEIPT" "$PRIVATE/verification.json"
```

Replay compares the complete visible root tree, including account backups, contents, names, owners, modes, hard links, symlink targets and visible extended attributes. It checks every byte outside the root partition against the authenticated base. Root filesystem allocation, timestamps, free space and journal bytes can differ between assemblies. The raw disk digest binds the exact candidate. The tree comparison alone cannot authenticate those raw details. A failure leaves the scratch disk for quarantine. Discard incomplete outputs and the disposable VM before retrying. Independent Secure Boot, systemd, networking, recovery and withdrawal qualification remain mandatory before any hosted rollout.

## Prepare one generation in isolation

Use independently verified Terraform and disk records plus a marker pinned after authorized offline initialization. Supply an operator-owned JSON object with exactly the following fields. The data here is fictitious.

```json
{
  "project": "example-test", "worker": "alpha", "realm": "test-alpha",
  "stateUUID": "34c35dbf-cab4-47be-8812-c94c15067dd3", "stateDiskID": "1001",
  "address": "10.128.1.2", "sentinelName": "inventory-marker",
  "sentinelId": "provider-id", "generation": 1
}
```

The number is the positive integer bootstrap generation, separate from the boot image generation. Choose a fresh generation for each rotation, never reusing a Secret name. Use a fresh private 0700 directory on encrypted volatile storage. The target generation must not exist. Keep this host single-user and exclude concurrent changes throughout. Use a private umask, disable core dumps and never log, archive or commit credential outputs.

```sh
umask 077
ulimit -c 0
python3 -IB release_kit.py prepare "$BINDING" "$PRIVATE/g1"
python3 -IB release_kit.py check "$BINDING" "$PRIVATE/g1" "$INDEPENDENT_ADMIN_SHA256"
```

Each preparation creates independent ephemeral server and client authorities with 30-day certificates. Private signing keys are never saved. Preserve the controller leaf fingerprint independently at issuance. Require external confirmation of the worker IP, server and client roots, controller leaf, disk identity and marker before staging. Check local outputs against those records. A successful check does not prove attachment, network policy, available capacity or hosted isolation.

| File | Later authorized destination |
| --- | --- |
| `bootstrap.json` | Version 1 of a fresh `openshell-test-<worker>-bootstrap-g<generation>` Secret |
| `admin/` | Controller-only immutable route Secret named by the route fragment, containing all four files |
| `route.json` | Non-secret routeAuth fragment for the disabled controller chart |

Never place the controller key on a worker or give a gateway either credential. Disable and replace the generation before expiry. On any ambiguous write, quarantine the whole directory and prepare a fresh generation. Keep the old route and recovery evidence until independent withdrawal checks complete. Destroy private working material through the approved storage procedure.
