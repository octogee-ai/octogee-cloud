package compute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var diskSegment = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func (c *GCEVmClient) VerifyDetachedOwnerHome(ctx context.Context, home map[string]any, uid string) error {
	name, _ := home["name"].(string)
	zone, _ := home["zone"].(string)
	source := fmt.Sprintf("projects/%s/zones/%s/disks/%s", c.HTTP.ProjectID, zone, name)
	if uid == "" || !diskSegment.MatchString(name) || !diskSegment.MatchString(zone) || home["projectId"] != c.HTTP.ProjectID || home["source"] != source {
		return errors.New("retained home project, zone or disk mismatch")
	}
	var disk struct {
		ID, Name, SizeGb, Type string
		Labels                 map[string]string
		Users                  []string
	}
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, source, nil, &disk); err != nil {
		return err
	}
	if size, ok := home["sizeGb"]; ok && fmt.Sprint(size) != disk.SizeGb {
		return errors.New("retained disk capacity changed")
	}
	id, err := strconv.ParseUint(disk.ID, 10, 64)
	if err != nil || id == 0 || disk.ID != home["id"] || disk.Name != name || disk.Labels["octogee-owner-uid"] != strings.ToLower(uid) || disk.Labels["octogee-storage"] != "customer-home" || len(disk.Users) != 0 {
		return errors.New("retained home ownership or detachment unverified")
	}
	return nil
}

type GuestDisks struct {
	Home          map[string]any
	BootImageID   string
	BootImageName string
	BootDiskID    string
}

func (c *GCEVmClient) VerifiedGuestDisks(ctx context.Context, expected VmDescription, uid, gateway string) (GuestDisks, error) {
	var evidence GuestDisks
	if uid == "" || gateway == "" || expected.ID == "" || expected.Name == "" || expected.Zone == "" {
		return evidence, errors.New("incomplete VM disk identity")
	}
	base := fmt.Sprintf("projects/%s/zones/%s/disks/", c.HTTP.ProjectID, expected.Zone)
	read := func() (string, string, error) {
		vm, err := c.Get(ctx, expected.Zone, expected.Name)
		if err != nil {
			return "", "", err
		}
		if vm == nil || vm.ID != expected.ID || vm.Name != expected.Name || vm.Zone != expected.Zone || vm.Metadata["gateway-id"] != gateway || vm.Metadata["octogee-owner-uid"] != uid || len(vm.Disks) != 2 {
			return "", "", errors.New("guest owner or disk set changed")
		}
		var boot, home string
		for _, d := range vm.Disks {
			name := path.Base(d.Source)
			source := strings.TrimPrefix(strings.TrimPrefix(d.Source, "https://www.googleapis.com/compute/v1/"), "https://compute.googleapis.com/compute/v1/")
			if !diskSegment.MatchString(name) || source != base+name {
				return "", "", errors.New("unexpected disk source")
			}
			if d.Boot {
				boot = name
			} else if !d.AutoDelete && d.DeviceName == "octogee-home" {
				home = name
			}
		}
		if boot == "" || home == "" || boot == home {
			return "", "", errors.New("guest requires a protected home and boot disk")
		}
		return boot, home, nil
	}
	boot, home, err := read()
	if err != nil {
		return evidence, err
	}
	var system struct{ SourceImageID, ID, SourceImage string }
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, base+boot, nil, &system); err != nil {
		return evidence, err
	}
	if id, err := strconv.ParseUint(system.SourceImageID, 10, 64); err != nil || id == 0 {
		return evidence, errors.New("invalid boot image identity")
	}
	if n, e := strconv.ParseUint(system.ID, 10, 64); e != nil || n == 0 {
		return evidence, errors.New("invalid boot disk identity")
	}
	evidence.BootDiskID = system.ID
	evidence.BootImageID = system.SourceImageID
	if system.SourceImage != "" {
		evidence.BootImageName = path.Base(system.SourceImage)
	}
	for i := range 2 {
		var disk struct {
			ID, Name, SizeGb, Type string
			Labels                 map[string]string
		}
		if err := c.HTTP.doJSON(ctx, false, http.MethodGet, base+home, nil, &disk); err != nil {
			return evidence, err
		}
		size, err := strconv.ParseInt(disk.SizeGb, 10, 64)
		typ := path.Base(disk.Type)
		if err != nil || size < 10 || disk.Name != home || typ != "pd-balanced" && typ != "pd-ssd" || disk.Labels["octogee-owner-uid"] != strings.ToLower(uid) {
			return evidence, errors.New("guest home identity or capacity changed")
		}
		if id, err := strconv.ParseUint(disk.ID, 10, 64); err != nil || id == 0 {
			return evidence, errors.New("invalid home disk identity")
		}
		if i == 1 && disk.ID != evidence.Home["id"] {
			return evidence, errors.New("guest home replaced during observation")
		}
		evidence.Home = map[string]any{"projectId": c.HTTP.ProjectID, "zone": expected.Zone, "name": home, "id": disk.ID, "sizeGb": size, "diskType": typ, "source": base + home}
		if i == 0 {
			b, h, err := read()
			if err != nil {
				return evidence, err
			}
			if b != boot || h != home {
				return evidence, errors.New("guest attachments changed")
			}
		}
	}
	var current struct{ SourceImageID, ID, SourceImage string }
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, base+boot, nil, &current); err != nil {
		return evidence, err
	}
	if current.SourceImage != system.SourceImage || current.ID != evidence.BootDiskID || current.SourceImageID != evidence.BootImageID {
		return evidence, errors.New("guest boot disk replaced during observation")
	}
	return evidence, nil
}
func (c *GCEVmClient) EraseDetachedOwnerHome(ctx context.Context, home map[string]any, uid string, check func() error) error {
	if check == nil || uid == "" {
		return errors.New("missing home erasure authority")
	}
	if err := c.VerifyDetachedOwnerHome(ctx, home, uid); err != nil {
		if IsNotFoundError(err) {
			return check()
		}
		return err
	}
	if err := check(); err != nil {
		return err
	}
	var op ComputeOperation
	err := c.HTTP.doJSON(ctx, false, http.MethodDelete, home["source"].(string), nil, &op)
	if err != nil && !IsNotFoundError(err) {
		return err
	}
	if err == nil {
		if op.Name == "" {
			return errors.New("home erasure returned no operation")
		}
		if err := c.HTTP.WaitZoneOperation(ctx, false, home["zone"].(string), op.Name); err != nil {
			return err
		}
	}
	if err := c.VerifyDetachedOwnerHome(ctx, home, uid); !IsNotFoundError(err) {
		return errors.New("home disk absence unverified")
	}
	return check()
}
