package provider

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func deepEq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

// asMap turns a value into what JSON would make of it: a generic map.
func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	must(t, err)
	var out map[string]any
	must(t, json.Unmarshal(raw, &out))
	return out
}

// sameJSON compares two values as JSON (object keys sorted, numbers as text).
func sameJSON(t *testing.T, what string, got, want any) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

func newMappingHarness(t *testing.T, f *fakeKeep) *harness {
	t.Helper()
	return newHarnessFor(t, context.Background(), f.client(), NewMappingRuleResource())
}

// mappingPlan is what Terraform plans for a new topology rule with the
// required arguments: the default priority filled in, the id unknown.
// Entries of over replace the defaults.
func (h *harness) mappingPlan(name string, over map[string]any) tftypes.Value {
	attrs := map[string]any{
		"id": unknown, "name": name, "priority": int64(0), "type": "topology", "matchers": groups([]string{"service"}),
	}
	for k, v := range over {
		attrs[k] = v
	}
	return h.object(attrs)
}

// csvPlan is mappingPlan for a csv rule with two rows.
func (h *harness) csvPlan(name string, over map[string]any) tftypes.Value {
	attrs := map[string]any{
		"type": "csv", "matchers": groups([]string{"host"}), "rows": tableRows(
			map[string]string{"host": "nomad-1", "service": "nomad"},
			map[string]string{"host": "pg-1", "service": "postgres"},
		),
	}
	for k, v := range over {
		attrs[k] = v
	}
	return h.mappingPlan(name, attrs)
}

// val is an attribute of a state or plan as goValue shows it.
func (h *harness) val(obj tftypes.Value, name string) any {
	h.t.Helper()
	return goValue(h.t, h.attrs(obj)[name])
}

func TestMappingSchemaHasTheDocumentedAttributes(t *testing.T) {
	h := newMappingHarness(t, newFakeKeep(t))
	if diags := h.schema.ValidateImplementation(context.Background()); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	var got []string
	for name := range h.schema.Attributes {
		got = append(got, name)
	}
	// There is no `disabled`: Keep 0.55.0 neither accepts it in POST or PUT nor returns it.
	want := []string{"id", "name", "description", "priority", "type", "matchers", "rows"}
	if !sameSet(got, want) {
		t.Errorf("attributes = %v, want %v", got, want)
	}
}

func TestMappingCreateTopologySendsTheBody(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)

	st := h.mustCreate(h.mappingPlan("topology-service", map[string]any{
		"description": "alerts to topology services", "priority": int64(10),
		"matchers": groups([]string{"service"}, []string{"labels.host"}),
	}))

	if got := f.count("POST /mapping"); got != 1 || len(f.requests) != 1 {
		t.Fatalf("requests = %v, want one POST /mapping", f.requests)
	}
	eq(t, "X-API-KEY header", f.headers[0].Get("X-API-KEY"), testKey)
	eq(t, "Authorization header", f.headers[0].Get("Authorization"), "")
	eq(t, "Content-Type", f.headers[0].Get("Content-Type"), "application/json")

	// No rows for a topology rule, and no disabled: Keep has no such field.
	sameJSON(t, "POST body", f.lastBody(), map[string]any{
		"name": "topology-service", "description": "alerts to topology services", "priority": 10,
		"type": "topology", "matchers": [][]string{{"service"}, {"labels.host"}},
	})

	eq(t, "id", h.val(st, "id"), "1")
	if f.mapping(1) == nil {
		t.Fatal("id 1 is not a mapping rule on the server")
	}
	eq(t, "type", h.val(st, "type"), "topology")
	eq(t, "rows", h.val(st, "rows"), nil)
}

