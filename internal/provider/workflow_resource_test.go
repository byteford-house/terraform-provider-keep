package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A workflow as it is in a Keep workflow file: the `workflow:` root key, the
// document in the order and style of a person.
const wfWrapped = `workflow:
  id: restart-postgres-alert
  name: Restart alert
  description: Tell the console about Postgres restarts
  triggers:
    - type: alert
      filters:
        - key: source
          value: grafana
  actions:
    - name: console
      provider:
        type: console
        with:
          message: "Alert {{ alert.name }} is {{ alert.status }}"
`

// The same document without the root key.
const wfPlain = `id: restart-postgres-alert
name: Restart alert
description: Tell the console about Postgres restarts
triggers:
  - type: alert
    filters:
      - key: source
        value: grafana
actions:
  - name: console
    provider:
      type: console
      with:
        message: "Alert {{ alert.name }} is {{ alert.status }}"
`

// Without a name: Keep sets it to the id on create.
const wfNoName = `id: restart-postgres-alert
description: Tell the console about Postgres restarts
triggers:
  - type: alert
    filters:
      - key: source
        value: grafana
actions:
  - name: console
    provider:
      type: console
      with:
        message: "Alert {{ alert.name }} is {{ alert.status }}"
`

// With comments, which Keep does not keep.
const wfCommented = `# Tell the console when Postgres restarts
id: restart-postgres-alert   # the id of the workflow
name: Restart alert

description: Tell the console about Postgres restarts
triggers:
    - type: alert   # any alert
      filters:
          - key: source
            value: grafana
actions:
    - name: console
      provider:
          type: console
          with:
              message: "Alert {{ alert.name }} is {{ alert.status }}"
`

// Another document, for an update.
const wfChanged = `workflow:
  id: restart-postgres-alert
  name: Restart alert
  description: Tell the console about restarts of Postgres and Keep
  triggers:
    - type: alert
      filters:
        - key: source
          value: grafana
        - key: labels.host
          value: nomad-1
  actions:
    - name: console
      provider:
        type: console
        with:
          message: "Restart: {{ alert.name }}"
`

// What Keep may answer for wfWrapped, in formats of its own (the documents
// differ from the configured text in formatting only): flow style, sorted keys,
// single quotes, no root key, no trailing newline.
const serverFlow = `{actions: [{name: console, provider: {type: console, with: {message: 'Alert {{ alert.name }} is {{ alert.status }}'}}}], description: Tell the console about Postgres restarts, id: restart-postgres-alert, name: Restart alert, triggers: [{filters: [{key: source, value: grafana}], type: alert}]}`

// Keep's own format: the root key back, sorted keys, indent 4.
const serverWrapped = `workflow:
    actions:
    -   name: console
        provider:
            type: console
            with:
                message: 'Alert {{ alert.name }} is {{ alert.status }}'
    description: Tell the console about Postgres restarts
    id: restart-postgres-alert
    name: Restart alert
    triggers:
    -   filters:
        -   key: source
            value: grafana
        type: alert
`

// The older root key, blank lines, double quotes everywhere.
const serverAlert = `

alert:
  "id": "restart-postgres-alert"
  "name": "Restart alert"

  "description": "Tell the console about Postgres restarts"
  "triggers": [ { "type": "alert", "filters": [ { "key": "source", "value": "grafana" } ] } ]
  "actions":
    - { "name": "console", "provider": { "type": "console", "with": { "message": "Alert {{ alert.name }} is {{ alert.status }}" } } }


`

func newWorkflowHarness(t *testing.T, f *fakeKeep) *harness {
	t.Helper()
	return newHarnessFor(t, context.Background(), f.client(), NewWorkflowResource())
}

// workflowPlan is what Terraform plans for a new workflow: the id and the
// revision are unknown.
func (h *harness) workflowPlan(text string) tftypes.Value {
	return h.object(map[string]any{"id": unknown, "yaml": text, "revision": unknown})
}

