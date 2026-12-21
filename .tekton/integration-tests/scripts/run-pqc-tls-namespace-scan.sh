#!/usr/bin/env bash
# Run a deployed-namespace PQC TLS scan for OLS-managed Services in openshift-lightspeed.
# Intended for Konflux IntegrationTestScenario on an OCP 5.0 ephemeral cluster after
# the OLS bundle under test has been installed.

set -euo pipefail

: "${KUBECONFIG:?KUBECONFIG must be set}"
: "${OLS_NAMESPACE:=openshift-lightspeed}"
: "${ARTIFACT_DIR:=/workspace}"
: "${OPENAI_PROVIDER_KEY_PATH:?OPENAI_PROVIDER_KEY_PATH must be set}"

LLM_PROVIDER="openai"
LLM_MODEL="gpt-6-luna"
SCANNER_IMAGE="${SCANNER_IMAGE:-quay.io/openshift-lightspeed/ols-qe:tls-scanner}"
SCANNER_POD="${SCANNER_POD:-ols-pqc-tls-scanner}"
SCANNER_LABEL_KEY="ols.openshift.io/pqc-tls-scanner"
SCANNER_LABEL_VALUE="true"
SCAN_POLICY_LABEL="ols.openshift.io/purpose=pqc-tls-namespace-scan"
SCAN_ROOT="${ARTIFACT_DIR}/pqc-tls-namespace-scan"
ENDPOINTS_JSONL="${SCAN_ROOT}/endpoints.jsonl"
SUMMARY_JSON="${SCAN_ROOT}/summary.json"
REMOTE_SCAN_DIR="/tmp/ols-pqc-tls-namespace-scan"
FAILURES=0
SCANNED=0
READY_FAILED=0

mkdir -p "${SCAN_ROOT}"
: > "${ENDPOINTS_JSONL}"

log() {
    echo "[pqc-tls-scan] $*"
}

cleanup() {
    oc delete networkpolicy -n "${OLS_NAMESPACE}" -l "${SCAN_POLICY_LABEL}" \
        --ignore-not-found=true --wait=false >/dev/null 2>&1 || true
    oc delete pod "${SCANNER_POD}" -n "${OLS_NAMESPACE}" --ignore-not-found=true --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

json_string_or_null() {
    if [[ -n "$1" ]]; then
        jq -Rn --arg v "$1" '$v'
    else
        printf 'null'
    fi
}

cluster_json() {
    local ocp_version release_image fips_mode tls_profile scanner_config
    ocp_version="$(oc get clusterversion version -o jsonpath='{.status.desired.version}' 2>/dev/null || true)"
    release_image="$(oc get clusterversion version -o jsonpath='{.status.desired.image}' 2>/dev/null || true)"
    tls_profile="$(oc get olsconfig cluster -n "${OLS_NAMESPACE}" -o jsonpath='{.spec.ols.tlsSecurityProfile.type}' 2>/dev/null || true)"
    if [[ -z "${tls_profile}" ]]; then
        tls_profile="cluster-default"
    fi
    fips_mode="$(oc exec -n "${OLS_NAMESPACE}" "${SCANNER_POD}" -- sh -c 'cat /proc/sys/crypto/fips_enabled 2>/dev/null || true' 2>/dev/null || true)"
    case "${fips_mode}" in
        1) fips_mode="true" ;;
        0) fips_mode="false" ;;
        *) fips_mode="unknown" ;;
    esac
    scanner_config="tls-scanner -pqc-check; scanner_image=${SCANNER_IMAGE}; namespace=${OLS_NAMESPACE}"
    jq -n \
        --arg ocp_version "${ocp_version:-unknown}" \
        --arg release_image "${release_image:-unknown}" \
        --arg fips_mode "${fips_mode}" \
        --arg tls_profile_mode "${tls_profile}" \
        --arg scanner_config "${scanner_config}" \
        '{ocp_version: $ocp_version, release_image: $release_image, fips_mode: $fips_mode, tls_profile_mode: $tls_profile_mode, scanner_config: $scanner_config}'
}

