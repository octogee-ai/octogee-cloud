package compute

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Archive evidence is portable across the TypeScript and Go workers. Never
// infer ownership from the resource name or the lowercased label alone.
type snapshotResource struct {
	ID, Name, SelfLink, SourceDisk, SourceDiskID, SnapshotType, DiskSizeGb, Status string
	Labels                                                                         map[string]string
	StorageLocations                                                               []string
}

var (
	archiveOwner    = regexp.MustCompile("^[a-zA-Z0-9_-]{1,63}$")
	archiveID       = regexp.MustCompile("^[1-9][0-9]{0,19}$")
	archiveZone     = regexp.MustCompile("^[a-z][a-z0-9-]+[0-9]-[a-z]$")
	archiveMismatch = errors.New("snapshot owner, source, zone or immutable identity changed")
)

func computePath(s string) string {
	for _, host := range []string{"https://www.googleapis.com/compute/v1/", "https://compute.googleapis.com/compute/v1/"} {
		s = strings.TrimPrefix(s, host)
	}
	return s
}
func intentID(fields ...string) string {
	b, _ := json.Marshal(fields)
	h := sha256.Sum256(b)
	s := hex.EncodeToString(h[:])
	return s[:8] + "-" + s[8:12] + "-8" + s[13:16] + "-a" + s[17:20] + "-" + s[20:32]
}

type archiveScope struct{ project, uid, name, source, diskID, zone, size, id string }

