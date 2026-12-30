package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

const (
	EdgeViewContainer = "octogee-edge-view"
	// edgeViewUnsupportedExit is the helper's answer for a computer that cannot map IDs.
	edgeViewUnsupportedExit = 78
	edgeViewProbeRoot       = EdgeViewRoot + "-probe"
	edgeViewProbeDir        = ".edge-view-probe"
)

// edgeViewScript runs in the host's mount namespace, where Docker resolves the
// folders it binds. Each view is an ID-mapped bind mount: the kernel shows files
// of the person's user as the edge's, and stores what the edge creates as the
// person's. Root stays root, so that Docker can make a mount point inside a
// view as it does in the folder itself. It removes earlier views first, because
// a folder that was replaced since leaves its view on the old one, and leaves
// none behind when it fails. Folders are only ever removed empty. An older
// mount tool ignores the mapping, which the owner check catches. A folder inside
// a view gets a view of its own, and must be that folder and nothing a link in
// its place points to. Only a mount that the kernel refuses, which mount reports
// as 32, and a mapping that was ignored say that this computer cannot map IDs.
const edgeViewScript = `
root=$1 uid=$2 edge_uid=$3 gid=$4 edge_gid=$5 mode=$6 unsupported=$7
shift 7
mounted() { awk -v at="$1" '$5 == at { print $3, $4 }' /proc/self/mountinfo | tail -n 1; }
drop() {
  awk -v r="$root/" 'index($5, r) == 1 { print $5 }' /proc/self/mountinfo | sort -r | while IFS= read -r at; do
    umount "$at" || umount -l "$at"
  done
  for dir in "$root"/* "$root"/.[!.]*; do
    [ ! -d "$dir" ] || rmdir "$dir"
  done
}
mkdir -p "$root"
chown 0:0 "$root"
chmod 0700 "$root"
drop
finish() {
  status=$?
  if [ "$mode" != keep ] || [ "$status" -ne 0 ]; then
    drop || :
    rmdir "$root" || :
    [ -z "${probe:-}" ] || rmdir "$probe" || :
  fi
}
trap finish EXIT
for view; do
  IFS='='
  set -f
  set -- $view
  set +f
  unset IFS
  name=$1 source=$2 sub=${3:-} parent=${4:-}
  if [ "$mode" = probe ]; then
    probe=$source
    mkdir -p "$source"
    chown "$uid:$gid" "$source"
  fi
  [ -z "$sub" ] || source=$source/$sub
  [ -e "$source" ] || mkdir -p "$source"
  [ -d "$source" ] || { echo "$source is not a folder" >&2; exit 1; }
  mkdir "$root/$name"
  mount --bind -o "X-mount.idmap=u:0:0:1 u:$uid:$edge_uid:1 g:0:0:1 g:$gid:$edge_gid:1" "$source" "$root/$name" || {
    [ $? -eq 32 ] || exit 1
    exit "$unsupported"
  }
  if [ -n "$sub" ]; then
    within=$(mounted "$root/$parent")
    [ "${within#* }" != / ] || within=${within% *}' '
    if [ "$(mounted "$root/$name")" != "$within/$sub" ]; then
      echo "$source is not the folder $sub of the view $parent" >&2
      exit 1
    fi
  fi
  if [ "$(stat -c %u:%g "$source")" = "$uid:$gid" ] && [ "$(stat -c %u:%g "$root/$name")" != "$edge_uid:$edge_gid" ]; then
    echo "the view of $source does not show the edge as its owner" >&2
    exit "$unsupported"
  fi
done
`

// edgeViewRefused is a computer that cannot make the views, as opposed to a
// Docker request or a helper that failed for another reason and is tried again.
type edgeViewRefused struct{ output string }

func (e *edgeViewRefused) Error() string {
	return "this computer could not make the edge's view of its folders: " + e.output
}

