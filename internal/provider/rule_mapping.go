package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The field names of a rule in the three places it appears. They differ, and
// the mapping is explicit (toDTO, applyAPI) rather than derived:
//
//	Terraform attribute        create/update body (RuleCreateDto)   GET /v2/rules, POST and PUT answer (Rule)
//	name                       ruleName                             name
//	sql_query                  sqlQuery                             definition
//	cel_query                  celQuery                             definition_cel
//	timeframe_seconds          timeframeInSeconds                   timeframe
//	time_unit                  timeUnit                             timeunit
//	grouping_criteria          groupingCriteria                     grouping_criteria
//	group_description          groupDescription                     group_description
//	require_approve            requireApprove                       require_approve
//	resolve_on                 resolveOn                            resolve_on
//	create_on                  createOn                             create_on
//	incident_name_template     incidentNameTemplate                 incident_name_template
//	incident_prefix            incidentPrefix                       incident_prefix
//	multi_level                multiLevel                           multi_level
//	multi_level_property_name  multiLevelPropertyName               multi_level_property_name
//	threshold                  threshold                            threshold
//	assignee                   assignee                             assignee
//	id                         (path of PUT and DELETE)             id
//	created_by                 -                                    created_by
//	creation_time              -                                    creation_time
//
// Source: keep/api/routes/rules.py (RuleCreateDto, create_rule, update_rule)
// and keep/api/models/db/rule.py (Rule) at Keep v0.55.0.

// ruleDTO is the body of POST /v2/rules and PUT /v2/rules/{id}. Optional text
// fields are omitted when unset, not sent as null: RuleCreateDto declares them
// as plain `str = None`, which pydantic v2 does not accept as an explicit null.
type ruleDTO struct {
	RuleName               string          `json:"ruleName"`
	SQLQuery               json.RawMessage `json:"sqlQuery"`
	CELQuery               string          `json:"celQuery"`
	TimeframeInSeconds     int64           `json:"timeframeInSeconds"`
	TimeUnit               string          `json:"timeUnit"`
	GroupingCriteria       []string        `json:"groupingCriteria"`
	GroupDescription       *string         `json:"groupDescription,omitempty"`
	RequireApprove         bool            `json:"requireApprove"`
	ResolveOn              string          `json:"resolveOn"`
	CreateOn               string          `json:"createOn"`
	IncidentNameTemplate   *string         `json:"incidentNameTemplate,omitempty"`
	IncidentPrefix         *string         `json:"incidentPrefix,omitempty"`
	MultiLevel             bool            `json:"multiLevel"`
	MultiLevelPropertyName *string         `json:"multiLevelPropertyName,omitempty"`
	Threshold              int64           `json:"threshold"`
	Assignee               *string         `json:"assignee,omitempty"`
}

// apiRule is one rule as GET /v2/rules lists it (the Rule table model of Keep,
// snake_case). POST and PUT answer with the same shape. Fields the provider
// does not use (tenant_id, updated_by, distribution, definition_cel_ast...) are
// left out.
type apiRule struct {
	ID                     string          `json:"id"`
	Name                   string          `json:"name"`
	Definition             json.RawMessage `json:"definition"`
	DefinitionCEL          string          `json:"definition_cel"`
	Timeframe              int64           `json:"timeframe"`
	Timeunit               string          `json:"timeunit"`
	CreatedBy              string          `json:"created_by"`
	CreationTime           string          `json:"creation_time"`
	GroupingCriteria       []string        `json:"grouping_criteria"`
	GroupDescription       *string         `json:"group_description"`
	RequireApprove         bool            `json:"require_approve"`
	ResolveOn              string          `json:"resolve_on"`
	CreateOn               string          `json:"create_on"`
	IncidentNameTemplate   *string         `json:"incident_name_template"`
	IncidentPrefix         *string         `json:"incident_prefix"`
	MultiLevel             bool            `json:"multi_level"`
	MultiLevelPropertyName *string         `json:"multi_level_property_name"`
	Threshold              int64           `json:"threshold"`
	Assignee               *string         `json:"assignee"`
}

