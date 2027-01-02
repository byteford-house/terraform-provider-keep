package provider

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	envEndpoint = "KEEP_ENDPOINT"
	envAPIKey   = "KEEP_API_KEY"
)

var _ provider.Provider = &keepProvider{}

type keepProvider struct {
	version string
	// httpClient is replaceable in tests; nil means a default client.
	httpClient *http.Client
}

type providerModel struct {
	Endpoint types.String `tfsdk:"endpoint"`
	APIKey   types.String `tfsdk:"api_key"`
}

// New returns a provider factory for the given build version.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &keepProvider{version: version}
	}
}

func (p *keepProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "keep"
	resp.Version = p.version
}

func (p *keepProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manage the correlation rules, mapping rules, workflows and API keys of a Keep (keephq) alert management server through its API (`/rules`, `/mapping`, `/workflows` and `/settings/apikey`). Tested against Keep 0.55.0.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Description: "Base URL of the Keep API, for example `https://keep.example.com`, or `https://keep.example.com/v2` when a reverse proxy serves the API under a path; the routes are `<endpoint>/rules`, `<endpoint>/mapping` and `<endpoint>/workflows`. May also be set with the " + envEndpoint + " environment variable.",
				Optional:    true,
			},
			"api_key": schema.StringAttribute{
				Description: "A Keep API key, sent as the `X-API-KEY` header. Its role must allow writing rules, mapping rules and workflows: `admin` (the `noc` role is read-only). May also be set with the " + envAPIKey + " environment variable.",
				Optional:    true,
				Sensitive:   true,
			},
		},
	}
}

func (p *keepProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	endpoint := p.setting(resp, "endpoint", cfg.Endpoint, envEndpoint)
	// A key read from a file or a variable often ends in a newline, which
	// would make every request fail with an unreadable header error.
	key := strings.TrimSpace(p.setting(resp, "api_key", cfg.APIKey, envAPIKey))
	if resp.Diagnostics.HasError() {
		return
	}

	base, err := apiURL(endpoint)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Invalid Keep endpoint", err.Error())
		return
	}

	httpClient := p.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: requestTimeout}
	}

	// Only non-secret values are logged.
	tflog.Debug(ctx, "configured the Keep API client", map[string]any{"endpoint": base})
	c := newAPIClient(httpClient, base, key)
	resp.DataSourceData = c
	resp.ResourceData = c
}

// setting returns the configured value or the environment fallback and adds
// an attribute error when neither is usable. An unknown value is an error: the
// provider cannot authenticate before it is known.
func (p *keepProvider) setting(resp *provider.ConfigureResponse, name string, v types.String, env string) string {
	if v.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root(name), "Unknown Keep "+name,
			"The "+name+" is not known until apply, so the provider cannot connect. Set it to a static value or use the "+env+" environment variable.")
		return ""
	}
	val := v.ValueString()
	if v.IsNull() {
		val = os.Getenv(env)
	}
	if strings.TrimSpace(val) == "" {
		resp.Diagnostics.AddAttributeError(path.Root(name), "Missing Keep "+name,
			"Set the "+name+" attribute in the provider block or the "+env+" environment variable.")
	}
	return val
}

func (p *keepProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{NewCorrelationRuleResource, NewMappingRuleResource, NewWorkflowResource, NewAPIKeyResource}
}

func (p *keepProvider) DataSources(context.Context) []func() datasource.DataSource {
	return nil
}
