#!/bin/bash
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

PROVIDER="gcp"
GCP_REGION="${GCP_REGION:-us-central1}"
SUBNET_RANGE="${SUBNET_RANGE:-10.0.0.0/20}"
MACHINE_TYPE="${MACHINE_TYPE:-e2-standard-4}"
SQL_TIER="${SQL_TIER:-db-custom-2-7680}"
SQL_AVAILABILITY="${SQL_AVAILABILITY:-REGIONAL}"
NETWORK_NAME="${CLUSTER_NAME}"
SQL_INSTANCE="${CLUSTER_NAME}"
NODES_ACCOUNT="${CLUSTER_NAME}-nodes"
FILES_ACCOUNT="${CLUSTER_NAME}-files"
FILES_KSA_NAME="${FILES_KSA_NAME:-${FILES_ACCOUNT}}"
LEGACY_HMAC=0
if [ -n "${GCP_ZONE:-}" ]; then
  CLUSTER_LOCATION=(--zone "${GCP_ZONE}")
else
  CLUSTER_LOCATION=(--region "${GCP_REGION}")
fi

g() {
  gcloud --project "${GCP_PROJECT}" --quiet "$@"
}

enable_apis() {
  step "Google Cloud APIs"
  g services enable compute.googleapis.com container.googleapis.com sqladmin.googleapis.com \
    servicenetworking.googleapis.com storage.googleapis.com iam.googleapis.com >/dev/null
}

ensure_network() {
  step "Network and Cloud NAT"
  g compute networks describe "${NETWORK_NAME}" >/dev/null 2>&1 \
    || g compute networks create "${NETWORK_NAME}" --subnet-mode=custom >/dev/null
  g compute networks subnets describe "${NETWORK_NAME}" --region "${GCP_REGION}" >/dev/null 2>&1 \
    || g compute networks subnets create "${NETWORK_NAME}" \
      --network="${NETWORK_NAME}" --region "${GCP_REGION}" --range="${SUBNET_RANGE}" \
      --enable-private-ip-google-access --enable-flow-logs >/dev/null
  g compute routers describe "${NETWORK_NAME}" --region "${GCP_REGION}" >/dev/null 2>&1 \
    || g compute routers create "${NETWORK_NAME}" --network "${NETWORK_NAME}" --region "${GCP_REGION}" >/dev/null
  g compute routers nats describe "${NETWORK_NAME}" --router "${NETWORK_NAME}" --region "${GCP_REGION}" >/dev/null 2>&1 \
    || g compute routers nats create "${NETWORK_NAME}" --router "${NETWORK_NAME}" --region "${GCP_REGION}" \
      --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges \
      --enable-logging --log-filter=ERRORS_ONLY >/dev/null
  g compute addresses describe "${NETWORK_NAME}-sql" --global >/dev/null 2>&1 \
    || g compute addresses create "${NETWORK_NAME}-sql" --global --purpose=VPC_PEERING \
      --prefix-length=20 --network="${NETWORK_NAME}" >/dev/null
  if [ -z "$(g services vpc-peerings list --network="${NETWORK_NAME}" --format='value(peering)')" ]; then
    g services vpc-peerings connect --service=servicenetworking.googleapis.com \
      --ranges="${NETWORK_NAME}-sql" --network="${NETWORK_NAME}" >/dev/null
  fi
}

ensure_service_account() {
  local account_id="${1}" display_name="${2}" email
  email="${account_id}@${GCP_PROJECT}.iam.gserviceaccount.com"
  if ! g iam service-accounts describe "${email}" >/dev/null 2>&1; then
    g iam service-accounts create "${account_id}" --display-name="${display_name}" >/dev/null
  fi
  g iam service-accounts describe "${email}" --format='value(email)'
}

ensure_nodes_account() {
  local email role
  email="$(ensure_service_account "${NODES_ACCOUNT}" "GKE node pool")"
  [ -n "${email}" ] || die "could not create the ${NODES_ACCOUNT} service account"
  for role in \
    roles/logging.logWriter \
    roles/monitoring.metricWriter \
    roles/stackdriver.resourceMetadata.writer \
    roles/artifactregistry.reader; do
    g projects add-iam-policy-binding "${GCP_PROJECT}" \
      --member="serviceAccount:${email}" --role="${role}" --condition=None >/dev/null
  done
  printf '%s\n' "${email}"
}

