package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

const labelsInstanceSQL = `{"params":{"status":"firing"},"sql":"status = :status"}`

func TestCreateSendsTheDTOAndTheKeyHeader(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())

	st := h.mustCreate(h.plan("labels-instance", map[string]any{"sql_query": labelsInstanceSQL}))

	if got := f.count("POST /v2/rules"); got != 1 {
		t.Fatalf("POST /v2/rules sent %d times, want 1", got)
	}
	// The header is X-API-KEY, and nothing else carries the key.
	hd := f.headers[0]
	eq(t, "X-API-KEY header", hd.Get("X-API-KEY"), testKey)
	eq(t, "Authorization header", hd.Get("Authorization"), "")

	// The body uses the RuleCreateDto names, not the Terraform or the GET names.
	body := f.lastBody()
	want := map[string]any{
		"ruleName": "labels-instance", "celQuery": `status == "firing"`,
		"timeframeInSeconds": float64(900), "timeUnit": "minutes",
		"groupingCriteria": []any{"labels.instance"}, "requireApprove": false,
		"resolveOn": "all_resolved", "createOn": "any", "multiLevel": false, "threshold": float64(1),
		"sqlQuery": map[string]any{"sql": "status = :status", "params": map[string]any{"status": "firing"}},
	}
	gotJSON, _ := json.Marshal(body)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("POST body:\n got %s\nwant %s", gotJSON, wantJSON)
	}

	id, _ := h.attr(st, "id").(string)
	if id == "" || f.find(id) == nil {
		t.Fatalf("id %q is not a rule on the server", id)
	}
	eq(t, "created_by", h.attr(st, "created_by"), "keep-api-key-user")
	eq(t, "creation_time", h.attr(st, "creation_time"), "2026-12-29T19:00:00.123456")
	eq(t, "sql_query keeps the configured text", h.attr(st, "sql_query"), labelsInstanceSQL)
}

// Create then Read must give the same state: this is what makes the second
// plan empty.
func TestReadAfterCreateIsStable(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())

	for name, over := range map[string]map[string]any{
		"defaults only": {},
		"every field": {
			"group_description": "{{ labels.instance }} fires", "require_approve": true,
			"resolve_on": "first_resolved", "create_on": "all", "incident_name_template": "Down: {{ labels.instance }}",
			"incident_prefix": "INC", "multi_level": true, "multi_level_property_name": "labels.team",
			"threshold": int64(3), "assignee": "alice@example.com", "time_unit": "hours", "timeframe_seconds": int64(7200),
			"grouping_criteria": strList("labels.instance", "labels.job"),
			"sql_query":         `{"sql": "a < :a", "params": {"a": 1}}`, // not canonical on purpose
		},
	} {
		t.Run(name, func(t *testing.T) {
			created := h.mustCreate(h.plan("rule "+name, over))
			read := h.mustRead(created)
			if !created.Equal(read) {
				t.Errorf("state after create differs from state after read:\ncreate: %s\n  read: %s", created, read)
			}
		})
	}
}

// Without sql_query the placeholder is sent, shown in the state and stable.
func TestSQLQueryDefaultsToThePlaceholder(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	st := h.mustCreate(h.plan("no-sql", nil))

	body := f.lastBody()
	sq, _ := json.Marshal(body["sqlQuery"])
	eq(t, "sqlQuery sent", string(sq), placeholderSQLQuery)
	eq(t, "sql_query in the state", h.attr(st, "sql_query"), placeholderSQLQuery)
	if !st.Equal(h.mustRead(st)) {
		t.Error("read changed the state")
	}
	// A later plan keeps it (UseStateForUnknown) and update sends it again.
	plan := h.planFrom(st, map[string]any{"threshold": int64(2)})
	h.mustUpdate(plan, st)
	sq, _ = json.Marshal(f.lastBody()["sqlQuery"])
	eq(t, "sqlQuery sent by update", string(sq), placeholderSQLQuery)
}

func TestSQLQueryIsChecked(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	for _, bad := range []string{`not json`, `[]`, `{"sql":"","params":{}}`, `{"sql":"x"}`, `{"sql":"x","params":"y"}`, `{"params":{}}`} {
		if _, errs := h.create(h.plan("bad", map[string]any{"sql_query": bad})); errs == "" {
			t.Errorf("sql_query %q must be refused", bad)
		}
	}
	if f.count("POST /v2/rules") != 0 {
		t.Error("an invalid sql_query reached the server")
	}
}