func TestMappingCreateCsvSendsTheRows(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)

	st := h.mustCreate(h.csvPlan("hosts", nil))

	sameJSON(t, "POST body", f.lastBody(), map[string]any{
		"name": "hosts", "priority": 0, "type": "csv", "matchers": [][]string{{"host"}},
		"rows": []map[string]string{{"host": "nomad-1", "service": "nomad"}, {"host": "pg-1", "service": "postgres"}},
	})
	want := []any{
		map[string]any{"host": "nomad-1", "service": "nomad"},
		map[string]any{"host": "pg-1", "service": "postgres"},
	}
	deepEq(t, "rows in the state", h.val(st, "rows"), want)

	// The rows come back through GET /mapping/{id}; GET /mapping does not list them.
	read := h.mustRead(st)
	deepEq(t, "rows after a read", h.val(read, "rows"), want)
	if f.count("GET /mapping/1") != 1 || f.count("GET /mapping") != 0 {
		t.Errorf("requests = %v, want the read to use GET /mapping/1 only", f.requests)
	}
}

// Create then Read must give the same state: this is what makes the second
// plan empty.
func TestMappingReadAfterCreateIsStable(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)

	cases := []struct {
		name string
		plan tftypes.Value
	}{
		{"topology, required arguments only", h.mappingPlan("a", nil)},
		{"topology, every argument", h.mappingPlan("b", map[string]any{
			"description": "d", "priority": int64(-3), "matchers": groups([]string{"service", "labels.job"}, []string{"labels.host"}),
		})},
		{"csv, required arguments only", h.csvPlan("c", nil)},
		{"csv, every argument", h.csvPlan("d", map[string]any{
			"description": "d", "priority": int64(100), "matchers": groups([]string{"host", "port"}, []string{"ip"}),
			"rows": tableRows(map[string]string{"host": "a", "port": "1", "ip": "", "zone": "x"}),
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := newMappingHarness(t, f)
			created := sub.mustCreate(tc.plan)
			read := sub.mustRead(created)
			if !created.Equal(read) {
				t.Errorf("state after create differs from state after read:\ncreate: %s\n  read: %s", created, read)
			}
		})
	}
}

func TestMappingUpdateTopologySendsPUTAndKeepsTheID(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	st := h.mustCreate(h.mappingPlan("a", map[string]any{"description": "first"}))
	f.reset()

	plan := h.planFrom(st, map[string]any{
		"name": "a-v2", "priority": int64(5), "description": nil, "matchers": groups([]string{"labels.host"}),
	})
	next := h.mustUpdate(plan, st)

	if f.count("PUT /mapping/1") != 1 || len(f.requests) != 1 {
		t.Fatalf("requests = %v, want one PUT /mapping/1", f.requests)
	}
	// A description that is no longer set is left out of the body, and is null on the server.
	sameJSON(t, "PUT body", f.lastBody(), map[string]any{
		"name": "a-v2", "priority": 5, "type": "topology", "matchers": [][]string{{"labels.host"}},
	})
	eq(t, "id kept", h.val(next, "id"), "1")
	stored := f.mapping(1)
	eq(t, "name on the server", stored["name"], "a-v2")
	eq(t, "description on the server", stored["description"], nil)
	eq(t, "priority on the server", stored["priority"], 5)
	if !next.Equal(h.mustRead(next)) {
		t.Error("the state after update differs from a read: the next plan would not be empty")
	}
}

func TestMappingUpdateCsvSendsTheNewRows(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	st := h.mustCreate(h.csvPlan("b", nil))
	f.reset()

	newRows := []map[string]string{{"host": "nomad-2", "service": "nomad"}}
	plan := h.planFrom(st, map[string]any{"priority": int64(2), "rows": tableRows(newRows[0])})
	next := h.mustUpdate(plan, st)

	sameJSON(t, "rows sent", f.lastBody()["rows"], newRows)
	sameJSON(t, "rows on the server", f.mapping(1)["rows"], newRows)
	if !next.Equal(h.mustRead(next)) {
		t.Error("the state after update differs from a read: the next plan would not be empty")
	}
}

