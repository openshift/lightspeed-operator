# Reconciliation

The operator reconciles the OLSConfig CR into Kubernetes resources through a two-phase process with finalizer-based lifecycle management.

## Behavioral Rules

### Reconciliation Trigger
1. Reconciliation is triggered by changes to the OLSConfig CR, any owned resource, or annotated external resources (including changes or deletes of referenced external Secrets/ConfigMaps). Create, data-update, delete, and recreation events for `openshift-config/pull-secret` enqueue reconciliation so the OTel Dataverse sidecar gate is reevaluated; data updates also refresh affected exporter processes. No periodic reconciliation. [PLANNED: OLS-4391] NetObserv filtering introduces no operator reconciliation triggers; see [OCP MCP server rules 24–26](ocpmcp.md#netobserv-compatibility-filtering-in-the-ocp-mcp-server-planned-ols-4391).
   - [PLANNED: OLS-4493] Pull-secret events reevaluate the Collector product-branch gate. A data update that leaves the gate unchanged does not restart the Collector, because a restart would lose the `dataverse` exporter's in-memory queue. A data update that changes the gate regenerates the runtime ConfigMap and rolls the Collector.
2. The controller handles error retries via controller-runtime exponential backoff. No custom retry logic.

### Reconciliation Order
3. Step 1: Fetch and validate CR (ignore if name != "cluster", return silently if not found)
4. Step 2: Handle finalizer (add if missing, run cleanup if CR being deleted)
5. Step 3: Reconcile operator-level resources (ServiceMonitor, NetworkPolicy)
6. Step 4: Annotate external resources for watching (validate LLM credentials and TLS secrets first). Validation failure updates status to NotReady with a ResourceReconciliation Failed condition and returns an error for backoff.
7. Step 5 (Phase 1): Reconcile independent resources -- ConfigMaps, Secrets, ServiceAccounts, Roles, NetworkPolicies for all components. Uses continue-on-error: reconcile as many as possible, report all failures.
8. Step 6 (Phase 2): Reconcile deployments and dependent resources -- Deployments, Services, TLS certificates, ServiceMonitors, PrometheusRules. After reconciliation, check deployment health and update CR status.

### Phase 1: Independent Resources
9. Phase 1 component groups, in execution order: chat Console UI, PostgreSQL, OpenShift MCP server (when introspection enabled), RHOKP (when OKP enabled, i.e. `!byokRAGOnly`), agentic console plugin (when the agentic console image is set), agentic alerts adapter (when `configMapRef` is set), OTEL Collector, and the application server. Because Phase 1 is continue-on-error over independent resources, this ordering is not a dependency contract; Phase 2 ordering (rule 12) is where sequencing matters.
10. Phase 1 uses continue-on-error: reconcile as many groups as possible, then report all failures.
11. If any Phase 1 resource fails, the operator continues reconciling the remaining resources, then reports all failures in the CR status with ResourceReconciliation conditions.
11a. Alerts adapter (OLS-3348) is **opt-in** via `spec.ols.deployment.alertsAdapter.configMapRef`. When unset, `ReconcileAlertsAdapterResources()` calls `RemoveAlertsAdapter()` to delete operator-managed operand resources (Deployment, HTTPS Service, SA, namespaced RBAC, ingress and egress NetworkPolicies, monitoring RoleBinding, and AgenticOLSConfig/TokenReview ClusterRoles and ClusterRoleBindings) and Phase 2 is skipped with `AlertsAdapterReady=True`, `Reason=NotConfigured`. During disable or finalization, both ingress and egress NetworkPolicies are retained while the adapter Deployment or selector-matching pods remain; cleanup is retried until they are gone, then both policies are deleted.
11b. When `configMapRef` is set, Phase 1 reconciles: ServiceAccount, HTTPS ClusterIP Service with service-ca serving-cert annotation, namespaced AgenticRun Role/RoleBinding (create, list, get), AgenticOLSConfig read ClusterRole/ClusterRoleBinding, TokenReview create ClusterRole/ClusterRoleBinding, RoleBinding in `openshift-monitoring` (binds SA to `monitoring-alertmanager-view`), HTTPS ingress from the operator namespace and `openshift-console`, and a separate egress NetworkPolicy. The Service and TokenReview RBAC are explicitly removed on disable or finalization; service-ca owns the serving-cert Secret lifecycle. The operator does not create, update, or validate ConfigMap data. When the referenced ConfigMap exists, Phase 2 mounts it at `/etc/alerts-adapter`; when absent, no config volume is mounted. The adapter reads `config.yaml` and uses built-in defaults when the file is missing or invalid.
11c. Agentic console Phase 1 resources: ServiceAccount, ConfigMap (nginx.conf), NetworkPolicy.
11d. OTEL Collector Phase 1 reconciles the runtime ConfigMap (`lightspeed-otel-collector-config`), ServiceAccount, Postgres DSN Secret, and NetworkPolicy. When transcripts are enabled and the readable, well-formed `openshift-config/pull-secret` has a nonempty (after trimming whitespace) `.dockerconfigjson.auths["cloud.openshift.com"].auth` token, Phase 1 also reconciles the Dataverse exporter ConfigMap, ClusterRole `lightspeed-otel-dataverse-exporter` with existing ClusterRoleBinding `lightspeed-otel-dataverse-exporter-binding`, and ClusterRole `lightspeed-otel-dataverse-exporter-pull-secret` with same-name RoleBinding in `openshift-config`. Both bindings target the `lightspeed-otel-collector` service account in the operator namespace; the namespaced RoleBinding scopes the named Secret read to `openshift-config`. The exporter RBAC and ConfigMap have OLSConfig owner references and are removed when transcripts are disabled, the pull-secret object is NotFound, or valid JSON has absent/empty telemetry auth; Phase 2 then omits the sidecar. When the credential check runs, a missing `.dockerconfigjson` key on an existing Secret, malformed JSON, or an API read error other than NotFound is a Phase 1 reconciliation error, not the gate-off cleanup path. The existing app-server auth-entry check and its invalid-pull-secret Phase 1 error behavior are unchanged, and FileExporter storage remains transcript-gated and credential-independent.
   - [PLANNED: OLS-4493] With the gate on, Phase 1 reconciles the trusted CA bundle ConfigMap and the exporter RBAC, and writes the `dataverse` exporter with the effective TLS profile into the runtime ConfigMap. With the gate off, the runtime ConfigMap has no product branch.
11e. OpenShift MCP Phase 1 resources (`ocpmcp`, when `introspectionEnabled`): ConfigMap (TOML), ServiceAccount, NetworkPolicy. When introspection is disabled, Phase 1 tears down those resources via `ocpmcp.Remove()` (including leftover legacy CA ConfigMap `openshift-mcp-server-ca`) and Phase 2 sets `MCPServerReady=True`, `Reason=NotConfigured`.
11f. RHOKP Phase 1 resources (`rhokp`, when `!byokRAGOnly`): NetworkPolicy. When `byokRAGOnly` is true, Phase 1 tears down RHOKP resources via `rhokp.Remove()`.
11g. Alerts adapter egress policy (OLS-4324): while the adapter is enabled, Phase 1 reconciles a separate egress-only NetworkPolicy selecting only adapter pods. It allows UDP/TCP 5353 to cluster DNS pods (the `dns-default` Service exposes port 53 and forwards to pod port 5353), TCP 9095 to the platform `main` Alertmanager pods in `openshift-monitoring` (the Service port is TCP 9094), and TCP 6443 to any destination for Kubernetes API connectivity. The HTTPS ingress policy remains separate. The TCP/6443 rule's broad destination is intentional; standard NetworkPolicy does not select a Service by name, and this avoids tracking changing API endpoint IPs. Target-cluster validation of service translation and Alertmanager selectors/ports remains required before release. See `security.md` and the parent operand-network-policies spec.

### Phase 2: Deployments and Status
12. Deployments reconciled in Phase 2: chat Console UI (condition: `ConsolePluginReady`), agentic console plugin (condition: `AgenticConsolePluginReady`), PostgreSQL (condition: `CacheReady`), OTEL Collector (condition: `OtelCollectorReady`), OpenShift MCP server when introspection enabled (condition: `MCPServerReady`, else `NotConfigured`), RHOKP when OKP enabled (condition: `RHOKPReady`, else `NotConfigured`), the app-server (condition: `ApiReady`), and (when `configMapRef` set) the agentic alerts adapter (condition: `AlertsAdapterReady`). MCP and RHOKP are reconciled before the app-server so their Services exist for client wiring; appserver publishes client CA Secrets conditionally (OTEL always, MCP when introspection enabled, RHOKP when OKP enabled). The MCP (OLS-3728) and RHOKP (OLS-3727) Phase 2 steps each also reconcile a ServiceMonitor (`openshift-mcp-server-monitor` / `lightspeed-rhokp-monitor`), skipped when Prometheus Operator CRDs are unavailable.
12a. Alerts adapter Phase 2 (OLS-3348): Deployment (1 replica, `ALERTMANAGER_URL` env hardcoded to `https://alertmanager-main.openshift-monitoring.svc:9094`, `POD_NAMESPACE` via downward API). The HTTPS investigation API uses port 8443 and TCP readiness/liveness probes. `lightspeed-agentic-alerts-adapter-tls` is mounted read-only at `/etc/tls/private` with `TLS_CERT_FILE` and `TLS_KEY_FILE` pointing to its cert/key; the required volume holds pods pending until service-ca provisions the Secret. The adapter hot-reloads rotated certificates. The selected adapter image must implement the HTTPS listener; older poller-only images fail these probes.
12b. Agentic console Phase 2: Deployment (1 replica, nginx with TLS via service-ca cert), Service (port 9443, serving-cert annotation), ConsolePlugin CR, Console CR activation.
12c. OTEL Collector Phase 2: Service (OTLP gRPC `:4317`, HTTP `:4318`, admin HTTPS `:8080`, metrics HTTPS `:8888`, serving-cert annotation), TLS secret wait (`lightspeed-otel-collector-cert`), Deployment (1 replica, metrics container port), and ServiceMonitor (`lightspeed-otel-collector-monitor`, skipped if Prometheus CRDs unavailable). The Deployment adds its Dataverse exporter sidecar only when transcripts and telemetry auth are both enabled; changes to the separate exporter ConfigMap roll the Deployment. Reconciled after the app-server in Phase 2 (app-server connects to the Collector by Service DNS, so Service pre-existence is not required). Agentic OTEL connectivity is published via appserver client CA Secrets + `agenticintegration` handoff ConfigMap (not a collector client ConfigMap).
   - [PLANNED: OLS-4493] With the gate on, the Deployment mounts the projected ServiceAccount token and the trusted CA bundle into the Collector container. A TLS profile change rolls the Deployment through the runtime ConfigMap.
12d. Appserver Phase 2 creates/refreshes client-only CA Secrets (`lightspeed-agentic-otel-ca`, `lightspeed-agentic-mcp-ca` when introspection enabled, and `lightspeed-agentic-rhokp-ca` when OKP enabled) from service-ca source ConfigMaps via table-driven `RefreshClientCASecrets`, mounts them into the app-server Deployment, then reconciles Service/TLS/Deployment.
12e. Agentic integration (`agenticintegration`, OLS-3684) runs **last in Phase 2** after appserver: handoff ConfigMap only (`lightspeed-agentic-configuration`) with sandbox mode/PodSpec, OTEL/MCP endpoints, and CA Secret **names**. Failure marks OverallStatus NotReady and requeues. See `agentic-sandbox-profile.md`.
13. After each deployment reconciliation, the operator checks the deployment's health status.
14. Deployment health has three states: Ready (Available condition true), Progressing (not yet available, no terminal failures), Failed (terminal pod failures detected).
15. Terminal pod failures include: CrashLoopBackOff, ImagePullBackOff, ErrImagePull, OOMKilled, and containers terminated with non-zero exit codes after CrashLoopBackOff.
16. If any deployment has pod failures, the operator returns an error to trigger exponential backoff retry.
17. If deployments are progressing, the operator returns an error to trigger retry, enabling early issue detection rather than relying solely on deployment watch events.
18. Status is updated once per reconciliation cycle, covering all component conditions.

### Finalizer Lifecycle
19. On CR creation: add finalizer, return immediately (controller-runtime auto-requeues).
20. On CR deletion: run finalizer cleanup before removing finalizer.
21. Finalizer cleanup sequence: remove chat Console UI from Console CR, delete chat ConsolePlugin CR, remove agentic console plugin from Console CR, delete agentic ConsolePlugin CR (`agenticconsole.RemoveAgenticConsole()`), delete alerts adapter operand resources via `alertsadapter.RemoveAlertsAdapter()` (Deployment, HTTPS Service, namespaced RBAC, SA, ingress and egress NetworkPolicies, monitoring RoleBinding, and AgenticOLSConfig/TokenReview ClusterRoles and ClusterRoleBindings); alerts-adapter cleanup requeues while its Deployment or selected pods remain, preserving both NetworkPolicies for up to three minutes from the CR `DeletionTimestamp`. After timeout, finalization logs and continues per rule 22. Then inventory owned resources in the operator namespace by owner reference, explicitly delete that inventory, and wait subject to the cleanup timeout. The OTel exporter’s two ClusterRoles, ClusterRoleBinding, and `openshift-config` RoleBinding are outside that inventory and rely on asynchronous owner-reference garbage collection, not an explicit finalizer delete or wait; their removal before OLSConfig recreation is not guaranteed.
22. If cleanup times out, the finalizer is removed anyway to prevent the CR from being stuck in Terminating state.
23. Console UI and agentic component removal errors during finalization are logged but do not block finalization.

### Status Conditions
24. The operator sets these condition types: `ApiReady`, `CacheReady`, `ConsolePluginReady`, `AgenticConsolePluginReady`, `OtelCollectorReady`, `MCPServerReady` (`NotConfigured` when introspection is disabled; does not block `OverallStatus=Ready`), `RHOKPReady` (`Disabled` when `byokRAGOnly` is true; does not block `OverallStatus=Ready`), `AlertsAdapterReady` (`NotConfigured` when `configMapRef` unset; does not block `OverallStatus=Ready`), `ResourceReconciliation`.
25. OverallStatus is Ready only when all deployment conditions are True.
26. OverallStatus is NotReady if any condition is False.
27. When deployments are not ready, diagnosticInfo is populated with per-pod failure details including container name, reason, message, exit code, and diagnostic type.
28. Status updates preserve LastTransitionTime for unchanged conditions.
29. Status updates use retry-on-conflict to handle concurrent modifications.

### Resource Lifecycle
30. The operator tracks resources through two mechanisms: owned resources (via OwnerReferences and `Owns()`) and external resources (via annotation-based watching). See `what/resource-lifecycle.md` for the full specification of both models, including change detection, restart triggers, and cleanup behavior.

### HubConfig operand lifecycle [PLANNED: OLS-4659, OLS-4661]

31. Watch the cluster-scoped singleton HubConfig `cluster` even when no hub process exists. Creation is the activation intent; do not introduce an OLSConfig activation field. HubConfig intent does not bypass completed OCP 5.0+ capability gating or independent unsuspended AgenticOLSConfig workflow opt-in. Unknown platform state is retryable, not unsupported or implicit teardown intent.
32. Persist lifecycle protection before creating the hub Deployment/supporting runtime configuration, NetworkPolicies, applicable Services/monitoring. Reconcile image/configuration rollouts, owned-resource changes and self-healing. Installation-owned ServiceAccount/RBAC is not runtime-owned; see [bundle-composition.md](bundle-composition.md).
33. Own controller-availability reporting only; hub owns fleet/configuration/drain/decommission reporting. Use non-overlapping condition ownership and conflict-safe writes. Ready means controller available and configuration accepted, not every spoke healthy; an empty fleet may be ready. Missing prerequisites/configuration failures are actionable and retryable.
34. On HubConfig deletion, run only protected shutdown: retain/recreate the hub as necessary, including deletion during startup, without restarting discovery/enrollment. Consume the shared OLS-4660 completion evidence before removing runtime resources and releasing the OLS lifecycle finalizer. Evidence must match the object incarnation and current shutdown state; reject stale acknowledgement. Never use the ordinary OLSConfig best-effort timeout as a fleet-drain deadline.
35. Exact finalizer/condition identifiers, status writer boundaries, image overrides, admitted-run boundary and completion acknowledgement require S0 review with OLS-4659/4660. This specification records required behavior, not a validated wire protocol. OLS-4787 produces fleet completion; OLS-4661 owns final runtime removal.

## Configuration Surface

Reconciliation behavior is not directly user-configurable. It is driven by the OLSConfig CR spec (see `what/crd-api.md`) and operator startup flags (see `what/system-overview.md`).

## Constraints

1. Phase 1 must complete before Phase 2 begins (deployments depend on ConfigMaps, Secrets, etc.).
2. Ordinary OLSConfig finalization retains its existing best-effort/timeout behavior. This does not apply to the separate planned HubConfig lifecycle, which must not release runtime protection before verified drain/decommission completion. Direct prerequisite OLSConfig/AgenticOLSConfig deletion policy is deferred to OLS-4782, not silently expanded here.
3. The operator must not create ServiceMonitor or PrometheusRule resources if Prometheus Operator CRDs are not installed.
4. Status updates must always set OverallStatus (required field after first reconciliation).

## Planned Changes

| Ticket | Summary |
|---|---|
| OLS-3236 | Remove duplicate agentic console deployment from agentic-operator CSV; productize agentic operand images |
| OLS-3594 | Deferred optional agentic auto-injection for MCP into agent runs |
| OLS-4391 | NetObserv configuration and filtering: see [OCP MCP server spec](ocpmcp.md#netobserv-compatibility-filtering-in-the-ocp-mcp-server-planned-ols-4391). |
| OLS-3685+ | Agentic-operator consumption of `lightspeed-agentic-configuration` / CA Secrets |
| OLS-4324 | Validate local alerts-adapter egress connectivity and selector/port assumptions on a target cluster before release. |
| OLS-4493 | Collector product branch: in-Collector `dataverse` exporter replaces the FileExporter branch and OTel sidecar; trusted CA bundle ConfigMap replaces the sidecar ConfigMap; no Collector restart on pull-secret data updates. See [`data-collection.md`](data-collection.md). |
