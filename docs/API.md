# REST API Contract

The generated [OpenAPI contract](openapi.json) is derived from the backend's route
registry and Go wire types. It is served at `GET /api/openapi.json` under the same
authentication rules as the other API endpoints. The frontend generates its types
from this file and calls the API through `openapi-fetch`.

`POST /api/tasks/{id}/dry-run` tests a saved task with a full source inventory and
reads changed content without destination writes or sync state changes. It returns
`complete`, `error`, `discoveredCount`, `createdCount`, `updatedCount`, `deletedCount`,
`unchangedCount`, `skippedCount`, `failedCount`, `items` and `truncated`. Each item has
`sourceItemId`, `name`, `path`, `action` and `reason`. Actions are `create`, `update`,
`delete`, `unchanged`, `skip`, `fail`. Counts cover the entire scan; `items` contains
the first 100 items sorted by source ID. An incomplete inventory does not infer
deletions of missing items. A source scan failure is returned in `error` with
`complete=false`; credential/setup errors use the standard error envelope. A busy
task returns `409`. The request shares the normal runner's concurrency limit and
can be cancelled using the task cancel endpoint. OAuth refresh may update tokens.

The `filesystem` source uses a credential `rootPath` (absolute server/container
directory), and task config `{ "folder": ".", "recursive": true }`.
New tasks run manually only if cron is omitted or blank. Clearing an existing
task's `cronExpression` removes its schedule and sets `nextRunAt` to `null`.

All endpoints live under `/api`, return JSON, and are protected by HTTP Basic Auth
unless `DISABLE_AUTH=true` (except `GET /api/health`, which is always public and
returns no sensitive data, and the OAuth callback, protected by its state token).
Basic Auth rejection returns a plain-text `401` response; application errors use
the JSON envelope below.

Requests other than `GET`, `HEAD` and `OPTIONS` require `X-CSRF-Protection: 1`,
including when authentication is disabled. Cross-origin browser write requests
are rejected using Fetch Metadata or Origin checks. Rejection returns JSON with
HTTP `403` and code `csrf`. The WebUI sends the required header automatically;
direct API clients must include it as well.

Errors use a uniform envelope with an appropriate HTTP status:

```json
{ "error": "human readable message", "code": "conflict", "fields": { "name": "is required" } }
```

`code` is one of `bad_request`, `validation`, `not_found`, `conflict`, `internal`, `upstream`, `csrf`.
`fields` is optional (validation errors).

Timestamps are RFC 3339 strings (UTC) or `null`. IDs are strings (UUID v4).

## Secrets

Secret values (API keys, passwords, tokens, secret keys, custom header values) are
**write-only**. Responses replace a stored secret with the mask string `"********"`
(empty string when unset). On create/update, sending the mask string for a secret
field (or a custom header value) keeps the stored value unchanged. Sending `""`
clears it.

## Health

`GET /api/health` → `{ "status": "ok", "version": "0.6.0", "authEnabled": true, "dbType": "sqlite" }`

## Settings

`GET /api/settings` / `PATCH /api/settings` (partial body)

```json
{
  "proxy": { "type": "default", "address": "", "username": "", "password": "" },
  "timezone": "UTC",
  "observationScope": { "rule": "combined", "scopes": [] },
  "incrementalSyncEnabled": true,
  "fullReconcileIntervalHours": 24,
  "maxFileSizeMB": 100,
  "filePolicy": { "plainText": true, "documents": true, "images": false, "audios": false, "videos": false },
  "oauthRedirectUri": ""   // read-only; empty means use the current browser origin + /api/oauth/callback
}
```

### Proxy and observation scope configuration

`proxy.type` accepts `default`, `none`, `http`, `https` or `socks5`. `default` uses the server process's `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` environment variables (or their lowercase equivalents); `none` forces a direct connection. Manual proxies take a `host:port` address and optional `username`/`password`. Passwords are AES-GCM encrypted at rest and returned as `********`. Omit the password or send the mask to preserve it on update; send an empty string to clear it. Credentials add `proxyMode: "global" | "override"` and the same proxy object. Existing credentials inherit global settings.

`observationScope.rule` accepts `combined`, `shared`, `per_tag`, `all_combinations` or `custom`. Tasks add `observationScopeMode: "global" | "override"` and the same scope object. Existing tasks inherit Combined. Custom scopes are nonempty groups of typed tag references:

```json
{
  "rule": "custom",
  "scopes": [
    [{ "kind": "dynamic", "value": "task" }],
    [{ "kind": "literal", "value": "ingestion" }, { "kind": "dynamic", "value": "source_group" }]
  ]
}
```

Dynamic values `task`, `source` and `source_group` resolve to the current task, connector and source group tags. A missing dynamic tag fails the item. Literal tags may be new and do not add tags to documents. Duplicate tags and groups are removed. `all_combinations` produces 2ⁿ − 1 scopes for n tags and can increase processing time and cost exponentially. Scopes apply to Notion and SiYuan text and inline content; file uploads keep Combined. Effective scope changes trigger a full scan and re-retain; upgrading with Combined preserves existing fingerprints.

## Connectors (schema for schema-driven forms)

`GET /api/connectors` →

```json
{
  "credentialTypes": [
    {
      "type": "notion",
      "name": "Notion",
      "description": "Notion internal integration token",
      "oauth": false,
      "fields": [FieldSpec, ...]
    }
  ],
  "sources": [
    {
      "type": "notion",
      "name": "Notion",
      "credentialType": "notion",
      "capabilities": {
        "incrementalMode": "high_water_mark",  // high_water_mark | delta_token | sync_token | inventory
        "deletionMode": "full_reconcile",       // full_reconcile | scan_generation | delta
        "supportsFiles": false,
        "supportsOAuth": false,
        "supportsAdvancedFilter": false
      },
      "browseKinds": ["data_source"],          // what the source "root" picker selects
      "fields": [FieldSpec, ...],               // Task.sourceConfig fields
      "filterFields": [FilterFieldSpec, ...],   // fields and operators available to structured conditions
      "filterCapabilities": { "combinators": ["and", "or"], "maxDepth": 8 }
    }
  ]
}
```

`FieldSpec`:

```json
{
  "key": "bucket",
  "label": "Bucket",
  "type": "string",          // string | password | number | boolean | select | url | textarea
  "required": true,
  "secret": false,           // password fields are always secret
  "placeholder": "my-bucket",
  "help": "Optional help text",
  "default": "",             // any JSON value
  "options": [{ "value": "a", "label": "A" }],   // for select
  "browse": true             // value can be picked via POST /api/credentials/:id/browse
}
```

`FilterFieldSpec`:

```json
{
  "key": "name",
  "label": "File name",
  "type": "string",          // string | boolean | number | datetime | enum
  "operators": ["equals", "notEquals", "contains", "in", "notIn"],
  "options": [{ "value": "x", "label": "X" }]    // for enum
}
```

Use each field's `operators` list from `/api/connectors`; unsupported fields and operators are rejected with `422` and the exact condition path.

| Field type | Operators |
| --- | --- |
| String (including string-array attributes such as SiYuan tags) | `equals`, `notEquals`, `contains`, `notContains`, `startsWith`, `endsWith`, `regex`, `in`, `notIn`, `containsAny`, `containsAll`, `exists`, `notExists` |
| Number | `equals`, `notEquals`, `greaterThan`, `lessThan`, `geq`, `leq`, `in`, `notIn`, `exists`, `notExists` |
| Boolean | `equals`, `notEquals`, `exists`, `notExists` |
| Datetime | `greaterThan`, `lessThan`, `geq`, `leq`, `exists`, `notExists` |
| Enum | `equals`, `notEquals`, `in`, `notIn`, `exists`, `notExists` |

`geq` and `leq` are inclusive comparisons (≥ and ≤). Datetime values accept RFC3339 timestamps (with timezone), local ISO datetime strings, or `YYYY-MM-DD`; timestamps without an offset are interpreted as UTC. The WebUI converts input from the configured timezone to an ISO timestamp.

`in`/`notIn` test exact membership. `containsAny`/`containsAll` test whether any/all of the supplied substrings occur; each takes a non-empty array of values. String matching is case-insensitive except `regex`. On string-array attributes, equality and positive text operators match any element; `containsAll` may match its different values in different elements. Negative operators require an existing attribute and invert the corresponding positive match.

`regex` uses Go/RE2 syntax and is compiled once per scan. It is case-sensitive by default; use `(?i)` for case-insensitive matching. Unsupported patterns (such as lookaround or backreferences) are rejected when saving.