// Keep 0.55.0 does not update the type with PUT, so it replaces.
func TestMappingTypeChangeRequiresReplace(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	a, ok := h.schema.Attributes["type"].(rschema.StringAttribute)
	if !ok {
		t.Fatal("type is not a string attribute")
	}
	req := planmodifier.StringRequest{
		StateValue: types.StringValue("topology"), PlanValue: types.StringValue("csv"), ConfigValue: types.StringValue("csv"),
		State: tfsdk.State{Raw: tftypes.NewValue(tftypes.String, "x")}, // non-null: the resource exists
		Plan:  tfsdk.Plan{Raw: tftypes.NewValue(tftypes.String, "x")},
	}
	replace := false
	for _, m := range a.PlanModifiers {
		var resp planmodifier.StringResponse
		m.PlanModifyString(context.Background(), req, &resp)
		replace = replace || resp.RequiresReplace
	}
	if !replace {
		t.Error("changing type must require replacement: PUT /mapping/{id} ignores it in Keep 0.55.0")
	}

	// The fake, like Keep, really keeps the old type on PUT.
	st := h.mustCreate(h.mappingPlan("a", nil))
	over := map[string]any{"type": "csv", "rows": tableRows(map[string]string{"service": "x"})}
	h.mustUpdate(h.planFrom(st, over), st)
	eq(t, "type on the server after PUT", f.mapping(1)["type"], "topology")
}

func TestMappingDelete(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	st := h.mustCreate(h.mappingPlan("a", nil))
	h.mustCreate(h.mappingPlan("b", nil))

	if errs := h.delete(st); errs != "" {
		t.Fatal(errs)
	}
	if f.count("DELETE /mapping/1") != 1 {
		t.Errorf("requests = %v", f.requests)
	}
	if f.mapping(1) != nil {
		t.Error("the mapping rule is still on the server")
	}
	if f.mapping(2) == nil {
		t.Error("delete removed another mapping rule")
	}
	// Already gone: destroy still succeeds.
	if errs := h.delete(st); errs != "" {
		t.Errorf("deleting a mapping rule that is gone must not fail: %s", errs)
	}
}

// A rule that Keep answers 404 for has been removed (in the UI): it leaves the
// state, and the next plan creates it again.
func TestMappingReadOfAMissingRuleRemovesItFromTheState(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	st := h.mustCreate(h.mappingPlan("a", nil))
	keep := h.mustCreate(h.mappingPlan("b", nil))

	f.mu.Lock()
	f.mappings = f.mappings[1:] // deleted in the UI
	f.mu.Unlock()
	f.reset()

	gone, errs := h.read(st)
	if errs != "" {
		t.Fatal(errs)
	}
	if !gone.IsNull() {
		t.Errorf("state after read of a missing rule = %s, want null (removed)", gone)
	}
	if still := h.mustRead(keep); still.IsNull() {
		t.Error("a rule that is on the server was removed")
	}
	// An update of a rule that is gone is an error that says so.
	if _, errs := h.update(h.planFrom(st, map[string]any{"name": "x"}), st); !strings.Contains(errs, "is gone") {
		t.Errorf("update of a missing rule: %q, want an error that says it is gone", errs)
	}
}

func TestMappingImportByID(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)

	cases := []struct {
		name string
		plan tftypes.Value
	}{
		{"topology", h.mappingPlan("imp-topology", map[string]any{"description": "d", "priority": int64(4)})},
		{"csv", h.csvPlan("imp-csv", nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := newMappingHarness(t, f)
			created := sub.mustCreate(tc.plan)
			id := sub.val(created, "id").(string)

			imported, errs := sub.importState(" " + id + " ")
			if errs != "" {
				t.Fatal(errs)
			}
			eq(t, "imported id", sub.val(imported, "id"), id)
			read := sub.mustRead(imported)
			// Every attribute, the rows included, is read back from the server.
			if !created.Equal(read) {
				t.Errorf("imported state differs from the created one:\ncreated: %s\nimported: %s", created, read)
			}
		})
	}

	padded, errs := h.importState("0001")
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "id without leading zeros", h.val(padded, "id"), "1")
	for _, bad := range []string{"", "  ", "abc", "-1", "1.5", "0x10", "3/4"} {
		if _, errs := h.importState(bad); errs == "" {
			t.Errorf("import id %q must be refused", bad)
		}
	}
}

