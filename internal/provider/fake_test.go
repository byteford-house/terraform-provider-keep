package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Test fixture. It is made up for these tests and belongs to no real server.
const testKey = "unit-test-key-9c1e47ab5d20f8b3"

// fakeKeep is a stub of /rules, /mapping, /workflows and /settings/apikey(s)
// with the behaviour of Keep 0.55.0 (keep/api/routes/rules.py, mapping.py,
// workflows.py, keep/api/core/db.py) and, for the API keys, of the fork's
// settings.py. The rules:
//
//   - GET answers every rule in snake_case, with the extra fields Keep adds;
//   - POST takes the camelCase RuleCreateDto, answers the stored rule;
//   - PUT /{id} takes the camelCase body and does NOT update group_description;
//   - DELETE /{id} answers 404 for an unknown rule;
//   - a request without the right X-API-KEY header is a 401 and, with
//     readOnly, any write is a 403 (the noc role).
//
// hostile makes every error body echo the key it was sent, the worst a server
// could do. requests lists "METHOD /path" in order; bodies keeps the raw
// request bodies of the writes.
type fakeKeep struct {
	mu       sync.Mutex
	rules    []map[string]any // in the order of creation, as GET answers them
	requests []string
	bodies   []map[string]any
	headers  []http.Header
	next     int
	readOnly bool
	hostile  bool
	srv      *httptest.Server

	// /mapping and /workflows (fake_mapping_workflow_test.go)
	mappings     []map[string]any
	workflows    []*fakeWorkflow
	texts        []string // the raw bodies of the workflow writes
	nextMapping  int
	nextWorkflow int

	// /settings/apikey and /settings/apikeys (fake_api_key_test.go)
	apiKeys     []*fakeAPIKey
	nextSecret  int
	hideSecrets bool // GET /settings/apikeys leaves the secrets out
}

func newFakeKeep(t *testing.T) *fakeKeep {
	t.Helper()
	f := &fakeKeep{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeKeep) client() *apiClient {
	return newAPIClient(f.srv.Client(), f.srv.URL, testKey)
}

func (f *fakeKeep) count(request string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r == request {
			n++
		}
	}
	return n
}

func (f *fakeKeep) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests, f.bodies, f.headers = nil, nil, nil
}

// find returns the stored rule (a copy of the map is not needed: tests only read).
func (f *fakeKeep) find(id string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rules {
		if r["id"] == id {
			return r
		}
	}
	return nil
}

// seed stores a rule exactly as given (a GET /rules element).
func (f *fakeKeep) seed(rule map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, rule)
}

func (f *fakeKeep) lastBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return nil
	}
	return f.bodies[len(f.bodies)-1]
}

func (f *fakeKeep) reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeKeep) fail(w http.ResponseWriter, r *http.Request, status int, detail string) {
	if f.hostile {
		detail += " (key " + r.Header.Get("X-API-KEY") + ")"
	}
	f.reply(w, status, map[string]any{"detail": detail})
}

// storedRule is what Keep keeps for a body of POST (or PUT): the camelCase
// names become the snake_case of the Rule table; sqlQuery becomes definition.
func storedRule(id string, body map[string]any, createdBy, creationTime string) map[string]any {
	get := func(k string) any { return body[k] }
	criteria := get("groupingCriteria")
	if criteria == nil {
		criteria = []any{}
	}
	rule := map[string]any{
		"id": id, "tenant_id": "keep",
		"name": get("ruleName"), "definition": get("sqlQuery"), "definition_cel": get("celQuery"),
		"timeframe": get("timeframeInSeconds"), "timeunit": get("timeUnit"),
		"created_by": createdBy, "creation_time": creationTime, "updated_by": nil, "update_time": nil,
		"grouping_criteria": criteria, "group_description": get("groupDescription"), "item_description": nil,
		"require_approve": get("requireApprove"), "resolve_on": get("resolveOn"), "create_on": get("createOn"),
		"is_deleted": false, "incident_name_template": get("incidentNameTemplate"),
		"incident_prefix": get("incidentPrefix"), "multi_level": get("multiLevel"),
		"multi_level_property_name": get("multiLevelPropertyName"), "threshold": get("threshold"),
		"assignee": get("assignee"),
	}
	for _, k := range []string{"require_approve", "multi_level"} {
		if rule[k] == nil {
			rule[k] = false
		}
	}
	if rule["threshold"] == nil {
		rule["threshold"] = 1
	}
	return rule
}