`exists`/`notExists` need no `value`. Missing or null attributes do not exist; `false`, `0`, `""`, and an empty array still exist. Other operators do not match missing/null attributes. Object arrays and nested attribute paths are not supported.

Structured filters use `sourceFilter.expression`:

```json
{
  "mode": "simple",
  "rules": [],
  "expression": {
    "combinator": "and",
    "rules": [
      { "field": "size", "operator": "geq", "value": 1024 },
      { "field": "size", "operator": "leq", "value": 10485760 }
    ],
    "groups": [{
      "combinator": "or",
      "rules": [
        { "field": "extension", "operator": "in", "value": ["md", "txt"] },
        { "field": "name", "operator": "regex", "value": "(?i)^report.*\\.pdf$" }
      ]
    }]
  },
  "advancedQuery": ""
}
```

A group's `combinator` applies to both its rules and its child groups, and defaults to `and`. The maximum depth is advertised by `filterCapabilities.maxDepth` (currently 8, including the root). An empty root imposes no restriction; empty nested groups are rejected. `rules` and `groups` are rendered as a visual condition builder.

Legacy flat `sourceFilter.rules` continue to mean AND. Supply either legacy rules or an expression, not both. Legacy advanced filters continue to ignore dormant flat rules. With an explicit expression and `mode: "advanced"`, the native provider query selects candidates and the expression further filters those candidates locally. Google Drive currently supports native queries; all sources support the structured evaluator using their advertised fields. Sync and Dry-run share the same compiled matcher. Changing the filter triggers full reconciliation, including deletion of previously synced documents that leave the scope.

## Credentials

Google People, Google Drive and OneDrive credentials require `config.clientId` and
`config.clientSecret`. OneDrive also accepts `config.tenant` (default `common`).
These OAuth application settings belong to the credential; there are no environment
defaults. The client secret is encrypted and returned as a masked value.

`google_people` reads saved Google Contacts using `contacts.readonly` and `openid`.
It uses the existing OAuth endpoints and binds each credential to its first Google
account. Reconnecting to another account, or changing a synced task to another
account's credential, is rejected. Its internal account subject is not exposed.
Tasks default to hourly sync, support structured `name`, `email`, `phone`,
`organization` and `modifiedAt` filters, and use `google_people:` document IDs.
Successful complete inventories, including empty ones, reconcile deletions.
Dry-run does not change committed identities, ledger rows, cursors or destination documents.

```json
Credential {
  "id": "…",
  "name": "Work Notion",
  "type": "notion",
  "config": { "baseUrl": "https://…", "token": "********" },   // secrets masked
  "customHeaders": { "CF-Access-Client-Id": "********" },      // values masked
  "status": "active",            // active | reauth_required | pending_oauth | error
  "statusMessage": "",
  "oauthConnected": false,
  "oauthExpiresAt": null,
  "usedByTasks": 2,
  "createdAt": "…",
  "updatedAt": "…"
}
```

- `GET /api/credentials` → `Credential[]`
- `POST /api/credentials` body `{ name, type, config, customHeaders, proxyMode?, proxy? }` → `201 Credential`
- `GET /api/credentials/:id` → `Credential`
- `GET /api/credentials/:id/tags?bankId=…&q=…&limit=100&offset=0` → `{ items: [{ tag, count }], total, limit, offset }`. Uses Hindsight bank tags for autocomplete; failed searches do not prevent literal input.
- `PATCH /api/credentials/:id` body partial `{ name?, config?, customHeaders?, proxyMode?, proxy? }` → `Credential`.
  `customHeaders`, when present, replaces the whole set (masked values keep the old value for that header).
  Header names are rejected when duplicated case-insensitively.
- `DELETE /api/credentials/:id` → `204` (`409` if used by a task)
- `POST /api/credentials/:id/test` → `{ "ok": true, "message": "Connected as …" }` (always 200; `ok:false` on failure)
- `POST /api/credentials/:id/oauth/start` → `{ "authUrl": "https://accounts.google.com/…" }` — the UI navigates the
  browser to it; the provider redirects to `/api/oauth/callback`, which then redirects to
  `/credentials?oauth=success&id=…` or `/credentials?oauth=error&message=…`.
  When `PUBLIC_URL` is empty, the callback uses the request's `Origin` (or its scheme and host if `Origin` is absent). The callback URL is saved for that authorization flow.