func (c *GCEVmClient) archiveScope(uid string, m map[string]any) (archiveScope, error) {
	get := func(k string) string { v, _ := m[k].(string); return v }
	a := archiveScope{project: c.HTTP.ProjectID, uid: uid, name: get("name"), diskID: get("sourceDiskId"), source: get("sourceDisk"), size: fmt.Sprint(m["sizeGb"]), id: get("id")}
	p := strings.Split(a.source, "/")
	n, err := strconv.ParseInt(a.size, 10, 64)
	if !archiveOwner.MatchString(uid) || get("projectId") != a.project || !diskSegment.MatchString(a.name) || !archiveID.MatchString(a.diskID) || len(p) != 6 || p[0] != "projects" || p[1] != a.project || p[2] != "zones" || !archiveZone.MatchString(p[3]) || p[4] != "disks" || !diskSegment.MatchString(p[5]) || err != nil || n < 10 {
		return a, archiveMismatch
	}
	a.zone = p[3]
	return a, nil
}
func (a archiveScope) labels() map[string]string {
	h := sha256.Sum256([]byte(a.uid))
	return map[string]string{"octogee-owner-uid": strings.ToLower(a.uid), "octogee-storage": "customer-home-snapshot", "octogee-owner-binding": hex.EncodeToString(h[:20])}
}
func (a archiveScope) path() string   { return "projects/" + a.project + "/global/snapshots/" + a.name }
func (a archiveScope) region() string { return a.zone[:len(a.zone)-2] }
func (a archiveScope) match(s snapshotResource) bool {
	if !archiveID.MatchString(s.ID) || a.id != "" && a.id != s.ID || s.Name != a.name || s.SnapshotType != "STANDARD" || s.DiskSizeGb != a.size || s.SourceDiskID != a.diskID || computePath(s.SourceDisk) != a.source || len(s.StorageLocations) != 1 || s.StorageLocations[0] != a.region() {
		return false
	}
	for k, v := range a.labels() {
		if s.Labels[k] != v {
			return false
		}
	}
	return true
}
func (c *GCEVmClient) readOwnedSnapshot(ctx context.Context, a archiveScope) (*snapshotResource, error) {
	var s snapshotResource
	if e := c.HTTP.doJSON(ctx, false, http.MethodGet, a.path(), nil, &s); e != nil {
		return nil, e
	}
	if computePath(s.SelfLink) != a.path() || s.Status != "CREATING" && s.Status != "UPLOADING" && s.Status != "READY" {
		return nil, archiveMismatch
	}
	if s.Status != "READY" {
		return nil, nil
	}
	if !a.match(s) {
		return nil, archiveMismatch
	}
	return &s, nil
}
func (c *GCEVmClient) VerifyOwnedSnapshot(ctx context.Context, uid string, snapshot map[string]any) error {
	a, err := c.archiveScope(uid, snapshot)
	if err != nil || !archiveID.MatchString(a.id) {
		return archiveMismatch
	}
	s, err := c.readOwnedSnapshot(ctx, a)
	if err != nil {
		return err
	}
	if s == nil {
		return archiveMismatch
	}
	return nil
}
func (c *GCEVmClient) ArchiveStoppedHome(ctx context.Context, uid string, vm VmDescription, home map[string]any, name string, check func() error) (map[string]any, error) {
	expected := map[string]any{"projectId": home["projectId"], "name": name, "sourceDisk": home["source"], "sourceDiskId": home["id"], "sizeGb": home["sizeGb"]}
	a, err := c.archiveScope(uid, expected)
	if err != nil || check == nil || vm.Zone != a.zone || !archiveID.MatchString(vm.ID) || !diskSegment.MatchString(vm.Name) || path.Base(a.source) != home["name"] {
		return nil, archiveMismatch
	}
	s, err := c.readOwnedSnapshot(ctx, a)
	if IsNotFoundError(err) {
		current, e := c.Get(ctx, a.zone, vm.Name)
		if e != nil {
			return nil, e
		}
		if current == nil || current.ID != vm.ID || current.Metadata["octogee-owner-uid"] != uid || current.Status != "TERMINATED" && current.Status != "STOPPED" {
			return nil, archiveMismatch
		}
		var disk struct {
			ID, Name, SizeGb string
			Labels           map[string]string
			Users            []string
		}
		if e = c.HTTP.doJSON(ctx, false, http.MethodGet, a.source, nil, &disk); e != nil {
			return nil, e
		}
		if disk.ID != a.diskID || disk.Name != home["name"] || disk.SizeGb != a.size || disk.Labels["octogee-owner-uid"] != strings.ToLower(uid) || disk.Labels["octogee-storage"] != "customer-home" || len(disk.Users) != 1 || computePath(disk.Users[0]) != "projects/"+a.project+"/zones/"+a.zone+"/instances/"+vm.Name {
			return nil, archiveMismatch
		}
		if e = check(); e != nil {
			return nil, e
		}
		key := intentID("snapshot", a.path(), a.diskID, vm.ID, uid)
		var op ComputeOperation
		e = c.HTTP.doJSON(ctx, false, http.MethodPost, a.source+"/createSnapshot?requestId="+key, map[string]any{"name": name, "snapshotType": "STANDARD", "labels": a.labels(), "storageLocations": []string{a.region()}}, &op)
		if e != nil {
			return nil, e
		}
		if op.Name == "" {
			return nil, errors.New("missing snapshot operation")
		}
		if e = c.HTTP.WaitZoneOperation(ctx, false, a.zone, op.Name); e != nil {
			return nil, e
		}
		s, err = c.readOwnedSnapshot(ctx, a)
	}
	if err != nil || s == nil {
		return nil, err
	}
	expected["id"] = s.ID
	return expected, nil
}
func (c *GCEVmClient) RestoreOwnedSnapshot(ctx context.Context, uid string, snapshot map[string]any, zone, name string, minimum int64, check func() error) (map[string]any, error) {
	a, err := c.archiveScope(uid, snapshot)
	if err != nil || !archiveZone.MatchString(zone) || zone[:len(zone)-2] != a.region() || !diskSegment.MatchString(name) || minimum < 10 || check == nil {
		return nil, archiveMismatch
	}
	if err = c.VerifyOwnedSnapshot(ctx, uid, snapshot); err != nil {
		return nil, err
	}
	n, _ := strconv.ParseInt(a.size, 10, 64)
	size := max(n, minimum)
	base := "projects/" + a.project + "/zones/" + zone
	target := base + "/disks/" + name
	labels := map[string]string{"octogee-owner-uid": strings.ToLower(uid), "octogee-storage": "customer-home"}
	var d struct {
		ID, Name, SourceSnapshot, SourceSnapshotID, SizeGb, Type, Status string
		Labels                                                           map[string]string
		Users                                                            []string
	}
	err = c.HTTP.doJSON(ctx, false, http.MethodGet, target, nil, &d)
	if IsNotFoundError(err) {
		if err = check(); err != nil {
			return nil, err
		}
		key := intentID("restore", target, a.id, uid, fmt.Sprint(size))
		var op ComputeOperation
		const prefix = "https://www.googleapis.com/compute/v1/"
		if err = c.HTTP.doJSON(ctx, false, http.MethodPost, base+"/disks?requestId="+key, map[string]any{"name": name, "labels": labels, "sizeGb": fmt.Sprint(size), "type": prefix + base + "/diskTypes/pd-balanced", "sourceSnapshot": prefix + a.path()}, &op); err != nil {
			return nil, err
		}
		if op.Name == "" {
			return nil, errors.New("missing restore operation")
		}
		if err = c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name); err != nil {
			return nil, err
		}
		err = c.HTTP.doJSON(ctx, false, http.MethodGet, target, nil, &d)
	}
	if err != nil {
		return nil, err
	}
	if d.Status == "CREATING" || d.Status == "RESTORING" {
		return nil, nil
	}
	if d.Status != "READY" || !archiveID.MatchString(d.ID) || d.Name != name || computePath(d.SourceSnapshot) != a.path() || d.SourceSnapshotID != a.id || d.SizeGb != fmt.Sprint(size) || computePath(d.Type) != base+"/diskTypes/pd-balanced" || len(d.Users) != 0 || !maps.Equal(d.Labels, labels) {
		return nil, archiveMismatch
	}
	return map[string]any{"projectId": a.project, "zone": zone, "name": name, "id": d.ID, "source": target, "diskType": "pd-balanced", "sizeGb": size}, nil
}
func (c *GCEVmClient) EraseOwnedSnapshot(ctx context.Context, uid string, snapshot map[string]any, check func() error) (bool, error) {
	a, err := c.archiveScope(uid, snapshot)
	if err != nil || !archiveID.MatchString(a.id) || check == nil {
		return false, archiveMismatch
	}
	s, err := c.readOwnedSnapshot(ctx, a)
	beta := IsNotFoundError(err)
	target, id := a.path(), a.id
	if beta {
		dir := "projects/" + a.project + "/global/recoverableSnapshots"
		query := url.Values{"filter": {fmt.Sprintf("originalResource.name = %q", a.name)}}
		found := false
		visited := map[string]bool{}
		for {
			var page struct {
				Items []struct {
					ID, Name         string
					OriginalResource snapshotResource
				}
				NextPageToken string
			}
			if err = c.HTTP.doJSON(ctx, true, http.MethodGet, dir+"?"+query.Encode(), nil, &page); err != nil {
				return false, err
			}
			for _, item := range page.Items {
				if item.OriginalResource.ID != a.id {
					continue
				}
				if found || !a.match(item.OriginalResource) || !archiveID.MatchString(item.ID) || !diskSegment.MatchString(item.Name) {
					return false, archiveMismatch
				}
				target, id, found = dir+"/"+item.Name, item.ID, true
			}
			if page.NextPageToken == "" {
				break
			}
			if visited[page.NextPageToken] {
				return false, archiveMismatch
			}
			visited[page.NextPageToken] = true
			query.Set("pageToken", page.NextPageToken)
		}
		if !found {
			return true, nil
		}
	} else if err != nil {
		return false, err
	} else if s == nil {
		return false, archiveMismatch
	}
	if err = check(); err != nil {
		return false, err
	}
	prefix := "https://compute.googleapis.com/compute/v1/"
	if beta {
		prefix = "https://compute.googleapis.com/compute/beta/"
	}
	key := intentID("erase", prefix+target, id)
	var op ComputeOperation
	err = c.HTTP.doJSON(ctx, beta, http.MethodDelete, target+"?requestId="+key, nil, &op)
	if IsNotFoundError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if op.Name == "" {
		return false, errors.New("missing snapshot release operation")
	}
	return false, c.HTTP.WaitGlobalOperation(ctx, beta, op.Name)
}
func (c *GCEVmClient) ArchiveDisksAbsent(ctx context.Context, zone string, names []string) (bool, error) {
	if !archiveZone.MatchString(zone) || len(names) != 2 || names[0] == names[1] || !diskSegment.MatchString(names[0]) || !diskSegment.MatchString(names[1]) {
		return false, archiveMismatch
	}
	return NewHomeDiskClient(c.HTTP).ArchiveDisksAbsent(ctx, zone, names)
}
