package adminapi

import (
	"fmt"
	"sort"
	"strconv"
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

// VMDiskUsageSample is the home disk of a gateway VM. BootSizeBytes is zero
// when the VM's agent does not report its boot disk.
type VMDiskUsageSample struct {
	GatewayID     string
	SizeBytes     int64
	FreeBytes     int64
	BootSizeBytes int64
	BootFreeBytes int64
	ObservedAt    int64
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

type MigrationCompletedSample struct {
	Flow           string
	Engine         string
	Outcome        string
	TotalMs        int64
	QueueWaitMs    int64
	ExecutionMs    int64
	CutoverPauseMs *int64
}

type MigrationPhaseSample struct {
	Flow       string
	Phase      string
	DurationMs int64
}

type histogramBucket struct {
	counts []int64
	sumMs  int64
	count  int64
}

type promHistogram struct {
	name       string
	help       string
	labelNames []string
	bounds     []float64
	series     map[string]*histogramBucket
}

func newPromHistogram(name, help string, labelNames []string, bounds []float64) promHistogram {
	return promHistogram{
		name:       name,
		help:       help,
		labelNames: labelNames,
		bounds:     bounds,
		series:     map[string]*histogramBucket{},
	}
}

func (h *promHistogram) observe(labelValues []string, durationMs int64) {
	if durationMs < 0 {
		durationMs = 0
	}
	if h.series == nil {
		h.series = map[string]*histogramBucket{}
	}
	key := strings.Join(labelValues, "\x00")
	bucket := h.series[key]
	if bucket == nil {
		bucket = &histogramBucket{counts: make([]int64, len(h.bounds))}
		h.series[key] = bucket
	}
	sec := float64(durationMs) / 1000.0
	for i, bound := range h.bounds {
		if sec <= bound {
			bucket.counts[i]++
		}
	}
	bucket.sumMs += durationMs
	bucket.count++
}

func (h *promHistogram) snapshot() promHistogram {
	copied := promHistogram{
		name:       h.name,
		help:       h.help,
		labelNames: h.labelNames,
		bounds:     h.bounds,
		series:     make(map[string]*histogramBucket, len(h.series)),
	}
	for k, v := range h.series {
		counts := make([]int64, len(v.counts))
		copy(counts, v.counts)
		copied.series[k] = &histogramBucket{
			counts: counts,
			sumMs:  v.sumMs,
			count:  v.count,
		}
	}
	return copied
}

func (h *promHistogram) render(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n", h.name, h.help)
	fmt.Fprintf(b, "# TYPE %s histogram\n", h.name)
	keys := make([]string, 0, len(h.series))
	for k := range h.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts := strings.Split(k, "\x00")
		if len(parts) != len(h.labelNames) {
			continue
		}
		var labels strings.Builder
		for i, name := range h.labelNames {
			if i > 0 {
				labels.WriteByte(',')
			}
			fmt.Fprintf(&labels, "%s=\"%s\"", name, escapePromLabel(parts[i]))
		}
		labelStr := labels.String()
		entry := h.series[k]
		for i, bound := range h.bounds {
			fmt.Fprintf(b, "%s_bucket{%s,le=\"%s\"} %d\n", h.name, labelStr, strconv.FormatFloat(bound, 'f', -1, 64), entry.counts[i])
		}
		fmt.Fprintf(b, "%s_bucket{%s,le=\"+Inf\"} %d\n", h.name, labelStr, entry.count)
		fmt.Fprintf(b, "%s_sum{%s} %.3f\n", h.name, labelStr, float64(entry.sumMs)/1000.0)
		fmt.Fprintf(b, "%s_count{%s} %d\n", h.name, labelStr, entry.count)
	}
}

var (
	migrationDurationBuckets     = []float64{1, 2, 5, 10, 15, 30, 45, 60, 90, 120, 180, 300, 600, 1200}
	migrationQueueWaitBuckets    = []float64{0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300}
	migrationCutoverPauseBuckets = []float64{0.25, 0.5, 1, 2, 5, 10, 15, 30, 60, 120}
	migrationPhaseBuckets        = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300}
)

func metricLabelOrUnknown(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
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
	stalledOperations      []StalledOperationSample
	disruptionSnapshot     DisruptionSnapshotSample
	migrationDuration      promHistogram
	migrationQueueWait     promHistogram
	migrationExecution     promHistogram
	migrationCutoverPause  promHistogram
	migrationPhase         promHistogram
	migrationAttempts      map[string]int64
	erasureAgentsInDoubt   int64
}

