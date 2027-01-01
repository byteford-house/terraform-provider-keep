package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"gopkg.in/yaml.v3"
)

// The /mapping and /workflows parts of fakeKeep. They behave like Keep 0.55.0
// (keep/api/routes/mapping.py, keep/api/models/db/mapping.py,
// keep/api/routes/workflows.py, keep/workflowmanager/workflowstore.py):
//
//	mapping rules
//	  - ids are integers; the body of POST and PUT has the same names as the answers;
//	  - POST answers the stored rule without rows; a csv rule needs rows (422);
//	  - GET /mapping lists the rules WITHOUT rows, GET /mapping/{id} has them;
//	  - PUT /mapping/{id} updates name, description, matchers, priority and the
//	    rows it is sent, and does NOT update the type;
//	  - nothing accepts or returns `disabled`;
//	  - an unknown id is a 404 "Rule not found".
//
//	workflows
//	  - the body of POST /workflows/json and PUT /workflows/{id} is the raw YAML;
//	    a root key `alert` or `workflow` is removed;
//	  - POST assigns a new UUID every time, whatever id the document has, and
//	    sets a missing name to the document's id; PUT keeps the UUID and the name;
//	  - GET /workflows/{id}/raw answers {"workflow_raw": text}: the document in
//	    Keep's own formatting (indent 4 here), under a `workflow:` root key;
//	  - GET /workflows/{id} has the revision;
//	  - an unknown id is a 404.

type fakeWorkflow struct {
	ID       string
	Name     string
	Revision int
	Raw      string // what GET /workflows/{id}/raw answers
}

// handleMappingOrWorkflow serves /mapping and /workflows and reports whether
// the path was one of theirs. The caller holds f.mu.
func (f *fakeKeep) handleMappingOrWorkflow(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.URL.Path == "/mapping" || strings.HasPrefix(r.URL.Path, "/mapping/"):
		f.handleMapping(w, r)
		return true
	case strings.HasPrefix(r.URL.Path, "/workflows/"):
		f.handleWorkflow(w, r)
		return true
	}
	return false
}

func (f *fakeKeep) unprocessable(w http.ResponseWriter, field, msg string) {
	f.reply(w, http.StatusUnprocessableEntity, map[string]any{"detail": []any{map[string]any{"loc": []any{"body", field}, "msg": msg}}})
}

// mappingBody parses the body of POST or PUT /mapping as MappingRuleDtoIn and
// MappingRuleUpdateDtoIn do.
func (f *fakeKeep) mappingBody(w http.ResponseWriter, r *http.Request, creating bool) (map[string]any, bool) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		f.fail(w, r, http.StatusBadRequest, "Invalid request body")
		return nil, false
	}
	f.bodies = append(f.bodies, body)
	for _, k := range []string{"name", "matchers"} {
		if body[k] == nil {
			f.unprocessable(w, k, "Field required")
			return nil, false
		}
	}
	if _, ok := body["name"].(string); !ok {
		f.unprocessable(w, "name", "Input should be a valid string")
		return nil, false
	}
	groups, ok := body["matchers"].([]any)
	if !ok {
		f.unprocessable(w, "matchers", "Input should be a valid list")
		return nil, false
	}
	for _, g := range groups {
		items, ok := g.([]any)
		if !ok {
			f.unprocessable(w, "matchers", "Input should be a valid list")
			return nil, false
		}
		for _, it := range items {
			if _, ok := it.(string); !ok {
				f.unprocessable(w, "matchers", "Input should be a valid string")
				return nil, false
			}
		}
	}
	typ := "csv"
	if v, present := body["type"]; present {
		s, _ := v.(string)
		if s != "csv" && s != "topology" {
			f.unprocessable(w, "type", "Input should be 'csv' or 'topology'")
			return nil, false
		}
		typ = s
	}
	if rows, _ := body["rows"].([]any); creating && len(rows) == 0 && typ == "csv" {
		f.unprocessable(w, "rows", "Value error, Mapping of type CSV cannot have empty rows")
		return nil, false
	}
	if creating && (body["name"] == "" || len(groups) == 0) {
		f.fail(w, r, http.StatusBadRequest, "Rule name and matchers are required")
		return nil, false
	}
	return body, true
}

// intOr is the integer of a JSON number in a body, or def when it is absent.
func intOr(v any, def int) int {
	if n, ok := v.(float64); ok {
		return int(n)
	}
	return def
}