// workflowChange is the plan for a new text of the workflow in state: the id is
// kept, the revision is unknown (Keep numbers it).
func (h *harness) workflowChange(state tftypes.Value, text string) tftypes.Value {
	return h.planFrom(state, map[string]any{"yaml": text, "revision": unknown})
}

func TestWorkflowSchemaHasTheDocumentedAttributes(t *testing.T) {
	h := newWorkflowHarness(t, newFakeKeep(t))
	if diags := h.schema.ValidateImplementation(context.Background()); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	var got []string
	for name := range h.schema.Attributes {
		got = append(got, name)
	}
	if want := []string{"id", "yaml", "revision"}; !sameSet(got, want) {
		t.Errorf("attributes = %v, want %v", got, want)
	}
}

func TestWorkflowCreateSendsTheDocumentAsItIs(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)

	st := h.mustCreate(h.workflowPlan(wfWrapped))

	if got := f.count("POST /workflows/json"); got != 1 || len(f.requests) != 1 {
		t.Fatalf("requests = %v, want one POST /workflows/json", f.requests)
	}
	eq(t, "X-API-KEY header", f.headers[0].Get("X-API-KEY"), testKey)
	eq(t, "Content-Type", f.headers[0].Get("Content-Type"), "application/x-yaml")
	// The body is the configured text, not a JSON wrapper and not a re-encoded document.
	eq(t, "body", f.lastText(), wfWrapped)

	id, _ := h.val(st, "id").(string)
	if id == "" || f.workflow(id) == nil {
		t.Fatalf("id %q is not a workflow on the server", id)
	}
	eq(t, "yaml keeps the configured text", h.val(st, "yaml"), wfWrapped)
	eq(t, "revision", h.val(st, "revision"), int64(1))
}

// POST /workflows/json never updates: Keep gives every create a new UUID, so the
// id of the resource is that UUID and not the id inside the document.
func TestWorkflowIDIsKeepsNotTheDocuments(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)

	a := h.mustCreate(h.workflowPlan(wfWrapped))
	b := h.mustCreate(h.workflowPlan(wfWrapped))

	idA, idB := h.val(a, "id"), h.val(b, "id")
	if idA == idB {
		t.Errorf("two creates of one document have the same id %v", idA)
	}
	if idA == "restart-postgres-alert" || idB == "restart-postgres-alert" {
		t.Errorf("the id of the resource is the id in the document: %v, %v", idA, idB)
	}
	if len(f.workflows) != 2 {
		t.Errorf("workflows on the server = %d, want 2", len(f.workflows))
	}
}

// Create then Read must give the same state: this is what makes the second plan
// empty, whatever Keep does to the text.
func TestWorkflowReadAfterCreateIsStable(t *testing.T) {
	f := newFakeKeep(t)

	cases := []struct{ name, text string }{
		{"with the root key", wfWrapped},
		{"without the root key", wfPlain},
		{"without a name (Keep sets it on create)", wfNoName},
		{"with comments and another indentation", wfCommented},
		{"without the trailing newline", strings.TrimSuffix(wfPlain, "\n")},
		{"as flow style", serverFlow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newWorkflowHarness(t, f)
			created := h.mustCreate(h.workflowPlan(tc.text))
			f.reset()
			read := h.mustRead(created)
			if !created.Equal(read) {
				t.Errorf("state after create differs from state after read:\ncreate: %s\n  read: %s", created, read)
			}
			// The document comes from /raw, the revision from the route of the workflow.
			id := h.val(created, "id").(string)
			if f.count("GET /workflows/"+id+"/raw") != 1 || f.count("GET /workflows/"+id) != 1 || len(f.requests) != 2 {
				t.Errorf("requests = %v, want GET .../raw and GET .../%s", f.requests, id)
			}
		})
	}
}

