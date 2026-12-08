# Hobby computer benchmark

Operator experiment: add a GPU-free X11 desktop to the existing Debian isolated
gateway image. TigerVNC supplies the display, Openbox the window manager, and
Chromium the shared visible browser. The installed OpenClaw gateway and desktop
node provide the actual browser and native computer tools. Chromium keeps its
namespace and seccomp sandbox enabled inside GKE Sandbox (gVisor).

This is a diagnostic image, not a fleet release. It has no user identity,
user secrets, service-account token, public ingress, or platform integration.
The local model fixture exercises OpenClaw's real exec tool orchestration without
an external model; its timings do not measure model inference or answer quality.

## Build and run

Run from the repository root. Build on amd64 Linux (local Apple Silicon emulation
is unsuitable for performance measurements). Use an immutable isolated image:

```sh
docker build --platform linux/amd64 \
  --build-arg GATEWAY_IMAGE='<registry>/octogee-gateway-builder@sha256:<digest>' \
  -f desktop/hobby/Dockerfile -t '<registry>/octogee-hobby-benchmark:<tag>' .
docker push '<registry>/octogee-hobby-benchmark:<tag>'
```

Copy `benchmark.yaml` to a temporary file. Replace its image digest and set the
CPU request/limit and `BENCH_CASE` for each run. Set its namespace to a
non-production environment and its compute class to that environment's
Spot-first class, which can fall back to on-demand.
Record the actual node's Spot label; do not infer it from the class name.

```sh
kubectl --context <kube-context> -n <namespace> \
  create configmap hobby-computer-benchmark-scripts --from-file=desktop/hobby
kubectl --context <kube-context> apply -f /tmp/hobby-benchmark.yaml
```

Container readiness is `/home/node/results/ready`, after Chromium, the gateway,
and the paired desktop node are all available. Kubernetes `Running` alone is
insufficient. Watch container logs for startup failure, then run:

```sh
kubectl --context <kube-context> -n <namespace> \
  exec hobby-computer-bench -- /benchmark/workload.sh
```

The workload measures screenshots, native typing/clicking and accessibility,
the actual OpenClaw browser plugin, eight additional tabs with 1,000 table rows
each, a terminal, a file manager, and an agent exec turn producing 10,000 records.
The final accessibility query includes the browser's tab list. Keep the initial
tab count consistent when comparing runs.

Collect authoritative host memory/CPU concurrently with `gke-sample.py`:

```sh
python3 desktop/hobby/gke-sample.py \
  --context <kube-context> --namespace <namespace> --pod hobby-computer-bench \
  --output /tmp/hobby-gke-metrics.jsonl --seconds 600
```

Guest samples are collected once per second; `summarize.py` groups them by
workload phase. gVisor guest CPU excludes host overhead and cannot establish CPU
throttling. Process RSS double-counts shared memory; do not sum it. GKE metrics
report working set at a lower sampling frequency than the guest memory counter.

For persistence, delete the pod, wait for termination, and recreate it with the
same PVC. Run the workload with `BENCH_BROWSER_PHASE=verify`; this asserts the
original HttpOnly cookie and localStorage survive. Verify `workspace/tasks.json`
before the workload overwrites it. The harness removes Chromium's stale
Singleton files only under the assumption that its previous pod has terminated
and it owns the profile exclusively. A production controller must enforce that
ownership. A zonal PVC constrains replacement nodes to the same zone.

Copy only selected metrics, test results, and fixture screenshots out of the pod.
Gateway/node state and runtime password files contain device/auth secrets.
Remove the diagnostic pod, ConfigMap, NetworkPolicy, and PVC when finished;
the temporary PVC's disk is deleted by the StorageClass reclaim policy.

## Selected production tiers

Hobby is an on-demand `e2-medium` GCE VM (2 shared vCPU, 4 GB);
Pro is `e2-standard-2` (2 vCPU / 8 GiB) and Team `e2-standard-4`
(4 vCPU / 16 GiB). The benchmark supports Hobby's core-computer floor;
the full platform still needs qualification at 4 GB before fleet release.

Every tier boots the Omarchy image family. A Hobby VM carries
`octogee-computer-desktop=x11`, so the image keeps the host Omarchy session off
and the gateway container runs the X11 session from the immutable isolated image:
TigerVNC, Openbox, a tint2 dock, and the Desk. The production session lives in
`gateway/hobby-session.sh` with its desktop configuration in
`gateway/hobby-desktop/`; this benchmark image is the bare X11 floor it was
measured on. Browser, computer, CLI, and the OpenClaw Dashboard are available on
every tier. The agent attaches to the same visible Chromium profile as the
user.

A Hobby VM keeps a retained 10 GiB home disk like Pro and Team. The
gateway container's `/home/octo` is the home disk's `desktop-home`; the host
login home stays on the boot disk, out of the gateway's reach. A tier change
reshapes the owner's one VM at its next park: machine type, provisioning
model, desktop, and home size.

The X11 controller creates virtual RandR modes for arbitrary pane dimensions;
local TigerVNC checks covered repeated resizing from 321x241 to 3840x2160.

Before deployment, build the immutable image family, then qualify a TEST Hobby
allocation with gateway-edge and provisioner, native human streaming,
Dashboard and terminal access, representative websites, and replacement during
activity. The isolated benchmark did not include those platform workloads.