func (f *fakeKeep) handleMapping(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/mapping"), "/")
	if rest == "" {
		switch r.Method {
		case http.MethodGet:
			out := make([]map[string]any, 0, len(f.mappings))
			for _, m := range f.mappings {
				m := cloneMap(m)
				delete(m, "rows") // response_model_exclude=["rows"]
				m["attributes"] = []any{}
				out = append(out, m)
			}
			f.reply(w, http.StatusOK, out)
		case http.MethodPost:
			body, ok := f.mappingBody(w, r, true)
			if !ok {
				return
			}
			f.nextMapping++
			typ := "csv"
			if s, ok := body["type"].(string); ok {
				typ = s
			}
			rule := map[string]any{
				"id": f.nextMapping, "tenant_id": "keep", "priority": intOr(body["priority"], 0),
				"name": body["name"], "description": body["description"], "file_name": body["file_name"],
				"created_by": "keep-api-key-user", "created_at": "2026-12-30T10:00:00.123456Z",
				"disabled": false, "override": true, "condition": nil, "type": typ,
				"matchers": body["matchers"], "rows": body["rows"], "updated_by": nil,
				"last_updated_at": "2026-12-30T10:00:00.123456", "is_multi_level": false,
				"new_property_name": nil, "prefix_to_remove": nil, "is_provisioned": false,
			}
			f.mappings = append(f.mappings, rule)
			out := cloneMap(rule)
			delete(out, "rows")
			delete(out, "tenant_id")
			f.reply(w, http.StatusOK, out)
		default:
			f.fail(w, r, http.StatusMethodNotAllowed, "Method Not Allowed")
		}
		return
	}

	id, err := strconv.Atoi(rest)
	if err != nil {
		f.unprocessable(w, "rule_id", "Input should be a valid integer, unable to parse string as an integer")
		return
	}
	idx := -1
	for i, m := range f.mappings {
		if m["id"] == id {
			idx = i
		}
	}
	if idx < 0 {
		f.fail(w, r, http.StatusNotFound, "Rule not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		f.reply(w, http.StatusOK, f.mappings[idx])
	case http.MethodDelete:
		f.mappings = append(f.mappings[:idx], f.mappings[idx+1:]...)
		f.reply(w, http.StatusOK, map[string]any{"message": "Rule deleted successfully"})
	case http.MethodPut:
		body, ok := f.mappingBody(w, r, false)
		if !ok {
			return
		}
		rule := f.mappings[idx]
		rule["name"] = body["name"]
		rule["description"] = body["description"]
		rule["matchers"] = body["matchers"]
		rule["file_name"] = body["file_name"]
		rule["priority"] = intOr(body["priority"], 0)
		rule["updated_by"] = "keep-api-key-user"
		if body["rows"] != nil {
			rule["rows"] = body["rows"]
		}
		// type is not updated, and neither is anything else
		out := cloneMap(rule)
		delete(out, "tenant_id")
		f.reply(w, http.StatusOK, out)
	default:
		f.fail(w, r, http.StatusMethodNotAllowed, "Method Not Allowed")
	}
}

// fakeYAML is how the fake server writes a document: sorted keys, indent 4.
func fakeYAML(doc any) string {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	_ = enc.Encode(doc)
	_ = enc.Close()
	return buf.String()
}

// workflowBody reads the raw YAML of a write and removes the root key the way
// get_workflow_dict_from_string does.
func (f *fakeKeep) workflowBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	raw, _ := io.ReadAll(r.Body)
	f.texts = append(f.texts, string(raw))
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil || doc == nil {
		f.fail(w, r, http.StatusBadRequest, "Invalid YAML format")
		return nil, false
	}
	for _, key := range []string{"alert", "workflow"} {
		if inner, ok := doc[key].(map[string]any); ok {
			return inner, true
		}
	}
	return doc, true
}

func (f *fakeKeep) findWorkflow(id string) *fakeWorkflow {
	for _, wf := range f.workflows {
		if wf.ID == id {
			return wf
		}
	}
	return nil
}