// Keep stores its own formatting of the document. A text that differs from the
// configured one in formatting only must not show as a change.
func TestWorkflowFormattingOnlyDifferencesAreNoDiff(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	created := h.mustCreate(h.workflowPlan(wfWrapped))
	id := h.val(created, "id").(string)

	cases := []struct{ name, server string }{
		{"flow style, single quotes, no root key, no trailing newline", serverFlow},
		{"Keep's own format: root key, indent 4, sorted keys", serverWrapped},
		{"the older root key, double quoted keys, blank lines", serverAlert},
		{"the plain document", wfPlain},
		{"comments and another indentation", wfCommented},
		{"CRLF line endings", strings.ReplaceAll(wfPlain, "\n", "\r\n")},
		{"no trailing newline", strings.TrimSuffix(wfWrapped, "\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.setWorkflow(id, tc.server, 0)
			sub := newWorkflowHarness(t, f)
			read := sub.mustRead(created)
			if !created.Equal(read) {
				t.Errorf("a re-read shows a difference:\nstate: %s\n read: %s", created, read)
			}
		})
	}
}

// A change of the document itself is a change, and the state shows the server's
// document so that the plan shows the difference.
func TestWorkflowRealChangeOnTheServerIsADiff(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	created := h.mustCreate(h.workflowPlan(wfWrapped))
	id := h.val(created, "id").(string)

	edited := strings.Replace(wfWrapped, "value: grafana", "value: prometheus", 1)
	f.setWorkflow(id, edited, 5)

	read := h.mustRead(created)
	text, _ := h.val(read, "yaml").(string)
	if strings.Contains(text, "grafana") || !strings.Contains(text, "prometheus") {
		t.Errorf("the state does not show the server's document:\n%s", text)
	}
	if sameWorkflow(text, wfWrapped) {
		t.Error("the changed document is taken for the configured one")
	}
	if !sameWorkflow(text, edited) {
		t.Error("the state holds another document than the one on the server")
	}
	eq(t, "revision", h.val(read, "revision"), int64(5))
	// and is stable once it is in the state
	if again := h.mustRead(read); !read.Equal(again) {
		t.Errorf("a second read changes the state:\n%s\n%s", read, again)
	}
}

func TestWorkflowUpdateSendsPUTAndKeepsTheID(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	st := h.mustCreate(h.workflowPlan(wfWrapped))
	id := h.val(st, "id").(string)
	f.reset()

	next := h.mustUpdate(h.workflowChange(st, wfChanged), st)

	if f.count("PUT /workflows/"+id) != 1 || len(f.requests) != 1 {
		t.Fatalf("requests = %v, want one PUT /workflows/%s", f.requests, id)
	}
	eq(t, "Content-Type", f.headers[0].Get("Content-Type"), "application/x-yaml")
	eq(t, "body", f.lastText(), wfChanged)
	eq(t, "id kept", h.val(next, "id"), id)
	eq(t, "yaml", h.val(next, "yaml"), wfChanged)
	eq(t, "revision", h.val(next, "revision"), int64(2))
	eq(t, "revision on the server", f.workflow(id).Revision, 2)
	if !sameWorkflow(f.workflow(id).Raw, wfChanged) {
		t.Errorf("the server holds another document:\n%s", f.workflow(id).Raw)
	}
	if len(f.workflows) != 1 {
		t.Errorf("workflows on the server = %d, want 1: an update must not create one", len(f.workflows))
	}
	if !next.Equal(h.mustRead(next)) {
		t.Error("the state after update differs from a read: the next plan would not be empty")
	}

	// Keep does not add a name on update, and that is no difference either.
	f.reset()
	nameless := h.mustUpdate(h.workflowChange(next, wfNoName), next)
	eq(t, "revision after the second update", h.val(nameless, "revision"), int64(3))
	if !nameless.Equal(h.mustRead(nameless)) {
		t.Error("an update to a document without a name differs from a read: the next plan would not be empty")
	}
}

