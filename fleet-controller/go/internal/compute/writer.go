package compute

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	writerProvider = regexp.MustCompile(`^gce://([a-z][a-z0-9-]+)/([a-z][a-z0-9-]+)/([a-z][a-z0-9-]+)$`)
	instanceNumber = regexp.MustCompile(`^[1-9][0-9]*$`)
)

func ValidWriterNode(project, provider, id string) bool {
	m := writerProvider.FindStringSubmatch(provider)
	return len(m) == 4 && m[1] == project && instanceNumber.MatchString(id)
}

type terminationEntry struct {
	LogName, Timestamp string
	Resource           struct {
		Type   string
		Labels map[string]string
	}
	Operation    struct{ Last bool }
	ProtoPayload struct {
		MethodName, ResourceName, ServiceName string
		Status                                struct{ Code int }
	}
}

const (
	preemptedMethod = "compute.instances.preempted"
	deleteMethod    = "v1.compute.instances.delete"
)

func (e terminationEntry) matches(project, zone, name, id string, since, through time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	a, l := e.ProtoPayload, e.Resource.Labels
	if err != nil || at.Before(since) || at.After(through) || e.Resource.Type != "gce_instance" || l["project_id"] != project || l["zone"] != zone || l["instance_id"] != id || a.ServiceName != "compute.googleapis.com" || a.Status.Code != 0 {
		return false
	}
	parts := strings.Split(a.ResourceName, "/")
	if len(parts) != 6 || parts[0] != "projects" || (parts[1] != project && !instanceNumber.MatchString(parts[1])) || parts[2] != "zones" || parts[3] != zone || parts[4] != "instances" || parts[5] != name {
		return false
	}
	prefix := "projects/" + project + "/logs/cloudaudit.googleapis.com%2F"
	return a.MethodName == preemptedMethod && e.LogName == prefix+"system_event" ||
		a.MethodName == deleteMethod && e.LogName == prefix+"activity" && e.Operation.Last
}

// WriterNodeGone refuses a bare 404 or a reused node name: require positive
// evidence for the original immutable instance ID within this allocation.
func (c *GCEVmClient) WriterNodeGone(ctx context.Context, provider, id string, sinceMS, throughMS int64) (bool, error) {
	if c == nil || c.HTTP == nil || !ValidWriterNode(c.HTTP.ProjectID, provider, id) || sinceMS <= 0 || throughMS < sinceMS {
		return false, nil
	}
	m := writerProvider.FindStringSubmatch(provider)
	project, zone, name := m[1], m[2], m[3]
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	current, err := c.Get(ctx, zone, name)
	if err != nil {
		return false, err
	}
	if current != nil && (current.ID == id || !instanceNumber.MatchString(current.ID) || current.Name != name || current.Zone != zone) {
		return false, nil
	}
	since, through := time.UnixMilli(sinceMS).UTC(), time.UnixMilli(throughMS).UTC()
	prefix := "projects/" + project + "/logs/cloudaudit.googleapis.com%2F"
	filter := fmt.Sprintf(`((logName=%q AND protoPayload.methodName=%q) OR (logName=%q AND protoPayload.methodName=%q AND operation.last=true)) AND resource.type="gce_instance" AND resource.labels.project_id=%q AND resource.labels.zone=%q AND resource.labels.instance_id=%q AND protoPayload.serviceName="compute.googleapis.com" AND timestamp>=%q AND timestamp<=%q`, prefix+"system_event", preemptedMethod, prefix+"activity", deleteMethod, project, zone, id, since.Format(time.RFC3339Nano), through.Format(time.RFC3339Nano))
	var result struct{ Entries []terminationEntry }
	body := map[string]any{"resourceNames": []string{"projects/" + project}, "filter": filter, "orderBy": "timestamp desc", "pageSize": 10}
	if err := c.HTTP.doJSONStatus(ctx, false, http.MethodPost, "https://logging.googleapis.com/v2/entries:list", body, &result, http.StatusOK); err != nil {
		return false, err
	}
	for _, e := range result.Entries {
		if e.matches(project, zone, name, id, since, through) {
			return true, nil
		}
	}
	return false, nil
}