func TestUpdateSendsPUTAndKeepsTheComputedFields(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	st := h.mustCreate(h.plan("labels-instance", map[string]any{"sql_query": labelsInstanceSQL}))
	id := h.attr(st, "id").(string)
	f.reset()

	plan := h.planFrom(st, map[string]any{
		"name": "labels-instance-v2", "timeframe_seconds": int64(1800), "assignee": "alice@example.com",
		"grouping_criteria": strList("labels.instance", "labels.job"),
	})
	next := h.mustUpdate(plan, st)

	if f.count("PUT /v2/rules/"+id) != 1 || len(f.requests) != 1 {
		t.Fatalf("requests = %v, want one PUT /v2/rules/%s", f.requests, id)
	}
	body := f.lastBody()
	eq(t, "ruleName", body["ruleName"], "labels-instance-v2")
	eq(t, "timeframeInSeconds", body["timeframeInSeconds"], float64(1800))
	eq(t, "assignee", body["assignee"], "alice@example.com")
	eq(t, "id kept", h.attr(next, "id"), id)
	eq(t, "created_by kept", h.attr(next, "created_by"), h.attr(st, "created_by"))
	eq(t, "creation_time kept", h.attr(next, "creation_time"), h.attr(st, "creation_time"))

	stored := f.find(id)
	eq(t, "name on the server", stored["name"], "labels-instance-v2")
	eq(t, "timeframe on the server", stored["timeframe"], float64(1800))
	if !next.Equal(h.mustRead(next)) {
		t.Error("the state after update differs from a read: the next plan would not be empty")
	}
}

// Keep 0.55.0 does not update group_description with PUT, so it replaces.
func TestGroupDescriptionChangeRequiresReplace(t *testing.T) {
	h := newHarness(t, context.Background(), newFakeKeep(t).client())
	a, ok := h.schema.Attributes["group_description"].(rschema.StringAttribute)
	if !ok {
		t.Fatal("group_description is not a string attribute")
	}
	req := planmodifier.StringRequest{
		StateValue: types.StringValue("old"), PlanValue: types.StringValue("new"), ConfigValue: types.StringValue("new"),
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
		t.Error("changing group_description must require replacement: PUT /v2/rules/{id} ignores it in Keep 0.55.0")
	}

	// The fake, like Keep, really keeps the old value on PUT.
	f := newFakeKeep(t)
	h = newHarness(t, context.Background(), f.client())
	st := h.mustCreate(h.plan("a", map[string]any{"group_description": "first"}))
	h.mustUpdate(h.planFrom(st, map[string]any{"group_description": "second"}), st)
	eq(t, "group_description on the server after PUT", f.find(h.attr(st, "id").(string))["group_description"], "first")
}

func TestDelete(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	st := h.mustCreate(h.plan("a", nil))
	other := h.mustCreate(h.plan("b", nil))
	id := h.attr(st, "id").(string)

	if errs := h.delete(st); errs != "" {
		t.Fatal(errs)
	}
	if f.count("DELETE /v2/rules/"+id) != 1 {
		t.Errorf("requests = %v", f.requests)
	}
	if f.find(id) != nil {
		t.Error("the rule is still on the server")
	}
	if f.find(h.attr(other, "id").(string)) == nil {
		t.Error("delete removed another rule")
	}
	// Already gone: destroy still succeeds.
	if errs := h.delete(st); errs != "" {
		t.Errorf("deleting a rule that is gone must not fail: %s", errs)
	}
}

// There is no GET by id: Read lists the rules and picks the id. A rule that is
// not listed leaves the state.
func TestReadOfAMissingRuleRemovesItFromTheState(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	st := h.mustCreate(h.plan("a", nil))
	keep := h.mustCreate(h.plan("b", nil))
	f.reset()

	f.mu.Lock()
	f.rules = f.rules[1:] // deleted in the UI
	f.mu.Unlock()

	gone, errs := h.read(st)
	if errs != "" {
		t.Fatal(errs)
	}
	if !gone.IsNull() {
		t.Errorf("state after read of a missing rule = %s, want null (removed)", gone)
	}
	if f.count("GET /v2/rules") != 1 || len(f.requests) != 1 {
		t.Errorf("requests = %v, want one GET /v2/rules", f.requests)
	}
	// The other rule is still found by its id in the same list.
	if still := h.mustRead(keep); still.IsNull() {
		t.Error("a rule that is on the server was removed")
	}
}

func TestImportByID(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	created := h.mustCreate(h.plan("labels-job", map[string]any{
		"grouping_criteria": strList("labels.job"), "sql_query": labelsInstanceSQL,
	}))
	id := h.attr(created, "id").(string)

	imported, errs := h.importState(" " + id + " ")
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "imported id", h.attr(imported, "id"), id)
	read := h.mustRead(imported)
	// Everything but the spelling of sql_query (not known after an import) matches.
	for name := range h.typ.AttributeTypes {
		if name == "sql_query" {
			continue
		}
		if a, b := h.attrs(created)[name], h.attrs(read)[name]; !a.Equal(b) {
			t.Errorf("%s: created %s, imported %s", name, a, b)
		}
	}
	eq(t, "sql_query after import", h.attr(read, "sql_query"), labelsInstanceSQL)

	if _, errs := h.importState("  "); errs == "" {
		t.Error("an empty import id must be refused")
	}
}

