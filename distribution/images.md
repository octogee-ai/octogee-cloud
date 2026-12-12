# Cloud images

Import [images.mjs](./images.mjs) from a pinned Cloud checkout with Node.
The module uses only Node built-ins and performs no registry operations on import.

## Consume a published image

`PLATFORM_IMAGES` lists the images that Cloud publishes. `PUBLISHED_PLATFORMS`
lists the published target platforms. `PLATFORMS` also includes local build
targets. To select a release, resolve the full Cloud commit SHA on
`${IMAGE_REGISTRY}/${name}:${sha}` for the required platform. Fetch the
selected manifest and configuration **by digest**. Check the platform,
`org.opencontainers.image.source` against `SOURCE_REPOSITORY` and
`org.opencontainers.image.revision` against the requested commit. Use
`${IMAGE_REGISTRY}/${name}@${digest}` for deployment or as a base image.
These labels describe the build and do not authenticate its signer.

A commit without a completed publication can lack a tag. If local builds
are permitted, build the same pinned sources in this case. Do not treat
authorization failures, malformed images or mismatched metadata as a missing tag.

## Build services from a checkout

`IMAGE_BUILDS` maps service names to Dockerfiles and build contexts assuming
a Cloud checkout named `platform` under the caller's working directory.
`imagePlan(name, { repository, sha, builds, nodeBase })` returns the source
build definition, short output tag, build arguments, revision label and
named contexts. Pass a full lowercase SHA and a registry/project/repository
path. Both `builds` and `nodeBase` are optional. Pass a custom `builds` map
to supply explicit named contexts such as the controller's chart values
under `product`. The public planner never discovers local overlays.

Use `nodeBaseTag()` to hash the base recipe, then
`ensureNodeBase({ repository, tag }, { exists, lock, run })` to check the
image reference, serialize its creation and run the Docker build through
caller-supplied functions. `nodeBaseContext(repository, tag)` returns the
named context for builds that use this base. The caller owns credentials,
locking, final publication, and any product-specific release policy.

## Verify a gateway supervisor layer

`gatewayLayerProbeArgs(image, nativeSourceSha)` returns an argument array for
Docker. Supply an immutable image reference ending in `@sha256:<digest>`
and the full OpenClaw source SHA. The probe runs the candidate's supervisor
migration routes with synthetic state, a temporary signing key, a read-only
filesystem and no external network. A successful exit proves that the
signed preflight recognizes the installed runtime and pod identity, refuses
unsigned and stale requests, and distinguishes mounted and unmounted tenants.
Run this in addition to image provenance and runtime equivalence checks.
