package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func ptr(s string) *string { return &s }

func configure(t *testing.T, endpoint, key *string) provider.ConfigureResponse {
	t.Helper()
	ctx := context.Background()
	p := &keepProvider{version: "test"}
	var sresp provider.SchemaResponse
	p.Schema(ctx, provider.SchemaRequest{}, &sresp)
	val := func(s *string) tftypes.Value {
		if s == nil {
			return tftypes.NewValue(tftypes.String, nil)
		}
		return tftypes.NewValue(tftypes.String, *s)
	}
	cfg := tfsdk.Config{
		Schema: sresp.Schema,
		Raw: tftypes.NewValue(sresp.Schema.Type().TerraformType(ctx).(tftypes.Object), map[string]tftypes.Value{
			"endpoint": val(endpoint), "api_key": val(key),
		}),
	}
	var resp provider.ConfigureResponse
	p.Configure(ctx, provider.ConfigureRequest{Config: cfg}, &resp)
	return resp
}

func diagText(resp provider.ConfigureResponse) string {
	var parts []string
	for _, d := range resp.Diagnostics {
		parts = append(parts, d.Summary()+": "+d.Detail())
	}
	return strings.Join(parts, "\n")
}

func TestProviderSchemaMarksTheKeySensitive(t *testing.T) {
	var sresp provider.SchemaResponse
	(&keepProvider{}).Schema(context.Background(), provider.SchemaRequest{}, &sresp)
	if diags := sresp.Schema.ValidateImplementation(context.Background()); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	if len(sresp.Schema.Attributes) != 2 {
		t.Errorf("the provider block has %d attributes, want endpoint and api_key", len(sresp.Schema.Attributes))
	}
	for name, a := range sresp.Schema.Attributes {
		if want := name == "api_key"; a.IsSensitive() != want {
			t.Errorf("%s: sensitive = %v, want %v", name, a.IsSensitive(), want)
		}
		if !a.IsOptional() {
			t.Errorf("%s must be optional (the environment can supply it)", name)
		}
	}
}

// No attribute of the resource holds the key, so it cannot reach the state.
func TestResourceSchemaHasNoKeyAttribute(t *testing.T) {
	h := newHarness(t, context.Background(), newFakeKeep(t).client())
	for name := range h.schema.Attributes {
		if strings.Contains(name, "key") || strings.Contains(name, "secret") || strings.Contains(name, "token") {
			t.Errorf("attribute %q could hold a secret", name)
		}
	}
}

func TestConfigureFromAttributes(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envAPIKey, "")
	resp := configure(t, ptr("https://keep.example.com/"), ptr(" "+testKey+"\n"))
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp))
	}
	c, ok := resp.ResourceData.(*apiClient)
	if !ok {
		t.Fatalf("ResourceData is %T, want *apiClient", resp.ResourceData)
	}
	eq(t, "base URL", c.base, "https://keep.example.com")
	eq(t, "key (whitespace trimmed)", c.key, testKey)
}

func TestConfigureFromEnvironment(t *testing.T) {
	t.Setenv(envEndpoint, "https://keep.example.com")
	t.Setenv(envAPIKey, testKey)
	resp := configure(t, nil, nil)
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp))
	}
	c := resp.ResourceData.(*apiClient)
	eq(t, "base URL from "+envEndpoint, c.base, "https://keep.example.com")
	eq(t, "key from "+envAPIKey, c.key, testKey)

	// An attribute wins over the environment.
	resp = configure(t, ptr("http://127.0.0.1:1"), ptr("attr-"+testKey))
	c = resp.ResourceData.(*apiClient)
	eq(t, "base URL from the attribute", c.base, "http://127.0.0.1:1")
	eq(t, "key from the attribute", c.key, "attr-"+testKey)
}

func TestConfigureReportsWhatIsMissing(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envAPIKey, "")

	if text := diagText(configure(t, nil, ptr(testKey))); !strings.Contains(text, envEndpoint) {
		t.Errorf("no endpoint: the diagnostic does not name %s: %s", envEndpoint, text)
	}
	if text := diagText(configure(t, ptr("https://keep.example.com"), nil)); !strings.Contains(text, envAPIKey) {
		t.Errorf("no key: the diagnostic does not name %s: %s", envAPIKey, text)
	}
	resp := configure(t, ptr("https://keep.example.com"), ptr("  "))
	if !resp.Diagnostics.HasError() {
		t.Error("a blank key must be an error")
	}
	if resp.ResourceData != nil {
		t.Error("a failed configuration must not hand out a client")
	}
}

func TestConfigureRefusesABadEndpointWithoutLeakingTheKey(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envAPIKey, "")
	for _, endpoint := range []string{
		"keep.example.com",
		"ftp://keep.example.com",
		"https://",
		"https://user:" + testKey + "@keep.example.com",
		"https://keep.example.com/?key=" + testKey,
	} {
		resp := configure(t, ptr(endpoint), ptr(testKey))
		if !resp.Diagnostics.HasError() {
			t.Errorf("endpoint %q must be refused", endpoint)
			continue
		}
		if text := diagText(resp); strings.Contains(text, testKey) {
			t.Errorf("the diagnostic for %q contains the key: %s", endpoint, text)
		}
	}
}

func TestAPIURL(t *testing.T) {
	for _, tc := range [][2]string{
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"https://keep.example.com/", "https://keep.example.com"},
		{" https://keep.example.com/api/ ", "https://keep.example.com/api"},
	} {
		got, err := apiURL(tc[0])
		if err != nil || got != tc[1] {
			t.Errorf("apiURL(%q) = %q, %v; want %q", tc[0], got, err, tc[1])
		}
	}
}

// A client made by the provider really sends the key as X-API-KEY: a resource
// configured from it works against the stub, which checks the header.
func TestConfiguredClientAuthenticates(t *testing.T) {
	f := newFakeKeep(t)
	t.Setenv(envEndpoint, f.srv.URL)
	t.Setenv(envAPIKey, testKey)
	resp := configure(t, nil, nil)
	if resp.Diagnostics.HasError() {
		t.Fatal(diagText(resp))
	}
	h := newHarness(t, context.Background(), resp.ResourceData.(*apiClient))
	st := h.mustCreate(h.plan("a", nil))
	if f.find(h.attr(st, "id").(string)) == nil {
		t.Error("the rule was not created")
	}
	for i, hd := range f.headers {
		if got := hd.Get("X-API-KEY"); got != testKey {
			t.Errorf("request %s: X-API-KEY = %q", f.requests[i], got)
		}
	}

	bad := configure(t, ptr(f.srv.URL), ptr("not-"+testKey))
	hBad := newHarness(t, context.Background(), bad.ResourceData.(*apiClient))
	_, errs := hBad.create(hBad.plan("b", nil))
	if !strings.Contains(errs, "401") || !strings.Contains(errs, "api_key") {
		t.Errorf("a wrong key must give a 401 with a hint: %s", errs)
	}
	if len(f.rules) != 1 {
		t.Error("an unauthorized request created a rule")
	}
}
