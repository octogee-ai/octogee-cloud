package metrics

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type GitKeyRowCount struct {
	Status string
	Reason string
	Count  int64
}

type WorkSnapshot struct {
	States               map[string]int64
	GitKeys              []GitKeyRowCount
	OldestDueSeconds     float64
	GenerationLagSeconds float64
	ExpiredLeases        int64
}

type attemptEntry struct {
	result string
	reason string
	value  int64
}

type hostCallEntry struct {
	host      string
	operation string
	status    string
	sum       float64
	count     int64
}

type Metrics struct {
	mu           sync.Mutex
	attempts     map[string]*attemptEntry
	hostCalls    map[string]*hostCallEntry
	leaseExpired int64
	leasesHeld   int64
}

func New() *Metrics {
	return &Metrics{
		attempts:  make(map[string]*attemptEntry),
		hostCalls: make(map[string]*hostCallEntry),
	}
}

func escapeLabel(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return value
}

func formatLabels(pairs [][2]string) string {
	if len(pairs) == 0 {
		return ""
	}
	parts := make([]string, len(pairs))
	for i, pair := range pairs {
		parts[i] = fmt.Sprintf(`%s="%s"`, pair[0], escapeLabel(pair[1]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func boundedKeyLabels(row GitKeyRowCount) [][2]string {
	status := row.Status
	switch status {
	case "True", "False", "Unknown":
	default:
		status = "Unrecognized"
	}
	reason := row.Reason
	if !types.IsKnownConditionReason(reason) {
		reason = "Unrecognized"
	}
	return [][2]string{{"status", status}, {"reason", reason}}
}

func (m *Metrics) Attempt(result, reason string) {
	key := formatLabels([][2]string{{"result", result}, {"reason", reason}})
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.attempts[key]
	if !ok {
		entry = &attemptEntry{result: result, reason: reason}
		m.attempts[key] = entry
	}
	entry.value++
}

func (m *Metrics) SetLeasesHeld(count int64) {
	m.mu.Lock()
	m.leasesHeld = count
	m.mu.Unlock()
}

func (m *Metrics) LeaseExpiredSeen(count int64) {
	m.mu.Lock()
	m.leaseExpired += count
	m.mu.Unlock()
}

func (m *Metrics) HostCall(host, operation, status string, seconds float64) {
	key := formatLabels([][2]string{{"host", host}, {"operation", operation}, {"status", status}})
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.hostCalls[key]
	if !ok {
		entry = &hostCallEntry{host: host, operation: operation, status: status}
		m.hostCalls[key] = entry
	}
	entry.sum += seconds
	entry.count++
}

func (m *Metrics) Render(snapshot WorkSnapshot) string {
	m.mu.Lock()
	leaseExpired := m.leaseExpired
	leasesHeld := m.leasesHeld
	attemptKeys := make([]string, 0, len(m.attempts))
	for k := range m.attempts {
		attemptKeys = append(attemptKeys, k)
	}
	sort.Strings(attemptKeys)
	attemptsCopy := make([]attemptEntry, 0, len(attemptKeys))
	for _, k := range attemptKeys {
		attemptsCopy = append(attemptsCopy, *m.attempts[k])
	}
	hostKeys := make([]string, 0, len(m.hostCalls))
	for k := range m.hostCalls {
		hostKeys = append(hostKeys, k)
	}
	sort.Strings(hostKeys)
	hostsCopy := make([]hostCallEntry, 0, len(hostKeys))
	for _, k := range hostKeys {
		hostsCopy = append(hostsCopy, *m.hostCalls[k])
	}
	m.mu.Unlock()

	var b strings.Builder
	b.WriteString("# TYPE provisioning_work gauge\n")
	for _, state := range types.ProvisioningWorkStates {
		count := snapshot.States[state]
		fmt.Fprintf(&b, "provisioning_work%s %d\n", formatLabels([][2]string{{"state", state}}), count)
	}

	b.WriteString("# TYPE provisioning_git_keys gauge\n")
	for _, row := range snapshot.GitKeys {
		fmt.Fprintf(&b, "provisioning_git_keys%s %d\n", formatLabels(boundedKeyLabels(row)), row.Count)
	}

	b.WriteString("# TYPE provisioning_oldest_due_seconds gauge\n")
	fmt.Fprintf(&b, "provisioning_oldest_due_seconds %s\n", strconv.FormatFloat(snapshot.OldestDueSeconds, 'g', -1, 64))

	b.WriteString("# TYPE provisioning_generation_lag_seconds gauge\n")
	fmt.Fprintf(&b, "provisioning_generation_lag_seconds %s\n", strconv.FormatFloat(snapshot.GenerationLagSeconds, 'g', -1, 64))

	b.WriteString("# TYPE provisioning_attempts_total counter\n")
	for _, entry := range attemptsCopy {
		lbl := formatLabels([][2]string{{"result", entry.result}, {"reason", entry.reason}})
		fmt.Fprintf(&b, "provisioning_attempts_total%s %d\n", lbl, entry.value)
	}

	b.WriteString("# TYPE provisioning_lease_expired_total counter\n")
	fmt.Fprintf(&b, "provisioning_lease_expired_total %d\n", leaseExpired)

	b.WriteString("# TYPE provisioning_leases_held gauge\n")
	fmt.Fprintf(&b, "provisioning_leases_held %d\n", leasesHeld)

	b.WriteString("# TYPE provisioning_host_call_seconds summary\n")
	for _, entry := range hostsCopy {
		lbl := formatLabels([][2]string{{"host", entry.host}, {"operation", entry.operation}, {"status", entry.status}})
		fmt.Fprintf(&b, "provisioning_host_call_seconds_sum%s %s\n", lbl, strconv.FormatFloat(entry.sum, 'g', -1, 64))
		fmt.Fprintf(&b, "provisioning_host_call_seconds_count%s %d\n", lbl, entry.count)
	}

	return b.String()
}
