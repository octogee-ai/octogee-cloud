package adminapi

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

type ConfigRollSample struct {
	Stage     string
	Result    string
	GatewayID string
	Revision  string
}

type StalledOperationSample struct {
	OperationID      string
	Kind             string
	Reason           string
	State            string
	QueuedOperations int
}

type GatewayHealthSample struct {
	InitialProvisioning bool
	GatewayID           string
	AvailableReplicas   int
}

type VMDiskUsageSample struct {
	GatewayID  string
	SizeBytes  int64
	FreeBytes  int64
	ObservedAt int64
}

type DisruptionObservationSample struct {
	Cause         string
	Source        string
	CapacityClass string
	Namespace     string
	NowMs         int64
}

type DisruptionSnapshotSample struct {
	SpotNodes          int
	OnDemandNodes      int
	UnknownNodes       int
	GatewayPods        int
	PendingGatewayPods int
	NowMs              int64
}

type PlacementAutomationMetricSample struct {
	Owner               string
	YieldedAt           *int64
	Phase               string
	PendingObservations int
}

var placementAutomationPhases = [][2]string{
	{"fleet-controller", "fleet-controller"},
	{"client", "handoff-pending"},
	{"client", "client"},
}

type MetricsRegistry struct {
	mu                     sync.Mutex
	reconcileOk            int64
	reconcileFail          int64
	lastSuccessMs          *int64
	gatewayHealth          []GatewayHealthSample
	gatewayFailures        []string
	vmDiskUsage            []VMDiskUsageSample
	configRoll             map[string]int64
	disruptionObservations map[string]int64
	disruptionLastObserved *int64
	provisioningMetrics    func() string
	placementAutomation    *PlacementAutomationMetricSample
	stalledOperations      []StalledOperationSample
	disruptionSnapshot     DisruptionSnapshotSample
}

func NewMetricsRegistry() *MetricsRegistry {
	return &MetricsRegistry{
		configRoll:             map[string]int64{},
		disruptionObservations: map[string]int64{},
	}
}

func (m *MetricsRegistry) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconcileOk = 0
	m.reconcileFail = 0
	m.lastSuccessMs = nil
	m.gatewayHealth = nil
	m.gatewayFailures = nil
	m.vmDiskUsage = nil
	m.configRoll = map[string]int64{}
	m.disruptionObservations = map[string]int64{}
	m.disruptionLastObserved = nil
	m.provisioningMetrics = nil
	m.placementAutomation = nil
	m.stalledOperations = nil
	m.disruptionSnapshot = DisruptionSnapshotSample{}
}

func (m *MetricsRegistry) SetProvisioningMetricsSource(fn func() string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.provisioningMetrics = fn
}

func (m *MetricsRegistry) RecordReconcile(ok bool, nowMs int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ok {
		m.reconcileOk++
		v := nowMs
		m.lastSuccessMs = &v
	} else {
		m.reconcileFail++
	}
}

func (m *MetricsRegistry) RecordConfigRoll(sample ConfigRollSample) {
	key := strings.Join([]string{sample.GatewayID, sample.Revision, sample.Stage, sample.Result}, "\x00")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.configRoll[key]++
}

// Clear the last leader snapshot without resetting process counters or
// detaching the provisioning metrics source when a replica loses its lease.
func (m *MetricsRegistry) ClearLeaderGauges() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastSuccessMs = nil
	m.gatewayHealth, m.gatewayFailures, m.vmDiskUsage = nil, nil, nil
	m.stalledOperations, m.placementAutomation = nil, nil
	m.disruptionLastObserved = nil
	m.disruptionSnapshot = DisruptionSnapshotSample{}
}

func (m *MetricsRegistry) RecordGatewayFailures(ids []string) {
	ordered := append([]string(nil), ids...)
	sort.Strings(ordered)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gatewayFailures = ordered
}

