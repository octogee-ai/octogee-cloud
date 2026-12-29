# Isolated gateway VM image build

Managed desktop sessions enable Omarchy's persistent stay-awake indicator
before starting the compositor. The Omarchy suspend hook honors that setting on
the managed VM desktop. The fleet controller owns parking so the passwordless
desktop is available to the agent and authenticated viewers after resume.

Reproducible build of the isolated gateway VM image: stock Omarchy from the
pinned ISO, installed unattended, plus the desktop session, `vkms` + `vgem`
for a display-less GCE guest, Docker for the gateway container, and a
metadata-driven SSH key installer. See the
[gateway architecture](../../docs/why-octogee-cloud.md) for placement and
trust boundaries.

## Build

```bash
export OCTOGEE_DESKTOP_REGISTRY=<your registry>   # default ghcr.io/octogee-ai/octogee-cloud
export OCTOGEE_DESKTOP_GATEWAY_IMAGE="$OCTOGEE_DESKTOP_REGISTRY/octogee-gateway-builder@sha256:<digest>"
export OCTOGEE_DESKTOP_EDGE_IMAGE="$OCTOGEE_DESKTOP_REGISTRY/gateway-edge@sha256:<digest>"
export OCTOGEE_DESKTOP_REGISTRY_SECRET=projects/<project>/secrets/<secret>/versions/<version>   # optional, private registry outside Google
desktop/image/build.sh --project <test-project>
```

`OCTOGEE_DESKTOP_REGISTRY` names the one registry the image may preload
from, as `host[:port]/repository`. It defaults to the public release registry.
`build.sh`, `pipeline.sh` and `test.sh` accept only the two images above,
pinned by digest, in exactly that registry. Any other image stops the build
before a VM starts, and the error names both the image and the registry.

### Registry credentials

Each registry host pulls through one credential provider:

| Provider | Chosen when | Credential |
| --- | --- | --- |
| `google-identity` | The host is `<region>-docker.pkg.dev` or `gcr.io` | The builder's Google access token at build time, the VM's on the booted VM |
| `secret-ref` | `OCTOGEE_DESKTOP_REGISTRY_SECRET` is set | The `username:password` held in that Secret Manager secret version |
| `anonymous` | Any other host | None |

The factory records the registry's provider in
`/etc/octogee-registry-credentials` as one line, `<host> <provider>
[<secret version>]`. It holds only the secret's name. It also writes
`/root/.docker/config.json`, which routes a `google-identity` or `secret-ref`
host to `docker-credential-octogee` and leaves every other host without a
helper.

The helper answers only for the host Docker asks about, and only with that
host's provider. For a `secret-ref` host it reads the secret version from
Secret Manager with the same Google access token and hands Docker the username
and password on its standard output. The token goes to `curl` on standard
input. The credential is never written to disk, never placed in process
arguments and never logged. A host with no entry is never offered another
host's credential: Google hosts keep the VM identity and every other host
pulls anonymously. `octo-gateway-agent` hands the same file to the VM agent,
which applies the same rules when it pulls bundle images through the Docker
Engine API.

`OCTOGEE_DESKTOP_REGISTRY_SECRET` must name a version
(`projects/<project>/secrets/<secret>/versions/<n|latest>`), and it is refused
for a Google registry host. Grant `roles/secretmanager.secretAccessor` on that
secret to the nested builder VM's service account (`--service-account`, or the
project's default compute account), to the account `gcloud` runs as for a
`--base-cache` build, and to the isolated gateway VM's service account. Secret
Manager accepts only the `cloud-platform` access scope, so `build.sh` adds it
to the nested builder's `storage-rw,logging-write` scopes when the secret is
set; a builder kept from an earlier run with `--keep-builder` keeps its old
scopes. The fleet controller already creates gateway VMs with `cloud-platform`.

Docker Hub is one host whether it is written `docker.io`, `index.docker.io` or
`registry-1.docker.io`: the provider file records it as `docker.io`, and the
Docker config routes Docker's Hub server URL, `https://index.docker.io/v1/`,
and each of those three host names to the helper, whichever one the image
references use.
A missing secret fails the pull with an error that names the secret and the
host, and a secret that does not hold `username:password` fails the same way.

