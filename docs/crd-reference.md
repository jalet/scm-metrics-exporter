# CRD reference

API group/version: **`scm.jalet.io/v1alpha1`**. Two kinds share a common
`ExporterSpec` (inlined) and `ExporterStatus`.

The operator discovers the target's repositories on `discoveryInterval` and dispatches one
run-once collection Job per repository (capped by `parallelism`); each Job pushes metrics
over OTLP. There is no long-running exporter Deployment and no scrape endpoint.

## Shared spec (`ExporterSpec`)

These fields are present on both `GitHubMetricsExporter` and `GitLabMetricsExporter`.

| Field | Type | Default | Notes |
|---|---|---|---|
| `discoveryInterval` | duration string | `15m` | How often the operator re-discovers repositories and re-dispatches Jobs. |
| `parallelism` | integer | `3` | Max concurrent collection Jobs (minimum 1). Bounds concurrent API pressure on the shared credential. |
| `rateLimitThreshold` | integer | `200` | Pause dispatching new collection Jobs when the credential's remaining API budget falls below this floor, resuming after the provider's rate-limit window resets. `0` disables the guard. See [Rate-limit handling](#rate-limit-handling). |
| `image` | string | (operator image) | Override the collection-Job container image. |
| `imagePullSecrets` | `[]LocalObjectReference` | none | Set on the collection-Job pods, for pulling the exporter image from a private registry. The operator's own pod takes the chart's `imagePullSecrets`; the Jobs need this as well, because they run as the namespace's `default` ServiceAccount. |
| `resources` | ResourceRequirements | none | Collection-Job container compute resources. |
| `volumes` | `[]Volume` | none | Added to the collection-Job pods, after any the operator sets (the GitHub App key). For example a Secret or ConfigMap holding a private CA. See [Trust a private CA](how-to-trust-a-private-ca.md). |
| `volumeMounts` | `[]VolumeMount` | none | Added to the collection-Job container. |
| `env` | `[]EnvVar` | none | Added to the collection-Job container after the operator's own variables, so a CR entry overrides an operator-set variable of the same name. |
| `export.otlpEndpoint` | string | (required) | OTLP metrics endpoint the Jobs push to. Ephemeral Jobs cannot be scraped, so this is mandatory. |
| `autoDiscover.include` | RepoFilter | (empty = all) | Candidate repositories to collect. |
| `autoDiscover.exclude` | RepoFilter | (empty = none) | Repositories removed from the include set. |
| `findingDimensions` | `[]string` (enum `ecosystem`\|`tool`\|`severity`) | none | Optional extra labels: `ecosystem`/`tool` on `scm_security_findings_open`, `severity` on the remediation histogram. Off by default (raises cardinality). |
| `collectWorkflows` | boolean | `false` | Collect recent CI-run metrics (`scm_workflow_runs_recent`): GitHub Actions runs or GitLab pipelines. Opt-in (adds an API call per repo + cardinality). |
| `workflowLookback` | duration string | `168h` | How far back to count CI runs (used when `collectWorkflows: true`). |
| `credentialsSecret.name` | string | (required) | Secret in the CR namespace holding the credentials. |
| `collectLifecycle` | boolean | `false` | Collect resolved findings and emit the remediation-time histogram (`scm_finding_remediation_seconds`) and the finding-state gauge (`scm_findings_by_state`). Requires `valkey` (enforced by CEL, see below). |
| `resolutionWindow` | duration string | `2160h` (90d) | How far back resolved findings are collected, and the Valkey dedup TTL. Used when `collectLifecycle: true`. |
| `valkey.endpoint` | string | (required when `collectLifecycle: true`) | Valkey `host:port` backing the remediation histogram, for example `valkey.observability:6379`. |
| `valkey.secretRef.name` | string | (optional) | Secret in the CR namespace holding the Valkey password under `passwordKey`. Omit for a passwordless Valkey. |
| `valkey.passwordKey` | string | `password` | Secret key holding the Valkey password. |

**Validation (CEL):** `collectLifecycle: true` requires a populated `valkey` block (the
runtime config also enforces this independently, so a CR that somehow bypasses the CEL
check still fails fast at Job start rather than silently skipping the histogram).

### `RepoFilter` (used by `autoDiscover.include` / `.exclude`)

| Field | Type | Notes |
|---|---|---|
| `topics` | `[]string` | Match repositories carrying any of these topics. |
| `visibility` | `[]string` (enum `public`\|`private`\|`internal`) | Match any of these visibilities. |
| `namePatterns` | `[]string` | Shell globs. GitHub matches the bare repo name; GitLab the full path. |
| `archived` | boolean | Match only archived (`true`) or only non-archived (`false`); unset matches both. |

Criteria within a filter are ANDed. `include` selects the candidate set (empty include
matches every repository); `exclude` then drops any repository it matches (empty exclude
removes nothing).

## Rate-limit handling

Before discovering repositories or dispatching Jobs, the operator checks the credential's
remaining API budget and pauses when it is low, so a throttled credential is not driven
further into exhaustion by more Jobs. The floor is `rateLimitThreshold` (shared spec); the
operator and the Jobs it spawns share one credential, and therefore one budget.

- **GitHub** reads the free `/rate_limit` endpoint (it does not consume quota) and gates on
  the tighter of the REST-core and GraphQL buckets, since Jobs spend from both.
- **GitLab** issues one cheap `GET /version` and reads the `RateLimit-Remaining` /
  `RateLimit-Reset` response headers. An instance with rate limiting disabled sends no such
  headers, so the guard is a no-op there.

When the remaining budget is below `rateLimitThreshold`, the operator dispatches no new Jobs,
sets `Ready=False` with reason `RateLimited`, and requeues at the reported reset time.
Already-running Jobs finish, and the cached discovery inventory is retained. The probe is
fail-open: if it errors (network, unexpected response), the operator proceeds with dispatch
rather than stalling collection.

Inside a collection Job, a GitHub rate-limit response (primary `403` with
`X-RateLimit-Remaining: 0`, or a secondary/abuse limit) is reported as a
`scm_exporter_scrape_errors_total{source="rest"|"secret_scanning"}` source error rather than
being treated as "feature not accessible", so exhaustion stays visible instead of silently
yielding empty findings.

## `GitHubMetricsExporter`

Short name `ghme`. Spec = `ExporterSpec` plus:

| Field | Type | Default | Notes |
|---|---|---|---|
| `targetType` | enum `org`\|`user` | `org` | Discover an organization or a user account. |
| `org` | string | (required for `org`) | GitHub organization. |
| `user` | string | (required for `user`) | GitHub user. |
| `authMode` | enum `token`\|`app` | `token` | Credential type in `credentialsSecret`. |
| `tokenKey` | string | | Secret key holding a PAT (required when `authMode: token`). |
| `appID` | integer | | GitHub App ID (required when `authMode: app`). |
| `appInstallationID` | integer | | GitHub App installation ID (required when `authMode: app`). |
| `appPrivateKeyKey` | string | | Secret key holding the App private key PEM (required when `authMode: app`). |
| `codeScanningTool` | string | (all tools) | Filter code scanning alerts to one SARIF tool. |

With `authMode: app`, each collection Job mints a repository-scoped installation token
(least privilege). Install one App per organization to give each CR its own rate budget.

**Validation (CEL, enforced by the API server):**

- `targetType: org` requires a non-empty `org`; `targetType: user` requires a non-empty `user`.
- `authMode: app` requires `appID > 0`, `appInstallationID > 0`, and a non-empty `appPrivateKeyKey`.
- `authMode: token` requires a non-empty `tokenKey`.

**Printer columns:** `Type`, `Org`, `User`, `Auth`, `Ready`, `Age`.

## `GitLabMetricsExporter`

Short name `glme`. Spec = `ExporterSpec` plus:

| Field | Type | Default | Notes |
|---|---|---|---|
| `targetType` | enum `group`\|`user` | `group` | Discover a group (including subgroups) or a user namespace. |
| `group` | string | (required for `group`) | GitLab group. |
| `user` | string | (required for `user`) | GitLab user namespace. |
| `tokenKey` | string | (required) | Secret key holding the GitLab access token. |
| `baseURL` | string | (gitlab.com) | API base URL for a self-hosted instance. |
| `reviewItems.authors` | `[]string` (1-10, no commas) | (off) | Usernames whose open MRs `scm_review_items_open_by` counts. Setting `reviewItems` turns the gauge on. |
| `reviewItems.labels` | `[]string` (up to 10, no commas) | none | Class labels in priority order; each MR counts under the first it carries, else `none`. |

**Validation (CEL):** `targetType: group` requires a non-empty `group`; `targetType: user`
requires a non-empty `user`.

**Printer columns:** `Type`, `Group`, `User`, `Ready`, `Age`.

Projects are keyed by `path_with_namespace`. Per-project vulnerability findings require the
GitLab Ultimate tier; open merge-request counts and posture work on all tiers (a project
without vulnerabilities access yields a partial snapshot). GitLab has no per-project token
scoping, so Jobs use the configured group/personal token.

## Status (`ExporterStatus`)

| Field | Type | Notes |
|---|---|---|
| `observedGeneration` | integer | `.metadata.generation` last reconciled. |
| `discoveredRepositories` | `[]string` | Repositories/projects found at the last successful discovery. |
| `lastDiscoveryTime` | timestamp | When discovery last succeeded. |
| `conditions` | `[]metav1.Condition` | Map-typed (keyed by `type`). |

Conditions set by the controller (type `Ready`):

| Reason | Status | Meaning |
|---|---|---|
| `Discovered` | True | Discovery succeeded; collection Jobs are dispatched. |
| `DiscoveryFailed` | False | Could not list repositories (check credentials/access). |
| `DispatchFailed` | False | Could not create collection Jobs. |
| `CredentialsInvalid` | False | The referenced Secret is missing or lacks the required key. |
| `RateLimited` | False | The credential's remaining API budget is below `rateLimitThreshold`; dispatch is paused until the provider's rate-limit window resets. |