// ruleModel is the Terraform state and plan of keep_correlation_rule.
type ruleModel struct {
	ID                     types.String `tfsdk:"id"`
	Name                   types.String `tfsdk:"name"`
	SQLQuery               types.String `tfsdk:"sql_query"`
	CELQuery               types.String `tfsdk:"cel_query"`
	TimeframeSeconds       types.Int64  `tfsdk:"timeframe_seconds"`
	TimeUnit               types.String `tfsdk:"time_unit"`
	GroupingCriteria       types.List   `tfsdk:"grouping_criteria"`
	GroupDescription       types.String `tfsdk:"group_description"`
	RequireApprove         types.Bool   `tfsdk:"require_approve"`
	ResolveOn              types.String `tfsdk:"resolve_on"`
	CreateOn               types.String `tfsdk:"create_on"`
	IncidentNameTemplate   types.String `tfsdk:"incident_name_template"`
	IncidentPrefix         types.String `tfsdk:"incident_prefix"`
	MultiLevel             types.Bool   `tfsdk:"multi_level"`
	MultiLevelPropertyName types.String `tfsdk:"multi_level_property_name"`
	Threshold              types.Int64  `tfsdk:"threshold"`
	Assignee               types.String `tfsdk:"assignee"`
	CreatedBy              types.String `tfsdk:"created_by"`
	CreationTime           types.String `tfsdk:"creation_time"`
}

// placeholderSQLQuery is sent when sql_query is not set. Keep's API requires a
// non-empty sql and a params object, but in v0.55.0 nothing reads them back:
// the rules engine evaluates only definition_cel (keep/rulesengine) and the UI
// rebuilds its query from the CEL syntax tree the API returns. See the README.
const placeholderSQLQuery = `{"params":{},"sql":"1 = 1"}`

// canonicalJSON returns the compact JSON of raw with the object keys sorted
// (what jsonencode() of Terraform also produces) and no HTML escaping, so that
// two spellings of the same value compare equal.
func canonicalJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(buf.Bytes())), nil
}

// checkSQLQuery requires what Keep requires of sqlQuery: a JSON object with a
// non-empty "sql" string and a "params" object. It returns the canonical JSON.
func checkSQLQuery(s string) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &obj); err != nil || obj == nil {
		return "", errors.New(`sql_query must be a JSON object such as {"sql": "status = :status", "params": {"status": "firing"}}`)
	}
	var sql string
	if err := json.Unmarshal(obj["sql"], &sql); err != nil || sql == "" {
		return "", errors.New(`sql_query needs a non-empty string "sql"`)
	}
	var params map[string]any
	if err := json.Unmarshal(obj["params"], &params); err != nil || params == nil {
		return "", errors.New(`sql_query needs an object "params" (it may be empty: {})`)
	}
	return canonicalJSON([]byte(s))
}

func strPtr(v types.String) *string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	s := v.ValueString()
	return &s
}

