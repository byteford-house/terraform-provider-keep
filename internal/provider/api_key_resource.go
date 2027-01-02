package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &apiKeyResource{}
	_ resource.ResourceWithConfigure   = &apiKeyResource{}
	_ resource.ResourceWithImportState = &apiKeyResource{}
)

// The roles of Keep (keep/identitymanager/rbac.py: admin, noc, webhook,
// workflowrunner). POST /settings/apikey answers 400 "Invalid request body"
// for any other name.
var apiKeyRoles = []string{"admin", "noc", "webhook", "workflowrunner"}

// apiKeyModel is the Terraform state and plan of keep_api_key.
//
// What Keep does (keep/api/routes/settings.py, keep/api/utils/tenant_utils.py
// of the software-dev/keep fork, branch yp-provider):
//
//	POST   /settings/apikey {name, role}   -> reference_id (the name without spaces), role, secret, ...
//	PUT    /settings/apikey {apiKeyId}     -> {message, apiKey: <new secret>}; 404 for an unknown id
//	GET    /settings/apikeys               -> {apiKeys: [{reference_id, role, secret, ...}]}, no system or deleted keys
//	DELETE /settings/apikey/{id}           -> soft delete (is_deleted = true); 404 for an unknown id
//
// The secret is the state's: it comes from create and from regenerate, and
// Read never replaces it (it only fills it when the state has none, after an
// import).
type apiKeyModel struct {
	ID                types.String `tfsdk:"id"`
	Name              types.String `tfsdk:"name"`
	Role              types.String `tfsdk:"role"`
	Secret            types.String `tfsdk:"secret"`
	RegenerateVersion types.Int64  `tfsdk:"regenerate_version"`
}

// NewAPIKeyResource returns the keep_api_key resource.
func NewAPIKeyResource() resource.Resource { return &apiKeyResource{} }

type apiKeyResource struct {
	client *apiClient
}

func (r *apiKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_api_key"
}

func (r *apiKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An API key of Keep (Settings, API keys), managed through `/settings/apikey`. " +
			"Keep returns the secret when the key is created and when it is regenerated; the provider keeps it in the state, marked sensitive. " +
			"The provider's API key needs the `admin` role to manage API keys. " +
			"The key the provider authenticates with cannot be managed by this resource.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The key's reference id: the name Keep stores it under (the same as `name`, which has no spaces).",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description: "The name of the key. It must not contain spaces (Keep would remove them and the key would be stored under another name). " +
					"Changing it replaces the key. Keep keeps a deleted key's row, so a name that was used once cannot be used again: the replacement (and a taint) fails with `API key already exists`. " +
					"To rotate a key use `regenerate_version`, and to change the role use a new name.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 255),
					noSpaces{},
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"role": schema.StringAttribute{
				Description: "The role of the key: `admin`, `noc`, `webhook` or `workflowrunner`. " +
					"Keep has no route to change the role of a key, so changing it replaces the key (which needs a new `name`, see there).",
				Required:      true,
				Validators:    []validator.String{stringvalidator.OneOf(apiKeyRoles...)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"secret": schema.StringAttribute{
				Description: "The secret of the key, the value of the `X-API-KEY` header. Returned by Keep when the key is created and when it is regenerated, and kept as it is in the state. " +
					"After an import it is read from `GET /settings/apikeys` when Keep lists it, and is null when it does not.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{keepSecretUnlessRegenerated{}},
			},
			"regenerate_version": schema.Int64Attribute{
				Description: "Change this number to get a new secret: the key is regenerated in place with `PUT /settings/apikey` (same `id`, new `secret`). " +
					"Setting it on an existing key counts as a change; removing it does nothing.",
				Optional: true,
			},
		},
	}
}

// noSpaces is the plan-time check of name: POST /settings/apikey removes
// every space of the name and uses the result as the key's id, so a name with
// spaces would be stored under another name than the configured one.
type noSpaces struct{}

func (noSpaces) Description(context.Context) string { return "must not contain spaces" }
func (v noSpaces) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (noSpaces) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if strings.Contains(req.ConfigValue.ValueString(), " ") {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid API key name",
			fmt.Sprintf("Keep removes the spaces of an API key's name and stores the key under the result, so %q would not be the key's id. Use a name without spaces, for example %q.",
				req.ConfigValue.ValueString(), strings.Join(strings.Fields(req.ConfigValue.ValueString()), "-")))
	}
}

// keepSecretUnlessRegenerated plans the secret: unknown on create, and when
// regenerate_version is set to a new value (the update gets a new secret from
// Keep); otherwise the state's secret, so that the plan of an unchanged key
// is empty.
type keepSecretUnlessRegenerated struct{}