service_evidence() {
    local svc_json selector pod_json images runtime_class
    svc_json="$1"
    selector="$(jq -r '.spec.selector // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<< "${svc_json}")"
    if [[ -n "${selector}" ]]; then
        pod_json="$(oc get pods -n "${OLS_NAMESPACE}" -l "${selector}" -o json 2>/dev/null || printf '{"items":[]}')"
    else
        pod_json='{"items":[]}'
    fi
    images="$(jq -c '[.items[].spec.containers[]? | {name: .name, image: .image}] | unique' <<< "${pod_json}")"
    runtime_class="$(jq -r '[.items[].spec.runtimeClassName // "default"] | unique | join(",")' <<< "${pod_json}")"
    jq -n --arg selector "${selector}" --arg runtime_class "${runtime_class:-unknown}" --argjson images "${images}" \
        '{selector: $selector, serving_images: $images, runtime_class: $runtime_class}'
}

record_endpoint() {
    local cluster service_ev endpoint_name svc namespace port_name port protocol status reason command artifacts
    cluster="$1"
    service_ev="$2"
    endpoint_name="$3"
    svc="$4"
    namespace="$5"
    port_name="$6"
    port="$7"
    protocol="$8"
    status="$9"
    reason="${10}"
    command="${11}"
    artifacts="${12}"
    jq -c -n \
        --arg endpoint_name "${endpoint_name}" \
        --arg namespace "${namespace}" \
        --arg service "${svc}" \
        --arg port_name "${port_name}" \
        --argjson port "${port}" \
        --arg protocol "${protocol}" \
        --arg status "${status}" \
        --arg omission_reason "${reason}" \
        --arg scanner_command "${command}" \
        --arg artifacts "${artifacts}" \
        --arg ownership_note "OLS includes deployed OpenShift MCP Service evidence when present; endpoint-specific MCP binary validation remains owned by the OpenShift MCP team." \
        --argjson cluster "${cluster}" \
        --argjson service_evidence "${service_ev}" \
        '{endpoint_name: $endpoint_name, namespace: $namespace, service: $service, port_name: $port_name, port: $port, protocol: $protocol, serving_component: $service_evidence, tls_profile_mode: $cluster.tls_profile_mode, fips_mode: $cluster.fips_mode, ocp_version: $cluster.ocp_version, release_image: $cluster.release_image, scanner_configuration: $cluster.scanner_config, scanner_command: $scanner_command, enabled_profile: "ols-pqc-tls-namespace-scan", result: $status, omission_reason: (if $omission_reason == "" then null else $omission_reason end), artifacts: (if $artifacts == "" then [] else ($artifacts | split(",")) end), ownership_note: $ownership_note}' \
        >> "${ENDPOINTS_JSONL}"
}

apply_scan_profile() {
    log "Applying OLSConfig scan profile in namespace ${OLS_NAMESPACE}"
    oc wait crd/olsconfigs.ols.openshift.io --for=condition=Established --timeout=5m
    log "Using ${LLM_PROVIDER} ${LLM_MODEL} credentials from OPENAI_PROVIDER_KEY_PATH"
    oc -n "${OLS_NAMESPACE}" create secret generic pqc-tls-scan-credentials \
        --from-file=apitoken="${OPENAI_PROVIDER_KEY_PATH}" \
        --dry-run=client -o yaml | oc apply -f -
    sed \
        -e "s/__LLM_PROVIDER__/${LLM_PROVIDER}/g" \
        -e "s/__LLM_MODEL__/${LLM_MODEL}/g" <<'EOF' | oc apply -n "${OLS_NAMESPACE}" -f -
apiVersion: ols.openshift.io/v1alpha1
kind: OLSConfig
metadata:
  name: cluster
spec:
  llm:
    providers:
      - name: __LLM_PROVIDER__
        type: __LLM_PROVIDER__
        credentialsSecretRef:
          name: pqc-tls-scan-credentials
        models:
          - name: __LLM_MODEL__
  ols:
    defaultProvider: __LLM_PROVIDER__
    defaultModel: __LLM_MODEL__
    introspectionEnabled: true
    byokRAGOnly: false
    tlsSecurityProfile:
      type: Modern
EOF
}