func (f *fakeKeep) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.headers = append(f.headers, r.Header.Clone())

	if r.Header.Get("X-API-KEY") != testKey {
		f.fail(w, r, http.StatusUnauthorized, "Invalid authentication credentials")
		return
	}
	if f.readOnly && r.Method != http.MethodGet {
		f.fail(w, r, http.StatusForbidden, "You don't have the required scopes to access this resource [required scopes: ['write:rules']]")
		return
	}

	switch {
	case r.URL.Path == "/rules" && r.Method == http.MethodGet:
		out := make([]map[string]any, 0, len(f.rules))
		for _, rule := range f.rules {
			rule := cloneMap(rule)
			rule["distribution"] = []any{}
			rule["incidents"] = 0
			rule["definition_cel_ast"] = map[string]any{"type": "comparison"}
			out = append(out, rule)
		}
		f.reply(w, http.StatusOK, out)

	case r.URL.Path == "/rules" && r.Method == http.MethodPost:
		body, ok := f.readBody(w, r)
		if !ok {
			return
		}
		f.next++
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", f.next)
		rule := storedRule(id, body, "keep-api-key-user", "2026-12-29T19:00:00.123456")
		f.rules = append(f.rules, rule)
		f.reply(w, http.StatusOK, rule)

	case strings.HasPrefix(r.URL.Path, "/rules/") && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
		id := strings.TrimPrefix(r.URL.Path, "/rules/")
		idx := -1
		for i, rule := range f.rules {
			if rule["id"] == id {
				idx = i
			}
		}
		if idx < 0 {
			f.fail(w, r, http.StatusNotFound, "Rule not found")
			return
		}
		if r.Method == http.MethodDelete {
			f.rules = append(f.rules[:idx], f.rules[idx+1:]...)
			f.reply(w, http.StatusOK, map[string]any{"message": "Rule deleted"})
			return
		}
		body, ok := f.readBody(w, r)
		if !ok {
			return
		}
		old := f.rules[idx]
		updated := storedRule(id, body, old["created_by"].(string), old["creation_time"].(string))
		updated["group_description"] = old["group_description"] // update_rule() has no group_description
		updated["updated_by"] = "keep-api-key-user"
		f.rules[idx] = updated
		f.reply(w, http.StatusOK, updated)

	default:
		if !f.handleMappingOrWorkflow(w, r) && !f.handleAPIKey(w, r) {
			f.fail(w, r, http.StatusNotFound, "Not Found")
		}
	}
}

// readBody parses a write body and applies what the RuleCreateDto and the
// handlers require (rules.py): the required fields, a non-empty sql, a params
// object, and no explicit null for the text fields (pydantic v2).
func (f *fakeKeep) readBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		f.fail(w, r, http.StatusBadRequest, "Invalid request body")
		return nil, false
	}
	f.bodies = append(f.bodies, body)
	for _, k := range []string{"ruleName", "sqlQuery", "celQuery", "timeframeInSeconds", "timeUnit"} {
		if body[k] == nil {
			f.reply(w, http.StatusUnprocessableEntity, map[string]any{"detail": []any{map[string]any{"loc": []any{"body", k}, "msg": "Field required"}}})
			return nil, false
		}
	}
	for _, k := range []string{"groupDescription", "incidentNameTemplate", "incidentPrefix", "multiLevelPropertyName", "assignee"} {
		if v, present := body[k]; present && v == nil {
			f.reply(w, http.StatusUnprocessableEntity, map[string]any{"detail": []any{map[string]any{"loc": []any{"body", k}, "msg": "Input should be a valid string"}}})
			return nil, false
		}
	}
	sq, _ := body["sqlQuery"].(map[string]any)
	if sql, _ := sq["sql"].(string); sql == "" {
		f.fail(w, r, http.StatusBadRequest, "SQL is required")
		return nil, false
	}
	if _, ok := sq["params"].(map[string]any); !ok {
		f.fail(w, r, http.StatusBadRequest, "Params are required")
		return nil, false
	}
	return body, true
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// harness drives a resource's CRUD methods with tftypes values, as Terraform
// would, without a terraform binary.
type harness struct {
	t      *testing.T
	ctx    context.Context
	r      resource.Resource
	schema schema.Schema
	typ    tftypes.Object
}