// toDTO builds the create/update body from a plan or state.
func (m ruleModel) toDTO(ctx context.Context) (ruleDTO, diag.Diagnostics) {
	var diags diag.Diagnostics
	sqlText := placeholderSQLQuery
	if !m.SQLQuery.IsNull() && !m.SQLQuery.IsUnknown() {
		sqlText = m.SQLQuery.ValueString()
	}
	canonical, err := checkSQLQuery(sqlText)
	if err != nil {
		diags.AddAttributeError(pathSQLQuery, "Invalid sql_query", err.Error())
		return ruleDTO{}, diags
	}

	criteria := []string{}
	if !m.GroupingCriteria.IsNull() && !m.GroupingCriteria.IsUnknown() {
		diags.Append(m.GroupingCriteria.ElementsAs(ctx, &criteria, false)...)
	}
	if diags.HasError() {
		return ruleDTO{}, diags
	}
	return ruleDTO{
		RuleName:               m.Name.ValueString(),
		SQLQuery:               json.RawMessage(canonical),
		CELQuery:               m.CELQuery.ValueString(),
		TimeframeInSeconds:     m.TimeframeSeconds.ValueInt64(),
		TimeUnit:               m.TimeUnit.ValueString(),
		GroupingCriteria:       criteria,
		GroupDescription:       strPtr(m.GroupDescription),
		RequireApprove:         m.RequireApprove.ValueBool(),
		ResolveOn:              m.ResolveOn.ValueString(),
		CreateOn:               m.CreateOn.ValueString(),
		IncidentNameTemplate:   strPtr(m.IncidentNameTemplate),
		IncidentPrefix:         strPtr(m.IncidentPrefix),
		MultiLevel:             m.MultiLevel.ValueBool(),
		MultiLevelPropertyName: strPtr(m.MultiLevelPropertyName),
		Threshold:              m.Threshold.ValueInt64(),
		Assignee:               strPtr(m.Assignee),
	}, diags
}

// optString maps an optional text field of the server to the state. The server
// answers null, and sometimes "", for a field that was never set; both are a
// null attribute unless the configuration (the prior value) says "".
func optString(server *string, prior types.String) types.String {
	if server == nil || *server == "" {
		if !prior.IsNull() && !prior.IsUnknown() && prior.ValueString() == "" {
			return prior
		}
		return types.StringNull()
	}
	return types.StringValue(*server)
}

// applyAPI copies a rule of the server into the model. prior is the model the
// values are compared with where more than one spelling is the same value
// (sql_query, empty strings).
func (m *ruleModel) applyAPI(a apiRule) diag.Diagnostics {
	var diags diag.Diagnostics
	prior := *m

	m.ID = types.StringValue(a.ID)
	m.Name = types.StringValue(a.Name)
	m.CELQuery = types.StringValue(a.DefinitionCEL)
	m.TimeframeSeconds = types.Int64Value(a.Timeframe)
	m.TimeUnit = types.StringValue(a.Timeunit)

	elems := make([]attr.Value, 0, len(a.GroupingCriteria))
	for _, c := range a.GroupingCriteria {
		elems = append(elems, types.StringValue(c))
	}
	list, d := types.ListValue(types.StringType, elems)
	diags.Append(d...)
	m.GroupingCriteria = list

	m.GroupDescription = optString(a.GroupDescription, prior.GroupDescription)
	m.RequireApprove = types.BoolValue(a.RequireApprove)
	m.ResolveOn = types.StringValue(a.ResolveOn)
	m.CreateOn = types.StringValue(a.CreateOn)
	m.IncidentNameTemplate = optString(a.IncidentNameTemplate, prior.IncidentNameTemplate)
	m.IncidentPrefix = optString(a.IncidentPrefix, prior.IncidentPrefix)
	m.MultiLevel = types.BoolValue(a.MultiLevel)
	m.MultiLevelPropertyName = optString(a.MultiLevelPropertyName, prior.MultiLevelPropertyName)
	m.Threshold = types.Int64Value(a.Threshold)
	m.Assignee = optString(a.Assignee, prior.Assignee)
	m.CreatedBy = types.StringValue(a.CreatedBy)
	m.CreationTime = types.StringValue(a.CreationTime)

	// sql_query: keep the configured spelling when it is the same JSON.
	if len(a.Definition) > 0 && string(a.Definition) != "null" {
		got, err := canonicalJSON(a.Definition)
		if err != nil {
			diags.AddError("Unreadable rule definition", fmt.Sprintf("The definition of rule %s is not JSON: %s", a.ID, err))
			return diags
		}
		same := false
		if !prior.SQLQuery.IsNull() && !prior.SQLQuery.IsUnknown() {
			if was, err := canonicalJSON([]byte(prior.SQLQuery.ValueString())); err == nil && was == got {
				same = true
			}
		}
		if !same {
			m.SQLQuery = types.StringValue(got)
		}
	}
	return diags
}
