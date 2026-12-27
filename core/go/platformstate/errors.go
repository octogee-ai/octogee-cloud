package platformstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

type RecordKey struct {
	Aggregate string
	Key       string
}

func (r RecordKey) describe() string {
	b, _ := json.Marshal(r.Key)
	return fmt.Sprintf("%s %s", r.Aggregate, string(b))
}

func describeValue(v any) string {
	if v == nil {
		return "absent"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

type FenceMismatchError struct {
	Record   RecordKey
	Fence    string
	Expected any
	Actual   any
}

func (e *FenceMismatchError) Error() string {
	return fmt.Sprintf("%s fence %s expected %s, found %s", e.Record.describe(), e.Fence, describeValue(e.Expected), describeValue(e.Actual))
}

type MissingRecordError struct {
	Record RecordKey
	Cause  error
}

func (e *MissingRecordError) Error() string {
	return fmt.Sprintf("%s does not exist", e.Record.describe())
}

func (e *MissingRecordError) Unwrap() error {
	return e.Cause
}

type AlreadyExistsError struct {
	Record RecordKey
	Cause  error
}

func (e *AlreadyExistsError) Error() string {
	return fmt.Sprintf("%s already exists", e.Record.describe())
}

func (e *AlreadyExistsError) Unwrap() error {
	return e.Cause
}

type DuplicateRecordError struct {
	Aggregate string
	Lookup    string
	Value     string
	KeysFound []string
}

func (e *DuplicateRecordError) Error() string {
	b, _ := json.Marshal(e.Value)
	return fmt.Sprintf("%s lookup %s = %s matched %d records: %s", e.Aggregate, e.Lookup, string(b), len(e.KeysFound), strings.Join(e.KeysFound, ", "))
}

type UnsupportedOperationError struct {
	Backend   string
	Operation string
	Reason    string
}

func (e *UnsupportedOperationError) Error() string {
	return fmt.Sprintf("%s platform state store cannot run %s: %s", e.Backend, e.Operation, e.Reason)
}

type ContentionExhaustedError struct {
	Backend          string
	TransactionLabel string
	Attempts         int
	Cause            error
}

func (e *ContentionExhaustedError) Error() string {
	return fmt.Sprintf("%s transaction %s gave up after %d contended attempts", e.Backend, e.TransactionLabel, e.Attempts)
}

func (e *ContentionExhaustedError) Unwrap() error {
	return e.Cause
}

type MalformedRecordError struct {
	Record RecordKey
	Detail string
}

func (e *MalformedRecordError) Error() string {
	return fmt.Sprintf("%s is malformed: %s", e.Record.describe(), e.Detail)
}

type BackendFailureError struct {
	Backend   string
	Operation string
	Cause     error
}

func (e *BackendFailureError) Error() string {
	msg := ""
	if e.Cause != nil {
		msg = e.Cause.Error()
	}
	return fmt.Sprintf("%s platform state store failed during %s: %s", e.Backend, e.Operation, msg)
}

func (e *BackendFailureError) Unwrap() error {
	return e.Cause
}

func IsPlatformStateError(err error) bool {
	var (
		fence       *FenceMismatchError
		missing     *MissingRecordError
		exists      *AlreadyExistsError
		dup         *DuplicateRecordError
		unsupported *UnsupportedOperationError
		contention  *ContentionExhaustedError
		malformed   *MalformedRecordError
		backend     *BackendFailureError
	)
	return errors.As(err, &fence) ||
		errors.As(err, &missing) ||
		errors.As(err, &exists) ||
		errors.As(err, &dup) ||
		errors.As(err, &unsupported) ||
		errors.As(err, &contention) ||
		errors.As(err, &malformed) ||
		errors.As(err, &backend)
}

const (
	sqlStateSerializationFailure = "40001"
	sqlStateDeadlockDetected     = "40P01"
	sqlStateUniqueViolation      = "23505"
	sqlStateForeignKeyViolation  = "23503"
	sqlStateLockNotAvailable     = "55P03"
)

var tableAggregates = map[string]string{
	"operations":                           "operation",
	"operation_audits":                     "operation-audit",
	"gateway_recovery_receipts":            "gateway-recovery-receipt",
	"gateways":                             "gateway",
	"gateway_releases":                     "gateway-release",
	"gateway_assignments":                  "gateway-assignment",
	"gateway_vm_runtime":                   "gateway-vm-runtime",
	"gateway_turn_capability_keys":         "gateway",
	"gateway_sleep_state":                  "sleep-state",
	"fleet_registry":                       "fleet-registry",
	"shared_pool_scaler_state":             "shared-pool-scaler",
	"platform_release_record":              "platform-release",
	"migration_transfer_tasks":             "migration-transfer-task",
	"orchestrator_config":                  "orchestrator-config",
	"writer_quiescence":                    "writer-quiescence",
	"channel_host_admin":                   "mattermost-admin",
	"channel_identities":                   "channel-identity",
	"platform_config":                      "platform-config",
	"users":                                "builder",
	"user_agents":                          "builder-agent",
	"placement_receipts":                   "placement-receipt",
	"schedule_transfers":                   "schedule-transfer",
	"agent_stores":                         "agent-store",
	"user_accounts":                        "user-account",
	"user_agent_models":                    "agent-model-selection",
	"session_model_audit":                  "session-model-audit",
	"user_model_credentials":               "model-credential",
	"user_subscription_links":              "subscription-link",
	"subscription_flows":                   "subscription-flow",
	"user_connector_integrations":          "connector-integration",
	"connect_flows":                        "connect-flow",
	"workspaces":                           "workspace",
	"workspace_members":                    "workspace-member",
	"workspace_projects":                   "workspace-project",
	"workspace_channels":                   "workspace-channel",
	"workspace_project_members":            "workspace-project-member",
	"project_membership_grants":            "project-membership-grant",
	"project_membership_teams":             "project-membership-team",
	"activity_receipts":                    "activity-receipt",
	"user_agent_identities":                "builder-agent-identity",
	"user_secrets":                         "builder-secret",
	"gateway_tickets":                      "gateway-ticket",
	"control_tickets":                      "control-ticket",
	"control_sessions":                     "control-session",
	"model_broker_tokens":                  "model-broker-token",
	"model_broker_gateway_tokens":          "model-broker-gateway-token",
	"gateway_access_audit":                 "gateway-access-audit",
	"user_deletion_jobs":                   "customer-deletion-job",
	"anonymous_operational_archives":       "anonymous-operational-archive",
	"agent_imports":                        "agent-import",
	"agent_import_pointers":                "agent-import-pointer",
	"chat_artifact_jobs":                   "chat-artifact-job",
	"workspace_storage_accounting":         "workspace-storage-accounting",
	"workspace_storage_accounting_entries": "workspace-storage-accounting",
	"project_agent_delivery_intents":       "project-agent-delivery-intent",
	"project_agent_handoffs":               "project-agent-handoff",
}

var (
	uniqueDetailRe        = regexp.MustCompile(`(?s)^Key \((.+)\)=\((.*)\) already exists\.$`)
	missingParentDetailRe = regexp.MustCompile(`(?s)^Key \((.+)\)=\((.*)\) is not present in table "([^"]+)"\.$`)
)

func SQLState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && len(pgErr.Code) == 5 {
		return pgErr.Code
	}
	return ""
}

func IsContention(err error) bool {
	code := SQLState(err)
	return code == sqlStateSerializationFailure || code == sqlStateDeadlockDetected
}

// IsBusy reports that a write lost to other writers and changed nothing, so the
// caller can repeat it. Unlike IsContention it includes a lock timeout, which
// transactions do not retry because they already waited for it.
func IsBusy(err error) bool {
	var exhausted *ContentionExhaustedError
	return IsContention(err) || SQLState(err) == sqlStateLockNotAvailable || errors.As(err, &exhausted)
}

func IsConnectionLoss(err error) bool {
	if err == nil {
		return false
	}
	code := SQLState(err)
	if strings.HasPrefix(code, "08") || code == "57P01" || code == "57P02" || code == "57P03" {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection terminated") ||
		strings.Contains(msg, "connection is closed") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "conn closed")
}

func TranslateWriteError(err error, record RecordKey) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case sqlStateUniqueViolation:
		if strings.HasSuffix(pgErr.ConstraintName, "_pkey") || pgErr.ConstraintName == "operation_audits_idempotency_key_key" {
			return &AlreadyExistsError{Record: record, Cause: err}
		}
		agg := tableAggregates[pgErr.TableName]
		if agg == "" {
			agg = record.Aggregate
		}
		lookup := pgErr.ConstraintName
		val := ""
		if m := uniqueDetailRe.FindStringSubmatch(pgErr.Detail); len(m) == 3 {
			lookup = m[1]
			val = m[2]
		}
		return &DuplicateRecordError{
			Aggregate: agg,
			Lookup:    lookup,
			Value:     val,
			KeysFound: []string{record.Key},
		}
	case sqlStateForeignKeyViolation:
		if m := missingParentDetailRe.FindStringSubmatch(pgErr.Detail); len(m) == 4 {
			if parentAgg, ok := tableAggregates[m[3]]; ok {
				key := strings.Join(strings.Split(m[2], ", "), "/")
				return &MissingRecordError{
					Record: RecordKey{Aggregate: parentAgg, Key: key},
					Cause:  err,
				}
			}
		}
		return err
	default:
		return err
	}
}