// The field names of a mapping rule as Keep answers it, with a distinct value
// in each field so that a mix-up of two fields is caught, including the
// fields the provider does not manage.
func TestMappingFieldMapping(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	f.seedMapping(map[string]any{
		"id": 42, "tenant_id": "keep", "priority": 7, "name": "seeded", "description": "about it",
		"file_name": "x.csv", "created_by": "creator@example.com", "created_at": "2026-12-01T08:09:10Z",
		"disabled": true, "override": true, "condition": nil, "type": "csv", "attributes": []any{"n"},
		"updated_by": nil, "is_multi_level": false, "is_provisioned": false, "matchers": []any{[]any{"host"}, []any{"a", "b"}},
		"rows": []any{map[string]any{"host": "h1", "n": 5, "ok": true, "none": nil, "s": "v"}},
	})

	st, errs := h.importState("42")
	if errs != "" {
		t.Fatal(errs)
	}
	st = h.mustRead(st)

	// The number, the boolean and the null of a row made elsewhere are shown as text.
	want := map[string]any{
		"id": "42", "name": "seeded", "description": "about it", "priority": int64(7), "type": "csv",
		"matchers": []any{[]any{"host"}, []any{"a", "b"}},
		"rows":     []any{map[string]any{"host": "h1", "n": "5", "ok": "true", "none": "", "s": "v"}},
	}
	if len(want) != len(h.typ.AttributeTypes) {
		t.Fatalf("the table covers %d attributes, the schema has %d", len(want), len(h.typ.AttributeTypes))
	}
	for name, w := range want {
		deepEq(t, "attribute "+name+" (from GET /mapping/42)", h.val(st, name), w)
	}

	// And the other way: the model becomes a body with Keep's names.
	var m mappingModel
	if diags := (tfsdk.State{Schema: h.schema, Raw: st}).Get(context.Background(), &m); diags.HasError() {
		t.Fatal(diags)
	}
	dto, diags := m.toDTO(context.Background())
	if diags.HasError() {
		t.Fatal(diags)
	}
	sameJSON(t, "DTO", asMap(t, dto), map[string]any{
		"name": "seeded", "description": "about it", "priority": 7, "type": "csv", "matchers": [][]string{{"host"}, {"a", "b"}},
		"rows": []map[string]string{{"host": "h1", "n": "5", "ok": "true", "none": "", "s": "v"}},
	})

	// The json names of both structs are pinned, so that a rename shows in this test.
	if got, want := jsonTags(apiMapping{}), []string{"id", "name", "description", "priority", "type", "matchers", "rows"}; !sameSet(got, want) {
		t.Errorf("apiMapping json names:\n got %v\nwant %v", got, want)
	}
	if got, want := jsonTags(mappingDTO{}), []string{"name", "description", "priority", "type", "matchers", "rows"}; !sameSet(got, want) {
		t.Errorf("mappingDTO json names:\n got %v\nwant %v", got, want)
	}
}

func TestMappingOptionalFieldsAreOmittedNotNull(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	h.mustCreate(h.mappingPlan("a", nil))
	for _, k := range []string{"description", "rows", "disabled", "file_name"} {
		if v, present := f.lastBody()[k]; present {
			t.Errorf("%s sent as %v for an unset attribute", k, v)
		}
	}
}

func (h *harness) validateConfig(cfg tftypes.Value) string {
	h.t.Helper()
	var resp resource.ValidateConfigResponse
	h.r.(resource.ResourceWithValidateConfig).ValidateConfig(h.ctx, resource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: h.schema, Raw: cfg},
	}, &resp)
	return diagString(resp.Diagnostics.Errors())
}

