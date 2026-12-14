package compute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

type AttachedGuestDisk struct {
	DeviceName string `json:"deviceName"`
	Source     string `json:"source"`
	Name       string `json:"name"`
	Boot       bool   `json:"boot"`
	AutoDelete bool   `json:"autoDelete"`
}

type HomeSnapshotSpec struct {
	SnapshotName     string `json:"snapshotName"`
	SourceDiskName   string `json:"sourceDiskName"`
	Zone             string `json:"zone"`
	SizeGb           int64  `json:"sizeGb"`
	Recoverable      bool   `json:"recoverable,omitempty"`
	RecoverableUntil string `json:"recoverableUntil,omitempty"`
}

type ArchiveDiskCheck struct {
	ArchiveDiskName string `json:"archiveDiskName"`
	Zone            string `json:"zone"`
	Absent          bool   `json:"absent"`
}

type HomeDiskClient struct {
	HTTP *ComputeHTTPClient
}

func NewHomeDiskClient(httpClient *ComputeHTTPClient) *HomeDiskClient {
	return &HomeDiskClient{HTTP: httpClient}
}

func (c *HomeDiskClient) ReadAttachedGuestDisks(ctx context.Context, zone, instanceName string) ([]AttachedGuestDisk, error) {
	var raw struct {
		Disks []struct {
			DeviceName string `json:"deviceName"`
			Source     string `json:"source"`
			Boot       bool   `json:"boot"`
			AutoDelete bool   `json:"autoDelete"`
		} `json:"disks"`
	}
	reqPath := fmt.Sprintf("projects/%s/zones/%s/instances/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(instanceName))
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &raw); err != nil {
		if IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]AttachedGuestDisk, 0, len(raw.Disks))
	for _, d := range raw.Disks {
		out = append(out, AttachedGuestDisk{
			DeviceName: d.DeviceName,
			Source:     d.Source,
			Name:       path.Base(d.Source),
			Boot:       d.Boot,
			AutoDelete: d.AutoDelete,
		})
	}
	return out, nil
}

func (c *HomeDiskClient) RetainHome(ctx context.Context, zone, instanceName, homeDiskName string) error {
	disks, err := c.ReadAttachedGuestDisks(ctx, zone, instanceName)
	if err != nil {
		return err
	}
	for _, d := range disks {
		if (homeDiskName != "" && d.Name == homeDiskName) || (!d.Boot && d.DeviceName == "octogee-home") {
			if !d.AutoDelete {
				return nil
			}
			var op ComputeOperation
			reqPath := fmt.Sprintf("projects/%s/zones/%s/instances/%s/setDiskAutoDelete?deviceName=%s&autoDelete=false",
				url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(instanceName), url.QueryEscape(d.DeviceName))
			if err := c.HTTP.doJSON(ctx, false, http.MethodPost, reqPath, nil, &op); err != nil {
				return err
			}
			return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
		}
	}
	return fmt.Errorf("home disk %q not attached to %s/%s", homeDiskName, zone, instanceName)
}

func (c *HomeDiskClient) VerifyDetachedHome(ctx context.Context, zone, diskName string) (bool, error) {
	var raw struct {
		Name  string   `json:"name"`
		Users []string `json:"users"`
	}
	reqPath := fmt.Sprintf("projects/%s/zones/%s/disks/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(diskName))
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &raw); err != nil {
		if IsNotFoundError(err) {
			return false, fmt.Errorf("home disk %s not found in zone %s", diskName, zone)
		}
		return false, err
	}
	return len(raw.Users) == 0, nil
}

func (c *HomeDiskClient) DeleteRetainedHome(ctx context.Context, zone, diskName string) error {
	var op ComputeOperation
	reqPath := fmt.Sprintf("projects/%s/zones/%s/disks/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(diskName))
	if err := c.HTTP.doJSON(ctx, false, http.MethodDelete, reqPath, nil, &op); err != nil {
		if IsNotFoundError(err) {
			return nil
		}
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *HomeDiskClient) ExpandHome(ctx context.Context, zone, diskName string, newSizeGiB int64) (int64, error) {
	if newSizeGiB <= 0 {
		return 0, errors.New("ExpandHome requires a positive size in GiB")
	}
	var current struct {
		SizeGb string `json:"sizeGb"`
	}
	diskPath := fmt.Sprintf("projects/%s/zones/%s/disks/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(diskName))
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, diskPath, nil, &current); err != nil {
		return 0, err
	}
	curSize, _ := strconv.ParseInt(current.SizeGb, 10, 64)
	if curSize >= newSizeGiB {
		return curSize, nil
	}
	var op ComputeOperation
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, diskPath+"/resize", map[string]any{
		"sizeGb": strconv.FormatInt(newSizeGiB, 10),
	}, &op); err != nil {
		return 0, err
	}
	if err := c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name); err != nil {
		return 0, err
	}
	return newSizeGiB, nil
}