ensure_cluster() {
  if ! g container clusters describe "${CLUSTER_NAME}" "${CLUSTER_LOCATION[@]}" >/dev/null 2>&1; then
    step "GKE cluster (about 10 minutes)"
    local node_email
    node_email="$(ensure_nodes_account)"
    g container clusters create "${CLUSTER_NAME}" "${CLUSTER_LOCATION[@]}" \
      --network "${NETWORK_NAME}" --subnetwork "${NETWORK_NAME}" \
      --enable-ip-alias --enable-private-nodes --enable-dataplane-v2 --release-channel regular \
      --enable-dns-access --no-enable-ip-access \
      --machine-type "${MACHINE_TYPE}" --num-nodes 1 \
      --enable-autoscaling --min-nodes 1 --max-nodes 3 \
      --service-account "${node_email}" \
      --workload-pool "${GCP_PROJECT}.svc.id.goog" --workload-metadata=GKE_METADATA \
      --enable-shielded-nodes --shielded-secure-boot --shielded-integrity-monitoring \
      --security-posture=standard --workload-vulnerability-scanning=standard >/dev/null
    step "GKE gVisor sandbox node pool"
    g container node-pools create "gvisor-pool" --cluster "${CLUSTER_NAME}" "${CLUSTER_LOCATION[@]}" \
      --machine-type "${MACHINE_TYPE}" --image-type COS_CONTAINERD --sandbox type=gvisor \
      --num-nodes 1 --enable-autoscaling --min-nodes 0 --max-nodes 4 \
      --service-account "${node_email}" \
      --workload-metadata=GKE_METADATA \
      --enable-shielded-nodes --shielded-secure-boot --shielded-integrity-monitoring >/dev/null
  elif [ "$(g container clusters describe "${CLUSTER_NAME}" "${CLUSTER_LOCATION[@]}" \
    --format='value(controlPlaneEndpointsConfig.dnsEndpointConfig.allowExternalTraffic)')" != True ]; then
    step "DNS access to the GKE control plane"
    g container clusters update "${CLUSTER_NAME}" "${CLUSTER_LOCATION[@]}" --enable-dns-access >/dev/null
  fi
  g container clusters get-credentials "${CLUSTER_NAME}" "${CLUSTER_LOCATION[@]}" --dns-endpoint >/dev/null
  KUBE_CONTEXT="$(kubectl config current-context)"
}

set_postgres_password() {
  (
    umask 077
    local workdir auth_cfg payload_file op_resp op_name status attempt
    workdir="$(mktemp -d)"
    trap 'rm -rf "${workdir}"' EXIT
    auth_cfg="${workdir}/auth.curl"
    payload_file="${workdir}/payload.json"
    op_resp="${workdir}/op.json"

    {
      printf 'header = "Authorization: Bearer '
      gcloud auth print-access-token --quiet | tr -d '\r\n'
      printf '"\n'
    } > "${auth_cfg}"
    grep -q 'Authorization: Bearer [^"]' "${auth_cfg}" \
      || die "could not obtain a Google Cloud access token"

    {
      printf '{"name":"postgres","password":"'
      secret_value platform-credentials postgres-password | sed 's/\\/\\\\/g; s/"/\\"/g' | tr -d '\r\n'
      printf '"}\n'
    } > "${payload_file}"
    grep -q '"password":"[^"]' "${payload_file}" \
      || die "platform-credentials postgres-password is empty"

    curl -fsS --max-time 30 -K "${auth_cfg}" -X PUT \
      -H "Content-Type: application/json" \
      -H "X-Goog-User-Project: ${GCP_PROJECT}" \
      --data-binary @- \
      "https://sqladmin.googleapis.com/v1/projects/${GCP_PROJECT}/instances/${SQL_INSTANCE}/users?name=postgres" \
      < "${payload_file}" > "${op_resp}"

    op_name="$(sed -n 's/.*"name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${op_resp}" | head -n 1)"
    for ((attempt = 1; attempt <= 60; attempt++)); do
      if grep -q '"error"[[:space:]]*:[[:space:]]*{' "${op_resp}"; then
        die "Cloud SQL rejected setting the postgres password"
      fi
      status="$(sed -n 's/.*"status"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${op_resp}" | head -n 1)"
      [ "${status}" = "DONE" ] && return 0
      [ -n "${op_name}" ] || die "Cloud SQL did not return an operation name when setting the postgres password"
      sleep 2
      curl -fsS --max-time 30 -K "${auth_cfg}" \
        -H "X-Goog-User-Project: ${GCP_PROJECT}" \
        "https://sqladmin.googleapis.com/v1/projects/${GCP_PROJECT}/operations/${op_name}" \
        > "${op_resp}"
    done
    die "timed out waiting for Cloud SQL to set the postgres password"
  )
}