func TestWorkflowDelete(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	st := h.mustCreate(h.workflowPlan(wfWrapped))
	other := h.mustCreate(h.workflowPlan(wfChanged))
	id := h.val(st, "id").(string)

	if errs := h.delete(st); errs != "" {
		t.Fatal(errs)
	}
	if f.count("DELETE /workflows/"+id) != 1 {
		t.Errorf("requests = %v", f.requests)
	}
	if f.workflow(id) != nil {
		t.Error("the workflow is still on the server")
	}
	if f.workflow(h.val(other, "id").(string)) == nil {
		t.Error("delete removed another workflow")
	}
	// Already gone: destroy still succeeds.
	if errs := h.delete(st); errs != "" {
		t.Errorf("deleting a workflow that is gone must not fail: %s", errs)
	}
}

// A workflow that Keep answers 404 for has been deleted in the UI: it leaves the
// state and the next plan creates it again.
func TestWorkflowReadOfAMissingWorkflowRemovesItFromTheState(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	st := h.mustCreate(h.workflowPlan(wfWrapped))
	keep := h.mustCreate(h.workflowPlan(wfChanged))

	f.mu.Lock()
	f.workflows = f.workflows[1:] // deleted in the UI
	f.mu.Unlock()

	gone, errs := h.read(st)
	if errs != "" {
		t.Fatal(errs)
	}
	if !gone.IsNull() {
		t.Errorf("state after read of a missing workflow = %s, want null (removed)", gone)
	}
	if still := h.mustRead(keep); still.IsNull() {
		t.Error("a workflow that is on the server was removed")
	}
	if _, errs := h.update(h.workflowChange(st, wfChanged), st); !strings.Contains(errs, "is gone") {
		t.Errorf("update of a missing workflow: %q, want an error that says it is gone", errs)
	}
}

func TestWorkflowImportByID(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	created := h.mustCreate(h.workflowPlan(wfWrapped))
	id := h.val(created, "id").(string)

	imported, errs := h.importState("  " + id + " ")
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "imported id", h.val(imported, "id"), id)

	read := h.mustRead(imported)
	eq(t, "id", h.val(read, "id"), id)
	eq(t, "revision", h.val(read, "revision"), int64(1))
	// Nothing says how the author formatted the document, so the state holds the
	// canonical text of the server's: the same document, without a root key.
	text, _ := h.val(read, "yaml").(string)
	if !sameWorkflow(text, wfWrapped) {
		t.Errorf("the imported document is not the configured one:\n%s", text)
	}
	if !strings.HasPrefix(text, "actions:\n") {
		t.Errorf("the imported text is not the canonical one (sorted keys, no root key):\n%s", text)
	}
	if again := h.mustRead(read); !read.Equal(again) {
		t.Error("a read after the import changes the state")
	}

	if _, errs := h.importState("   "); errs == "" {
		t.Error("an empty import id must be refused")
	}
}