func (c *HomeDiskClient) SnapshotStoppedHome(ctx context.Context, zone, diskName, snapshotName string, labels map[string]string) (*HomeSnapshotSpec, error) {
	if diskName == "" || snapshotName == "" {
		return nil, errors.New("SnapshotStoppedHome requires diskName and snapshotName")
	}
	var op ComputeOperation
	reqPath := fmt.Sprintf("projects/%s/zones/%s/disks/%s/createSnapshot", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(diskName))
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, reqPath, map[string]any{
		"name":   snapshotName,
		"labels": labels,
	}, &op); err != nil {
		return nil, err
	}
	if err := c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name); err != nil {
		return nil, err
	}
	return c.VerifyHomeSnapshot(ctx, snapshotName)
}

func (c *HomeDiskClient) VerifyHomeSnapshot(ctx context.Context, snapshotName string) (*HomeSnapshotSpec, error) {
	var raw struct {
		Name         string `json:"name"`
		Status       string `json:"status"`
		DiskSizeGb   string `json:"diskSizeGb"`
		SourceDisk   string `json:"sourceDisk"`
		SnapshotType string `json:"snapshotType"`
	}
	reqPath := fmt.Sprintf("projects/%s/global/snapshots/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(snapshotName))
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &raw); err != nil {
		if IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	if raw.Status != "READY" {
		return nil, fmt.Errorf("snapshot %s is in status %s (expected READY)", snapshotName, raw.Status)
	}
	sz, _ := strconv.ParseInt(raw.DiskSizeGb, 10, 64)
	return &HomeSnapshotSpec{
		SnapshotName:   raw.Name,
		SourceDiskName: path.Base(raw.SourceDisk),
		SizeGb:         sz,
	}, nil
}

func (c *HomeDiskClient) RestoreHomeFromSnapshot(ctx context.Context, zone, newDiskName, snapshotName string, sizeGiB int64, labels map[string]string) error {
	payload := map[string]any{
		"name":           newDiskName,
		"sourceSnapshot": fmt.Sprintf("projects/%s/global/snapshots/%s", c.HTTP.ProjectID, snapshotName),
		"type":           fmt.Sprintf("projects/%s/zones/%s/diskTypes/pd-balanced", c.HTTP.ProjectID, zone),
		"labels":         labels,
	}
	if sizeGiB > 0 {
		payload["sizeGb"] = strconv.FormatInt(sizeGiB, 10)
	}
	var op ComputeOperation
	reqPath := fmt.Sprintf("projects/%s/zones/%s/disks", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone))
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, reqPath, payload, &op); err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *HomeDiskClient) EraseHomeSnapshot(ctx context.Context, snapshotName string, betaRecoverable bool) error {
	var op ComputeOperation
	reqPath := fmt.Sprintf("projects/%s/global/snapshots/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(snapshotName))
	err := c.HTTP.doJSON(ctx, betaRecoverable, http.MethodDelete, reqPath, nil, &op)
	if err != nil {
		if IsNotFoundError(err) {
			return nil
		}
		return err
	}
	return c.HTTP.WaitGlobalOperation(ctx, betaRecoverable, op.Name)
}

func (c *HomeDiskClient) ReadArchiveBootDisk(ctx context.Context, zone, diskName string) (bool, error) {
	var raw struct {
		Name string `json:"name"`
	}
	reqPath := fmt.Sprintf("projects/%s/zones/%s/disks/%s", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.PathEscape(diskName))
	err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &raw)
	if err != nil {
		if IsNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return raw.Name != "", nil
}

func (c *HomeDiskClient) ArchiveDisksAbsent(ctx context.Context, zone string, diskNames []string) (bool, error) {
	for _, name := range diskNames {
		exists, err := c.ReadArchiveBootDisk(ctx, zone, name)
		if err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}
	return true, nil
}

func ParseDfUsageBytes(dfOutput string) (usedBytes int64, totalBytes int64, ok bool) {
	lines := strings.Split(strings.TrimSpace(dfOutput), "\n")
	if len(lines) < 2 {
		return 0, 0, false
	}
	fields := strings.Fields(lines[1])
	if len(fields) < 4 {
		return 0, 0, false
	}
	totalKB, err1 := strconv.ParseInt(fields[1], 10, 64)
	usedKB, err2 := strconv.ParseInt(fields[2], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return usedKB * 1024, totalKB * 1024, true
}
