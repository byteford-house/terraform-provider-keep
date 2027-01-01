# terraform-provider-keep

Terraform provider for [Keep](https://www.keephq.dev) (alert management), built
on [terraform-plugin-framework](https://github.com/hashicorp/terraform-plugin-framework).
It manages Keep's **correlation rules** (`/rules`), **mapping rules**
(`/mapping`) and **workflows** (`/workflows`) through the API, the same
stack as [terraform-provider-vikunja](https://github.com/byteford-house/terraform-provider-vikunja)
and terraform-provider-ergo.

Status: early. Three resources, `keep_correlation_rule`, `keep_mapping_rule` and
`keep_workflow` (docs in `docs/`, examples in `examples/`). Tested against
**Keep 0.55.0**. It is not yet published to the Terraform Registry; see
[Releases](#releases).

Forgejo (`software-dev/terraform-provider-keep`) is the home of the code;
github.com/byteford-house/terraform-provider-keep is a push mirror of it, which
the Terraform Registry reads. Open pull requests on Forgejo only.

## Provider

```hcl
provider "keep" {
  endpoint = "https://keep.example.com" # or KEEP_ENDPOINT
  api_key  = var.keep_api_key           # or KEEP_API_KEY (sensitive)
}
```

- `endpoint`: base URL of Keep's API; the routes are `<endpoint>/rules`,
  `<endpoint>/mapping` and `<endpoint>/workflows`. Keep has no version prefix
  on these routes, so when a reverse proxy serves the API under a path (the
  homelab's svc-keep serves it at `https://keep.sandford.house/v2` and strips
  the `/v2`), that path belongs in the endpoint: `https://keep.example.com/v2`.
  Before 0.3.0 the rules route was hard-coded as `/v2/rules`, which only worked
  with exactly that proxy layout and broke mapping rules and workflows; 0.3.0
  moves the `/v2` into the endpoint.
  `http://` and `https://` are accepted. A redirect is reported as an error,
  not followed.
- `api_key`: a Keep API key, sent as the `X-API-KEY` header. Sensitive.
  Whitespace around it is ignored.
- An attribute wins over its environment variable. Both are checked when the
  provider is configured; no request is made until a resource needs one.
- The key is never written to the state, to logs or to error messages. Every
  error text built from a server answer is scrubbed of the key first (unit test
  `TestTheKeyReachesNeitherLogsNorErrors`).

### The key's role

Keep's API keys carry a role. **To write rules, mapping rules and workflows the
key needs the `admin` role.** (Checked in the Keep source at v0.55.0,
`keep/identitymanager/rbac.py` and `keep/api/routes/rules.py`, `mapping.py` and
`workflows.py`; not tried against the deployed server.) Mapping rules use the
scopes `read:rules` and `write:rules` (the delete route too), workflows
`read:workflows`, `write:workflows` and `delete:workflows`.

| Role             | Rules                                                | Mapping rules                      | Workflows                                        |
| ---------------- | ---------------------------------------------------- | ---------------------------------- | ------------------------------------------------ |
| `admin`          | read, create, update, delete                         | read, create, update, delete       | read, create, update, delete                     |
| `noc`            | read only: `plan` works, `apply` fails with HTTP 403 | read only (same)                   | read only (same)                                 |
| `webhook`        | no access                                            | no access                          | no access                                        |
| `workflowrunner` | no access                                            | no access                          | write and run, no read or delete: not usable     |

## `keep_correlation_rule`

```hcl
resource "keep_correlation_rule" "labels_instance" {
  name              = "labels-instance"
  cel_query         = "status == \"firing\""
  timeframe_seconds = 900
  time_unit         = "minutes"
  grouping_criteria = ["labels.instance"]
  create_on         = "any"
  require_approve   = false
  resolve_on        = "all_resolved"

  sql_query = jsonencode({ sql = "status = :status", params = { status = "firing" } })
}
```

`examples/resources/keep_correlation_rule/resource.tf` declares the two rules of
`services/svc-keep` (`keep/correlations/labels-instance.yaml` and
`labels-job.yaml`).

| Argument                    | Keep field (create)      | What                                                           |
| --------------------------- | ------------------------ | -------------------------------------------------------------- |
| `name`                      | `ruleName`               | Required.                                                      |
| `cel_query`                 | `celQuery`               | Required. The CEL expression an alert must match.              |
| `timeframe_seconds`         | `timeframeInSeconds`     | Required. Always seconds.                                      |
| `time_unit`                 | `timeUnit`               | Required. `seconds`, `minutes`, `hours`, `days`: how the UI shows the window. |
| `grouping_criteria`         | `groupingCriteria`       | List of alert attributes. Default none.                        |
| `group_description`         | `groupDescription`       | Changing it replaces the rule (see below).                     |
| `require_approve`           | `requireApprove`         | Default `false`.                                               |
| `resolve_on`                | `resolveOn`              | `first_resolved`, `last_resolved`, `all_resolved`, `never` (default). |
| `create_on`                 | `createOn`               | `any` (default) or `all`.                                      |
| `incident_name_template`    | `incidentNameTemplate`   |                                                                |
| `incident_prefix`           | `incidentPrefix`         |                                                                |
| `multi_level`               | `multiLevel`             | Default `false`.                                               |
| `multi_level_property_name` | `multiLevelPropertyName` |                                                                |
| `threshold`                 | `threshold`              | At least 1, default 1.                                         |
| `assignee`                  | `assignee`               |                                                                |
| `sql_query`                 | `sqlQuery`               | JSON string, optional. See below.                              |
| `id`, `created_by`, `creation_time` |                  | Computed.                                                      |

Create is `POST /rules`, update `PUT /rules/{id}`, delete
`DELETE /rules/{id}`. Keep has **no "get one rule" route**: read lists
`GET /rules` and picks the rule by id; a rule that is not listed any more
(deleted in the UI) leaves the state. Import is by rule id:
`terraform import keep_correlation_rule.x <uuid>`.

**Field names.** `GET /rules` (and the answers of POST and PUT) use the
snake_case names of Keep's `Rule` table (`definition_cel`, `timeframe`,
`timeunit`, `grouping_criteria`, `definition`, ...), the create and update
bodies the camelCase `RuleCreateDto` names. The mapping is explicit; the table
is at the top of `internal/provider/rule_mapping.go` and
`TestFieldMapping` pins both name sets.

### How `sql_query` is handled

The API requires a `sqlQuery` (`{"sql": "...", "params": {...}}`) next to the
CEL. Keep's UI makes both from one react-querybuilder tree
(`formatQuery(query, "parameterized_named")` and `formatQuery(query, "cel")`,
`keep-ui/.../CorrelationSidebarBody.tsx` at v0.55.0). It is **not derived from
the CEL** by this provider: that would mean parsing CEL and re-implementing the
query builder's SQL output, and a wrong guess would be stored silently. It is
also not needed to evaluate the rule: at v0.55.0 the rules engine
(`keep/rulesengine`) reads only `definition_cel`, nothing reads
`rule.definition` back, and the UI rebuilds its editor from the
`definition_cel_ast` the API returns.

So `sql_query` is an **optional JSON string**: set it (`jsonencode()`) to store
the value the UI would have stored; leave it out and the provider sends the
placeholder `{"params":{},"sql":"1 = 1"}`, which the attribute then shows. It is
compared as JSON, not as text, and checked at plan time (non-empty `sql`, a
`params` object).

### Things to know

- **`group_description` is create-only.** `PUT /rules/{id}` of Keep 0.55.0
  does not update it (`update_rule` has no such parameter), so changing it
  replaces the rule (new id) instead of doing nothing.
- **`timeframe_seconds` is seconds whatever `time_unit` is.** The UI computes
  the seconds from the amount and the unit and sends both.
- Optional text arguments that are not set are left out of the request: the
  request model declares them as plain `str = None`, which Keep's pydantic does
  not accept as an explicit `null`.
- Not verified against a running Keep: whether Keep normalises any value it
  stores (for example the CEL text). If it does, the plan after apply would show
  a diff; the acceptance test `TestAccCorrelationRule` checks exactly that.

## `keep_mapping_rule`

```hcl
resource "keep_mapping_rule" "topology_service" {
  name     = "topology-service"
  type     = "topology"
  priority = 10
  matchers = [["service"]]
}

resource "keep_mapping_rule" "host_service" {
  name     = "host-service"
  type     = "csv"
  matchers = [["host"]]
  rows = [
    { host = "nomad-1", service = "nomad" },
    { host = "pg-1", service = "postgres" },
  ]
}
```

| Argument      | What                                                                                       |
| ------------- | ------------------------------------------------------------------------------------------ |
| `name`        | Required.                                                                                  |
| `description` | Optional.                                                                                  |
| `priority`    | Rules run in descending priority. Default 0.                                               |
| `type`        | Required: `csv` or `topology`. Changing it replaces the rule (see below).                  |
| `matchers`    | Required. A list of groups of alert attributes: AND within a group, OR between groups.     |
| `rows`        | The csv table, a list of maps. Required for `csv`, not allowed for `topology` (plan time). |
| `id`          | Computed: the integer Keep assigns.                                                        |

Create is `POST /mapping`, update `PUT /mapping/{id}`, delete
`DELETE /mapping/{id}`. Import is by rule id: `terraform import keep_mapping_rule.x 3`.
The checks of `type` and `rows` are at plan time (`ValidateConfig`): what Keep
answers 422 for on apply is an error before it.

### Things to know

- **There is no `disabled` argument.** The mapping rule of Keep has a `disabled`
  flag, but in Keep 0.55.0 neither `POST /mapping` nor `PUT /mapping/{id}` accepts
  it (`MappingRuleDtoIn` and `MappingRuleUpdateDtoIn` have no such field) and no
  route returns it. The provider cannot manage it; a rule made here is enabled.
- **Read is `GET /mapping/{id}`, not `GET /mapping`.** The list answers without
  the rows (`response_model_exclude=["rows"]`), so it could not show a csv
  rule's table; the by-id route has them. A 404 removes the rule from the state.
- **`type` is create-only.** `PUT /mapping/{id}` does not update it, so changing
  it replaces the rule (new id).
- **A topology rule matches on a field of the topology service.** Keep looks the
  service up with `getattr(TopologyService, matcher) == <the alert's value>` and
  reads the first attribute of each group, so use one attribute per group, named
  like a field of the topology service (`service`, `display_name`, ...), and the
  alert must carry an attribute of that name. (`keep/api/bl/enrichments_bl.py`,
  `keep/api/core/db.py` at v0.55.0.)

## `keep_workflow`

```hcl
resource "keep_workflow" "log_grafana_alerts" {
  yaml = <<-EOT
    workflow:
      id: log-grafana-alerts
      name: Log Grafana alerts
      triggers:
        - type: alert
          filters:
            - key: source
              value: grafana
      actions:
        - name: log-alert
          provider:
            type: console
            with:
              message: "Alert {{ alert.name }} is {{ alert.status }}"
  EOT
}
```

| Argument   | What                                                                       |
| ---------- | -------------------------------------------------------------------------- |
| `yaml`     | Required. The workflow document: one YAML mapping with a string `id`.      |
| `id`       | Computed: the UUID Keep assigns. Not the `id` in the document (see below). |
| `revision` | Computed: Keep's revision number, 1 on create, +1 for every update.        |

Create is `POST /workflows/json` (the body is the raw YAML), update
`PUT /workflows/{id}`, delete `DELETE /workflows/{id}`. Read is
`GET /workflows/{id}/raw` for the document and `GET /workflows/{id}` for the
revision. Import is by the workflow id Keep assigned:
`terraform import keep_workflow.x <uuid>`.

### Things to know

- **The resource id is Keep's UUID, not the `id` in the document.**
  `create_workflow` of Keep 0.55.0 (`keep/workflowmanager/workflowstore.py`)
  gives every workflow a new `uuid4()`; the `id` of the document is only a field
  of it (and the name, when the document has none). So changing the `id` in
  `yaml` is an update in place, and two resources with one document are two
  workflows.
- **The document is compared, not the text.** Keep loads the YAML, drops the
  comments and stores it again with sorted keys (`cyaml.dump`); `/raw` puts a
  `workflow:` root key around it. `canonicalWorkflow` (`workflow_yaml.go`)
  removes a root key `workflow` or `alert`, sets a missing `name` to the `id`
  (Keep does on create) and writes the document with sorted keys; two texts with
  the same canonical text are the same workflow, so key order, quoting,
  indentation, comments, a trailing newline and flow or block style are not a
  change. The state keeps the configured text when the server's document is the
  same, and holds the canonical text after an import or when the document differs.
- **YAML 1.1 words.** Keep (PyYAML) reads a bare `yes`, `no`, `on` and `off` as
  booleans, the provider's parser does not; write `true` and `false`.
- `disabled: true` inside the document disables the workflow.

## Releases

The provider's address is `registry.terraform.io/byteford-house/keep` (set in
`main.go`). Releases are cut on GitHub from the push mirror, as for the Vikunja
provider: pushing a semver tag runs `.github/workflows/release.yml` (GoReleaser
with `.goreleaser.yml`), which creates the GitHub release with the assets the
registry expects (`<name>_<version>_<os>_<arch>.zip`, `SHA256SUMS`, its detached
GPG signature, `manifest.json`). The steps that stay with Byteford: the public
GitHub repository, repository secrets `GPG_PRIVATE_KEY` and `PASSPHRASE`,
publishing on registry.terraform.io, pushing `v0.1.0`.

Every pull request runs a dry run (`release-dry-run` in
`.forgejo/workflows/test.yml`): `goreleaser check`, then `goreleaser release
--snapshot --clean --skip=sign` and a check of the 12 archives and the checksum
file.

## Development

Needs Go (the version in `go.mod`) and `make`; `make docs` also needs a
Terraform CLI and network, the acceptance tests a Terraform CLI and a Keep.

| Command        | What it does                                                                            |
| -------------- | --------------------------------------------------------------------------------------- |
| `make build`   | `go build ./...`                                                                        |
| `make test`    | `go test ./...`: unit tests (an `httptest` stub of `/rules`, `/mapping` and `/workflows`); acceptance tests skip without `TF_ACC` |
| `make testacc` | acceptance tests against a real Keep: `KEEP_ENDPOINT=... KEEP_API_KEY=... make testacc` |
| `make docs`    | regenerate `docs/` with tfplugindocs from the schema, `templates/` and `examples/`      |

### Tests

- Unit tests (`internal/provider/*_test.go`) call the resource's CRUD methods
  against `fakeKeep`, an `httptest` stub of `/rules`, `/mapping` and
  `/workflows` that behaves like Keep 0.55.0 (snake_case answers with the extra
  fields and camelCase bodies for rules, a PUT that ignores `groupDescription`
  and one that ignores a mapping rule's `type`, a list of mapping rules without
  rows, a new UUID for every workflow, raw YAML bodies, a `/raw` answer in Keep's
  own YAML format under a `workflow:` root key, 404 for an unknown id, 401 for a
  wrong `X-API-KEY`, 403 for a read-only key). They cover create, read, update,
  delete, import, a 401, a rule or workflow missing on the server, the field-name
  mapping, that create then read is stable (so the second plan is empty), that a
  workflow text that differs from the configured one in formatting only is no
  difference, the plan-time checks of `type` and `rows`, the `X-API-KEY` header,
  the provider's environment fallback, that `api_key` is sensitive, and that the
  key reaches neither a log line nor an error text, even when the server echoes
  it.
- Acceptance tests (`correlation_rule_acc_test.go`, `mapping_rule_acc_test.go`,
  `workflow_acc_test.go`, `TF_ACC=1`): create, import by id, in-place update,
  empty plan, destroy. They create rules, mapping rules and workflows named
  `tfacc-*` and refuse a non-local `KEEP_ENDPOINT` unless
  `KEEP_ACC_ALLOW_REMOTE=1`. CI does not run them (no Keep there).

## CI

`.forgejo/workflows/test.yml` (Forgejo Actions, runner label `self-hosted`, no
Node.js: plain git checkout, Go/Terraform/GoReleaser downloaded with a pinned
SHA-256) runs on pull requests and on `main`: build, vet, gofmt and unit tests;
`make docs` with `git diff --exit-code docs/`; and, on pull requests, the
release dry run.
