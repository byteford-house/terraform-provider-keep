package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                   = &mappingRuleResource{}
	_ resource.ResourceWithConfigure      = &mappingRuleResource{}
	_ resource.ResourceWithImportState    = &mappingRuleResource{}
	_ resource.ResourceWithValidateConfig = &mappingRuleResource{}

	// One group of matchers is a list of alert attributes; a row of a csv rule
	// is a map of column to value.
	matcherGroupType = types.ListType{ElemType: types.StringType}
	rowType          = types.MapType{ElemType: types.StringType}
)

// The field names of a mapping rule. The request and the answers agree, so
// unlike a correlation rule there is no mapping table; what differs is which
// fields each route reads (keep/api/routes/mapping.py, keep/api/models/db/mapping.py
// at Keep v0.55.0):
//
//	field        POST /mapping   PUT /mapping/{id}   GET /mapping/{id}   GET /mapping
//	name         yes             yes                 yes                 yes
//	description  yes             yes                 yes                 yes
//	priority     yes             yes                 yes                 yes
//	matchers     yes             yes                 yes                 yes
//	type         yes             ignored             yes                 yes
//	rows         yes (csv)       yes, when sent      yes                 NOT listed
//	disabled     not accepted    not accepted        not returned        not returned
//
// so `type` is create-only (changing it replaces the rule), the list cannot be
// used to read the rows back, and `disabled` cannot be managed through the API
// of Keep 0.55.0 at all: the provider has no such attribute.

// mappingDTO is the body of POST /mapping and PUT /mapping/{id}. Optional
// fields are omitted when unset, not sent as null.
type mappingDTO struct {
	Name        string              `json:"name"`
	Description *string             `json:"description,omitempty"`
	Priority    int64               `json:"priority"`
	Type        string              `json:"type"`
	Matchers    [][]string          `json:"matchers"`
	Rows        []map[string]string `json:"rows,omitempty"`
}

// apiMapping is a mapping rule as Keep answers it. Fields the provider does
// not use (tenant_id, created_by, attributes, is_multi_level, ...) are left out.
// Rows are arbitrary JSON objects in Keep; the provider writes strings only.
type apiMapping struct {
	ID          int64            `json:"id"`
	Name        string           `json:"name"`
	Description *string          `json:"description"`
	Priority    int64            `json:"priority"`
	Type        string           `json:"type"`
	Matchers    [][]string       `json:"matchers"`
	Rows        []map[string]any `json:"rows"`
}

// mappingModel is the Terraform state and plan of keep_mapping_rule.
type mappingModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	Priority    types.Int64  `tfsdk:"priority"`
	Type        types.String `tfsdk:"type"`
	Matchers    types.List   `tfsdk:"matchers"`
	Rows        types.List   `tfsdk:"rows"`
}

// checkRowsForType is the rule between type and rows: a csv rule needs rows
// (Keep answers 422 "Mapping of type CSV cannot have empty rows") and a
// topology rule has none (its attributes are the topology's). It returns ""
// when the combination is fine or not known yet.
func checkRowsForType(typ types.String, rows types.List) string {
	if typ.IsNull() || typ.IsUnknown() || rows.IsUnknown() {
		return ""
	}
	switch typ.ValueString() {
	case "csv":
		if rows.IsNull() || len(rows.Elements()) == 0 {
			return `A mapping rule with type = "csv" needs rows: the table that enriches the alerts (Keep refuses a csv rule without rows).`
		}
	case "topology":
		if !rows.IsNull() {
			return `A mapping rule with type = "topology" takes no rows: it enriches the alerts from Keep's topology. Remove rows, or use type = "csv".`
		}
	}
	return ""
}

// rowString shows one cell of a row as text. The provider only writes strings;
// a number or a boolean that a rule made elsewhere holds is shown as its JSON.
func rowString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

