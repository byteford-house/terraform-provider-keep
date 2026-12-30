# terraform-provider-keep

Terraform provider for [Keep](https://www.keephq.dev) (alert management), built
on [terraform-plugin-framework](https://github.com/hashicorp/terraform-plugin-framework).
It manages Keep's **correlation rules** through the API (`/v2/rules`), the same
stack as [terraform-provider-vikunja](https://github.com/byteford-house/terraform-provider-vikunja)
and terraform-provider-ergo.

Status: early. One resource, `keep_correlation_rule` (docs in `docs/`, example
in `examples/`). Tested against **Keep 0.55.0**. There is no release yet and it
is not yet published to the Terraform Registry; see [Releases](#releases).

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

- `endpoint`: base URL of Keep's API; the routes are `<endpoint>/v2/...`.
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

Keep's API keys carry a role. **To write rules the key needs the `admin`
role.** (Checked in the Keep source at v0.55.0, `keep/identitymanager/rbac.py`
and `keep/api/routes/rules.py`; not tried against the deployed server.)

| Role                        | Rules                                                    |
| --------------------------- | -------------------------------------------------------- |
| `admin`                     | read, create, update, delete                             |
| `noc`                       | read only: `plan` works, `apply` fails with HTTP 403     |
| `webhook`, `workflowrunner` | no access to rules                                       |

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

Create is `POST /v2/rules`, update `PUT /v2/rules/{id}`, delete
`DELETE /v2/rules/{id}`. Keep has **no "get one rule" route**: read lists
`GET /v2/rules` and picks the rule by id; a rule that is not listed any more
(deleted in the UI) leaves the state. Import is by rule id:
`terraform import keep_correlation_rule.x <uuid>`.

**Field names.** `GET /v2/rules` (and the answers of POST and PUT) use the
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

- **`group_description` is create-only.** `PUT /v2/rules/{id}` of Keep 0.55.0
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
| `make test`    | `go test ./...`: unit tests (an `httptest` stub of `/v2/rules`); acceptance tests skip without `TF_ACC` |
| `make testacc` | acceptance tests against a real Keep: `KEEP_ENDPOINT=... KEEP_API_KEY=... make testacc` |
| `make docs`    | regenerate `docs/` with tfplugindocs from the schema, `templates/` and `examples/`      |

### Tests

- Unit tests (`internal/provider/*_test.go`) call the resource's CRUD methods
  against `fakeKeep`, an `httptest` stub of `/v2/rules` that behaves like Keep
  0.55.0 (snake_case answers with the extra fields, camelCase bodies, PUT that
  ignores `groupDescription`, 404 for an unknown id, 401 for a wrong
  `X-API-KEY`, 403 for a read-only key). They cover create, read, update,
  delete, import, a 401, a rule missing from `GET /v2/rules`, the field-name
  mapping, that create then read is stable (so the second plan is empty), the
  `X-API-KEY` header, the provider's environment fallback, that `api_key` is
  sensitive, and that the key reaches neither a log line nor an error text, even
  when the server echoes it.
- Acceptance tests (`correlation_rule_acc_test.go`, `TF_ACC=1`): create, import
  by id, in-place update, empty plan, destroy. They create rules named
  `tfacc-*` and refuse a non-local `KEEP_ENDPOINT` unless
  `KEEP_ACC_ALLOW_REMOTE=1`. CI does not run them (no Keep there).

## CI

`.forgejo/workflows/test.yml` (Forgejo Actions, runner label `self-hosted`, no
Node.js: plain git checkout, Go/Terraform/GoReleaser downloaded with a pinned
SHA-256) runs on pull requests and on `main`: build, vet, gofmt and unit tests;
`make docs` with `git diff --exit-code docs/`; and, on pull requests, the
release dry run.