// mountEdgeViews makes the views and keeps them, or with mode "probe" makes one
// of a new folder and removes both again.
func mountEdgeViews(ctx context.Context, deps *VmAgentDeps, root, mode string, views []EdgeView) error {
	deps.edgeViewMu.Lock()
	defer deps.edgeViewMu.Unlock()
	agent, err := InspectContainer(ctx, deps.Engine, AgentContainer)
	if err != nil {
		return err
	}
	if agent == nil || agent.Image == "" {
		return fmt.Errorf("edge view: %s container not found", AgentContainer)
	}
	entrypoint := []string{
		"/usr/bin/nsenter", "--target", "1", "--mount", "--",
		"/bin/sh", "-euc", edgeViewScript, EdgeViewContainer,
		root, strconv.Itoa(DesktopUID), strconv.Itoa(EdgeUID), strconv.Itoa(DesktopGID), strconv.Itoa(EdgeGID), mode, strconv.Itoa(edgeViewUnsupportedExit),
	}
	for _, view := range views {
		source := view.Source
		if view.Volume {
			resp, err := deps.Engine.Request(ctx, http.MethodGet, "/volumes/"+encodeURIComponent(view.Source), nil, nil)
			if err != nil {
				return err
			}
			if err := assertDockerOK(resp, "inspect volume "+view.Source); err != nil {
				return err
			}
			volume, err := decodeDockerBody[scratchVolume](resp)
			if err != nil {
				return err
			}
			source = volume.Mountpoint
		}
		arg := view.Name + "=" + source
		if view.Sub != "" {
			arg += "=" + view.Sub + "=" + view.Parent
		}
		entrypoint = append(entrypoint, arg)
	}
	if err := RemoveContainer(ctx, deps.Engine, EdgeViewContainer); err != nil {
		return err
	}
	config := map[string]any{
		"Image":           agent.Image,
		"User":            "0:0",
		"NetworkDisabled": true,
		"Entrypoint":      entrypoint,
		"HostConfig": map[string]any{
			"PidMode":       "host",
			"Privileged":    true,
			"RestartPolicy": map[string]string{"Name": "no"},
		},
	}
	if _, err := CreateContainer(ctx, deps.Engine, EdgeViewContainer, config); err != nil {
		return err
	}
	run := func() error {
		if err := StartContainer(ctx, deps.Engine, EdgeViewContainer); err != nil {
			return err
		}
		code, err := WaitContainer(ctx, deps.Engine, EdgeViewContainer)
		if err != nil || code == 0 {
			return err
		}
		output, err := initOutput(ctx, deps.Engine, DockerContainerSpec{Name: EdgeViewContainer})
		if err != nil {
			output = err.Error()
		}
		if code != edgeViewUnsupportedExit {
			return fmt.Errorf("the helper for the edge's views failed with exit %d: %s", code, output)
		}
		return &edgeViewRefused{output: output}
	}
	return errors.Join(run(), RemoveContainer(ctx, deps.Engine, EdgeViewContainer))
}

// edgeUserLayout decides once per agent run whether the edge gets its own user.
// A computer that cannot make the views keeps the edge as the person's user:
// that leaves the edge's credentials readable from the desktop, as before, and
// keeps the computer usable.
func (d *VmAgentDeps) edgeUserLayout(ctx context.Context) (bool, error) {
	d.edgeUserMu.Lock()
	defer d.edgeUserMu.Unlock()
	if d.edgeUser != nil {
		return *d.edgeUser, nil
	}
	// The probe folder is on the disk that holds the person's home.
	err := mountEdgeViews(ctx, d, edgeViewProbeRoot, "probe", []EdgeView{{Name: "probe", Source: d.StateRoot + "/" + edgeViewProbeDir}})
	var refused *edgeViewRefused
	if errors.As(err, &refused) {
		d.keepEdgeAsDesktopUserLocked(err)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	supported := true
	d.edgeUser = &supported
	return true, nil
}

func (d *VmAgentDeps) keepEdgeAsDesktopUserLocked(cause error) {
	unsupported := false
	d.edgeUser = &unsupported
	d.LogError(fmt.Sprintf("[vm-agent] %s; the edge keeps running as the person's user, so its credentials stay readable from the desktop", cause.Error()))
}

// ensureEdgeViews makes the views of the containers that are about to start.
func ensureEdgeViews(ctx context.Context, deps *VmAgentDeps, services []DockerContainerSpec) error {
	for _, svc := range services {
		if len(svc.Views) == 0 {
			continue
		}
		err := mountEdgeViews(ctx, deps, EdgeViewRoot, "keep", svc.Views)
		var refused *edgeViewRefused
		if errors.As(err, &refused) {
			deps.edgeUserMu.Lock()
			deps.keepEdgeAsDesktopUserLocked(err)
			deps.edgeUserMu.Unlock()
		}
		return err
	}
	return nil
}
