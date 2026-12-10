# Config Generation

## Module Map

| File | Key Functions | Responsibility |
|---|---|---|
| `internal/controller/appserver/assets.go` | `GenerateOLSConfigMap()`, `buildProviderConfigs()`, `buildOLSConfig()`, `generateMCPServerConfigs()`, `buildToolFilteringConfig()` | OLS config YAML (olsconfig.yaml) |
| `internal/controller/postgres/assets.go` | `GeneratePostgresConfigMap()`, `GeneratePostgresBootstrapSecret()`, `GeneratePostgresSecret()` | PostgreSQL config + bootstrap script + credentials |
| `internal/controller/console/assets.go` | `GenerateConsoleUIConfigMap()` | Nginx config for console plugin |
| `internal/controller/ocpmcp/assets.go` | `GenerateConfigMap()` | MCP server denied-resources config (TOML) |

## Data Flow

Tool-result inspection generation conforms to `openshift/ols/.ai/spec/what/tool-result-inspection.md`. This document defines only the operator mappings.

### OLS Config (olsconfig.yaml)
```
CR spec -> GenerateOLSConfigMap() -> ConfigMap "olsconfig"
```

Generated YAML structure (marshaled from `utils.AppSrvConfigFile`):
```yaml
llm_providers:
  - name: <provider.Name>
    type: <provider.Type>  # direct from CRD enum: openai, azure_openai, etc.
    url: <provider.URL>                     # non-Azure providers
    credentials_path: /etc/apikeys/<secretName>  # mount path to secret dir
    models:
      - name: <model.Name>
        url: <model.URL>
        context_window_size: <model.ContextWindowSize>
        parameters:
          max_tokens_for_response: <model.Parameters.MaxTokensForResponse>
          tool_budget_ratio: <default 0.25 if zero>
          temperature: <model.Parameters.Temperature>  # omitted when unset; explicit 0 preserved
          reasoning_config: <model.Parameters.ReasoningConfig>  # [PLANNED: OLS-3442] omitted when nil
    # Azure-specific:
    azure_openai_config:
      url: <provider.URL>
      credentials_path: /etc/apikeys/<secretName>
      azure_deployment_name: <deploymentName>
    api_version: <apiVersion>
    # Watsonx-specific:
    project_id: <projectID>
    # Fake provider:
    fake_provider_config:
      url: "http://example.com"
      response: "This is a preconfigured fake response."
      chunks: 30
      sleep: 0.1
      stream: false
      mcp_tool_call: <fakeProviderMCPToolCall>

ols_config:
  default_model: <spec.ols.defaultModel>
  default_provider: <spec.ols.defaultProvider>
  max_iterations: <spec.ols.maxIterations>
  logging:
    app_log_level: <spec.ols.logLevel>
    lib_log_level: <spec.ols.logLevel>
    uvicorn_log_level: <spec.ols.logLevel>
  conversation_cache:
    type: postgres
    postgres:
      host: lightspeed-postgres-server.<namespace>.svc
      port: 5432
      user: postgres
      db: postgres
      password_path: /etc/credentials/lightspeed-postgres-secret/password
      ssl_mode: require
      ca_cert_path: /etc/certs/postgres-ca/service-ca.crt
  tls_config:
    tls_certificate_path: /etc/certs/lightspeed-tls/tls.crt
    tls_key_path: /etc/certs/lightspeed-tls/tls.key
  reference_content:
    indexes:                                  # one per spec.ols.rag entry; empty when no BYOK RAG
      - product_docs_index_path: /rag-data/rag-0
        product_docs_index_id: <rag.IndexID>
        product_docs_origin: <rag.Image>
    embeddings_model_path: /app-root/embeddings_model   # written but not read by the service; model is fixed and bundled in the service image

  openshift_docs_mcp:                       # unless byokRAGOnly
    url: "https://lightspeed-rhokp.<ns>.svc:8443/mcp"
    max_results: 5
  user_data_collection:
    feedback_disabled: <computed: CRvalue || !dataCollectorEnabled>
    feedback_storage: /app-root/ols-user-data/feedback
    transcripts_disabled: <computed: CRvalue || !dataCollectorEnabled>
    transcripts_storage: /app-root/ols-user-data/transcripts
  extra_ca: [<stable order: kube-root-ca, OTEL, MCP, RHOKP, then user CA paths sorted by file name>]
  certificate_directory: /etc/certs/cert-bundle
  proxy_config:
    proxy_url: <proxyConfig.proxyURL>
    proxy_ca_cert_path: /etc/certs/cm-proxycacert/<certKey>
  query_filters: [{name, pattern, replace_with}]   # if spec.ols.queryFilters set
  tool_output_redaction: <spec.ols.toolOutputRedaction, default true>
  system_prompt_path: /etc/ols/system_prompt        # if spec.ols.querySystemPrompt set
  quota_handlers_config:                             # if spec.ols.quotaHandlersConfig set
    storage: <postgres cache config>
    scheduler: {period: 300}
    limiters_config: [{name, type, initial_quota, quota_increase, period}]
    enable_token_history: <bool>
  tool_filtering:                                    # if ToolFiltering gate + MCP servers exist
    alpha: <default 0.8>
    top_k: <default 10>
    threshold: <default 0.01>
  credential_hot_reload: <credentialHotReload>         # OLS-3450; true when CR flag enabled
  guardrails:                                        # [PLANNED: OLS-3928]
    tool_result_inspection:
      enabled: <spec.ols.guardrails.toolResultInspection.enabled, default true>
  tools_approval:                                    # always present
    approval_type: <default "tool_annotations">
    approval_timeout: <default 600>

mcp_servers:                                         # if any MCP servers configured
  - name: openshift                                  # if introspectionEnabled
    url: https://openshift-mcp-server.<ns>.svc:8443/mcp
    timeout: <mcpKubeServerConfig.timeout or default 60>
    headers:
      x-kube-auth: "{{KUBERNETES_TOKEN}}"
  - name: <user server>                              # if MCPServer feature gate
    url: <url>
    timeout: <timeout>
    headers:
      <name>: <resolved value>                       # kubernetes -> "{{KUBERNETES_TOKEN}}"
                                                     # client -> "{{CLIENT_TOKEN}}"
                                                     # secret -> /etc/mcp/headers/<secretName>/header

user_data_collector_config:                          # if dataCollectorEnabled
  data_storage: /app-root/ols-user-data
  log_level: <spec.olsDataCollector.logLevel>
```

