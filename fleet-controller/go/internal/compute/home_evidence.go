package compute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
)

type GuestDisks struct {
	Home        map[string]any
	BootImageID string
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
			if name == "." || name == ".." || name == "/" || !(d.Source == base+name || strings.HasSuffix(d.Source, "/"+base+name)) {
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
	var system struct{ SourceImageID string }
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, base+boot, nil, &system); err != nil {
		return evidence, err
	}
	if id, err := strconv.ParseUint(system.SourceImageID, 10, 64); err != nil || id == 0 {
		return evidence, errors.New("invalid boot image identity")
	}
	evidence.BootImageID = system.SourceImageID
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
	return evidence, nil
}