func newHarness(t *testing.T, ctx context.Context, c *apiClient) *harness {
	t.Helper()
	return newHarnessFor(t, ctx, c, NewCorrelationRuleResource())
}

// newHarnessFor is newHarness for any resource of the provider.
func newHarnessFor(t *testing.T, ctx context.Context, c *apiClient, r resource.Resource) *harness {
	t.Helper()
	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	var cresp resource.ConfigureResponse
	r.(resource.ResourceWithConfigure).Configure(ctx, resource.ConfigureRequest{ProviderData: c}, &cresp)
	if cresp.Diagnostics.HasError() {
		t.Fatal(cresp.Diagnostics)
	}
	return &harness{t: t, ctx: ctx, r: r, schema: sresp.Schema, typ: sresp.Schema.Type().TerraformType(ctx).(tftypes.Object)}
}

var unknown = tftypes.UnknownValue

func strList(items ...string) []tftypes.Value {
	out := make([]tftypes.Value, 0, len(items))
	for _, s := range items {
		out = append(out, tftypes.NewValue(tftypes.String, s))
	}
	return out
}

// object builds an object value; a Go nil is a null and the unknown marker an
// unknown value.
func (h *harness) object(attrs map[string]any) tftypes.Value {
	h.t.Helper()
	vals := map[string]tftypes.Value{}
	for name, typ := range h.typ.AttributeTypes {
		v, ok := attrs[name]
		if !ok {
			v = nil
		}
		vals[name] = tftypes.NewValue(typ, v)
	}
	for name := range attrs {
		if _, ok := h.typ.AttributeTypes[name]; !ok {
			h.t.Fatalf("the schema has no attribute %q", name)
		}
	}
	return tftypes.NewValue(h.typ, vals)
}

// plan is what Terraform plans for a new rule with the required arguments of
// the example (labels-instance): the defaults filled in, the computed
// attributes unknown. Entries of over replace the defaults.
func (h *harness) plan(name string, over map[string]any) tftypes.Value {
	attrs := map[string]any{
		"id": unknown, "name": name, "cel_query": `status == "firing"`,
		"timeframe_seconds": int64(900), "time_unit": "minutes",
		"grouping_criteria": strList("labels.instance"),
		"require_approve":   false, "resolve_on": "all_resolved", "create_on": "any",
		"multi_level": false, "threshold": int64(1),
		"sql_query": unknown, "created_by": unknown, "creation_time": unknown,
	}
	for k, v := range over {
		attrs[k] = v
	}
	return h.object(attrs)
}

// planFrom is the plan for a change of the rule in state: the computed
// attributes keep their state value (UseStateForUnknown), the rest is the
// state with over applied.
func (h *harness) planFrom(state tftypes.Value, over map[string]any) tftypes.Value {
	var m map[string]tftypes.Value
	if err := state.As(&m); err != nil {
		h.t.Fatal(err)
	}
	for k, v := range over {
		m[k] = tftypes.NewValue(h.typ.AttributeTypes[k], v)
	}
	return tftypes.NewValue(h.typ, m)
}