1. Creates a nested-virt builder VM (`n2-standard-8`, Debian 12) with a second
   40 GB pd-ssd (`<builder>-image`, auto-deleted with the builder) that will
   become the image, and uploads the payload: `pipeline.sh`, `customize.sh`, `registry.sh`, the `cidata` template, the
   guest overlay in `rootfs/`, and the shared session scripts from
   `../rootfs`.
2. `pipeline.sh` (on the builder) downloads the ISO, verifies it against the
   checksum pinned in `build.sh`, renders the `cidata` drive (native installer
   layout for `/dev/vda` with the LUKS root the installer requires, a throwaway
   build password and LUKS passphrase, a one-build SSH key), and runs Omarchy's
   unattended install in QEMU/KVM directly onto the attached image disk. The
   installed system's first boot asks for the passphrase on the console, so the
   pipeline types it through the QEMU monitor until the guest answers SSH.
3. The build preloads the digest-addressed isolated gateway and gateway-edge
   images into Docker on the boot disk, then verifies both are present.
   `customize.sh` (inside the guest, as root) installs the session packages,
   builds `wlrctl` from its pinned release archive, installs pinned noVNC and websockify, copies the overlay
   and session scripts, enables the units, enrolls the boot unlock key and
   removes the build passphrase (see [Encrypted root](#encrypted-root)), sets
   Limine's timeout to zero,
   cleans the kernel command line, resets the machine identity and SSH host
   keys, and records the image name in `/etc/octogee-computer-image`.
   `/etc/octogee-computer.env` records both the ISO version and installed Omarchy
   package version; the build requires the pinned package version.
4. The build key is removed and the guest powers off. The serial log goes to
   `gs://<project>-octogee-computer-images/images/`, as does failure evidence
   (serial log, screen) when the install fails.
5. `build.sh` stops the builder and `gcloud compute images create
   --source-disk` registers the image disk as
   `octogee-computer-<omarchy>-<stamp>` in family `octogee-computer` with
   `UEFI_COMPATIBLE`. Deleting the builder deletes the image disk, on success
   and on failure.

The image carries no credentials: no password login, no authorized keys, no
SSH host keys. `octo-metadata-ssh-keys.service` reconciles keys for `octo` from
the instance or project `ssh-keys` metadata at boot, which is how `test.sh`
and an operator get in.
The timer removes revoked keys, honors `block-project-ssh-keys`, and filters
expired [Google SSH metadata entries](https://docs.cloud.google.com/compute/docs/connect/add-ssh-keys).
Active expiring keys also receive OpenSSH's `expiry-time` option, so expiration
continues to apply during a metadata outage. Failed or malformed metadata
leaves the current file intact and logs a failure for retry.

An SSH key alone does not give root. A VM in warm standby has no user to
authorize `sudo`, so it refuses `octo` until an operator sets the instance
attribute `acceptance-passwordless-sudo=true`, which is how `test.sh` runs its
root checks. `octo-gateway-agent.service` applies the attribute only while the
VM has no gateway binding, turns passwordless sudo off again when the attribute
is removed or a binding arrives, and never changes a sudo mode that the registration agent
set for a bound gateway. uid 1000 cannot reach the metadata server.

## Test

```bash
desktop/image/test.sh --project <test-project> --stop-start
python3 -m unittest desktop/image/test_acceptance.py
```

Boots the newest image in the family (or `--image <name>`), waits for SSH,
verifies every installed service executable with `systemd-analyze`,
checks the modules, all five services (including the registration agent), and
the root-growth oneshot's result, a LUKS root that fills a boot disk created
larger than the image,
waits for the desktop to report a Chromium
client on the loopback control API, requires Chromium on the AT-SPI registry
(`acceptance/accessibility-bus.sh`), takes a screenshot, drives a navigation
and verifies it through the window title, optionally stops and starts the VM
to prove the home persists, prints a results block, and deletes the VM.
Missing modules, non-executable service commands, inactive services, a compositor that needed a service restart,
and missing browser-profile persistence all fail acceptance.
With `--keep` the VM stays, the key lands next to the screenshot, and the
script prints the SSH tunnel to open noVNC at `http://localhost:6080/vnc.html`
and take over the desktop.

## Familiar desktop

Every isolated gateway's desktop starts in the **Familiar** style: windows float and
overlap with traffic-light title bars (hyprbars, built in `customize.sh`
against the image's Hyprland), a bottom dock, Super+Tab window switching, and
the light `octogee` theme on the Quattro wallpaper (`*-quattro.*` from Tokyo Night; Omarchy renumbers its bundled backgrounds between releases). The stock Omarchy desktop
is one command away and both styles are stock Omarchy underneath:

```bash
octo-desktop-style familiar   # dock, title bars, floating windows, light theme
octo-desktop-style omarchy    # stock Omarchy: tiling, Tokyo Night
octo-desktop-style status
```

`octo-desktop-session` runs `octo-desktop-style apply` before the compositor:
a home with no recorded choice becomes Familiar; a recorded choice is kept,
and only its structural pieces (plugin links, `shell.json` entries, the
`require("octo-desktop.familiar")` line) are re-ensured, so a theme the
user or agent picked later survives restarts and home restores. The choice
and everything it writes live under `.config/hypr` and `.config/omarchy`,
which the home checkpoint already carries.

The dock and the window switcher are vendored Omarchy shell plugins under
`rootfs/usr/share/omarchy/octo-desktop/plugins/` at the commits recorded in
`provenance.json`; Familiar links them into `~/.config/omarchy/plugins/`.
Acceptance (`acceptance/familiar-desktop.sh`) checks the loaded hyprbars,
theme, wallpaper, plugin links, pinned desktop entries, a floating Chromium,
and a clean `omarchy` → `familiar` round trip with no Hyprland config errors
left five seconds after each switch.

### The Desk

At session start `octo-desktop-browser` launches Chromium with
`--app=http://127.0.0.1:7777/desk` (`OCTO_HOME_URL`): the Desk is a
frameless app window, class `chrome-127.0.0.1__desk-Default` (the same
shape Omarchy's web apps take), which `familiar.lua` floats centred at 80%
of the screen with `hyprbars:no_bar`; the stock `omarchy` style simply tiles
it. Session restore is not requested at start, so old browser windows never
reopen over the Desk; a later `chromium`/`omarchy launch browser` joins the
same profile and opens a normal browser window on top, where the managed
policy makes the homepage and new tab
(`rootfs/etc/chromium/policies/managed/octogee-desk.json`) the Desk at
`http://127.0.0.1:7777/desk`,
a static page (`rootfs/usr/share/omarchy/octo-desktop/desk/`) served by the
control API: the agent character, a speech bubble with the agent's note, the
clock, "Welcome back, {first name}" and an app grid built from the installed
desktop entries (`GET /apps`, launched through `POST /launch` the way the dock
does, `uwsm-app -- gtk-launch`). The desktop renders through llvmpipe, so the
page is static at rest: no continuous animation, a 240 ms blink every few
seconds (none under `prefers-reduced-motion`), a clock that updates once a
minute, and polling that compares state before touching the DOM; `desk.sh`
fails when the VM is under 85% idle with the Desk in front. `GET /apps` curates
the grid with desktop-entry metadata (NoDisplay/Hidden, `Terminal=true`,
`OnlyShowIn`/`NotShowIn` against Hyprland, and entries whose categories are
only System/Settings/ConsoleOnly or absent are dropped; Omarchy web apps
stay) and lists the dock's pinned apps first, then alphabetical. The page polls
`GET /desk/state`, which reads `~/.config/octogee/desk.json` and `desk.svg`;
the VM gateway agent writes both from the gateway's bootstrap payload (name,
agent name and look), rendering the shared character drawing, and
keeps the stored `note`. Until the agent has written them the control API
serves the shipped default drawing (`desk/character.svg`, pinned to the shared
drawing by `scripts/go/desktop`) and the default note.
The agent changes the note with `octo-desk note "<text>"` and the style with
`octo-desktop-style familiar|omarchy` from its gateway container; both reach
`POST /desk/note` and `POST /style` through gateway-edge's internal VM
route with the gateway's own credential. `.config/octogee` rides the home
checkpoint, so the note survives VM replacement.

`octo-desktop-style familiar --accent <#rrggbb>` recolours the `octogee`
theme's `accent`, `blue` and `selection` from the agent look colour (the
seven mascot colours have hand-tuned selection tints; any other colour is
mixed with white). The gateway agent re-runs it on a look change only while the
recorded style is Familiar and the current theme is still `octogee`; a plain
`familiar` keeps the accent already installed.

The user's time zone is the IANA zone in their platform record
(`preferences.timeZone`), which a product sets; every consumer re-parses it.
It rides the bootstrap `desk` field into `desk.json`, and the gateway agent
sets the VM's system zone through `POST /timezone` on the control API
(`timedatectl set-timezone`, validated against `/usr/share/zoneinfo`), only
when `GET /timezone` disagrees. The Desk clock formats in that zone and falls
back to the browser's only when `desk.json` has none. The same zone is seeded
into the agent's USER.md (`- **Timezone:**`) and that one line is re-synced
on change.

Acceptance (`acceptance/desk.sh`, run before the style round trip so the
boot-time window state is what it sees) checks the Desk app window is present
and floating with no normal browser window open, the served page, the default note and
SVG in `/desk/state`, `chromium` and `folio` in `/apps` with a
resolvable icon, a `POST /desk/note` round trip into `desk.json`, launch input
validation, a `POST /timezone` round trip against `timedatectl` (and that the
system zone matches `desk.json` once the agent has written one), at least 85%
idle CPU after a 5 s settle with the Desk in front, the Chromium policy file,
and Chromium actually showing the Desk.

## What runs on the VM at boot

| Unit | Role |
| --- | --- |
| `octo-home-disk.service` | oneshot before Docker, the agent, and the desktop: mounts the attached `octogee-home` pd-ssd (formatting it btrfs only when blank) at `/srv/octogee` and binds `/home/octo` from its `desktop-home`, so the user home (gateway data, desktop profile, Documents, checkpoint staging) lives on its own quota-sized disk and image churn on the boot disk cannot fill it; refuses to start the agent or desktop when the disk is missing or holds another filesystem; before seeding a fresh home whose `octogee-home-restore` instance attribute is `checkpoint` it writes the restore gate `/srv/octogee/home-restore.gate`; it retries a metadata server that is unreachable or answers 5xx or 429, and fails closed when it still cannot tell or answers an unexpected value; on an `x11` VM (`octo-desktop-wanted` exits 1) it skips the `/home/octo` bind, so the login home stays on the boot disk and only the X11 gateway container mounts `desktop-home` |
| `octo-grow-root.service` | oneshot before Docker and the agent: grows the root partition to whole mebibytes (`sfdisk` + `partx`), the LUKS mapping on it (`cryptsetup resize` with the boot unlock key) and the btrfs filesystem to fill the boot disk, so `gcloud compute disks resize` plus a reboot recovers a full VM; a no-op when the partition already fills the disk |
| `systemd-zram-setup@zram0.service` | zstd-compressed swap in RAM sized to the machine's memory (`/etc/systemd/zram-generator.conf`), with the image's own reclaim setting (`/etc/sysctl.d/zzz-octogee-computer.conf`: `vm.swappiness=150`, which sorts after Omarchy's memory profiles; Omarchy 4.6 picks its own value from the memory of the machine it was installed on, here the build guest) and Omarchy's `vm.page-cluster=0`, so a memory spike slows the desktop instead of OOM-killing it; acceptance requires it active with swappiness above 100 |
| `octo-seatd.service` | seatd unbound from a VT, so the compositor gets a seat with no console |
| `octo-desktop-wanted` | `ExecCondition` (run as root) of `octo-seatd` and `octo-desktop`: reads the `octogee-computer-desktop` instance attribute and skips both units when it is `x11`, because that VM runs the Hobby X11 desktop inside its gateway container; a missing attribute or `omarchy` starts them, and an unreachable metadata server or any other value fails the units |
| `user-runtime-dir@1000.service` | creates the desktop user's runtime mount before compositor sockets; user linger keeps it alive without an SSH session |
| `octo-desktop.service` | as `octo`, on the user manager's session bus `/run/user/1000/bus` with AT-SPI running: Hyprland on the `vkms` output at 1440x900, wayvnc, noVNC over websockify, the control API, Chromium with its accessibility tree exposed; everything bound to 127.0.0.1 |
| `octo-desktop-lifecycle.service` | root-only Unix socket for checkpoint freeze/thaw and restore stop/start of the desktop plus applications in `user@1000.service`; `stop-home` allows a full-home restore only behind a closed restore gate with the desktop, user manager and sshd inactive and no `octo` processes, and `start` refuses while the gate exists, then starts the user manager, `octo-home-migrate` and the desktop in that order, and sshd whether or not they started |
| `octo-metadata-ssh-keys.service` | installs `octo:` keys from GCE metadata before sshd |
| `octo-gateway-agent.service` | blocks the metadata server for uid 1000, polls instance metadata until `gateway-id`, `gateway-image`, and `octogee-api-url` are set, then pulls the gateway image with the VM's service account and runs the registration agent (`vm-gateway-agent/`) from that image against the host Docker socket, with the home disk mounted at `/srv/octogee` and no view of the boot disk's `/home/octo`. It wants `octo-home-migrate` without requiring it, so it still restarts after a failed migration; Docker keeps requiring the migration. A new image pull requires at least 16 GiB free on the Docker boot filesystem. When space is short, the script first removes the images that no container uses; an already-cached image can start below that threshold. It restarts the agent only when the metadata server answers with a different binding; while the server is unreachable, as it can be for a while after a resume, it keeps the bound agent and retries. Stopping the agent is bounded at 40 seconds, so a Docker daemon that does not answer cannot hold the restart |
| `octo-stepup-grant.socket` | Unix socket `/run/octogee-stepup/grant.sock`, which starts the root `octo-stepup-grant.service` on first use; it reports the current sudo state, and records a sudo grant for a token that octogee-api confirms. Every container on the VM runs as `octo`, so the service trusts the token and not the caller |
| `docker.service` | hosts the gateway and gateway-edge containers the agent manages |

Power: `HandlePowerKey=poweroff`, so a GCE stop completes on the ACPI signal
instead of waiting for the timeout. `sudo` and the polkit rule
(`/etc/polkit-1/rules.d/49-octogee-builder.rules`) both ask
`octo-pam-stepup`. It allows `octo` when the user's gateway settings allow
passwordless sudo, or while a sudo grant is live. Both answers come from files
only root can write, so no `sudo` command waits for the network. Only root can
read the grant; the polkit rule runs its check as polkit's own user, so that
check asks the root service behind `octo-stepup-grant.socket`.

To get a grant, the user signs in again in the app that manages the VM and
gateway-edge passes the resulting token to `octo-stepup-grant.socket`. The root
service behind it asks octogee-api whether the token belongs to the VM's user
and to a sign-in less than 5 minutes old, then writes
`/run/octogee/sudo-grant.json`. The grant ends 15 minutes after the sign-in and
covers only that user and gateway. The token is never stored. Without a grant,
`sudo` never asks for a password: it fails and prints that the VM's user must
authorize it in the app and run the command again. The polkit rule then leaves
the decision to the system's own polkit policy.

greetd is masked because this image's desktop service owns the display. The
runtime-directory dependency prevents logind from mounting over live Wayland
sockets when the first SSH session opens.

Checkpoint freeze covers desktop processes and Omarchy applications launched
through the user's systemd manager. The gateway agent separately pauses its
runtime containers. Arbitrary operator processes started in SSH sessions are
outside these scopes. During a restore of an older, partial checkpoint, the
user manager is stopped and masked in `/run` so an SSH reconnect cannot restart
native applications against the home being replaced; the lifecycle start action
removes that hold.

A full-home restore never replaces a live home. It runs only on a new computer
whose fresh home booted behind the restore gate: `user@1000.service`,
`octo-home-migrate.service`, `octo-desktop.service` and `sshd.service` carry
`ConditionPathExists=!/srv/octogee/home-restore.gate`, so they are skipped while
it exists. The network, the metadata SSH key reconciler, Docker, the lifecycle
socket and the agent still start, because a skipped unit does not fail the units
that require it. The agent downloads and verifies the exact checkpoint, installs
and flushes it, then removes the gate, flushes again and asks the lifecycle to
start the writers, so migration runs against the restored files. If the
migration or the desktop fails, sshd still starts. A failed restore keeps the
gate across retries and reboots. While the gate is closed, each attempt first
sweeps the staging an interrupted attempt left on the home disk, and refuses a
checkpoint the disk cannot hold twice, at error with reason
`insufficient-space`, before downloading it; the archive is deleted as soon as
it is extracted, and the agent retries a failed restore after one minute,
doubling to thirty. The fleet controller creates a checkpoint-restoring computer only from an
image labeled `home-restore=gated-v1`. A retained home never has the gate and
boots as before.

## Encrypted root

Omarchy's installer encrypts every install, so the image's root is a LUKS
volume. Nobody can type a passphrase at a VM's boot, so `customize.sh` runs
Omarchy's own `omarchy-setup-security-passwordless-login` to enroll a key file
(`/crypto_keyfile.bin`) that the initramfs carries, and then removes the
build's passphrase, which leaves the key file as the volume's only key.

Every VM booted from one image carries the same key file, in a boot image on
the unencrypted boot partition. The LUKS layer therefore keeps the installer
and Omarchy's tooling on their supported path; it does not protect the root
from someone who holds the disk. Google Cloud's disk encryption protects the
boot and home disks at rest.

## Pins

| Input | Where |
| --- | --- |
| Omarchy 4.6.0 x86 ISO + sha256 | `build.sh` (`ISO_SHA256`); [official download](https://omarchy.org/) |
| Omarchy `4.6.0-1` and session packages | `customize.sh` checks `OMARCHY_PACKAGE_VERSION` and uses the dated [Arch Linux Archive index](https://archive.archlinux.org/repos/2026/12/02/) for session packages. Pacman can fetch those exact signed files from the official Arch mirror. |
| wlrctl 0.2.2 release archive + sha256 | `../rootfs/usr/share/omarchy/octo-desktop/fetch-wlrctl.sh`; Debian's copy of the upstream release |
| noVNC, websockify | `customize.sh` |
| hyprbars (hyprwm/hyprland-plugins commit) | `customize.sh` (`HYPRBARS_COMMIT`) |
| Dock + window switcher shell plugins | `rootfs/usr/share/omarchy/octo-desktop/plugins/provenance.json` |
| Session scripts | `../rootfs` (shared with the [development container](../docs/development-container.md)) |

## Results

`build.sh` end to end (builder create → registered image): about 11 minutes on
an n2-standard-8 builder; the unattended install itself takes 3 minutes from
the ISO's offline mirror, customization 30 seconds, packaging and upload 3.5
minutes.

`test.sh --stop-start` on `octogee-computer-4-0-2-20260905-0555`,
n2-standard-4, 2026-09-05:

| Metric | Value |
| --- | --- |
| Create to SSH | 42 s |
| Create to desktop healthy (Chromium mapped) | 50 s |
| Guest boot (systemd-analyze) | 2.1 s firmware + 8.3 s loader + 1.1 s kernel + 8.1 s userspace = 19.6 s |
| vkms + vgem loaded | yes |
| Input verified (typed URL changed window title) | yes |
| Home survives stop/start | yes, 29 s from start to SSH |

Findings baked into the pipeline, each cost one build: Omarchy's ISO answers
SSH from the live installer (wait for the installed kernel cmdline); the
installer writes `/etc/sudoers.d/04_octo` with a password rule and sudoers
is last-match-wins (the bootstrap entry sorts after it); Omarchy masks
`NetworkManager-wait-online` (unmask before enabling); the overlay copy must
not carry the payload's ownership onto `/etc`; QEMU unlinks its pidfile on a
clean exit; the seal removes the build key so the poweroff rides the same SSH
session; the builder needs `/dev/kvm` opened; `gcloud compute ssh` with the
default RSA key was refused by fresh VMs on 2026-09-05 while an ed25519 key
delivered the same way worked, so the orchestrator uses its own ed25519 key.

### Why `vkms` and `vgem`

A Compute Engine guest has no VGA or virtio-gpu device and no `/dev/dri`, and
Hyprland's backend needs both a KMS display and a render node. `vkms` supplies
the display and `vgem` the render node; either alone fails (`vkms` only:
"Can't create renderer, no matching devices"; `vgem` only: "not a KMS
device"). Both are stock modules in the Arch kernel Omarchy ships and absent
from Debian's cloud and full kernels, which is why the desktop is a VM rather
than a container on a GKE node.

The spike that chose this measured Omarchy installed unattended under QEMU/KVM
on a Compute Engine host (4 vCPU / 8 GiB), then as a native VM:

| Guest shape | Hyprland up | Chromium mapped | Screenshot | Settled CPU / guest mem |
| --- | --- | --- | --- | --- |
| virtio-vga display device | 0.71 s | 2.5 s | 0.14 s | 2.1 GiB used (Hyprland ~230% at 75 Hz before `vfr`) |
| no display device, `vkms` + `vgem` loaded | 0.43 s | 3.2 s | 0.09 s | Hyprland 0%, Chromium 0%, 1.9 GiB used |
| native Compute Engine VM (n2-standard-4) | 0.46 s | 4.2 s | 0.10 s | Hyprland 0%, Chromium 0%, 2.4 GiB used |

## Candidate acceptance and publication

Build with `--candidate` to register an image without advancing the family:

```bash
desktop/image/build.sh --project <test-project> --candidate
desktop/image/test.sh --project <test-project> --image <candidate-name> --stop-start
```

Acceptance checks the native resize API, screenshot dimensions, and XWayland
geometry at 800×600 and 1024×768, restores 1440×900, and repeats after stop/start.
Missing resize support fails acceptance. The Python acceptance fixtures and
candidate-family behavior run in the scripts CI suite.

### Boot new Builders from a qualified candidate

An operator can use the smoke-tested image for new, empty Builders before publishing a new family head. Set `glm-controller.freshBuilderImage` in a trusted release values file. Pin the immutable numeric Compute image ID, including the quotes. Supply the two digests actually preloaded during the bake.

```yaml
glm-controller:
  freshBuilderImage:
    project: my-image-project
    name: octogee-computer-0123456789abcdef01234567
    id: "1234567890123456789"
    gatewayDigest: "sha256:<64 lowercase hex digits for the Builder>"
    edgeDigest: "sha256:<64 lowercase hex digits for gateway-edge>"
```

When a pin is configured, the Go controller checks its project and both runtime digests against the requested release before allocating a new Builder. During a rollout the pin can arrive before Shared updates. A `fresh-builder-image-mismatch` response (HTTP 409) leaves demand pending. Wait for the release to settle before retrying an operator move. At first boot the named image must still have the configured ID, be ready and active. A failed check blocks the boot even if the family has another image.

An installation without a pin uses its configured family. Retained disks, checkpoint restores and VM replacements keep their own recovery rules. When layering values over an installed pin, use `freshBuilderImage: null` and verify that the rendered controller no longer has `OCTOGEE_FRESH_BUILDER_IMAGE` before relying on family selection. Keep the accepted image until the override is removed. Verify a fresh boot by comparing the boot disk's `sourceImage` and `sourceImageId` with the accepted artifact and checking the guest's image cache and first reply.

### Publish the family

After acceptance, publish the image by assigning that exact image to the
`octogee-computer` family of the project the VMs boot from, the
`imageFamily` in the platform chart's `global.computer.vmSpec`. Existing boot
disks do not change when a family advances; the fleet controller moves a
stopped VM to the current image on its next boot. To replace a VM at once,
call the Admin API's `POST /api/admin/gateways/<gateway-id>/vm/replace`; the
replacement checkpoints the home and restores it onto the new VM. Enlarge a
boot disk and cold-start the VM to apply the new capacity; a suspended VM does
not run `octo-grow-root` until a cold boot.

A parked VM whose user is served by a Shared gateway can be rebuilt from its
home disk, also after a failed update or retirement. Call
`POST /api/admin/users/<uid>/vm/replace` with
`{"force": true, "acceptBootDataLoss": true}`. The request ends a background
update of that VM, powers the VM off, deletes it with its boot disk, keeps the
home disk and retires the VM's gateway, including a retirement that failed
earlier. The user's next start creates a gateway and a VM from the current
image and attaches the home disk. Everything outside the home disk is lost,
along with whatever a suspended VM held in memory. The request is refused, and
changes nothing, while a move, restore, reset or erasure of that user is
unfinished, or while the home still has an archive.

`test.sh --smoke` is the shorter check: boot health and the identities of the
preloaded images, without the UI or the stop and start. Both forms first
require the fresh VM to refuse `sudo`, then opt it in with
`acceptance-passwordless-sudo=true` and wait until it works.

## Automation

No workflow in this repository builds, tests or publishes the VM image; an
operator runs `build.sh` and `test.sh`. [`scripts/distribution/desktop-image.mjs`](../../scripts/distribution/desktop-image.md) validates the
record of an accepted image (project, image name, numeric image ID, source
SHA, input fingerprint and acceptance level) and checks that the live image
still matches it.

Image acceptance verifies the host desktop, browser input, resize, XWayland
geometry, and reboot persistence. It does not start a paired OpenClaw agent;
gateway container and node wiring remain covered by their existing tests.