- `POST /api/credentials/:id/refresh` → `Credential` (force OAuth refresh)
- `POST /api/credentials/:id/browse` body `{ "parentId": "", "kind": "" }` →

```json
{
  "items": [
    { "id": "abc", "name": "Projects", "kind": "folder", "path": "/Projects", "hasChildren": true, "selectable": true }
  ],
  "parentId": "",
  "breadcrumbs": [{ "id": "", "name": "Root" }]
}
```

  `kind` values: `folder`, `file`, `page`, `data_source`, `notebook`, `bucket`, `bank`, `drive`, `site`.
  For a Hindsight credential, browsing the root lists banks.

- `GET /api/credentials/:id/strategies?bankId=…` → `{ "defaultStrategy": "", "strategies": ["documents", "chat"] }`
  (Hindsight credentials only).

## Tasks

Notion tasks support two source modes. Existing `{ "dataSourceId": "…" }` configurations remain in Database mode with subpages disabled. Database mode uses `mode: "database"` and one `dataSourceId` (a data source ID, not a database ID). Pages mode uses `mode: "pages"` and a nonempty `pageIds` array; browse with `kind: "page"` to select multiple shared pages.

```json
{ "mode": "pages", "pageIds": ["page-a", "page-b"], "includeSubpages": true, "maxDepth": 3 }
```

`includeSubpages` defaults to `false` in both modes. When enabled, the connector discovers child pages even inside nested content blocks, but skips child databases and page links. `maxDepth` defaults to `3`: selected pages or database entries are depth `0`, and direct child pages are depth `1`. Set `maxDepth` to `0` for roots only, or `null` for unlimited traversal. Overlapping roots are deduplicated and use their shortest depth from a selected root. Scope changes reset the cursor and force reconciliation; source item IDs remain the Notion page IDs, preserving the sync engine's existing task-scoped document IDs.

Pages mode and database tasks with subpages enabled enumerate the complete hierarchy each scan, while unchanged revisions skip Markdown retrieval and retaining. Only a successful complete inventory confirms disappearance; inaccessible pages or failed block pagination fail the scan. Pages mode emits `notion_root_page_id:<root-id>` source group tags; Database mode retains `notion_data_source_id:<data-source-id>` tags.

```json
Task {
  "id": "…",
  "name": "Notion → Personal",
  "enabled": true,
  "sourceType": "notion",
  "sourceCredentialId": "…",
  "sourceConfig": { "dataSourceId": "…" },
  "sourceFilter": {
    "mode": "simple",              // simple | advanced
    "rules": [{ "field": "name", "operator": "contains", "value": "notes" }],
    "advancedQuery": ""            // raw provider query (Google Drive q) when mode=advanced
  },
  "destinationCredentialId": "…",
  "destinationBankId": "personal",
  "destinationType": "memory",      // memory (default) | knowledge
  "knowledgeStrategy": "",          // optional server-side knowledge ingestion strategy
  "maxDeletePercent": 0,            // 0 disables the guard, 1–100 limits cleanup on complete scans
  "retainStrategy": "",            // empty → bank default
  "customTags": ["team:alpha"],
  "customMetadata": { "project": "x" },   // keys starting with "_ingestion_" are rejected
  "observationScopeMode": "global", // global | override
  "observationScope": { "rule": "combined", "scopes": [] },
  "filePolicyMode": "global",      // global | override
  "filePolicy": { "plainText": true, "documents": true, "images": false, "audios": false, "videos": false },
  "cronExpression": "*/15 * * * *",
  "configRevision": 3,
  "policyRevision": 1,
  "reconcileRequired": false,
  "destinationLocked": true,       // true after the first successful run
  "running": false,
  "nextRunAt": "…" | null,
  "lastRun": Run | null,
  "itemCount": 120,
  "state": { "lastStartedAt": null, "lastSuccessAt": null, "lastFullReconcileAt": null, "hasCursor": false },
  "createdAt": "…",
  "updatedAt": "…"
}
```

Hindsight credential browse and tag requests accept `?destinationType=knowledge` for knowledge banks. Omitting the parameter selects memory banks. The credential test may include `features.knowledgeBanks`, `features.fileUploadAPI` and `features.bankConfigAPI`. A null capability means the server did not report it.