// The three field-name sets of a rule, side by side. The GET /v2/rules element
// is written out by hand, the way Keep 0.55.0 answers it (snake_case, with the
// extra fields), with a distinct value in each field so that a mix-up of two
// fields is caught. Read must map it onto the Terraform attributes, and the DTO
// built from the model must use exactly the RuleCreateDto names.
func TestFieldMapping(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	f.seed(map[string]any{
		"id": "6a1b2c3d-0000-4000-8000-00000000abcd", "tenant_id": "keep", "name": "n-ame",
		"definition":     map[string]any{"sql": "a = :a", "params": map[string]any{"a": "x"}},
		"definition_cel": `a == "x"`, "timeframe": 5400, "timeunit": "hours",
		"created_by": "creator@example.com", "creation_time": "2026-12-01T08:09:10.111111",
		"updated_by": "someone", "update_time": "2026-12-02T08:09:10", "grouping_criteria": []any{"g.one", "g.two"},
		"group_description": "gd", "item_description": "ignored", "require_approve": true,
		"resolve_on": "last_resolved", "create_on": "all", "is_deleted": false,
		"incident_name_template": "int", "incident_prefix": "ipx", "multi_level": true,
		"multi_level_property_name": "mlpn", "threshold": 7, "assignee": "asg",
		"distribution": []any{}, "incidents": 4, "definition_cel_ast": map[string]any{},
	})

	st, errs := h.importState("6A1B2C3D-0000-4000-8000-00000000ABCD") // UUID case does not matter
	if errs != "" {
		t.Fatal(errs)
	}
	st = h.mustRead(st)

	want := map[string]any{
		"id": "6a1b2c3d-0000-4000-8000-00000000abcd", "name": "n-ame",
		"sql_query": `{"params":{"a":"x"},"sql":"a = :a"}`, "cel_query": `a == "x"`,
		"timeframe_seconds": int64(5400), "time_unit": "hours", "grouping_criteria": "g.one,g.two",
		"group_description": "gd", "require_approve": true, "resolve_on": "last_resolved", "create_on": "all",
		"incident_name_template": "int", "incident_prefix": "ipx", "multi_level": true,
		"multi_level_property_name": "mlpn", "threshold": int64(7), "assignee": "asg",
		"created_by": "creator@example.com", "creation_time": "2026-12-01T08:09:10.111111",
	}
	if len(want) != len(h.typ.AttributeTypes) {
		t.Fatalf("the table covers %d attributes, the schema has %d", len(want), len(h.typ.AttributeTypes))
	}
	for name, w := range want {
		eq(t, "attribute "+name+" (from GET /v2/rules)", h.attr(st, name), w)
	}

	// And the other way: the model becomes a body with the DTO names.
	var m ruleModel
	if diags := (tfsdk.State{Schema: h.schema, Raw: st}).Get(context.Background(), &m); diags.HasError() {
		t.Fatal(diags)
	}
	dto, diags := m.toDTO(context.Background())
	if diags.HasError() {
		t.Fatal(diags)
	}
	raw, _ := json.Marshal(dto)
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	wantDTO := map[string]any{
		"ruleName": "n-ame", "sqlQuery": map[string]any{"sql": "a = :a", "params": map[string]any{"a": "x"}},
		"celQuery": `a == "x"`, "timeframeInSeconds": float64(5400), "timeUnit": "hours",
		"groupingCriteria": []any{"g.one", "g.two"}, "groupDescription": "gd", "requireApprove": true,
		"resolveOn": "last_resolved", "createOn": "all", "incidentNameTemplate": "int", "incidentPrefix": "ipx",
		"multiLevel": true, "multiLevelPropertyName": "mlpn", "threshold": float64(7), "assignee": "asg",
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(wantDTO)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("DTO:\n got %s\nwant %s", gotJSON, wantJSON)
	}

	// The json tags of apiRule are the snake_case names of Keep's Rule table
	// and the tags of ruleDTO are the RuleCreateDto names; both lists are
	// pinned here so that a rename on either side shows in this test.
	if got, want := jsonTags(apiRule{}), []string{"assignee", "create_on", "created_by", "creation_time", "definition", "definition_cel",
		"grouping_criteria", "group_description", "id", "incident_name_template", "incident_prefix", "multi_level",
		"multi_level_property_name", "name", "require_approve", "resolve_on", "threshold", "timeframe", "timeunit"}; !sameSet(got, want) {
		t.Errorf("apiRule json names:\n got %v\nwant %v", got, want)
	}
	if got, want := jsonTags(ruleDTO{}), []string{"assignee", "celQuery", "createOn", "groupDescription", "groupingCriteria", "incidentNameTemplate",
		"incidentPrefix", "multiLevel", "multiLevelPropertyName", "requireApprove", "resolveOn", "ruleName", "sqlQuery", "threshold",
		"timeUnit", "timeframeInSeconds"}; !sameSet(got, want) {
		t.Errorf("ruleDTO json names:\n got %v\nwant %v", got, want)
	}
}