func TestWorkflowDocumentIsChecked(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	v := workflowYAMLValidator{}

	bad := []struct{ name, text string }{
		{"empty", ""},
		{"blank", "  \n"},
		{"not YAML", "id: a\nx: [1, 2\n"},
		{"a list", "- id: a\n- id: b\n"},
		{"a string", "just text\n"},
		{"no id", "name: x\ntriggers: []\n"},
		{"an id that is not a string", "id: 5\n"},
		{"an empty id", "id: ''\n"},
		{"two documents", "id: a\n---\nid: b\n"},
		{"a root key that holds no mapping", "workflow: text\n"},
		{"the root key without an id", "workflow:\n  name: x\n"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			var resp validator.StringResponse
			v.ValidateString(context.Background(), validator.StringRequest{Path: path.Root("yaml"), ConfigValue: types.StringValue(tc.text)}, &resp)
			if !resp.Diagnostics.HasError() {
				t.Errorf("%q must be refused at plan time", tc.text)
			}
			sub := newWorkflowHarness(t, f)
			if _, errs := sub.create(sub.workflowPlan(tc.text)); errs == "" {
				t.Errorf("create of %q must be refused", tc.text)
			}
		})
	}
	if n := f.count("POST /workflows/json"); n != 0 {
		t.Errorf("%d invalid documents reached the server", n)
	}

	for _, text := range []string{wfWrapped, wfPlain, wfNoName, wfCommented, serverFlow, serverWrapped, serverAlert} {
		var resp validator.StringResponse
		v.ValidateString(context.Background(), validator.StringRequest{Path: path.Root("yaml"), ConfigValue: types.StringValue(text)}, &resp)
		if resp.Diagnostics.HasError() {
			t.Errorf("a valid document is refused: %v\n%s", resp.Diagnostics, text)
		}
	}
	// An unknown value (known after apply) is not checked.
	var resp validator.StringResponse
	v.ValidateString(context.Background(), validator.StringRequest{Path: path.Root("yaml"), ConfigValue: types.StringUnknown()}, &resp)
	if resp.Diagnostics.HasError() {
		t.Error("an unknown yaml must pass the plan-time check")
	}
}

// The comparison behind "a re-plan is empty".
func TestCanonicalWorkflow(t *testing.T) {
	same := []struct{ name, a, b string }{
		{"key order", "id: a\nb: 1\nc: 2\n", "c: 2\nid: a\nb: 1\n"},
		{"quoting", "id: a\nname: \"x y\"\n", "id: 'a'\nname: x y\n"},
		{"indentation", "id: a\nl:\n    - 1\n    - 2\n", "id: a\nl:\n- 1\n- 2\n"},
		{"trailing newline", "id: a\n", "id: a"},
		{"flow and block style", "id: a\nl: [1, 2]\nm: {k: v}\n", "id: a\nl:\n  - 1\n  - 2\nm:\n  k: v\n"},
		{"comments", "# c\nid: a # t\n", "id: a\n"},
		{"line endings", "id: a\r\nx: 1\r\n", "id: a\nx: 1\n"},
		{"the root key workflow", "workflow:\n  id: a\n  x: 1\n", "id: a\nx: 1\n"},
		{"the root key alert", "alert:\n  id: a\n  x: 1\n", "id: a\nx: 1\n"},
		{"a missing name and the name set to the id", "id: a\n", "id: a\nname: a\n"},
		{"an empty name and the name set to the id", "id: a\nname: \"\"\n", "id: a\nname: a\n"},
		{"a null name and the name set to the id", "id: a\nname:\n", "id: a\nname: a\n"},
		{"multi-line text", "id: a\nm: |\n  one\n  two\n", "id: a\nm: \"one\\ntwo\\n\"\n"},
	}
	for _, tc := range same {
		t.Run("same: "+tc.name, func(t *testing.T) {
			if !sameWorkflow(tc.a, tc.b) || !sameWorkflow(tc.b, tc.a) {
				ca, _ := canonicalWorkflow(tc.a)
				cb, _ := canonicalWorkflow(tc.b)
				t.Errorf("these are one document:\n%s\n--\n%s\ncanonical:\n%s\n--\n%s", tc.a, tc.b, ca, cb)
			}
		})
	}

	different := []struct{ name, a, b string }{
		{"a value", "id: a\nx: 1\n", "id: a\nx: 2\n"},
		{"a string and a number", "id: a\nx: '1'\n", "id: a\nx: 1\n"},
		{"the id", "id: a\n", "id: b\n"},
		{"another name", "id: a\nname: n\n", "id: a\n"},
		{"an extra key", "id: a\n", "id: a\nx: 1\n"},
		{"the order of a list", "id: a\nl: [1, 2]\n", "id: a\nl: [2, 1]\n"},
		{"a nested value", "id: a\nm:\n  k: v\n", "id: a\nm:\n  k: w\n"},
		{"a text that is not a document", "id: a\n", "id: a\nx: [\n"},
	}
	for _, tc := range different {
		t.Run("different: "+tc.name, func(t *testing.T) {
			if sameWorkflow(tc.a, tc.b) || sameWorkflow(tc.b, tc.a) {
				t.Errorf("these are two documents:\n%s\n--\n%s", tc.a, tc.b)
			}
		})
	}

	// The canonical text is stable: it is its own canonical text.
	for _, text := range []string{wfWrapped, wfPlain, wfCommented, serverFlow, serverWrapped, serverAlert} {
		once, err := canonicalWorkflow(text)
		must(t, err)
		twice, err := canonicalWorkflow(once)
		must(t, err)
		eq(t, "canonical text of the canonical text", twice, once)
	}
}