### PostgreSQL Bootstrap Script
Content is in `utils.PostgresBootStrapScriptContent` constant. Deployed as a Secret (not ConfigMap) named `lightspeed-postgres-bootstrap`.

```bash
#!/bin/bash
cat /var/lib/pgsql/data/userdata/postgresql.conf

_psql () { psql --set ON_ERROR_STOP=1 "$@" ; }

# Create pg_trgm extension in default database (for OLS conversation cache)
echo "CREATE EXTENSION IF NOT EXISTS pg_trgm;" | _psql -d $POSTGRESQL_DATABASE

# Create schemas for isolating different components' data
echo "CREATE SCHEMA IF NOT EXISTS quota;" | _psql -d $POSTGRESQL_DATABASE
echo "CREATE SCHEMA IF NOT EXISTS conversation_cache;" | _psql -d $POSTGRESQL_DATABASE
```

The `templogs` schema is not created here; the OTEL Collector always creates it via `postgres_admin` at collector startup. See `what/templog.md`.

### PostgreSQL Config (postgresql.conf.sample)
Content is in `utils.PostgresConfigMapContent` constant. Deployed as ConfigMap.
```
huge_pages = off
ssl = on
ssl_cert_file = '/etc/certs/tls.crt'
ssl_key_file = '/etc/certs/tls.key'
ssl_ca_file = '/etc/certs/cm-olspostgresca/service-ca.crt'
```

### PostgreSQL Password Secret
Generated via `GeneratePostgresSecret()`: 12 random bytes, base64 encoded, stored in secret key `password` (`utils.PostgresSecretKeyName`).