// jsonTags lists the JSON names of the fields of a struct.
func jsonTags(v any) []string {
	var out []string
	typ := reflect.TypeOf(v)
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		out = append(out, name)
	}
	return out
}

func sameSet(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return strings.Join(a, "\x00") == strings.Join(b, "\x00")
}

func TestOptionalTextFieldsAreOmittedNotNull(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())
	h.mustCreate(h.plan("a", nil))
	for _, k := range []string{"groupDescription", "incidentNameTemplate", "incidentPrefix", "multiLevelPropertyName", "assignee"} {
		if v, present := f.lastBody()[k]; present {
			t.Errorf("%s sent as %v for an unset attribute; Keep rejects an explicit null", k, v)
		}
	}
}

func TestServerErrorsAreReported(t *testing.T) {
	f := newFakeKeep(t)
	h := newHarness(t, context.Background(), f.client())

	// A rule with an empty name is refused by the server's own check.
	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	_, errs := h.create(h.plan("a", nil))
	if !strings.Contains(errs, "403") || !strings.Contains(errs, "admin") {
		t.Errorf("a read-only key must give a 403 that names the admin role: %s", errs)
	}
}

func TestA401IsAnErrorNotAGoneRule(t *testing.T) {
	f := newFakeKeep(t)
	good := newHarness(t, context.Background(), f.client())
	st := good.mustCreate(good.plan("a", nil))

	bad := newHarness(t, context.Background(), newAPIClient(f.srv.Client(), f.srv.URL, "wrong-"+testKey))
	if _, errs := bad.create(bad.plan("b", nil)); !strings.Contains(errs, "401") {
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
	if len(f.rules) != 1 {
		t.Errorf("rules on the server = %d, want 1: a 401 changed something", len(f.rules))
	}
}

// Nothing the provider logs or reports holds the API key, even when the server
// echoes it in an error body, in a redirect, or in the transport error.
func TestTheKeyReachesNeitherLogsNorErrors(t *testing.T) {
	var logs bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &logs)

	f := newFakeKeep(t)
	f.hostile = true // every error body echoes the X-API-KEY it was sent

	// A rule made with the right key, to have a state to read, update and delete.
	good := newHarness(t, ctx, f.client())
	st := good.mustCreate(good.plan("a", nil))

	// A client whose key the server rejects: the 401 body echoes the key.
	wrong := "wrong-" + testKey
	h := newHarness(t, ctx, newAPIClient(f.srv.Client(), f.srv.URL, wrong))
	var all []string
	_, e := h.create(h.plan("a", nil))
	all = append(all, e)
	_, e = h.read(st)
	all = append(all, e)
	_, e = h.update(st, st)
	all = append(all, e)
	all = append(all, h.delete(st))

	// The right key, but a 403 body that echoes it.
	f.readOnly = true
	h2 := newHarness(t, ctx, f.client())
	_, e = h2.create(h2.plan("a", nil))
	all = append(all, e)

	// A transport error: the URL of a closed server, with the key as a path
	// segment of the endpoint is refused earlier, so use a closed port.
	dead := newAPIClient(f.srv.Client(), "http://127.0.0.1:1", testKey)
	h3 := newHarness(t, ctx, dead)
	_, e = h3.create(h3.plan("a", nil))
	all = append(all, e)

	for i, text := range all {
		if text == "" {
			t.Errorf("case %d produced no error text, so it proves nothing", i)
		}
		for _, secret := range []string{testKey, wrong} {
			if strings.Contains(text, secret) {
				t.Errorf("case %d: the error text contains the key: %s", i, text)
			}
		}
	}
	if !strings.Contains(all[0], "[redacted]") {
		t.Errorf("the echoed key was not replaced by [redacted]: %s", all[0])
	}
	if !strings.Contains(logs.String(), "Keep API request") {
		t.Fatalf("the test captured no provider log line, so it proves nothing: %q", logs.String())
	}
	for _, secret := range []string{testKey, wrong} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log contains the key:\n%s", logs.String())
		}
	}
}
