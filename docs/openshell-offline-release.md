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

A matching digest only checks integrity. Require an independent review before proposing a launcher pin.

## Verify an independent package review

The [unsigned December 26 request](openshell-releases/workspace-entry-8f3991846.json) records two matching local assemblies of the workspace-only Linux amd64 runtime. Both used the following source and packaging environment on one host. Each ran as an unprivileged user in a separate network-disabled container with a fresh private working directory. Both used the same read-only inputs, including the pinned Linux 0.1.12 gateway archive, four locked wheels and six pinned protobuf files. No boot image was built. This request carries **no approval**.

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

On the December 26 candidate the request SHA-256 was `e5ab226ec3b3054f9a8d497691a9cf01dc5c8108e9c6357713b22723799a4ed7`. Compare the exact bytes, including the final newline. The independent reviewer must authenticate the source and toolchain, reproduce the package on a separately trusted host, compare the request and inspect the stage policy. If approving the proposed TEST workspace entry, the reviewer supplies a detached Ed25519 signature over the entire canonical request through the release process. Keep signing keys outside the workspace.

The [reproduction workflow](../.github/workflows/openshell-package.yml) checks out that historical revision, runs two Linux amd64 builds with networking disabled, exercises staging with simulated mounts, and compares the canonical request byte for byte. Its job summary records the input and result digests. This evidence cannot substitute for an independent signature or boot acceptance.

To repeat the proof on a separate trusted Linux amd64 host, use a checkout containing the source commit. Install Docker, curl, Git, sha256sum and a Python 3.13 environment with pip and cryptography. Run unprivileged from the repository root. The script streams only the archived recipe and hash-checked package inputs through standard input. Each build uses a nonzero container UID and a private 512 MiB temporary filesystem. Rootless Docker needs no host bind mounts or permission changes. The first form downloads pinned inputs before assembly. The second requires the exact packaging image in the local Docker cache and a dedicated directory containing the locked wheels, gateway archive and protobuf files.

```sh
bash desktop/image/openshell-worker/reproduce.sh .
bash desktop/image/openshell-worker/reproduce.sh . "$INPUTS"
```

Obtain the authorized reviewer's current 32-byte Ed25519 public key as 64 lowercase hex characters from a separate trusted channel. Never accept a key from the package, signature sender or build job. Supply the independently checked revision, packaging image digest and raw 64-byte signature file. The verifier rebuilds the signed statement from the local runtime and recipe without executing the runtime.

```sh
python3 -IB release_kit.py verify-review "$FIRST" "$SOURCE_REVISION" \
  "$PACKAGING_IMAGE_SHA256" "$TRUSTED_REVIEWER_KEY_HEX" "$SIGNATURE_FILE"
```

Stop on any mismatch, revoked key, missing approval or ambiguous source. A matching signature only records review of this package. It cannot qualify a base image, modify the launcher or grant access. A separate reviewed change must pin the entry digest in `worker.py`. Regenerate and review the resulting changed manifest before staging. Never use a CI fixture digest as an approved release pin. Verify boot, recovery and withdrawal separately under the [worker image procedure](openshell-worker-image.md).

## Prepare a launcher proposal

The operator signed off on the proposed workspace-only package. [Hosted reproduction run 52115890505](https://github.com/octogee-ai/octogee-cloud/actions/runs/52115890505) independently matched the recorded request. That signoff covers this candidate only. Release authority still requires the detached reviewer signature, a separately reviewed launcher change and boot qualification.

| December 26 candidate | SHA-256 |
| --- | --- |
| Gateway archive | `7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5` |
| Runtime payload | `39dcd9a1f127d938576a8ab8bea02a88c31c3a59d9b551f7cfd48fac5d7b1e1e` |
| Entry | `cf996d9369cc5d11cb164524a115d4320c3785cdccd1a932014aece342c56678` |
| Unpinned manifest | `3ca4c52dce3892319f08633a76de84fcf37ee07de38e8c27ca7142625bcc6d47` |
| Original request | `e5ab226ec3b3054f9a8d497691a9cf01dc5c8108e9c6357713b22723799a4ed7` |

After receiving the authorized signature, run the following command from the trusted unpinned recipe directory.

```sh
python3 -IB release_kit.py propose-pin "$FIRST" "$SECOND" "$SOURCE_REVISION" \
  "$PACKAGING_IMAGE_SHA256" "$TRUSTED_REVIEWER_KEY_HEX" "$SIGNATURE_FILE"
```

The command compares both packages and verifies the signature over the original canonical request. It writes a JSON proposal to standard output with the request digest, one-line launcher change, proposed manifest and proposed manifest digest. It leaves the checkout and packages unchanged. Compare the request digest with the independently verified original and review the proposed change. Never feed proposal output directly into staging as an approved digest.

## Verify the staged worker files after the pin review

The signed request binds the original **unpinned** launcher. The post-review manifest changes when the launcher is pinned. Keep both records. The current request is unsigned and the current launcher will fail this check.

1. After independent package approval, review a separate change replacing only the `QUALIFIED_SHA256 = None` line in `worker.py` with `QUALIFIED_SHA256 = "<approved entrySHA256>"`. Use the exact lowercase hex digest and double quotes. Require a new package review for any other recipe change.
2. From the trusted pinned checkout use `compare` on two clean assemblies again. Have the reviewer authenticate the final manifest digest independently. Supply that digest as `PINNED_MANIFEST_SHA256`. Keep the original signed request's source revision, toolchain digest, trusted public key and detached signature for the command below.
3. Follow the [worker staging procedure](openshell-worker-image.md#prepare-a-non-serving-image) from that pinned checkout, including the locked Debian service account after staging. Install the reviewed runtime tree preserving file modes. Unmount, then mount the dedicated offline filesystem read-only at its root in a private mount namespace with no nested mounts or concurrent writers. Never use the mounted volume as the verifier checkout or source of trust.
4. Run as root on the isolated Linux build host from the trusted pinned recipe directory.

```sh
python3 -IB release_kit.py verify-stage /mnt/worker-candidate \
  "$PINNED_MANIFEST_SHA256" "$SOURCE_REVISION" "$PACKAGING_IMAGE_SHA256" \
  "$TRUSTED_REVIEWER_KEY_HEX" "$SIGNATURE_FILE"
```

The check compares the staged runtime and pinned recipe with the independently supplied final digest. It reconstructs the original launcher by undoing only the entry pin in memory and verifies the independent signature on the resulting request. It also compares installed launcher, rollback module, units, service link and masks to the recipe. Nothing on the mounted volume is executed or updated. Quarantine any mismatch.

This is a check of the staged worker files only. Independently authenticate the base image, inspect effective systemd policy including overrides, and verify Secure Boot, identity, network isolation, recovery and withdrawal before release. No image label, route, publication or activation is authorized by this command.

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