### Nginx Config (Console UI)
Inline in `GenerateConsoleUIConfigMap()`:
- PID file: `/tmp/nginx/nginx.pid`
- Temp paths: `/tmp/nginx/{client_body,proxy,fastcgi,uwsgi,scgi}` (for read-only root filesystem)
- Serves static files from `/usr/share/nginx/html` on port 9443 with SSL
- TLS cert/key from `/var/cert/tls.crt` and `/var/cert/tls.key`

### MCP Server Config (TOML)
In `ocpmcp`, `GenerateConfigMap` calls `metricsURLs(cr)` to select each endpoint independently,
then passes both URLs to `configTOML(prometheusURL, alertmanagerURL)`. The excerpt below shows the defaults.

`configTOML` inserts the URLs into double-quoted TOML strings without escaping them.
For each override, CRD CEL validation requires a valid URL with a literal `https://` prefix
and a hostname, and rejects spaces, double quotes, and backslashes.

```toml
read_only = false
disable_destructive = false

[[denied_resources]]
group = ""
version = "v1"
kind = "Secret"

[[denied_resources]]
group = "rbac.authorization.k8s.io"
version = "v1"

[toolset_configs."observability/metrics"]
prometheus_url = "https://thanos-querier.openshift-monitoring.svc.cluster.local:9091"
alertmanager_url = "https://alertmanager-main.openshift-monitoring.svc.cluster.local:9094"
guardrails = "!tsdb"
```
Both filter flags must be set explicitly. `openshift-mcp-server-rhel9` ships build-time
defaults `ReadOnly=true` and `DisableDestructive=true`. `read_only = true` exposes only
tools annotated `readOnlyHint=true` and hides every other tool, including non-destructive
writes such as `pods_run` and `helm_install`. `disable_destructive = true` hides tools
annotated `destructiveHint=true`, such as `resources_create_or_update` and `pods_delete`.
See OLS-4630.

## Key Abstractions

### Credential Injection Pattern
Provider credentials are mounted as files at `/etc/apikeys/<secretName>/`. The OLS config references the directory path as `credentials_path`. The secret key used is `apitoken` by default, overridable by `credentialKey` in the CR.

### External Resource Iteration
`utils.ForEachExternalSecret(cr, callback)` and `utils.ForEachExternalConfigMap(cr, callback)` provide consistent iteration over CR-referenced external resources. Each callback receives `(name, source)` where `source` identifies the reference origin:
- `"llm-provider-<providerName>"` for LLM credential secrets
- `"mcp-<serverName>"` for MCP header secrets
- `"additional-ca"` for additional CA configmaps
- `"proxy-ca"` for proxy CA configmaps

### Config Building Pattern
Config is built programmatically using typed Go structs from the `utils/` package (e.g., `utils.AppSrvConfigFile`) and marshaled with `yaml.Marshal()`. No templates are used.

### Deterministic Generated Data

`GenerateOLSConfigMap()` MUST return byte-identical `Data` for identical CR, Secret, and ConfigMap inputs. `utils.ConfigMapEqual()` compares the marshaled YAML string, so any byte difference is a content change and triggers a ConfigMap rewrite.

A list built by ranging over a Go map MUST be sorted before marshaling. Go randomizes map iteration order, so an unsorted list changes the generated YAML on every reconcile. The `extra_ca` list keeps the fixed kube-root-ca, OTEL, MCP, and RHOKP paths in their defined order, then appends the user-provided additional CA paths sorted by file name.

A unit test in `assets_test.go` generates the ConfigMap 20 times from a fixture with multi-key maps and requires byte-identical data. When a new map-backed config input is added, add it to that fixture.

### PostgreSQL Schema Isolation
PostgreSQL schemas isolate data from different components within the same database:
- `conversation_cache` schema: conversation history (created by Postgres bootstrap)
- `quota` schema: token quota tracking (created by Postgres bootstrap)
- `templogs` schema: temporary audit log storage (always created by OTEL Collector `postgres_admin` at startup; not part of Postgres bootstrap). `spec.audit.logging` only toggles the logs export pipeline. See `templog.md`.

## Integration Points