func (f *fakeKeep) handleWorkflow(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/workflows/")

	if rest == "json" && r.Method == http.MethodPost {
		doc, ok := f.workflowBody(w, r)
		if !ok {
			return
		}
		name, _ := doc["name"].(string)
		if name == "" {
			name, _ = doc["id"].(string)
			doc["name"] = name
		}
		f.nextWorkflow++
		wf := &fakeWorkflow{
			ID:       fmt.Sprintf("00000000-0000-4000-9000-%012d", f.nextWorkflow),
			Name:     name,
			Revision: 1,
			Raw:      fakeYAML(map[string]any{"workflow": doc}),
		}
		f.workflows = append(f.workflows, wf)
		f.reply(w, http.StatusCreated, map[string]any{"workflow_id": wf.ID, "status": "created", "revision": 1})
		return
	}

	id, suffix, _ := strings.Cut(rest, "/")
	wf := f.findWorkflow(id)
	if wf == nil || (suffix != "" && suffix != "raw") {
		f.fail(w, r, http.StatusNotFound, "Workflow not found")
		return
	}
	switch {
	case r.Method == http.MethodGet && suffix == "raw":
		f.reply(w, http.StatusOK, map[string]any{"workflow_raw": wf.Raw})
	case r.Method == http.MethodGet:
		// The document of this route is reordered for the UI; the provider must not use it.
		f.reply(w, http.StatusOK, map[string]any{
			"id": wf.ID, "name": wf.Name, "revision": wf.Revision, "workflow_raw": "id: reordered\ndescription: null\n",
		})
	case r.Method == http.MethodDelete && suffix == "":
		for i, x := range f.workflows {
			if x == wf {
				f.workflows = append(f.workflows[:i], f.workflows[i+1:]...)
				break
			}
		}
		f.reply(w, http.StatusOK, map[string]any{"workflow_id": id, "status": "deleted"})
	case r.Method == http.MethodPut && suffix == "":
		doc, ok := f.workflowBody(w, r)
		if !ok {
			return
		}
		if name, _ := doc["name"].(string); name != "" {
			wf.Name = name
		}
		wf.Revision++
		wf.Raw = fakeYAML(map[string]any{"workflow": doc}) // no name is added on update
		f.reply(w, http.StatusCreated, map[string]any{"workflow_id": id, "status": "updated", "revision": wf.Revision})
	default:
		f.fail(w, r, http.StatusMethodNotAllowed, "Method Not Allowed")
	}
}

// seedMapping stores a mapping rule exactly as given (its id must be an int).
func (f *fakeKeep) seedMapping(rule map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mappings = append(f.mappings, rule)
}

func (f *fakeKeep) mapping(id int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.mappings {
		if m["id"] == id {
			return m
		}
	}
	return nil
}

// seedWorkflow stores a workflow whose /raw answer is exactly raw.
func (f *fakeKeep) seedWorkflow(id, raw string, revision int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workflows = append(f.workflows, &fakeWorkflow{ID: id, Name: id, Revision: revision, Raw: raw})
}

func (f *fakeKeep) workflow(id string) *fakeWorkflow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.findWorkflow(id)
}

// lastText is the raw body of the last workflow write.
func (f *fakeKeep) lastText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.texts) == 0 {
		return ""
	}
	return f.texts[len(f.texts)-1]
}

// groups builds a value of matchers: a list of lists of strings.
func groups(lists ...[]string) []tftypes.Value {
	out := make([]tftypes.Value, 0, len(lists))
	for _, l := range lists {
		out = append(out, tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, strList(l...)))
	}
	return out
}

// tableRows builds a value of rows: a list of maps of strings.
func tableRows(rows ...map[string]string) []tftypes.Value {
	out := make([]tftypes.Value, 0, len(rows))
	for _, row := range rows {
		cells := map[string]tftypes.Value{}
		for k, v := range row {
			cells[k] = tftypes.NewValue(tftypes.String, v)
		}
		out = append(out, tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, cells))
	}
	return out
}

// goValue turns a value of any attribute of the new resources into Go values
// that can be compared with reflect.DeepEqual: string, bool, int64, []any,
// map[string]any, nil for a null and the unknown marker for an unknown.
func goValue(t *testing.T, v tftypes.Value) any {
	t.Helper()
	if !v.IsKnown() {
		return unknown
	}
	if v.IsNull() {
		return nil
	}
	switch {
	case v.Type().Is(tftypes.String):
		var s string
		must(t, v.As(&s))
		return s
	case v.Type().Is(tftypes.Bool):
		var b bool
		must(t, v.As(&b))
		return b
	case v.Type().Is(tftypes.Number):
		var n big.Float
		must(t, v.As(&n))
		i, _ := n.Int64()
		return i
	case v.Type().Is(tftypes.List{}):
		var items []tftypes.Value
		must(t, v.As(&items))
		out := []any{}
		for _, it := range items {
			out = append(out, goValue(t, it))
		}
		return out
	case v.Type().Is(tftypes.Map{}):
		var items map[string]tftypes.Value
		must(t, v.As(&items))
		out := map[string]any{}
		for k, it := range items {
			out[k] = goValue(t, it)
		}
		return out
	}
	t.Fatalf("goValue: unsupported type %s", v.Type())
	return nil
}

// setWorkflow changes what the server holds for a workflow, as an edit in the
// UI would: the text /raw answers and, when revision is above 0, the revision.
func (f *fakeKeep) setWorkflow(id, raw string, revision int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	wf := f.findWorkflow(id)
	wf.Raw = raw
	if revision > 0 {
		wf.Revision = revision
	}
}