collect_namespace_diagnostics() {
    local reason="$1" diag_dir="${SCAN_ROOT}/diagnostics"
    log "Collecting namespace diagnostics: ${reason}"
    mkdir -p "${diag_dir}"
    printf '%s\n' "${reason}" > "${diag_dir}/reason.txt"
    oc get olsconfig cluster -n "${OLS_NAMESPACE}" -o yaml > "${diag_dir}/olsconfig.yaml" 2>&1 || true
    oc get pods -n "${OLS_NAMESPACE}" -o wide > "${diag_dir}/pods-wide.txt" 2>&1 || true
    oc get deploy -n "${OLS_NAMESPACE}" -o wide > "${diag_dir}/deployments-wide.txt" 2>&1 || true
    oc get svc -n "${OLS_NAMESPACE}" -o wide > "${diag_dir}/services-wide.txt" 2>&1 || true
    oc get endpointslice -n "${OLS_NAMESPACE}" -o wide > "${diag_dir}/endpointslices-wide.txt" 2>&1 || true
    oc get events -n "${OLS_NAMESPACE}" --sort-by=.lastTimestamp > "${diag_dir}/events.txt" 2>&1 || true
    oc describe pods -n "${OLS_NAMESPACE}" > "${diag_dir}/pods-describe.txt" 2>&1 || true
    oc describe deploy -n "${OLS_NAMESPACE}" > "${diag_dir}/deployments-describe.txt" 2>&1 || true
    log "Namespace diagnostics written to ${diag_dir}"
}

wait_for_operands() {
    log "Waiting for OLS operands to become available"
    if ! oc wait olsconfig/cluster -n "${OLS_NAMESPACE}" --for=jsonpath='{.status.overallStatus}'=Ready --timeout=15m; then
        log "OLSConfig did not reach Ready before timeout; continuing scan of discovered Services and failing at end"
        READY_FAILED=1
        collect_namespace_diagnostics "OLSConfig did not reach Ready before timeout"
    fi
    oc get olsconfig cluster -n "${OLS_NAMESPACE}" -o yaml > "${SCAN_ROOT}/olsconfig.yaml" 2>/dev/null || true
    oc get svc,deploy,pods,endpointslice -n "${OLS_NAMESPACE}" -o yaml > "${SCAN_ROOT}/namespace-resources.yaml" 2>/dev/null || true
}

allow_scanner_ingress_for_service() {
    local service_name="$1" port="$2" policy_name="$3" service_json selector
    service_json="$(oc get svc "${service_name}" -n "${OLS_NAMESPACE}" -o json 2>/dev/null || true)"
    if [[ -z "${service_json}" ]]; then
        log "Skipping scanner ingress policy for ${service_name}: Service missing"
        return 0
    fi
    selector="$(jq -c '.spec.selector // {}' <<< "${service_json}")"
    if [[ -z "${selector}" || "${selector}" == "{}" ]]; then
        log "Skipping scanner ingress policy for ${service_name}: Service has no selector"
        return 0
    fi

    jq -n \
        --arg name "${policy_name}" \
        --arg purpose "pqc-tls-namespace-scan" \
        --argjson selector "${selector}" \
        --arg scanner_key "${SCANNER_LABEL_KEY}" \
        --arg scanner_value "${SCANNER_LABEL_VALUE}" \
        --argjson port "${port}" \
        '{
          apiVersion: "networking.k8s.io/v1",
          kind: "NetworkPolicy",
          metadata: {
            name: $name,
            labels: {"ols.openshift.io/purpose": $purpose}
          },
          spec: {
            podSelector: {matchLabels: $selector},
            policyTypes: ["Ingress"],
            ingress: [{
              from: [{podSelector: {matchLabels: {($scanner_key): $scanner_value}}}],
              ports: [{protocol: "TCP", port: $port}]
            }]
          }
        }' | oc apply -n "${OLS_NAMESPACE}" -f -
}