// toDTO builds the create/update body from a plan or state.
func (m mappingModel) toDTO(ctx context.Context) (mappingDTO, diag.Diagnostics) {
	var diags diag.Diagnostics
	if msg := checkRowsForType(m.Type, m.Rows); msg != "" {
		diags.AddAttributeError(path.Root("rows"), "Invalid rows for the type", msg)
		return mappingDTO{}, diags
	}

	matchers := [][]string{}
	diags.Append(m.Matchers.ElementsAs(ctx, &matchers, false)...)
	var rows []map[string]string
	if !m.Rows.IsNull() && !m.Rows.IsUnknown() {
		diags.Append(m.Rows.ElementsAs(ctx, &rows, false)...)
	}
	if diags.HasError() {
		return mappingDTO{}, diags
	}
	return mappingDTO{
		Name:        m.Name.ValueString(),
		Description: strPtr(m.Description),
		Priority:    m.Priority.ValueInt64(),
		Type:        m.Type.ValueString(),
		Matchers:    matchers,
		Rows:        rows,
	}, diags
}

// applyAPI copies a mapping rule of the server into the model. Rows are only
// kept for a csv rule: a topology rule has none.
func (m *mappingModel) applyAPI(ctx context.Context, a apiMapping) diag.Diagnostics {
	var diags diag.Diagnostics
	prior := *m

	m.ID = types.StringValue(strconv.FormatInt(a.ID, 10))
	m.Name = types.StringValue(a.Name)
	m.Description = optString(a.Description, prior.Description)
	m.Priority = types.Int64Value(a.Priority)
	m.Type = types.StringValue(a.Type)

	if a.Matchers == nil {
		a.Matchers = [][]string{}
	}
	matchers, d := types.ListValueFrom(ctx, matcherGroupType, a.Matchers)
	diags.Append(d...)
	m.Matchers = matchers

	m.Rows = types.ListNull(rowType)
	if a.Type == "csv" {
		rows := make([]map[string]string, 0, len(a.Rows))
		for _, r := range a.Rows {
			row := make(map[string]string, len(r))
			for k, v := range r {
				row[k] = rowString(v)
			}
			rows = append(rows, row)
		}
		list, d := types.ListValueFrom(ctx, rowType, rows)
		diags.Append(d...)
		m.Rows = list
	}
	return diags
}

// NewMappingRuleResource returns the keep_mapping_rule resource.
func NewMappingRuleResource() resource.Resource { return &mappingRuleResource{} }

type mappingRuleResource struct {
	client *apiClient
}

func (r *mappingRuleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_mapping_rule"
}

func (r *mappingRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A mapping rule of Keep (the rules of the Mapping page), managed through `/mapping`. " +
			"A mapping rule enriches the alerts that carry one of its matcher attributes, from a csv table or from Keep's topology. " +
			"The provider's API key needs the `admin` role to write mapping rules. Tested against Keep 0.55.0.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The mapping rule id (an integer, assigned by Keep). Use it to import: `terraform import keep_mapping_rule.x <id>`.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description: "The name of the mapping rule.",
				Required:    true,
				Validators:  []validator.String{stringvalidator.LengthBetween(1, 255)},
			},
			"description": schema.StringAttribute{
				Description: "What the mapping rule is for.",
				Optional:    true,
				Validators:  []validator.String{stringvalidator.LengthAtMost(2048)},
			},
			"priority": schema.Int64Attribute{
				Description: "The rules run in descending priority: the higher number runs first. Defaults to `0`.",
				Optional:    true,
				Computed:    true,
				Default:     int64default.StaticInt64(0),
			},
			"type": schema.StringAttribute{
				Description: "Where the enrichment comes from: `csv` (the `rows` of this rule) or `topology` (the fields of the topology service that matches the alert). " +
					"Keep 0.55.0 does not update the type with `PUT /mapping/{id}`, so changing it replaces the rule (a new id).",
				Required:      true,
				Validators:    []validator.String{stringvalidator.OneOf("csv", "topology")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"matchers": schema.ListAttribute{
				Description: "The alert attributes a rule matches on, as a list of groups, for example `[[\"service\"]]` or `[[\"host\"], [\"ip\", \"port\"]]`. " +
					"Within a group the attributes must all match (AND), the groups are alternatives (OR). " +
					"For a `topology` rule Keep reads the first attribute of each group, so use one attribute per group, and it must be the name of a field of Keep's topology services, such as `service`, `display_name` or `ip_address`: " +
					"the alert is enriched with the topology service whose field equals the alert's value of that attribute.",
				ElementType: matcherGroupType,
				Required:    true,
				Validators: []validator.List{
					listvalidator.SizeAtLeast(1),
					listvalidator.ValueListsAre(
						listvalidator.SizeAtLeast(1),
						listvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1)),
					),
				},
			},
			"rows": schema.ListAttribute{
				Description: "The csv table, a list of rows; each row maps a column to a value. The columns named in `matchers` are compared with the alert, the other columns are added to the alert. " +
					"Required for `type = \"csv\"`, and not allowed for `type = \"topology\"` (checked at plan time).",
				ElementType: rowType,
				Optional:    true,
				Validators:  []validator.List{listvalidator.ValueMapsAre(mapvalidator.SizeAtLeast(1))},
			},
		},
	}
}