func NewMetricsRegistry() *MetricsRegistry {
	m := &MetricsRegistry{
		configRoll:             map[string]int64{},
		disruptionObservations: map[string]int64{},
		migrationAttempts:      map[string]int64{},
	}
	m.initMigrationHistograms()
	return m
}

func (m *MetricsRegistry) initMigrationHistograms() {
	m.migrationDuration = newPromHistogram(
		"glm_migration_duration_seconds",
		"End-to-end duration of completed user migrations in seconds.",
		[]string{"flow", "engine", "outcome"},
		migrationDurationBuckets,
	)
	m.migrationQueueWait = newPromHistogram(
		"glm_migration_queue_wait_seconds",
		"Queue wait duration before first migration attempt in seconds.",
		[]string{"flow", "engine"},
		migrationQueueWaitBuckets,
	)
	m.migrationExecution = newPromHistogram(
		"glm_migration_execution_duration_seconds",
		"Execution duration from first migration attempt to completion in seconds.",
		[]string{"flow", "engine", "outcome"},
		migrationDurationBuckets,
	)
	m.migrationCutoverPause = newPromHistogram(
		"glm_migration_cutover_pause_seconds",
		"Cutover pause duration from source drain/quiesce to cutover commit in seconds.",
		[]string{"flow", "engine"},
		migrationCutoverPauseBuckets,
	)
	m.migrationPhase = newPromHistogram(
		"glm_migration_phase_duration_seconds",
		"Duration of individual migration execution phases in seconds.",
		[]string{"flow", "phase"},
		migrationPhaseBuckets,
	)
}