| Config Section | Source | Notes |
|---|---|---|
| Provider credentials | CR `spec.llm.providers[].credentialsSecretRef` | File mount at `/etc/apikeys/<secretName>/` |
| Default model/provider | CR `spec.ols.defaultModel`, `spec.ols.defaultProvider` | Required fields |
| Log level | CR `spec.ols.logLevel` | Enum: DEBUG, INFO, WARNING, ERROR, CRITICAL. Default: INFO |
| PostgreSQL connection | `utils/constants.go` | Host built from service name + namespace + ".svc" |
| TLS certs | Service-ca operator or user-provided secret | Path: `/etc/certs/lightspeed-tls/` |
| BYOK RAG indexes | CR `spec.ols.rag[]` | Local FAISS indexes only; empty list when no BYOK RAG configured |
| `openshift_docs_mcp` | Operator defaults + `!byokRAGOnly` | OCP product docs via the RHOKP MCP endpoint at `https://lightspeed-rhokp.<ns>.svc:8443/mcp` (standalone RHOKP Deployment, OLS-4714) |
| RHOKP image | `--rhokp-image` flag | Standalone RHOKP Deployment image; default from `related_images.json` (`rhokp`); listed in bundle `relatedImages` |
| ROSA product | Console brand + Infrastructure topology (detected at operator startup) | `OLS_ROSA_PRODUCT` env var on app-server when brand is `ROSA` (not in config YAML). `External` → HCP product; otherwise Classic. Omitted on detection failure or non-ROSA. |
| MCP servers | CR `spec.mcpServers[]` + `spec.ols.introspectionEnabled` | Feature gated by `MCPServer` gate |
| MCP metrics `prometheus_url` | CR `spec.ols.mcpKubeServerConfig.prometheusURL` | Defaults to the in-cluster Thanos Querier |
| MCP metrics `alertmanager_url` | CR `spec.ols.mcpKubeServerConfig.alertmanagerURL` | Defaults to the in-cluster Alertmanager |
| Tool filtering | CR `spec.ols.toolFilteringConfig` | Feature gated by `ToolFiltering` gate; requires MCP servers |
| Proxy config | CR `spec.ols.proxyConfig` | Proxy URL + optional CA cert configmap |
| Query filters | CR `spec.ols.queryFilters[]` | Regex patterns for content filtering |
| Tool-output redaction | CR `spec.ols.toolOutputRedaction` | [DONE: OLS-4879] Writes `ols_config.tool_output_redaction`; defaults to `true` and preserves explicit `false` |
| Quota config | CR `spec.ols.quotaHandlersConfig` | Rate limiting with scheduler period fixed at 300s |
| Tool-result inspection | CR `spec.ols.guardrails.toolResultInspection.enabled` | [PLANNED: OLS-3928] Writes `ols_config.guardrails.tool_result_inspection.enabled`; same effective value enters the agentic handoff |

## Implementation Notes

- Config YAML is built programmatically using Go structs and marshaled with `yaml.Marshal()`, not templates.
- The fake provider config is hardcoded with test response values (`"This is a preconfigured fake response."`).
- PostgreSQL uses `POSTGRESQL_ADMIN_PASSWORD` env var for the admin password (mapped from the generated secret in the deployment spec, not shown in config files).
- The existing app-server exporter config uses its separate ConfigMap (`utils.ExporterConfigCmName` / `lightspeed-exporter-config`) with a 300-second collection interval, cleanup after send, and the ingress URL to `console.redhat.com`. It is not reused for Collector trace ingestion.
- The OTel Dataverse sidecar has a separate generated ConfigMap with `data_mode: otel`, `data_dir: /input`, active file `traces.jsonl`, ledger `/state/ledger.json`, archive prefix `v1/`, a 300-second collection interval, `cleanup_after_send: false`, the same service-ID selection and ingress URL, and no credentials. It runs with `--mode openshift`; see `what/data-collection.md`.
- [PLANNED: OLS-4493] The Collector runtime ConfigMap contains the `dataverse` exporter (endpoint, `tls.min_version`, IANA `tls.cipher_suites`, `tls.ca_file`, `service_id`, `archive_path_prefix: agentic-v1/`); see `what/data-collection.md`.
- The `OLSSystemPromptFileName` is stored as a separate key in the OLS config ConfigMap when `querySystemPrompt` is set.
