package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &workflowResource{}
	_ resource.ResourceWithConfigure   = &workflowResource{}
	_ resource.ResourceWithImportState = &workflowResource{}

	pathYAML = path.Root("yaml")
)

// apiWorkflowWrite is the answer of POST /workflows/json and PUT /workflows/{id}
// (WorkflowCreateOrUpdateDTO in keep/api/models/workflow.py). workflow_id is
// the id Keep assigns (a new UUID on every create), not the id in the document.
type apiWorkflowWrite struct {
	WorkflowID string `json:"workflow_id"`
	Status     string `json:"status"`
	Revision   int64  `json:"revision"`
}

// apiWorkflow is a workflow as the provider reads it: the stored text
// (GET /workflows/{id}/raw) and its revision (GET /workflows/{id}).
type apiWorkflow struct {
	Raw      string
	Revision int64
}

// workflowModel is the Terraform state and plan of keep_workflow.
type workflowModel struct {
	ID       types.String `tfsdk:"id"`
	YAML     types.String `tfsdk:"yaml"`
	Revision types.Int64  `tfsdk:"revision"`
}

// applyAPI copies a workflow of the server into the model. The configured text
// is kept when the server's text is the same workflow (see workflow_yaml.go);
// otherwise, and after an import, the state holds the canonical text of the
// server's document.
func (m *workflowModel) applyAPI(w apiWorkflow) diag.Diagnostics {
	var diags diag.Diagnostics
	canonical, err := canonicalWorkflow(w.Raw)
	if err != nil {
		diags.AddError("Unreadable workflow", fmt.Sprintf("The text Keep stores for workflow %s cannot be read: %s", m.ID.ValueString(), err))
		return diags
	}
	if m.YAML.IsNull() || m.YAML.IsUnknown() || !sameWorkflow(m.YAML.ValueString(), canonical) {
		m.YAML = types.StringValue(canonical)
	}
	m.Revision = types.Int64Value(w.Revision)
	return diags
}

// workflowYAMLValidator rejects a document Keep cannot take as a workflow.
type workflowYAMLValidator struct{}

func (workflowYAMLValidator) Description(context.Context) string {
	return `one YAML document: a mapping with a non-empty string "id"`
}
func (v workflowYAMLValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (workflowYAMLValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := checkWorkflowDocument(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid yaml", err.Error())
	}
}

// NewWorkflowResource returns the keep_workflow resource.
func NewWorkflowResource() resource.Resource { return &workflowResource{} }

type workflowResource struct {
	client *apiClient
}

func (r *workflowResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_workflow"
}

func (r *workflowResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A workflow of Keep (the Workflows page), managed through `/workflows`. " +
			"The workflow is the YAML document in `yaml`. " +
			"The provider's API key needs the `admin` role to write workflows. Tested against Keep 0.55.0.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "The workflow id Keep assigns (a UUID), the one in the URL of the workflow in Keep's UI. " +
					"It is not the `id` inside the document. Use it to import: `terraform import keep_workflow.x <id>`.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"yaml": schema.StringAttribute{
				Description: "The workflow document: one YAML mapping with an `id`, and the `triggers`, `steps` and `actions` of the workflow, as in Keep's workflow files. " +
					"Use `disabled: true` inside the document to disable the workflow. " +
					"Keep stores the document in its own formatting (sorted keys, its own quoting and indentation, no comments), so the provider compares the document, not the text: " +
					"a different key order, quoting, indentation or trailing newline, a `workflow:` root key around the document and a missing `name` (Keep sets it to the `id`) are not a change. " +
					"Write booleans as `true` and `false`, not `yes` and `no`.",
				Required:   true,
				Validators: []validator.String{workflowYAMLValidator{}},
			},
			"revision": schema.Int64Attribute{
				Description: "The revision of the workflow, as reported by Keep: 1 on create, one more for every update.",
				Computed:    true,
			},
		},
	}
}

func (r *workflowResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *workflowResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan workflowModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := checkWorkflowDocument(plan.YAML.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(pathYAML, "Invalid yaml", err.Error())
		return
	}

	created, err := r.client.createWorkflow(ctx, plan.YAML.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Creating the Keep workflow failed", err.Error())
		return
	}
	if created.WorkflowID == "" {
		resp.Diagnostics.AddError("Creating the Keep workflow failed",
			"Keep accepted the workflow but its answer has no workflow_id, so the workflow cannot be tracked. Look for it in GET /workflows.")
		return
	}

	// The configured text stays as planned; the id and the revision are Keep's.
	plan.ID = types.StringValue(created.WorkflowID)
	plan.Revision = types.Int64Value(created.Revision)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *workflowResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state workflowModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	w, err := r.client.getWorkflow(ctx, state.ID.ValueString())
	if errors.Is(err, errWorkflowNotFound) {
		// Deleted in the UI: plan to create it again.
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading the Keep workflow failed", err.Error())
		return
	}
	resp.Diagnostics.Append(state.applyAPI(w)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *workflowResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state workflowModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := checkWorkflowDocument(plan.YAML.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(pathYAML, "Invalid yaml", err.Error())
		return
	}

	updated, err := r.client.updateWorkflow(ctx, state.ID.ValueString(), plan.YAML.ValueString())
	if err != nil {
		if errors.Is(err, errWorkflowNotFound) {
			resp.Diagnostics.AddError("The Keep workflow is gone",
				"Keep has no workflow with id "+state.ID.ValueString()+" any more. Run `terraform apply -refresh-only` (or plan again): the workflow is then planned for creation.")
			return
		}
		resp.Diagnostics.AddError("Updating the Keep workflow failed", err.Error())
		return
	}

	plan.ID = state.ID
	plan.Revision = types.Int64Value(updated.Revision)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *workflowResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state workflowModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.deleteWorkflow(ctx, state.ID.ValueString())
	if err != nil && !errors.Is(err, errWorkflowNotFound) { // already gone is what destroy wants
		resp.Diagnostics.AddError("Deleting the Keep workflow failed", err.Error())
	}
}

func (r *workflowResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := strings.TrimSpace(req.ID)
	if id == "" {
		resp.Diagnostics.AddError("Invalid import id", "The import id is the workflow id Keep assigns (a UUID, in the URL of the workflow in Keep's UI), not the id inside the document, for example `terraform import keep_workflow.x 5b0e1a2c-...`.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}