func (keepSecretUnlessRegenerated) Description(context.Context) string {
	return "The secret stays as it is, except when regenerate_version changes."
}
func (m keepSecretUnlessRegenerated) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (keepSecretUnlessRegenerated) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || req.StateValue.IsNull() {
		return // create, or an imported key that Keep did not list a secret for
	}
	var planned, current types.Int64
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("regenerate_version"), &planned)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("regenerate_version"), &current)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if regenerates(planned, current) {
		resp.PlanValue = types.StringUnknown()
		return
	}
	resp.PlanValue = req.StateValue
}

// regenerates reports whether a change of regenerate_version from current to
// planned asks for a new secret: a value that is (or may be) another one.
// Removing the attribute does not.
func regenerates(planned, current types.Int64) bool {
	if planned.IsNull() {
		return false
	}
	return planned.IsUnknown() || current.IsNull() || planned.ValueInt64() != current.ValueInt64()
}

func (r *apiKeyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *apiKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan apiKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := plan.Name.ValueString()

	created, err := r.client.createAPIKey(ctx, name, plan.Role.ValueString())
	if err != nil {
		detail := err.Error()
		if isStatus(err, http.StatusBadRequest) && strings.Contains(detail, "already exists") {
			detail += " Keep keeps a deleted key's row, so a name that was used once (even if the key was deleted) cannot be used again: " +
				"use another name, and to rotate a key use regenerate_version instead of replacing it."
		}
		resp.Diagnostics.AddError("Creating the Keep API key failed", detail)
		return
	}
	if created.ReferenceID == "" || created.Secret == "" {
		resp.Diagnostics.AddError("Creating the Keep API key failed",
			fmt.Sprintf("Keep accepted the API key %q but its answer has no reference_id or no secret, so the key cannot be tracked or used. "+
				"Delete it in Keep (Settings, API keys) or with DELETE /settings/apikey/%s, and use another name: this one is taken.", name, name))
		return
	}

	plan.ID = types.StringValue(created.ReferenceID)
	plan.Secret = types.StringValue(created.Secret)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *apiKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state apiKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	key, err := r.client.getAPIKey(ctx, state.ID.ValueString())
	if errors.Is(err, errAPIKeyNotFound) {
		// Deleted in the UI (or not listed for this API key): plan to create it again.
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading the Keep API key failed", err.Error())
		return
	}

	if state.Name.IsNull() { // after an import
		state.Name = types.StringValue(key.ReferenceID)
	}
	state.Role = types.StringValue(key.Role)
	// The secret of the state is the one Keep returned on create or regenerate;
	// the list is only used when the state has none.
	if (state.Secret.IsNull() || state.Secret.ValueString() == "") && key.Secret != "" {
		state.Secret = types.StringValue(key.Secret)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *apiKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state apiKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.ID = state.ID
	plan.Secret = state.Secret
	if regenerates(plan.RegenerateVersion, state.RegenerateVersion) {
		secret, err := r.client.regenerateAPIKey(ctx, state.ID.ValueString())
		if errors.Is(err, errAPIKeyNotFound) {
			resp.Diagnostics.AddError("The Keep API key is gone",
				"Keep has no API key with id "+state.ID.ValueString()+" any more. Run `terraform apply -refresh-only` (or plan again): the key is then planned for creation.")
			return
		}
		if err != nil {
			resp.Diagnostics.AddError("Regenerating the Keep API key failed", err.Error())
			return
		}
		if secret == "" {
			resp.Diagnostics.AddError("Regenerating the Keep API key failed",
				"Keep answered without the new secret (apiKey). The key may have a new secret that is not in the state: run the apply again with another regenerate_version.")
			return
		}
		plan.Secret = types.StringValue(secret)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *apiKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state apiKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.deleteAPIKey(ctx, state.ID.ValueString())
	if err != nil && !errors.Is(err, errAPIKeyNotFound) { // already gone is what destroy wants
		resp.Diagnostics.AddError("Deleting the Keep API key failed", err.Error())
	}
}

// ImportState takes the key's name (its reference id, as GET /settings/apikeys
// lists it) and checks that the key is listed. Read then fills the role and,
// when Keep lists it, the secret.
func (r *apiKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	name := strings.TrimSpace(req.ID)
	if name == "" || strings.Contains(name, " ") {
		resp.Diagnostics.AddError("Invalid import id",
			"The import id is the name of the API key (its reference_id in GET /settings/apikeys; it has no spaces), for example `terraform import keep_api_key.x hermes`.")
		return
	}
	if _, err := r.client.getAPIKey(ctx, name); err != nil {
		if errors.Is(err, errAPIKeyNotFound) {
			resp.Diagnostics.AddError("No such Keep API key",
				fmt.Sprintf("GET /settings/apikeys does not list an API key named %q. Keep lists the keys that are not deleted and not system keys "+
					"(the keys of KEEP_DEFAULT_API_KEYS, such as the one the provider authenticates with, are not listed and cannot be imported), "+
					"and a key with a role other than admin only sees the keys it created itself.", name))
			return
		}
		resp.Diagnostics.AddError("Reading the Keep API key failed", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
}