// ValidateConfig checks at plan time what Keep would answer with a 422 on
// apply: rows on a topology rule, and a csv rule without rows.
func (r *mappingRuleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var typ types.String
	var rows types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("type"), &typ)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("rows"), &rows)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if msg := checkRowsForType(typ, rows); msg != "" {
		resp.Diagnostics.AddAttributeError(path.Root("rows"), "Invalid rows for the type", msg)
	}
}

func (r *mappingRuleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*apiClient)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("Expected *apiClient, got %T.", req.ProviderData))
		return
	}
	r.client = c
}

func (r *mappingRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan mappingModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dto, diags := plan.toDTO(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.client.createMapping(ctx, dto)
	if err != nil {
		resp.Diagnostics.AddError("Creating the Keep mapping rule failed", err.Error())
		return
	}
	if created.ID == 0 {
		resp.Diagnostics.AddError("Creating the Keep mapping rule failed",
			"Keep accepted the mapping rule but its answer has no id, so the rule cannot be tracked. Look for the rule "+fmt.Sprintf("%q", dto.Name)+" in GET /mapping.")
		return
	}

	// The configured values stay as planned; only the id is Keep's.
	plan.ID = types.StringValue(strconv.FormatInt(created.ID, 10))
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *mappingRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state mappingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	rule, err := r.client.getMapping(ctx, state.ID.ValueString())
	if errors.Is(err, errMappingNotFound) {
		// Deleted in the UI: plan to create it again.
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading the Keep mapping rule failed", err.Error())
		return
	}
	resp.Diagnostics.Append(state.applyAPI(ctx, rule)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *mappingRuleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state mappingModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dto, diags := plan.toDTO(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := r.client.updateMapping(ctx, state.ID.ValueString(), dto); err != nil {
		if errors.Is(err, errMappingNotFound) {
			resp.Diagnostics.AddError("The Keep mapping rule is gone",
				"Keep has no mapping rule with id "+state.ID.ValueString()+" any more. Run `terraform apply -refresh-only` (or plan again): the rule is then planned for creation.")
			return
		}
		resp.Diagnostics.AddError("Updating the Keep mapping rule failed", err.Error())
		return
	}

	plan.ID = state.ID
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *mappingRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state mappingModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.deleteMapping(ctx, state.ID.ValueString())
	if err != nil && !errors.Is(err, errMappingNotFound) { // already gone is what destroy wants
		resp.Diagnostics.AddError("Deleting the Keep mapping rule failed", err.Error())
	}
}

func (r *mappingRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	n, err := strconv.ParseUint(strings.TrimSpace(req.ID), 10, 63)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import id", "The import id is the mapping rule id (an integer; see GET /mapping), for example `terraform import keep_mapping_rule.x 3`.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), strconv.FormatUint(n, 10))...)
}