apply_scanner_network_policies() {
    log "Applying temporary scanner ingress NetworkPolicies"
    allow_scanner_ingress_for_service "lightspeed-app-server" 8443 "allow-pqc-tls-scanner-app-server"
    allow_scanner_ingress_for_service "lightspeed-operator-controller-manager-service" 8443 "allow-pqc-tls-scanner-operator-metrics"
    allow_scanner_ingress_for_service "lightspeed-otel-collector" 8888 "allow-pqc-tls-scanner-otel-metrics"
}

start_scanner_pod() {
    log "Starting tls-scanner pod ${SCANNER_POD} from ${SCANNER_IMAGE}"
    oc delete pod "${SCANNER_POD}" -n "${OLS_NAMESPACE}" --ignore-not-found=true --wait=true >/dev/null 2>&1 || true
    oc run "${SCANNER_POD}" -n "${OLS_NAMESPACE}" \
        --image="${SCANNER_IMAGE}" \
        --labels="${SCANNER_LABEL_KEY}=${SCANNER_LABEL_VALUE}" \
        --restart=Never \
        --command -- sleep 3600
    oc wait pod "${SCANNER_POD}" -n "${OLS_NAMESPACE}" --for=condition=Ready --timeout=5m
    oc exec -n "${OLS_NAMESPACE}" "${SCANNER_POD}" -- mkdir -p "${REMOTE_SCAN_DIR}"
}

ready_endpoint_count() {
    local svc="$1"
    oc get endpointslice -n "${OLS_NAMESPACE}" -l "kubernetes.io/service-name=${svc}" -o json 2>/dev/null |
        jq '[.items[].endpoints[]? | select(.conditions.ready != false)] | length'
}

should_omit_port() {
    local svc="$1" port_name="$2" port="$3" protocol="$4" ready_count="$5"
    if [[ "${protocol}" != "TCP" ]]; then
        echo "non-TCP Service port"
        return 0
    fi
    if [[ "${ready_count}" == "0" ]]; then
        echo "no ready endpoints for Service"
        return 0
    fi
    if [[ "${port}" == "5432" || "${svc}" =~ postgres || "${port_name}" =~ postgres|database|db|pg ]]; then
        echo "PostgreSQL uses protocol negotiation before TLS; raw tls-scanner PQC check is not applicable"
        return 0
    fi
    return 1
}

scan_endpoint() {
    local cluster service_ev svc port_name port endpoint command remote_base artifact_list status
    cluster="$1"
    service_ev="$2"
    svc="$3"
    port_name="$4"
    port="$5"
    endpoint="${svc}:${port}"
    remote_base="${REMOTE_SCAN_DIR}/${svc}-${port}"
    command="tls-scanner -host ${svc}.${OLS_NAMESPACE}.svc -port ${port} -pqc-check"
    artifact_list="scanner-artifacts/${svc}-${port}-scan.log,scanner-artifacts/${svc}-${port}.json,scanner-artifacts/${svc}-${port}-junit.xml,${svc}-${port}-pqc.log"

    log "Scanning ${endpoint} with tls-scanner -pqc-check"
    status="pass"
    if ! oc exec -n "${OLS_NAMESPACE}" "${SCANNER_POD}" -- tls-scanner \
        -host "${svc}.${OLS_NAMESPACE}.svc" \
        -port "${port}" \
        -json-file "${remote_base}.json" \
        -junit-file "${remote_base}-junit.xml" \
        -log-file "${remote_base}-scan.log"; then
        log "Baseline TLS scan failed for ${endpoint}"
        status="fail"
    fi
    if ! oc exec -n "${OLS_NAMESPACE}" "${SCANNER_POD}" -- tls-scanner \
        -host "${svc}.${OLS_NAMESPACE}.svc" \
        -port "${port}" \
        -pqc-check > "${SCAN_ROOT}/${svc}-${port}-pqc.log" 2>&1; then
        log "PQC TLS scan failed for ${endpoint}"
        status="fail"
    fi

    SCANNED=$((SCANNED + 1))
    if [[ "${status}" != "pass" ]]; then
        FAILURES=$((FAILURES + 1))
    fi
    record_endpoint "${cluster}" "${service_ev}" "${endpoint}" "${svc}" "${OLS_NAMESPACE}" "${port_name}" "${port}" "TCP" "${status}" "" "${command}" "${artifact_list}"
}