// Rows belong to csv rules only, and a csv rule needs them: what Keep refuses
// with a 422 on apply is an error at plan time.
func TestMappingRowsMustFitTheType(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	rows := tableRows(map[string]string{"service": "a", "x": "y"})

	cases := []struct {
		name    string
		over    map[string]any
		wantErr string // a part of the error, "" for none
	}{
		{"topology without rows", map[string]any{"type": "topology"}, ""},
		{"csv with rows", map[string]any{"type": "csv", "rows": rows}, ""},
		{"topology with rows", map[string]any{"type": "topology", "rows": rows}, "takes no rows"},
		{"csv without rows", map[string]any{"type": "csv"}, "needs rows"},
		{"csv with an empty table", map[string]any{"type": "csv", "rows": []tftypes.Value{}}, "needs rows"},
		{"type not known yet", map[string]any{"type": unknown, "rows": rows}, ""},
		{"csv, rows not known yet", map[string]any{"type": "csv", "rows": unknown}, ""},
		{"topology, rows not known yet", map[string]any{"type": "topology", "rows": unknown}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := newMappingHarness(t, f)
			attrs := map[string]any{"name": "n", "matchers": groups([]string{"service"})}
			for k, v := range tc.over {
				attrs[k] = v
			}
			errs := sub.validateConfig(sub.object(attrs))
			switch {
			case tc.wantErr == "" && errs != "":
				t.Errorf("unexpected error: %s", errs)
			case tc.wantErr != "" && !strings.Contains(errs, tc.wantErr):
				t.Errorf("error = %q, want one with %q", errs, tc.wantErr)
			}
		})
	}

	// apply refuses it too, before anything is sent
	if _, errs := h.create(h.mappingPlan("x", map[string]any{"rows": rows})); errs == "" {
		t.Error("create of a topology rule with rows must be refused")
	}
	if _, errs := h.create(h.mappingPlan("x", map[string]any{"type": "csv"})); errs == "" {
		t.Error("create of a csv rule without rows must be refused")
	}
	if f.count("POST /mapping") != 0 {
		t.Error("a rule whose rows do not fit its type reached the server")
	}
}

func TestMappingServerErrorsAreReported(t *testing.T) {
	f := newFakeKeep(t)
	h := newMappingHarness(t, f)
	st := h.mustCreate(h.mappingPlan("a", nil))

	// The noc role: reads work, writes are a 403 that names the admin role.
	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	if _, errs := h.create(h.mappingPlan("b", nil)); !strings.Contains(errs, "403") || !strings.Contains(errs, "admin") {
		t.Errorf("a read-only key must give a 403 that names the admin role: %s", errs)
	}
	if errs := h.delete(st); !strings.Contains(errs, "403") {
		t.Errorf("delete with a read-only key: %q, want a 403", errs)
	}
	if _, errs := h.read(st); errs != "" {
		t.Errorf("a read-only key can read: %s", errs)
	}
}

func TestMappingA401IsAnErrorNotAGoneRule(t *testing.T) {
	f := newFakeKeep(t)
	good := newMappingHarness(t, f)
	st := good.mustCreate(good.mappingPlan("a", nil))

	bad := newHarnessFor(t, context.Background(), newAPIClient(f.srv.Client(), f.srv.URL, "wrong-"+testKey), NewMappingRuleResource())
	if _, errs := bad.create(bad.mappingPlan("b", nil)); !strings.Contains(errs, "401") {
		t.Errorf("create with a wrong key: %q, want a 401", errs)
	}
	gone, errs := bad.read(st)
	if !strings.Contains(errs, "401") {
		t.Errorf("read with a wrong key: %q, want a 401", errs)
	}
	if gone.IsNull() {
		t.Error("a 401 must not remove the rule from the state")
	}
	if errs := bad.delete(st); !strings.Contains(errs, "401") {
		t.Errorf("delete with a wrong key: %q, want a 401", errs)
	}
	if _, errs := bad.update(st, st); !strings.Contains(errs, "401") {
		t.Errorf("update with a wrong key: %q, want a 401", errs)
	}
	if len(f.mappings) != 1 {
		t.Errorf("mapping rules on the server = %d, want 1: a 401 changed something", len(f.mappings))
	}
}
