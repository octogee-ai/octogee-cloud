package compute

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

// BootReplacementWindow identifies the original and replacement VM using
// immutable Compute IDs. The inclusive bounds are Unix milliseconds.
type BootReplacementWindow struct {
	InstanceName, Zone, PreviousInstanceID, InstanceID string
	StartedAt, EndedAt                                 int64
}

// VerifyBootReplacement accepts only a complete, unambiguous provider history.
// A name can be reused, so both IDs and the ordering must match the receipt.
func (c *GCEVmClient) VerifyBootReplacement(ctx context.Context, w BootReplacementWindow) (bool, error) {
	if !diskSegment.MatchString(w.InstanceName) || !archiveZone.MatchString(w.Zone) ||
		!archiveID.MatchString(w.InstanceID) || !archiveID.MatchString(w.PreviousInstanceID) ||
		w.PreviousInstanceID == w.InstanceID || w.StartedAt <= 0 || w.StartedAt > w.EndedAt {
		return false, nil
	}
	target := "https://www.googleapis.com/compute/v1/" + c.instancePath(w.Zone, w.InstanceName)
	q := url.Values{"filter": {`targetLink eq "` + regexp.QuoteMeta(target) + `"`}, "maxResults": {"500"}}
	endpoint := "projects/" + url.PathEscape(c.HTTP.ProjectID) + "/zones/" + w.Zone + "/operations?" + q.Encode()
	var page struct {
		NextPageToken string
		Items         []struct {
			TargetLink, OperationType, TargetID, Status, InsertTime, EndTime string
			Error, HTTPErrorStatusCode                                       json.RawMessage
		}
	}
	if err := c.HTTP.doJSONStatus(ctx, false, http.MethodGet, endpoint, nil, &page, http.StatusOK); err != nil {
		return false, err
	}
	if page.NextPageToken != "" {
		return false, nil
	}
	var deleted, inserted time.Time
	for _, op := range page.Items {
		if op.TargetLink != target || (op.OperationType != "delete" && op.OperationType != "insert") {
			continue
		}
		start, err := time.Parse(time.RFC3339Nano, op.InsertTime)
		if err != nil {
			return false, nil
		}
		if start.UnixMilli() < w.StartedAt || start.UnixMilli() > w.EndedAt {
			continue
		}
		end, err := time.Parse(time.RFC3339Nano, op.EndTime)
		if err != nil || end.Before(start) || end.UnixMilli() > w.EndedAt || op.Status != "DONE" || op.Error != nil || op.HTTPErrorStatusCode != nil {
			return false, nil
		}
		switch {
		case op.OperationType == "delete" && op.TargetID == w.PreviousInstanceID && deleted.IsZero():
			deleted = end
		case op.OperationType == "insert" && op.TargetID == w.InstanceID && inserted.IsZero():
			inserted = start
		default:
			return false, nil
		}
	}
	return !deleted.IsZero() && !inserted.IsZero() && !deleted.After(inserted), nil
}