record_absent_optional_services() {
    local cluster="$1" service_ev='{"selector":"","serving_images":[],"runtime_class":"unknown"}' svc
    for svc in openshift-mcp-server lightspeed-rhokp lightspeed-agentic-alerts-adapter lightspeed-agentic-console-plugin; do
        if ! oc get svc "${svc}" -n "${OLS_NAMESPACE}" >/dev/null 2>&1; then
            record_endpoint "${cluster}" "${service_ev}" "${svc}:omitted" "${svc}" "${OLS_NAMESPACE}" "" 0 "TCP" "omitted" \
                "optional, transient, or feature-gated endpoint not present in this scan profile" "" ""
        fi
    done
}

scan_namespace_services() {
    local services cluster svc_json svc service_ev ready_count port_json port_name port protocol omission scanner_artifacts
    services="$(oc get svc -n "${OLS_NAMESPACE}" -o json)"
    cluster="$(cluster_json)"
    record_absent_optional_services "${cluster}"

    while IFS= read -r svc_json; do
        svc="$(jq -r '.metadata.name' <<< "${svc_json}")"
        service_ev="$(service_evidence "${svc_json}")"
        ready_count="$(ready_endpoint_count "${svc}")"
        while IFS= read -r port_json; do
            port_name="$(jq -r '.name // ""' <<< "${port_json}")"
            port="$(jq -r '.port' <<< "${port_json}")"
            protocol="$(jq -r '.protocol // "TCP"' <<< "${port_json}")"
            if omission="$(should_omit_port "${svc}" "${port_name}" "${port}" "${protocol}" "${ready_count}")"; then
                record_endpoint "${cluster}" "${service_ev}" "${svc}:${port}" "${svc}" "${OLS_NAMESPACE}" "${port_name}" "${port}" "${protocol}" "omitted" "${omission}" "" ""
                continue
            fi
            scan_endpoint "${cluster}" "${service_ev}" "${svc}" "${port_name}" "${port}"
        done < <(jq -c '.spec.ports[]' <<< "${svc_json}")
    done < <(jq -c '.items[]' <<< "${services}")

    mkdir -p "${SCAN_ROOT}/scanner-artifacts"
    local copy_tmp
    copy_tmp="$(mktemp -d)"
    if oc cp -n "${OLS_NAMESPACE}" "${SCANNER_POD}:${REMOTE_SCAN_DIR}" "${copy_tmp}" >/dev/null 2>&1; then
        if [[ -d "${copy_tmp}/$(basename "${REMOTE_SCAN_DIR}")" ]]; then
            cp -R "${copy_tmp}/$(basename "${REMOTE_SCAN_DIR}")/." "${SCAN_ROOT}/scanner-artifacts/"
        else
            cp -R "${copy_tmp}/." "${SCAN_ROOT}/scanner-artifacts/"
        fi
        log "Copied scanner artifacts to ${SCAN_ROOT}/scanner-artifacts"
    else
        log "Could not copy scanner pod artifacts; local PQC logs and summary are still available"
    fi
    rm -rf "${copy_tmp}"

    jq -s --argjson cluster "${cluster}" \
        '{metadata: ($cluster + {enabled_profile: "ols-pqc-tls-namespace-scan", mcp_ownership: "OLS includes deployed OpenShift MCP Service evidence when present; endpoint-specific MCP binary validation remains owned by the OpenShift MCP team."}), endpoints: .}' \
        "${ENDPOINTS_JSONL}" > "${SUMMARY_JSON}"
}

apply_scan_profile
wait_for_operands
apply_scanner_network_policies
start_scanner_pod
scan_namespace_services

if [[ "${READY_FAILED}" == "1" ]]; then
    FAILURES=$((FAILURES + 1))
fi
if [[ "${SCANNED}" == "0" ]]; then
    log "No Service ports were scanned"
    FAILURES=$((FAILURES + 1))
fi

log "Scanned ${SCANNED} Service port(s); failures=${FAILURES}; summary=${SUMMARY_JSON}"
if [[ "${FAILURES}" -gt 0 ]]; then
    exit 1
fi