Knowledge tasks use plain text and standalone files. Leave `retainStrategy` empty, disable inline attachments, inherit the observation scope and omit custom metadata. Both destination types support tags. The prefix `ingestion_task:` is reserved. `filePolicy.videos` defaults to false and applies only to knowledge banks. Once locked, the destination type, bank and connection cannot change.

- `GET /api/tasks` → `Task[]`
- `POST /api/tasks` → `201 Task`
- `GET /api/tasks/:id` → `Task`
- `PATCH /api/tasks/:id` (partial; same fields) → `Task`. Changing destination after `destinationLocked` → `422`.
- `DELETE /api/tasks/:id?deleteDocuments=false` → `204`. By default removes only the local task and history. When `deleteDocuments=true`, completes document cleanup first and keeps the task on partial failure.
- `DELETE /api/tasks/:id/documents` → `{ deletedCount }`. Pauses the task and resets its cursor. Cleanup verifies the strict `ingestion_task:<id>` tag and checks the local ledger or protected source metadata before deleting documents. Conflicting ownership or unfinished writes return `409`. Large eligible memory groups use an exact ID selection, task and run metadata, a count preview and a completion check. Knowledge banks use per-document deletion. Shared crawl tasks retain documents still referenced by another task. Source content is unaffected.
- `maxDeletePercent` applies to automatic cleanup following complete inventories. Individual changes in incremental feeds and explicit task cleanup are separate. A blocked run preserves the cursor and reports the count and threshold in its error message.
- `POST /api/tasks/:id/run` → `202 { "runId": "…" }`, `409` if already running
  Stale active run rows without a live execution are marked `interrupted` before starting a new run.
- `POST /api/tasks/:id/full-reconcile` → same as run, scans all source items and checks the remote task inventory for missing documents on non-shared tasks
- `POST /api/tasks/:id/full-reingest` → same as run, resubmits every matching item
- `POST /api/tasks/:id/reprocess` → same as run, requests fresh extraction from confirmed documents using stored text and retain parameters, without scanning the source. Only available for non-shared memory tasks.
- `POST /api/tasks/:id/cancel` → `202` cancels the active run (`409` if not running)
- `GET /api/tasks/:id/runs?limit=50&offset=0` → `{ "items": Run[], "total": 10 }`
- `POST /api/tasks/validate-cron` body `{ "cronExpression": "…" }` →
  `{ "valid": true, "error": "", "nextRuns": ["…", "…", "…"] }`
  A blank expression is valid and returns an empty `nextRuns` array.

## Runs

```json
Run {
  "id": "…",
  "taskId": "…",
  "taskName": "…",
  "triggerType": "scheduled",      // scheduled | manual
  "status": "succeeded",           // pending | running | waiting_operations | succeeded | failed | interrupted | cancelled
  "syncMode": "incremental",       // incremental | full | reingest | reprocess
  "scheduledFor": null,
  "startedAt": "…",
  "finishedAt": "…",
  "discoveredCount": 0, "createdCount": 0, "updatedCount": 0, "deletedCount": 0,
  "unchangedCount": 0, "skippedCount": 0, "failedCount": 0,
  "errorMessage": ""
}
```

- `GET /api/runs?limit=50&offset=0&status=failed&taskId=…` → `{ "items": Run[], "total": 10 }`
- `GET /api/runs/:id` → `Run & { "cursorBefore": "…", "cursorAfter": "…", "operations": Operation[], "log": LogLine[] }`
  - `Operation { id, remoteOperationId, type, status, retryCount, clientRetries, createdAt, updatedAt }`
  - `retryCount` reflects the worker's retry counter. `clientRetries` counts retries requested by the sync service and stays independent of worker counter resets.
  - `LogLine { time, level, message }` (most recent 500)

## Dashboard

`GET /api/dashboard` →

```json
{
  "totalTasks": 4,
  "enabledTasks": 3,
  "runningTasks": [{ "taskId": "…", "taskName": "…", "runId": "…", "startedAt": "…" }],
  "recentFailures": [Run, ...],          // last 10 failed/interrupted runs
  "reauthCredentials": [{ "id": "…", "name": "…", "type": "google_drive", "status": "reauth_required" }],
  "nextRuns": [{ "taskId": "…", "taskName": "…", "nextRunAt": "…" }],
  "totals": { "items": 1234, "runs24h": 30, "failed24h": 1 }
}
```