func (m *MetricsRegistry) ensureMigrationInitLocked() {
	if m.migrationDuration.name == "" {
		m.initMigrationHistograms()
	}
	if m.migrationAttempts == nil {
		m.migrationAttempts = map[string]int64{}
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
	m.stalledOperations = nil
	m.disruptionSnapshot = DisruptionSnapshotSample{}
	m.initMigrationHistograms()
	m.migrationAttempts = map[string]int64{}
	m.erasureAgentsInDoubt = 0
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
	m.stalledOperations = nil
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
			GatewayID:     s.GatewayID,
			SizeBytes:     sz,
			FreeBytes:     free,
			BootSizeBytes: s.BootSizeBytes,
			BootFreeBytes: s.BootFreeBytes,
			ObservedAt:    s.ObservedAt,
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

func (m *MetricsRegistry) RecordMigrationCompleted(sample MigrationCompletedSample) {
	if m == nil {
		return
	}
	flow := metricLabelOrUnknown(sample.Flow)
	engine := metricLabelOrUnknown(sample.Engine)
	outcome := metricLabelOrUnknown(sample.Outcome)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureMigrationInitLocked()
	m.migrationDuration.observe([]string{flow, engine, outcome}, sample.TotalMs)
	m.migrationQueueWait.observe([]string{flow, engine}, sample.QueueWaitMs)
	m.migrationExecution.observe([]string{flow, engine, outcome}, sample.ExecutionMs)
	if sample.CutoverPauseMs != nil {
		m.migrationCutoverPause.observe([]string{flow, engine}, *sample.CutoverPauseMs)
	}
}

func (m *MetricsRegistry) RecordMigrationPhase(sample MigrationPhaseSample) {
	if m == nil {
		return
	}
	flow := metricLabelOrUnknown(sample.Flow)
	phase := metricLabelOrUnknown(sample.Phase)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureMigrationInitLocked()
	m.migrationPhase.observe([]string{flow, phase}, sample.DurationMs)
}

func (m *MetricsRegistry) RecordErasureAgentInDoubt() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.erasureAgentsInDoubt++
}

func (m *MetricsRegistry) RecordMigrationAttempt(flow, engine, result string) {
	if m == nil {
		return
	}
	key := strings.Join([]string{
		metricLabelOrUnknown(flow),
		metricLabelOrUnknown(engine),
		metricLabelOrUnknown(result),
	}, "\x00")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureMigrationInitLocked()
	m.migrationAttempts[key]++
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
	m.ensureMigrationInitLocked()
	migrationDuration := m.migrationDuration.snapshot()
	migrationQueueWait := m.migrationQueueWait.snapshot()
	migrationExecution := m.migrationExecution.snapshot()
	migrationCutoverPause := m.migrationCutoverPause.snapshot()
	migrationPhase := m.migrationPhase.snapshot()
	migrationAttempts := make(map[string]int64, len(m.migrationAttempts))
	for k, v := range m.migrationAttempts {
		migrationAttempts[k] = v
	}
	stalled := append([]StalledOperationSample(nil), m.stalledOperations...)
	provFn := m.provisioningMetrics
	erasureAgentsInDoubt := m.erasureAgentsInDoubt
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

	b.WriteString("# HELP glm_gateway_vm_disk_size_bytes Home disk filesystem size reported by each running gateway VM.\n")
	b.WriteString("# TYPE glm_gateway_vm_disk_size_bytes gauge\n")
	for _, s := range vmDiskUsage {
		fmt.Fprintf(&b, "glm_gateway_vm_disk_size_bytes{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.SizeBytes)
	}

	b.WriteString("# HELP glm_gateway_vm_disk_free_bytes Home disk filesystem bytes still free on each running gateway VM.\n")
	b.WriteString("# TYPE glm_gateway_vm_disk_free_bytes gauge\n")
	for _, s := range vmDiskUsage {
		fmt.Fprintf(&b, "glm_gateway_vm_disk_free_bytes{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.FreeBytes)
	}

	b.WriteString("# HELP glm_gateway_vm_disk_observed_timestamp_seconds Unix time of each running gateway VM's last disk report.\n")
	b.WriteString("# TYPE glm_gateway_vm_disk_observed_timestamp_seconds gauge\n")
	for _, s := range vmDiskUsage {
		fmt.Fprintf(&b, "glm_gateway_vm_disk_observed_timestamp_seconds{gateway_id=\"%s\"} %.3f\n", escapePromLabel(s.GatewayID), float64(s.ObservedAt)/1000.0)
	}

	b.WriteString("# HELP glm_gateway_vm_boot_disk_size_bytes Boot disk filesystem size reported by each running gateway VM.\n")
	b.WriteString("# TYPE glm_gateway_vm_boot_disk_size_bytes gauge\n")
	for _, s := range vmDiskUsage {
		if s.BootSizeBytes > 0 {
			fmt.Fprintf(&b, "glm_gateway_vm_boot_disk_size_bytes{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.BootSizeBytes)
		}
	}

	b.WriteString("# HELP glm_gateway_vm_boot_disk_free_bytes Boot disk filesystem bytes still free on each running gateway VM. Images are pulled to this disk.\n")
	b.WriteString("# TYPE glm_gateway_vm_boot_disk_free_bytes gauge\n")
	for _, s := range vmDiskUsage {
		if s.BootSizeBytes > 0 {
			fmt.Fprintf(&b, "glm_gateway_vm_boot_disk_free_bytes{gateway_id=\"%s\"} %d\n", escapePromLabel(s.GatewayID), s.BootFreeBytes)
		}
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

	b.WriteString("# HELP glm_operation_stalled Fleet operation that has stopped making progress; state is parked once it stops retrying until an operator resumes it, and account-inactive when its account must be active first.\n")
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

	migrationDuration.render(&b)
	migrationQueueWait.render(&b)
	migrationExecution.render(&b)
	migrationCutoverPause.render(&b)
	migrationPhase.render(&b)

	b.WriteString("# HELP glm_migration_attempts_total User migration execution attempts by flow, engine, and result.\n")
	b.WriteString("# TYPE glm_migration_attempts_total counter\n")
	attemptKeys := make([]string, 0, len(migrationAttempts))
	for k := range migrationAttempts {
		attemptKeys = append(attemptKeys, k)
	}
	sort.Strings(attemptKeys)
	for _, k := range attemptKeys {
		parts := strings.Split(k, "\x00")
		if len(parts) != 3 {
			continue
		}
		fmt.Fprintf(&b, "glm_migration_attempts_total{flow=\"%s\",engine=\"%s\",result=\"%s\"} %d\n",
			escapePromLabel(parts[0]), escapePromLabel(parts[1]), escapePromLabel(parts[2]), migrationAttempts[k])
	}

	b.WriteString("# HELP glm_erasure_agents_in_doubt_total Chat accounts that a finished erasure left because they are not proven to belong to the erased account.\n")
	b.WriteString("# TYPE glm_erasure_agents_in_doubt_total counter\n")
	fmt.Fprintf(&b, "glm_erasure_agents_in_doubt_total %d\n", erasureAgentsInDoubt)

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
