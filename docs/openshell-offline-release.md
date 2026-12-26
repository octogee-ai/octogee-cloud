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

Record the recipe hashes, entry digest and independent approval. Any change to the launcher, including pinning the entry, requires regenerating and reviewing the manifest. Keep `QUALIFIED_SHA256` unset until the independent release decision. Never use the CI fixture digest as an approved release pin.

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