func (m *MetricsRegistry) RecordGatewayHealth(samples []GatewayHealthSample) {
	copied := make([]GatewayHealthSample, len(samples))
	for i, s := range samples {
		avail := s.AvailableReplicas
		if avail < 0 {
			avail = 0
		}
		copied[i] = GatewayHealthSample{
			GatewayID:           s.GatewayID,
			AvailableReplicas:   avail,
			InitialProvisioning: s.InitialProvisioning,
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gatewayHealth = copied
}

func (m *MetricsRegistry) RecordVMDiskUsage(samples []VMDiskUsageSample) {
	copied := make([]VMDiskUsageSample, len(samples))
	for i, s := range samples {
		sz := s.SizeBytes
		if sz < 0 {
			sz = 0
		}
		free := s.FreeBytes
		if free < 0 {
			free = 0
		}
		copied[i] = VMDiskUsageSample{
			GatewayID:  s.GatewayID,
			SizeBytes:  sz,
			FreeBytes:  free,
			ObservedAt: s.ObservedAt,
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vmDiskUsage = copied
}

func disruptionKey(s DisruptionObservationSample) string {
	return strings.Join([]string{s.Cause, s.Source, s.CapacityClass, s.Namespace}, "\x00")
}

func (m *MetricsRegistry) InitializeDisruptionObservation(s DisruptionObservationSample) {
	key := disruptionKey(s)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.disruptionObservations[key]; !ok {
		m.disruptionObservations[key] = 0
	}
}

func (m *MetricsRegistry) RecordDisruptionObservation(s DisruptionObservationSample) {
	key := disruptionKey(s)
	nowMs := s.NowMs
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disruptionObservations[key]++
	if nowMs > 0 {
		v := nowMs
		m.disruptionLastObserved = &v
	}
}

func (m *MetricsRegistry) RecordDisruptionSnapshot(s DisruptionSnapshotSample) {
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		return v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disruptionSnapshot = DisruptionSnapshotSample{
		SpotNodes:          clamp(s.SpotNodes),
		OnDemandNodes:      clamp(s.OnDemandNodes),
		UnknownNodes:       clamp(s.UnknownNodes),
		GatewayPods:        clamp(s.GatewayPods),
		PendingGatewayPods: clamp(s.PendingGatewayPods),
	}
	if s.NowMs > 0 {
		v := s.NowMs
		m.disruptionLastObserved = &v
	}
}

func (m *MetricsRegistry) RecordStalledOperations(samples []StalledOperationSample) {
	copied := make([]StalledOperationSample, len(samples))
	copy(copied, samples)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stalledOperations = copied
}

func (m *MetricsRegistry) RecordPlacementAutomation(sample *PlacementAutomationMetricSample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sample == nil {
		m.placementAutomation = nil
		return
	}
	copied := *sample
	if copied.Phase == "handoff-pending" && copied.PendingObservations == 0 {
		copied.PendingObservations = 1
		if m.placementAutomation != nil && m.placementAutomation.Phase == copied.Phase {
			copied.PendingObservations += m.placementAutomation.PendingObservations
		}
	}
	if sample.YieldedAt != nil {
		v := *sample.YieldedAt
		copied.YieldedAt = &v
	}
	m.placementAutomation = &copied
}

func (m *MetricsRegistry) Render() string {
	m.mu.Lock()
	reconcileOk := m.reconcileOk
	reconcileFail := m.reconcileFail
	lastSuccessMs := m.lastSuccessMs
	gatewayHealth := append([]GatewayHealthSample(nil), m.gatewayHealth...)
	failedIDs := append([]string(nil), m.gatewayFailures...)
	vmDiskUsage := append([]VMDiskUsageSample(nil), m.vmDiskUsage...)
	configRoll := make(map[string]int64, len(m.configRoll))
	for k, v := range m.configRoll {
		configRoll[k] = v
	}
	disruptions := make(map[string]int64, len(m.disruptionObservations))
	for k, v := range m.disruptionObservations {
		disruptions[k] = v
	}
	disruptionLastObserved := m.disruptionLastObserved
	snap := m.disruptionSnapshot
	var automation *PlacementAutomationMetricSample
	if m.placementAutomation != nil {
		cp := *m.placementAutomation
		automation = &cp
	}
	stalled := append([]StalledOperationSample(nil), m.stalledOperations...)
	provFn := m.provisioningMetrics
	m.mu.Unlock()

	lastSuccessSec := 0.0
	if lastSuccessMs != nil {
		lastSuccessSec = float64(*lastSuccessMs) / 1000.0
	}
	disruptionSec := 0.0
	if disruptionLastObserved != nil {
		disruptionSec = float64(*disruptionLastObserved) / 1000.0
	}

	var b strings.Builder
	b.WriteString("# HELP glm_reconcile_total Fleet reconcile ticks by result.\n")
	b.WriteString("# TYPE glm_reconcile_total counter\n")
	fmt.Fprintf(&b, "glm_reconcile_total{result=\"ok\"} %d\n", reconcileOk)
	fmt.Fprintf(&b, "glm_reconcile_total{result=\"fail\"} %d\n", reconcileFail)

	b.WriteString("# HELP glm_reconcile_last_success_timestamp_seconds Unix time of the last successful reconcile tick.\n")
	b.WriteString("# TYPE glm_reconcile_last_success_timestamp_seconds gauge\n")
	fmt.Fprintf(&b, "glm_reconcile_last_success_timestamp_seconds %.3f\n", lastSuccessSec)

	b.WriteString("# HELP glm_gateway_reconcile_failed Gateway failed individual reconciliation in the latest sweep.\n# TYPE glm_gateway_reconcile_failed gauge\n")
	for _, id := range failedIDs {
		fmt.Fprintf(&b, "glm_gateway_reconcile_failed{gateway_id=\"%s\"} 1\n", escapePromLabel(id))
	}
	b.WriteString("# HELP glm_gateway_initial_provisioning Desired-running cluster gateway awaiting its first live release.\n# TYPE glm_gateway_initial_provisioning gauge\n")
	for _, s := range gatewayHealth {
		if s.InitialProvisioning {
			fmt.Fprintf(&b, "glm_gateway_initial_provisioning{gateway_id=\"%s\"} 1\n", escapePromLabel(s.GatewayID))
		}
	}
	b.WriteString("# HELP glm_gateway_available_replicas Available Kubernetes replicas for each desired-running gateway.\n")
	b.WriteString("# TYPE glm_gateway_available_replicas gauge\n")
	for _, s := range gatewayHealth {
		fmt.Fprintf(&b, "glm_gateway_available_replicas{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.AvailableReplicas)
	}

	b.WriteString("# HELP glm_gateway_desired_running_unavailable Desired-running gateway has no available Kubernetes replica.\n")
	b.WriteString("# TYPE glm_gateway_desired_running_unavailable gauge\n")
	for _, s := range gatewayHealth {
		unavail := 1
		if s.AvailableReplicas > 0 {
			unavail = 0
		}
		fmt.Fprintf(&b, "glm_gateway_desired_running_unavailable{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), unavail)
	}

	b.WriteString("# HELP glm_gateway_vm_disk_size_bytes Boot disk filesystem size reported by each running gateway VM.\n")
	b.WriteString("# TYPE glm_gateway_vm_disk_size_bytes gauge\n")
	for _, s := range vmDiskUsage {
		fmt.Fprintf(&b, "glm_gateway_vm_disk_size_bytes{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.SizeBytes)
	}

	b.WriteString("# HELP glm_gateway_vm_disk_free_bytes Boot disk filesystem bytes still free on each running gateway VM.\n")
	b.WriteString("# TYPE glm_gateway_vm_disk_free_bytes gauge\n")
	for _, s := range vmDiskUsage {
		fmt.Fprintf(&b, "glm_gateway_vm_disk_free_bytes{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.FreeBytes)
	}

	b.WriteString("# HELP glm_gateway_vm_disk_observed_timestamp_seconds Unix time of each running gateway VM's last disk report.\n")
	b.WriteString("# TYPE glm_gateway_vm_disk_observed_timestamp_seconds gauge\n")
	for _, s := range vmDiskUsage {
		fmt.Fprintf(&b, "glm_gateway_vm_disk_observed_timestamp_seconds{gateway_id=\"%s\"} %.3f\n", escapePromLabel(s.GatewayID), float64(s.ObservedAt)/1000.0)
	}

	b.WriteString("# HELP glm_config_roll_total Durable config roll fencing outcomes.\n")
	b.WriteString("# TYPE glm_config_roll_total counter\n")
	rollKeys := make([]string, 0, len(configRoll))
	for k := range configRoll {
		rollKeys = append(rollKeys, k)
	}
	sort.Strings(rollKeys)
	for _, k := range rollKeys {
		parts := strings.Split(k, "\x00")
		if len(parts) != 4 {
			continue
		}
		fmt.Fprintf(&b, "glm_config_roll_total{gateway_id=\"%s\",revision_id=\"%s\",stage=\"%s\",result=\"%s\"} %d\n",
			escapePromLabel(parts[0]), escapePromLabel(parts[1]), escapePromLabel(parts[2]), escapePromLabel(parts[3]), configRoll[k])
	}

	b.WriteString("# HELP glm_disruption_observations_total Kubernetes disruption observations emitted by the controller.\n")
	b.WriteString("# TYPE glm_disruption_observations_total counter\n")
	disKeys := make([]string, 0, len(disruptions))
	for k := range disruptions {
		disKeys = append(disKeys, k)
	}
	sort.Strings(disKeys)
	for _, k := range disKeys {
		parts := strings.Split(k, "\x00")
		if len(parts) != 4 {
			continue
		}
		fmt.Fprintf(&b, "glm_disruption_observations_total{cause=\"%s\",source=\"%s\",capacity_class=\"%s\",namespace=\"%s\"} %d\n",
			escapePromLabel(parts[0]), escapePromLabel(parts[1]), escapePromLabel(parts[2]), escapePromLabel(parts[3]), disruptions[k])
	}

	b.WriteString("# HELP glm_disruption_last_observed_timestamp_seconds Unix time of the last disruption observer observation.\n")
	b.WriteString("# TYPE glm_disruption_last_observed_timestamp_seconds gauge\n")
	fmt.Fprintf(&b, "glm_disruption_last_observed_timestamp_seconds %.3f\n", disruptionSec)

	b.WriteString("# HELP glm_disruption_nodes Current node capacity classification observed by the disruption observer.\n")
	b.WriteString("# TYPE glm_disruption_nodes gauge\n")
	fmt.Fprintf(&b, "glm_disruption_nodes{capacity_class=\"spot\"} %d\n", snap.SpotNodes)
	fmt.Fprintf(&b, "glm_disruption_nodes{capacity_class=\"on-demand\"} %d\n", snap.OnDemandNodes)
	fmt.Fprintf(&b, "glm_disruption_nodes{capacity_class=\"unknown\"} %d\n", snap.UnknownNodes)

	b.WriteString("# HELP glm_disruption_gateway_pods Current gateway pods observed by the disruption observer.\n")
	b.WriteString("# TYPE glm_disruption_gateway_pods gauge\n")
	fmt.Fprintf(&b, "glm_disruption_gateway_pods %d\n", snap.GatewayPods)

	b.WriteString("# HELP glm_disruption_pending_gateway_pods Current Pending gateway pods observed by the disruption observer.\n")
	b.WriteString("# TYPE glm_disruption_pending_gateway_pods gauge\n")
	fmt.Fprintf(&b, "glm_disruption_pending_gateway_pods %d\n", snap.PendingGatewayPods)

	if automation != nil {
		b.WriteString("# HELP glm_placement_automation_owner Placement automation owner and handoff phase; 1 marks the current one.\n")
		b.WriteString("# TYPE glm_placement_automation_owner gauge\n")
		for _, item := range placementAutomationPhases {
			val := 0
			if automation.Owner == item[0] && automation.Phase == item[1] {
				val = 1
			}
			fmt.Fprintf(&b, "glm_placement_automation_owner{owner=\"%s\",phase=\"%s\"} %d\n", item[0], item[1], val)
		}
		yieldedSec := 0.0
		if automation.YieldedAt != nil {
			yieldedSec = float64(*automation.YieldedAt) / 1000.0
		}
		b.WriteString("# HELP glm_placement_automation_yielded_timestamp_seconds Unix time the fleet controller yielded placement automation to the client; 0 when it has not.\n")
		b.WriteString("# TYPE glm_placement_automation_yielded_timestamp_seconds gauge\n")
		fmt.Fprintf(&b, "glm_placement_automation_yielded_timestamp_seconds %.3f\n", yieldedSec)

		b.WriteString("# HELP glm_placement_automation_handoff_pending_observations Consecutive observations of a handoff to the client still awaiting the fleet controller's yield.\n")
		b.WriteString("# TYPE glm_placement_automation_handoff_pending_observations gauge\n")
		fmt.Fprintf(&b, "glm_placement_automation_handoff_pending_observations %d\n", automation.PendingObservations)
	}

	b.WriteString("# HELP glm_operation_stalled Fleet operation that has stopped making progress; state is parked once it stops retrying until an operator resumes it.\n")
	b.WriteString("# TYPE glm_operation_stalled gauge\n")
	for _, s := range stalled {
		fmt.Fprintf(&b, "glm_operation_stalled{operation_id=\"%s\",kind=\"%s\",reason=\"%s\",state=\"%s\"} 1\n",
			escapePromLabel(s.OperationID), escapePromLabel(s.Kind), escapePromLabel(s.Reason), escapePromLabel(s.State))
	}

	b.WriteString("# HELP glm_operation_stalled_queued_operations Conflicting operations queued behind each stalled fleet operation.\n")
	b.WriteString("# TYPE glm_operation_stalled_queued_operations gauge\n")
	for _, s := range stalled {
		fmt.Fprintf(&b, "glm_operation_stalled_queued_operations{operation_id=\"%s\"} %d\n", escapePromLabel(s.OperationID), s.QueuedOperations)
	}

	if provFn != nil {
		b.WriteString(provFn())
	}
	return b.String()
}

func escapePromLabel(v string) string {
	v = strings.ReplaceAll(v, "\\", "\\\\")
	v = strings.ReplaceAll(v, "\"", "\\\"")
	v = strings.ReplaceAll(v, "\n", "\\n")
	return v
}