ensure_database() {
  if ! g sql instances describe "${SQL_INSTANCE}" >/dev/null 2>&1; then
    step "Cloud SQL for PostgreSQL 16 (about 15 minutes)"
    g sql instances create "${SQL_INSTANCE}" --database-version=POSTGRES_16 --edition=ENTERPRISE \
      --tier="${SQL_TIER}" --region="${GCP_REGION}" \
      --network="projects/${GCP_PROJECT}/global/networks/${NETWORK_NAME}" --no-assign-ip \
      --availability-type="${SQL_AVAILABILITY}" --storage-size=20 --storage-auto-increase \
      --backup-start-time=03:00 --enable-point-in-time-recovery \
      --retain-backups-on-delete --database-flags=cloudsql.iam_authentication=on \
      --ssl-mode=ENCRYPTED_ONLY --deletion-protection >/dev/null
  fi
  set_postgres_password
  DB_HOST="$(g sql instances describe "${SQL_INSTANCE}" --format='value(ipAddresses[0].ipAddress)')"
  [ -n "${DB_HOST}" ] || die "Cloud SQL did not report a private address for ${SQL_INSTANCE}"
}

ensure_bucket() {
  step "Cloud Storage bucket"
  BUCKET_NAME="${GCP_PROJECT}-${CLUSTER_NAME}"
  g storage buckets describe "gs://${BUCKET_NAME}" >/dev/null 2>&1 \
    || g storage buckets create "gs://${BUCKET_NAME}" --location="${GCP_REGION}" \
      --uniform-bucket-level-access --public-access-prevention >/dev/null
  local email
  email="$(ensure_service_account "${FILES_ACCOUNT}" "Platform file storage")"
  [ -n "${email}" ] || die "could not create the ${FILES_ACCOUNT} service account"
  g storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}" \
    --member="serviceAccount:${email}" --role=roles/storage.objectAdmin >/dev/null
  if [ "${LEGACY_HMAC}" -ne 1 ]; then
    g iam service-accounts add-iam-policy-binding "${email}" \
      --member="serviceAccount:${GCP_PROJECT}.svc.id.goog[${NAMESPACE}/${FILES_KSA_NAME}]" \
      --role=roles/iam.workloadIdentityUser --condition=None >/dev/null
    k create serviceaccount "${FILES_KSA_NAME}" --dry-run=client -o yaml | k apply -f - >/dev/null
    k annotate serviceaccount "${FILES_KSA_NAME}" \
      "iam.gke.io/gcp-service-account=${email}" --overwrite >/dev/null
    echo "Configured Workload Identity for gs://${BUCKET_NAME} (${NAMESPACE}/${FILES_KSA_NAME} -> ${email}); skipping static HMAC key creation."
    echo "Pass --legacy-hmac (deprecated) only if S3-compatible callers still require the object-store secret during migration."
    return 0
  fi
  echo "WARNING: --legacy-hmac is deprecated and creates a static Cloud Storage HMAC key. Migrate S3-compatible callers to Workload Identity / native GCS auth." >&2
  k get secret object-store >/dev/null 2>&1 && return 0
  local keys
  keys="$(g storage hmac create "${email}" --format='value(metadata.accessId,secret)')"
  [ -n "${keys}" ] || die "Cloud Storage did not return an HMAC key"
  write_object_store "https://storage.googleapis.com" "${BUCKET_NAME}" "auto" \
    "$(printf '%s' "${keys}" | cut -f1)" "$(printf '%s' "${keys}" | cut -f2)"
}

parse_args() {
  while [ "$#" -gt 0 ]; do
    case "${1}" in
      --legacy-hmac)
        LEGACY_HMAC=1
        ;;
      -h | --help)
        echo "Usage: $0 [--legacy-hmac]"
        echo "  --legacy-hmac  Deprecated: create a static Cloud Storage HMAC key and object-store secret for S3-compatible callers during migration."
        exit 0
        ;;
      *)
        die "unknown option: ${1}"
        ;;
    esac
    shift
  done
}

main() {
  parse_args "$@"
  require_tools gcloud gke-gcloud-auth-plugin kubectl helm openssl curl base64
  require_settings GCP_PROJECT DOMAIN ACME_EMAIL
  use_dedicated_kubeconfig "${PROVIDER}"
  load_public_hosts
  enable_apis
  ensure_network
  ensure_cluster
  ensure_namespace
  ensure_credentials
  ensure_database
  ensure_bucket
  apply_settings
  apply_model_keys
  prepare_databases
  install_on_cluster
}

main "$@"
