# Desktop image artifacts

Import `scripts/distribution/desktop-image.mjs` from the pinned Cloud checkout.
This public ES module works before dependency installation. Its TypeScript
declarations live beside it. Build, release and publication jobs must use
the same Cloud revision.

`validateDesktopImage(value)` returns a normalized `DesktopImageArtifact`
or throws. It accepts a project, image name, decimal image ID (a string),
40-character lowercase hexadecimal source SHA, 64-character lowercase
hexadecimal input fingerprint and an acceptance value of `boot-smoke-v1`
or `resize-reboot-v1`. Pass the image object from a verified release
manifest. The caller verifies the manifest digest and build provenance.

`assertDesktopImageIdentity(artifact, image)` also checks the current
image returned by the cloud provider. It requires READY status and
matching name, ID and source label. Resolve the image in the artifact's
project before calling this function. A new image with the same name
cannot stand in for the tested one.