func (h *harness) empty() tftypes.Value { return tftypes.NewValue(h.typ, nil) }

func (h *harness) create(plan tftypes.Value) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.CreateResponse{State: tfsdk.State{Schema: h.schema, Raw: h.empty()}}
	h.r.Create(h.ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: h.schema, Raw: plan}}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

// read returns a null state when the resource is gone.
func (h *harness) read(state tftypes.Value) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.ReadResponse{State: tfsdk.State{Schema: h.schema, Raw: state}}
	h.r.Read(h.ctx, resource.ReadRequest{State: tfsdk.State{Schema: h.schema, Raw: state}}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

func (h *harness) update(plan, state tftypes.Value) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: h.schema, Raw: state}}
	h.r.Update(h.ctx, resource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: h.schema, Raw: plan},
		State: tfsdk.State{Schema: h.schema, Raw: state},
	}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

func (h *harness) delete(state tftypes.Value) string {
	h.t.Helper()
	resp := resource.DeleteResponse{State: tfsdk.State{Schema: h.schema, Raw: state}}
	h.r.Delete(h.ctx, resource.DeleteRequest{State: tfsdk.State{Schema: h.schema, Raw: state}}, &resp)
	return diagString(resp.Diagnostics.Errors())
}

func (h *harness) importState(id string) (tftypes.Value, string) {
	h.t.Helper()
	resp := resource.ImportStateResponse{State: tfsdk.State{Schema: h.schema, Raw: h.empty()}}
	h.r.(resource.ResourceWithImportState).ImportState(h.ctx, resource.ImportStateRequest{ID: id}, &resp)
	return resp.State.Raw, diagString(resp.Diagnostics.Errors())
}

func diagString[T interface {
	Summary() string
	Detail() string
}](ds []T) string {
	var parts []string
	for _, d := range ds {
		parts = append(parts, d.Summary()+": "+d.Detail())
	}
	return strings.Join(parts, "; ")
}

// attrs returns the attributes of an object value.
func (h *harness) attrs(obj tftypes.Value) map[string]tftypes.Value {
	h.t.Helper()
	var m map[string]tftypes.Value
	if err := obj.As(&m); err != nil {
		h.t.Fatalf("not an object: %v", err)
	}
	return m
}

// attr returns a string attribute: the string, nil when null, the unknown
// marker when unknown.
func (h *harness) attr(obj tftypes.Value, name string) any {
	h.t.Helper()
	v, ok := h.attrs(obj)[name]
	if !ok {
		h.t.Fatalf("no attribute %q", name)
	}
	if !v.IsKnown() {
		return unknown
	}
	if v.IsNull() {
		return nil
	}
	switch {
	case v.Type().Is(tftypes.String):
		var s string
		must(h.t, v.As(&s))
		return s
	case v.Type().Is(tftypes.Bool):
		var b bool
		must(h.t, v.As(&b))
		return b
	case v.Type().Is(tftypes.Number):
		var n big.Float
		must(h.t, v.As(&n))
		i, _ := n.Int64()
		return i
	}
	// a list of strings
	var items []tftypes.Value
	must(h.t, v.As(&items))
	out := []string{}
	for _, it := range items {
		var s string
		must(h.t, it.As(&s))
		out = append(out, s)
	}
	return strings.Join(out, ",")
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) mustCreate(plan tftypes.Value) tftypes.Value {
	h.t.Helper()
	st, errs := h.create(plan)
	if errs != "" {
		h.t.Fatalf("create: %s", errs)
	}
	return st
}

func (h *harness) mustRead(state tftypes.Value) tftypes.Value {
	h.t.Helper()
	st, errs := h.read(state)
	if errs != "" {
		h.t.Fatalf("read: %s", errs)
	}
	return st
}

func (h *harness) mustUpdate(plan, state tftypes.Value) tftypes.Value {
	h.t.Helper()
	st, errs := h.update(plan, state)
	if errs != "" {
		h.t.Fatalf("update: %s", errs)
	}
	return st
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
