package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &correlationRuleResource{}
	_ resource.ResourceWithConfigure   = &correlationRuleResource{}
	_ resource.ResourceWithImportState = &correlationRuleResource{}

	pathSQLQuery = path.Root("sql_query")
)

// NewCorrelationRuleResource returns the keep_correlation_rule resource.
func NewCorrelationRuleResource() resource.Resource { return &correlationRuleResource{} }

type correlationRuleResource struct {
	client *apiClient
}

func (r *correlationRuleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_correlation_rule"
}

// sqlQueryValidator rejects a sql_query that Keep would answer with a 400.
type sqlQueryValidator struct{}

func (sqlQueryValidator) Description(context.Context) string {
	return `a JSON object with a non-empty string "sql" and an object "params"`
}
func (v sqlQueryValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (sqlQueryValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := checkSQLQuery(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid sql_query", err.Error())
	}
}

func (r *correlationRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A correlation rule of Keep (the rules of the Correlations page), managed through `/v2/rules`. " +
			"A correlation rule groups the alerts that match its CEL query into an incident. " +
			"The provider's API key needs the `admin` role to write rules. Tested against Keep 0.55.0.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The rule id (a UUID, assigned by Keep). Use it to import: `terraform import keep_correlation_rule.x <id>`.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description: "The name of the rule (`ruleName`).",
				Required:    true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"cel_query": schema.StringAttribute{
				Description: "The CEL expression an alert must match, for example `status == \"firing\"` (`celQuery`). Keep evaluates this; it is the rule's definition.",
				Required:    true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"timeframe_seconds": schema.Int64Attribute{
				Description: "The time window of the rule, in seconds (`timeframeInSeconds`). It is always seconds, whatever `time_unit` is: `time_unit` is only how Keep's UI shows it, so a 15 minute window is `timeframe_seconds = 900` with `time_unit = \"minutes\"`.",
				Required:    true,
				Validators:  []validator.Int64{int64validator.AtLeast(1)},
			},
			"time_unit": schema.StringAttribute{
				Description: "The unit Keep's UI shows the time window in: `seconds`, `minutes`, `hours` or `days` (`timeUnit`). Does not change the window; see `timeframe_seconds`.",
				Required:    true,
				Validators:  []validator.String{stringvalidator.OneOf("seconds", "minutes", "hours", "days")},
			},
			"grouping_criteria": schema.ListAttribute{
				Description: "Alert attributes that must all be present and equal for alerts to land in the same incident, for example `[\"labels.instance\"]` (`groupingCriteria`). Defaults to none.",
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Default:     listdefault.StaticValue(types.ListValueMust(types.StringType, []attr.Value{})),
			},
			"group_description": schema.StringAttribute{
				Description:   "Description template of the incidents the rule creates (`groupDescription`). Keep 0.55.0 does not update it with `PUT /v2/rules/{id}`, so changing it replaces the rule (a new id).",
				Optional:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"require_approve": schema.BoolAttribute{
				Description: "Whether an incident the rule creates must be approved before it is shown as confirmed (`requireApprove`). Defaults to `false`.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
			},
			"resolve_on": schema.StringAttribute{
				Description: "When the incident is resolved: `first_resolved`, `last_resolved`, `all_resolved` or `never` (`resolveOn`). Defaults to `never`.",
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString("never"),
				Validators:  []validator.String{stringvalidator.OneOf("first_resolved", "last_resolved", "all_resolved", "never")},
			},
			"create_on": schema.StringAttribute{
				Description: "Whether `any` or `all` of the rule's conditions must match to create the incident (`createOn`). Defaults to `any`.",
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString("any"),
				Validators:  []validator.String{stringvalidator.OneOf("any", "all")},
			},
			"incident_name_template": schema.StringAttribute{
				Description: "Template for the name of the incidents the rule creates (`incidentNameTemplate`).",
				Optional:    true,
			},
			"incident_prefix": schema.StringAttribute{
				Description: "Prefix of the incident names (`incidentPrefix`).",
				Optional:    true,
			},
			"multi_level": schema.BoolAttribute{
				Description: "Create one incident per value of `multi_level_property_name` (`multiLevel`). Defaults to `false`.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
			},
			"multi_level_property_name": schema.StringAttribute{
				Description: "The alert attribute whose values separate the incidents when `multi_level` is set (`multiLevelPropertyName`).",
				Optional:    true,
			},
			"threshold": schema.Int64Attribute{
				Description: "How many alerts must match before the incident is created (`threshold`). At least 1, which is the default.",
				Optional:    true,
				Computed:    true,
				Default:     int64default.StaticInt64(1),
				Validators:  []validator.Int64{int64validator.AtLeast(1)},
			},
			"assignee": schema.StringAttribute{
				Description: "Who the incidents the rule creates are assigned to (`assignee`).",
				Optional:    true,
			},
			"sql_query": schema.StringAttribute{
				Description: "The rule's `sqlQuery` as a JSON string: an object with a non-empty `sql` and an object `params`, for example `jsonencode({ sql = \"status = :status\", params = { status = \"firing\" } })`. " +
					"Keep's UI builds it next to the CEL from its query builder; the API requires it, but Keep 0.55.0 does not use it to evaluate the rule (only `cel_query` counts), and it cannot be derived from the CEL in general. " +
					"When unset the provider sends the placeholder `{\"params\":{},\"sql\":\"1 = 1\"}` and this attribute shows it. Set it to keep the value the UI would have stored. Compared as JSON, not as text.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{sqlQueryValidator{}},
			},
			"created_by": schema.StringAttribute{
				Description:   "Who created the rule (from the API key), as reported by Keep.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"creation_time": schema.StringAttribute{
				Description:   "When the rule was created (UTC timestamp, as reported by Keep).",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *correlationRuleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *correlationRuleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ruleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	dto, diags := plan.toDTO(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := r.client.createRule(ctx, dto)
	if err != nil {
		resp.Diagnostics.AddError("Creating the Keep correlation rule failed", err.Error())
		return
	}
	if created.ID == "" {
		resp.Diagnostics.AddError("Creating the Keep correlation rule failed",
			"Keep accepted the rule but its answer has no id, so the rule cannot be tracked. Look for the rule "+fmt.Sprintf("%q", dto.RuleName)+" in GET /v2/rules.")
		return
	}

	// The configured values stay as planned; only what Keep decides is taken
	// from its answer.
	plan.ID = types.StringValue(created.ID)
	plan.CreatedBy = types.StringValue(created.CreatedBy)
	plan.CreationTime = types.StringValue(created.CreationTime)
	if plan.SQLQuery.IsUnknown() || plan.SQLQuery.IsNull() {
		plan.SQLQuery = types.StringValue(string(dto.SQLQuery))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *correlationRuleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ruleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	rule, err := r.client.getRule(ctx, state.ID.ValueString())
	if errors.Is(err, errRuleNotFound) {
		// Not in GET /v2/rules any more (deleted in the UI): plan to create it again.
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading the Keep correlation rule failed", err.Error())
		return
	}
	resp.Diagnostics.Append(state.applyAPI(rule)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *correlationRuleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state ruleModel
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

	if err := r.client.updateRule(ctx, state.ID.ValueString(), dto); err != nil {
		if errors.Is(err, errRuleNotFound) {
			resp.Diagnostics.AddError("The Keep correlation rule is gone",
				"Keep has no rule with id "+state.ID.ValueString()+" any more. Run `terraform apply -refresh-only` (or plan again): the rule is then planned for creation.")
			return
		}
		resp.Diagnostics.AddError("Updating the Keep correlation rule failed", err.Error())
		return
	}

	plan.ID = state.ID
	plan.CreatedBy = state.CreatedBy
	plan.CreationTime = state.CreationTime
	if plan.SQLQuery.IsUnknown() || plan.SQLQuery.IsNull() {
		plan.SQLQuery = types.StringValue(string(dto.SQLQuery))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *correlationRuleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ruleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.deleteRule(ctx, state.ID.ValueString())
	if err != nil && !errors.Is(err, errRuleNotFound) { // already gone is what destroy wants
		resp.Diagnostics.AddError("Deleting the Keep correlation rule failed", err.Error())
	}
}

func (r *correlationRuleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := strings.TrimSpace(req.ID)
	if id == "" {
		resp.Diagnostics.AddError("Invalid import id", "The import id is the rule id (a UUID; see GET /v2/rules), for example `terraform import keep_correlation_rule.x 0b5f2c7e-...`.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}