func TestWorkflowServerErrorsAreReported(t *testing.T) {
	f := newFakeKeep(t)
	h := newWorkflowHarness(t, f)
	st := h.mustCreate(h.workflowPlan(wfWrapped))

	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	if _, errs := h.create(h.workflowPlan(wfChanged)); !strings.Contains(errs, "403") || !strings.Contains(errs, "admin") {
		t.Errorf("a read-only key must give a 403 that names the admin role: %s", errs)
	}
	if _, errs := h.update(h.workflowChange(st, wfChanged), st); !strings.Contains(errs, "403") {
		t.Errorf("update with a read-only key: %q, want a 403", errs)
	}
	if errs := h.delete(st); !strings.Contains(errs, "403") {
		t.Errorf("delete with a read-only key: %q, want a 403", errs)
	}
	if _, errs := h.read(st); errs != "" {
		t.Errorf("a read-only key can read: %s", errs)
	}
}

func TestWorkflowA401IsAnErrorNotAGoneWorkflow(t *testing.T) {
	f := newFakeKeep(t)
	good := newWorkflowHarness(t, f)
	st := good.mustCreate(good.workflowPlan(wfWrapped))

	bad := newHarnessFor(t, context.Background(), newAPIClient(f.srv.Client(), f.srv.URL, "wrong-"+testKey), NewWorkflowResource())
	if _, errs := bad.create(bad.workflowPlan(wfChanged)); !strings.Contains(errs, "401") {
		t.Errorf("create with a wrong key: %q, want a 401", errs)
	}
	gone, errs := bad.read(st)
	if !strings.Contains(errs, "401") {
		t.Errorf("read with a wrong key: %q, want a 401", errs)
	}
	if gone.IsNull() {
		t.Error("a 401 must not remove the workflow from the state")
	}
	if errs := bad.delete(st); !strings.Contains(errs, "401") {
		t.Errorf("delete with a wrong key: %q, want a 401", errs)
	}
	if _, errs := bad.update(bad.workflowChange(st, wfChanged), st); !strings.Contains(errs, "401") {
		t.Errorf("update with a wrong key: %q, want a 401", errs)
	}
	if len(f.workflows) != 1 {
		t.Errorf("workflows on the server = %d, want 1: a 401 changed something", len(f.workflows))
	}
}

// The provider has the three resources, and their schemas are valid.
func TestProviderRegistersTheResources(t *testing.T) {
	ctx := context.Background()
	var names []string
	for _, newResource := range (&keepProvider{}).Resources(ctx) {
		h := newHarnessFor(t, ctx, newFakeKeep(t).client(), newResource())
		if diags := h.schema.ValidateImplementation(ctx); diags.HasError() {
			t.Errorf("invalid schema: %v", diags)
		}
		var resp resource.MetadataResponse
		newResource().Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "keep"}, &resp)
		names = append(names, resp.TypeName)
	}
	want := []string{"keep_correlation_rule", "keep_mapping_rule", "keep_workflow"}
	if !sameSet(names, want) || len(names) != len(want) {
		t.Errorf("resources = %v, want %v", names, want)
	}
}
