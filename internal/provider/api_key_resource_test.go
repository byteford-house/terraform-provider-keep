package provider

import (
	"bytes"
	"context"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

// tfSim drives the provider through the protocol Terraform speaks (validate,
// plan, apply, read, import) against a fakeKeep, without a terraform binary.
// That is what shows what a plan would say: a replace or an in-place update,
// a secret that is unknown or kept, an empty plan.
type tfSim struct {
	t   *testing.T
	ctx context.Context
	srv tfprotov6.ProviderServer
	typ tftypes.Object
}

const apiKeyType = "keep_api_key"

func newTFSim(t *testing.T, f *fakeKeep) *tfSim {
	t.Helper()
	ctx := context.Background()
	srv := providerserver.NewProtocol6(&keepProvider{version: "test", httpClient: f.srv.Client()})()

	schemas, err := srv.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	must(t, err)
	for _, d := range schemas.Diagnostics {
		t.Fatalf("provider schema: %s: %s", d.Summary, d.Detail)
	}
	rs, ok := schemas.ResourceSchemas[apiKeyType]
	if !ok {
		t.Fatalf("the provider has no resource %s", apiKeyType)
	}

	provType := schemas.Provider.ValueType().(tftypes.Object)
	cfg := tftypes.NewValue(provType, map[string]tftypes.Value{
		"endpoint": tftypes.NewValue(tftypes.String, f.srv.URL),
		"api_key":  tftypes.NewValue(tftypes.String, testKey),
	})
	dv, err := tfprotov6.NewDynamicValue(provType, cfg)
	must(t, err)
	conf, err := srv.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &dv})
	must(t, err)
	for _, d := range conf.Diagnostics {
		t.Fatalf("configure: %s: %s", d.Summary, d.Detail)
	}
	return &tfSim{t: t, ctx: ctx, srv: srv, typ: rs.ValueType().(tftypes.Object)}
}

func (s *tfSim) dyn(v tftypes.Value) *tfprotov6.DynamicValue {
	s.t.Helper()
	dv, err := tfprotov6.NewDynamicValue(s.typ, v)
	must(s.t, err)
	return &dv
}

func (s *tfSim) undyn(dv *tfprotov6.DynamicValue) tftypes.Value {
	s.t.Helper()
	v, err := dv.Unmarshal(s.typ)
	must(s.t, err)
	return v
}

func (s *tfSim) null() tftypes.Value { return tftypes.NewValue(s.typ, nil) }

// config is the configuration of a keep_api_key block; version is nil or an int64.
func (s *tfSim) config(name, role string, version any) tftypes.Value {
	return tftypes.NewValue(s.typ, map[string]tftypes.Value{
		"id":                 tftypes.NewValue(tftypes.String, nil),
		"name":               tftypes.NewValue(tftypes.String, name),
		"role":               tftypes.NewValue(tftypes.String, role),
		"secret":             tftypes.NewValue(tftypes.String, nil),
		"regenerate_version": tftypes.NewValue(tftypes.Number, version),
	})
}

func (s *tfSim) attrs(v tftypes.Value) map[string]tftypes.Value {
	s.t.Helper()
	var m map[string]tftypes.Value
	must(s.t, v.As(&m))
	return m
}

// str is the string attribute of a state, or "" when it is null or unknown.
func (s *tfSim) str(v tftypes.Value, name string) string {
	s.t.Helper()
	a := s.attrs(v)[name]
	if !a.IsKnown() || a.IsNull() {
		return ""
	}
	var out string
	must(s.t, a.As(&out))
	return out
}

// num is the regenerate_version of a state, or -1 when it is null.
func (s *tfSim) num(v tftypes.Value, name string) int64 {
	s.t.Helper()
	a := s.attrs(v)[name]
	if !a.IsKnown() || a.IsNull() {
		return -1
	}
	var out big.Float
	must(s.t, a.As(&out))
	n, _ := out.Int64()
	return n
}

func diagsText(ds []*tfprotov6.Diagnostic) string {
	var parts []string
	for _, d := range ds {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			parts = append(parts, d.Summary+": "+d.Detail)
		}
	}
	return strings.Join(parts, "; ")
}

// validate is the plan-time check of a configuration: the errors, as text.
func (s *tfSim) validate(config tftypes.Value) string {
	s.t.Helper()
	resp, err := s.srv.ValidateResourceConfig(s.ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: apiKeyType, Config: s.dyn(config)})
	must(s.t, err)
	return diagsText(resp.Diagnostics)
}

// planResult is what Terraform would show for one resource.
type planResult struct {
	planned tftypes.Value
	replace []string // the attributes whose change replaces the resource
	errs    string
}

// proposed is what Terraform hands the provider as the proposed new state:
// the configured values, and the prior values of the computed attributes.
func (s *tfSim) proposed(prior, config tftypes.Value) tftypes.Value {
	out := s.attrs(config)
	if !prior.IsNull() {
		p := s.attrs(prior)
		for _, computed := range []string{"id", "secret"} {
			if out[computed].IsNull() {
				out[computed] = p[computed]
			}
		}
	}
	return tftypes.NewValue(s.typ, out)
}

func (s *tfSim) plan(prior, config tftypes.Value) planResult {
	s.t.Helper()
	resp, err := s.srv.PlanResourceChange(s.ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName: apiKeyType, PriorState: s.dyn(prior), ProposedNewState: s.dyn(s.proposed(prior, config)), Config: s.dyn(config),
	})
	must(s.t, err)
	res := planResult{errs: diagsText(resp.Diagnostics)}
	if res.errs != "" {
		return res
	}
	res.planned = s.undyn(resp.PlannedState)
	for _, p := range resp.RequiresReplace {
		res.replace = append(res.replace, p.String())
	}
	return res
}

// isEmptyPlan is true when Terraform would report "no changes".
func (s *tfSim) isEmptyPlan(prior, config tftypes.Value) bool {
	s.t.Helper()
	p := s.plan(prior, config)
	if p.errs != "" {
		s.t.Fatalf("plan: %s", p.errs)
	}
	return p.planned.Equal(prior) && len(p.replace) == 0
}

// applyPlanned applies a planned state and checks what Terraform checks of the
// result: every value that was known in the plan is the same after the apply,
// and nothing is unknown.
func (s *tfSim) applyPlanned(prior, planned, config tftypes.Value) (tftypes.Value, string) {
	s.t.Helper()
	resp, err := s.srv.ApplyResourceChange(s.ctx, &tfprotov6.ApplyResourceChangeRequest{
		TypeName: apiKeyType, PriorState: s.dyn(prior), PlannedState: s.dyn(planned), Config: s.dyn(config),
	})
	must(s.t, err)
	if errs := diagsText(resp.Diagnostics); errs != "" {
		return s.null(), errs
	}
	got := s.undyn(resp.NewState)
	if planned.IsNull() {
		return got, ""
	}
	want, have := s.attrs(planned), s.attrs(got)
	for name, w := range want {
		if !have[name].IsFullyKnown() {
			s.t.Errorf("%s is unknown after apply", name)
		}
		if w.IsFullyKnown() && !w.Equal(have[name]) {
			s.t.Errorf("Provider produced inconsistent result after apply: %s was planned as %s and is %s", name, w, have[name])
		}
	}
	return got, ""
}

// up is plan and apply of a configuration on a prior state (null to create).
func (s *tfSim) up(prior, config tftypes.Value) (tftypes.Value, string) {
	s.t.Helper()
	p := s.plan(prior, config)
	if p.errs != "" {
		return s.null(), p.errs
	}
	return s.applyPlanned(prior, p.planned, config)
}

func (s *tfSim) mustUp(prior, config tftypes.Value) tftypes.Value {
	s.t.Helper()
	st, errs := s.up(prior, config)
	if errs != "" {
		s.t.Fatalf("apply: %s", errs)
	}
	return st
}

func (s *tfSim) read(state tftypes.Value) (tftypes.Value, string) {
	s.t.Helper()
	resp, err := s.srv.ReadResource(s.ctx, &tfprotov6.ReadResourceRequest{TypeName: apiKeyType, CurrentState: s.dyn(state)})
	must(s.t, err)
	if errs := diagsText(resp.Diagnostics); errs != "" {
		return s.null(), errs
	}
	return s.undyn(resp.NewState), ""
}

func (s *tfSim) mustRead(state tftypes.Value) tftypes.Value {
	s.t.Helper()
	st, errs := s.read(state)
	if errs != "" {
		s.t.Fatalf("read: %s", errs)
	}
	return st
}

// destroy is plan and apply of the removal of a resource.
func (s *tfSim) destroy(state tftypes.Value) string {
	s.t.Helper()
	resp, err := s.srv.PlanResourceChange(s.ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName: apiKeyType, PriorState: s.dyn(state), ProposedNewState: s.dyn(s.null()), Config: s.dyn(s.null()),
	})
	must(s.t, err)
	if errs := diagsText(resp.Diagnostics); errs != "" {
		return errs
	}
	_, errs := s.applyPlanned(state, s.null(), s.null())
	return errs
}

// importByName is terraform import: ImportResourceState, then the Read that
// follows it.
func (s *tfSim) importByName(id string) (tftypes.Value, string) {
	s.t.Helper()
	resp, err := s.srv.ImportResourceState(s.ctx, &tfprotov6.ImportResourceStateRequest{TypeName: apiKeyType, ID: id})
	must(s.t, err)
	if errs := diagsText(resp.Diagnostics); errs != "" {
		return s.null(), errs
	}
	if len(resp.ImportedResources) != 1 {
		s.t.Fatalf("import returned %d resources, want 1", len(resp.ImportedResources))
	}
	return s.read(s.undyn(resp.ImportedResources[0].State))
}

func hasReplace(paths []string, attr string) bool {
	for _, p := range paths {
		if strings.Contains(p, `"`+attr+`"`) {
			return true
		}
	}
	return false
}

func TestApiKeySchema(t *testing.T) {
	h := newHarnessFor(t, context.Background(), newFakeKeep(t).client(), NewAPIKeyResource())
	if diags := h.schema.ValidateImplementation(context.Background()); diags.HasError() {
		t.Fatalf("invalid schema: %v", diags)
	}
	want := map[string]struct{ required, optional, computed, sensitive bool }{
		"name":               {required: true},
		"role":               {required: true},
		"id":                 {computed: true},
		"secret":             {computed: true, sensitive: true},
		"regenerate_version": {optional: true},
	}
	if len(h.schema.Attributes) != len(want) {
		t.Errorf("the resource has %d attributes, want %d", len(h.schema.Attributes), len(want))
	}
	for name, w := range want {
		a, ok := h.schema.Attributes[name]
		if !ok {
			t.Errorf("no attribute %q", name)
			continue
		}
		got := struct{ required, optional, computed, sensitive bool }{a.IsRequired(), a.IsOptional(), a.IsComputed(), a.IsSensitive()}
		if got != w {
			t.Errorf("%s: required/optional/computed/sensitive = %v, want %v", name, got, w)
		}
	}
}

// Create stores the secret Keep answers and the id, and sends what the route reads.
func TestApiKeyCreateStoresSecretAndID(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)

	st := s.mustUp(s.null(), s.config("hermes", "noc", nil))

	sameJSON(t, "POST body", f.lastBody(), map[string]any{"name": "hermes", "role": "noc"})
	eq(t, "POST /settings/apikey sent", f.count("POST /settings/apikey"), 1)
	eq(t, "X-API-KEY header", f.headers[0].Get("X-API-KEY"), testKey)

	eq(t, "id", s.str(st, "id"), "hermes")
	eq(t, "name", s.str(st, "name"), "hermes")
	eq(t, "role", s.str(st, "role"), "noc")
	secret := s.str(st, "secret")
	if secret == "" {
		t.Fatal("the secret is empty")
	}
	k := f.storedAPIKey("hermes")
	if k == nil {
		t.Fatal("the key is not on the server")
	}
	eq(t, "secret is the one Keep returned", secret, k.Secret)
	eq(t, "role on the server", k.Role, "noc")
	if s.num(st, "regenerate_version") != -1 {
		t.Error("regenerate_version was not configured and must stay null")
	}
}

// A Read after create keeps the secret, and the next plan is empty. The list
// answer is not allowed to replace the state's secret.
func TestApiKeyReadKeepsTheSecretAndThePlanIsEmpty(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	cfg := s.config("grafana", "webhook", nil)
	st := s.mustUp(s.null(), cfg)

	f.reset()
	read := s.mustRead(st)
	if !read.Equal(st) {
		t.Errorf("Read changed the state:\n before %s\n after  %s", st, read)
	}
	eq(t, "requests of a Read", strings.Join(f.requests, ","), "GET /settings/apikeys")
	if !s.isEmptyPlan(read, cfg) {
		t.Error("the second plan is not empty")
	}

	// The key was regenerated behind Terraform's back (the list carries the
	// other secret): Read still keeps the state's secret, as designed.
	f.mu.Lock()
	f.apiKey("grafana").Secret = "regenerated-elsewhere"
	f.mu.Unlock()
	again := s.mustRead(st)
	eq(t, "secret after a Read with another secret in the list", s.str(again, "secret"), s.str(st, "secret"))

	// The version of the configuration is part of the plan too.
	cfg1 := s.config("grafana", "webhook", int64(1))
	st1 := s.mustUp(read, cfg1)
	if !s.isEmptyPlan(s.mustRead(st1), cfg1) {
		t.Error("the plan after a regenerate is not empty")
	}
}

// A new regenerate_version is an in-place update: no replace, PUT with the id,
// a new secret in the state, the same id.
func TestApiKeyRegenerateVersionUpdatesInPlace(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	st := s.mustUp(s.null(), s.config("hermes", "noc", int64(1)))
	old := s.str(st, "secret")

	next := s.config("hermes", "noc", int64(2))
	p := s.plan(st, next)
	if p.errs != "" {
		t.Fatal(p.errs)
	}
	if len(p.replace) != 0 {
		t.Errorf("a new regenerate_version plans a replace of %v, want an in-place update", p.replace)
	}
	if p.planned.Equal(st) {
		t.Fatal("a new regenerate_version plans no change")
	}
	if s.attrs(p.planned)["secret"].IsKnown() {
		t.Error("the secret must be unknown in the plan: Keep returns a new one")
	}
	eq(t, "id in the plan", s.str(p.planned, "id"), "hermes")

	f.reset()
	got, errs := s.applyPlanned(st, p.planned, next)
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "requests of the update", strings.Join(f.requests, ","), "PUT /settings/apikey")
	sameJSON(t, "PUT body", f.lastBody(), map[string]any{"apiKeyId": "hermes"})

	fresh := s.str(got, "secret")
	if fresh == "" || fresh == old {
		t.Errorf("secret after regenerate = %q, want a non-empty one that differs from %q", fresh, old)
	}
	eq(t, "secret is the one Keep returned", fresh, f.storedAPIKey("hermes").Secret)
	eq(t, "id after regenerate", s.str(got, "id"), "hermes")
	eq(t, "regenerate_version", s.num(got, "regenerate_version"), int64(2))
	if !s.isEmptyPlan(s.mustRead(got), next) {
		t.Error("the plan after the regenerate is not empty")
	}
}

// What else changes the version: setting it on a key that had none rotates the
// secret, removing it does not, and an unchanged one does not either.
func TestApiKeyRegenerateVersionSetRemovedUnchanged(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	st := s.mustUp(s.null(), s.config("k", "admin", nil))
	first := s.str(st, "secret")

	f.reset()
	withV := s.mustUp(st, s.config("k", "admin", int64(7)))
	eq(t, "PUT when the version is set", f.count("PUT /settings/apikey"), 1)
	second := s.str(withV, "secret")
	if second == first {
		t.Error("setting regenerate_version on an existing key kept the secret")
	}

	f.reset()
	same := s.mustUp(withV, s.config("k", "admin", int64(7)))
	eq(t, "PUT when the version is unchanged", f.count("PUT /settings/apikey"), 0)
	eq(t, "secret when unchanged", s.str(same, "secret"), second)

	f.reset()
	removed := s.mustUp(withV, s.config("k", "admin", nil))
	eq(t, "PUT when the version is removed", f.count("PUT /settings/apikey"), 0)
	eq(t, "secret when removed", s.str(removed, "secret"), second)
	if s.num(removed, "regenerate_version") != -1 {
		t.Error("the removed version is still in the state")
	}
}

func TestApiKeyNameOrRoleChangeReplaces(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	st := s.mustUp(s.null(), s.config("hermes", "noc", nil))

	p := s.plan(st, s.config("hermes-2", "noc", nil))
	if p.errs != "" {
		t.Fatal(p.errs)
	}
	if !hasReplace(p.replace, "name") {
		t.Errorf("a name change must plan a replace, RequiresReplace = %v", p.replace)
	}

	p = s.plan(st, s.config("hermes", "admin", nil))
	if p.errs != "" {
		t.Fatal(p.errs)
	}
	if !hasReplace(p.replace, "role") {
		t.Errorf("a role change must plan a replace, RequiresReplace = %v", p.replace)
	}

	p = s.plan(st, s.config("hermes", "noc", int64(2)))
	if len(p.replace) != 0 {
		t.Errorf("regenerate_version must not replace: %v", p.replace)
	}
}

func TestApiKeyDelete(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	a := s.mustUp(s.null(), s.config("a", "noc", nil))
	s.mustUp(s.null(), s.config("b", "noc", nil))

	f.reset()
	if errs := s.destroy(a); errs != "" {
		t.Fatal(errs)
	}
	eq(t, "requests of the destroy", strings.Join(f.requests, ","), "DELETE /settings/apikey/a")
	eq(t, "keys GET /settings/apikeys lists", strings.Join(f.listedAPIKeys(), ","), "b")
	if k := f.storedAPIKey("a"); k == nil || !k.Deleted {
		t.Error("Keep flags the key as deleted (soft delete); the fake must show it")
	}

	// Already gone (404): destroy still succeeds.
	if errs := s.destroy(a); errs != "" {
		t.Errorf("deleting a key that is gone must not fail: %s", errs)
	}
	if f.count("DELETE /settings/apikey/a") != 2 {
		t.Errorf("requests = %v, want the second DELETE to have been sent", f.requests)
	}
	// A key that Keep has no row for at all is a 404 too.
	f.mu.Lock()
	f.apiKeys = nil
	f.mu.Unlock()
	if errs := s.destroy(a); errs != "" {
		t.Errorf("deleting a key Keep does not know must not fail: %s", errs)
	}
}

// A key that the list does not have any more (deleted in the UI) leaves the state.
func TestApiKeyMissingFromTheListLeavesTheState(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	a := s.mustUp(s.null(), s.config("a", "noc", nil))
	b := s.mustUp(s.null(), s.config("b", "noc", nil))

	f.mu.Lock()
	f.apiKey("a").Deleted = true
	f.mu.Unlock()

	gone, errs := s.read(a)
	if errs != "" {
		t.Fatal(errs)
	}
	if !gone.IsNull() {
		t.Errorf("state after a Read of a key that is not listed = %s, want null (removed)", gone)
	}
	if still := s.mustRead(b); still.IsNull() {
		t.Error("a key that is listed was removed")
	}

	// The next plan creates it again; its name is taken, which Keep says.
	_, errs = s.up(s.null(), s.config("a", "noc", nil))
	if !strings.Contains(errs, "API key already exists") {
		t.Errorf("creating a key with the name of a deleted one: %q, want Keep's \"API key already exists\"", errs)
	}

	// An update of a key that Keep has no row for says it is gone.
	f.mu.Lock()
	f.apiKeys = nil
	f.mu.Unlock()
	if _, errs := s.up(b, s.config("b", "noc", int64(1))); !strings.Contains(errs, "is gone") {
		t.Errorf("regenerate of an unknown key: %q, want an error that says it is gone", errs)
	}
}

func TestApiKeyImportByName(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	created := s.mustUp(s.null(), s.config("hermes", "noc", nil))
	other := s.mustUp(s.null(), s.config("grafana", "webhook", nil))
	f.seedSystemKey("keep-config", "admin")

	imported, errs := s.importByName(" hermes ")
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "id", s.str(imported, "id"), "hermes")
	eq(t, "name", s.str(imported, "name"), "hermes")
	eq(t, "role", s.str(imported, "role"), "noc")
	// The list carries the secret in this fork, so an import needs no taint.
	eq(t, "secret from the list", s.str(imported, "secret"), s.str(created, "secret"))
	if !imported.Equal(created) {
		t.Errorf("imported state differs from the created one:\ncreated:  %s\nimported: %s", created, imported)
	}
	if !s.isEmptyPlan(imported, s.config("hermes", "noc", nil)) {
		t.Error("the plan after an import is not empty")
	}
	if s.str(other, "id") != "grafana" {
		t.Fatal("setup")
	}

	for _, tc := range []struct{ id, want string }{
		{"nobody", "No such Keep API key"},
		{"keep-config", "No such Keep API key"}, // a system key is not listed
		{"", "Invalid import id"},
		{"   ", "Invalid import id"},
		{"with space", "Invalid import id"},
	} {
		if _, errs := s.importByName(tc.id); !strings.Contains(errs, tc.want) {
			t.Errorf("import %q: %q, want an error with %q", tc.id, errs, tc.want)
		}
	}
	// The error names what the user can do.
	_, errs = s.importByName("keep-config")
	if !strings.Contains(errs, "KEEP_DEFAULT_API_KEYS") {
		t.Errorf("the error for a key that is not listed does not explain system keys: %s", errs)
	}

	// A Keep that does not list the secrets: the import works, the secret stays unknown (null).
	f.mu.Lock()
	f.hideSecrets = true
	f.mu.Unlock()
	noSecret, errs := s.importByName("hermes")
	if errs != "" {
		t.Fatal(errs)
	}
	eq(t, "secret when the list has none", s.str(noSecret, "secret"), "")
	eq(t, "role when the list has none", s.str(noSecret, "role"), "noc")
	// regenerate_version brings it: the update stores the new secret.
	fixed := s.mustUp(noSecret, s.config("hermes", "noc", int64(1)))
	if s.str(fixed, "secret") == "" {
		t.Error("regenerate_version did not fill the secret of an imported key")
	}
}

// The plan-time checks: spaces in the name (Keep would store another name),
// an empty name, and a role that Keep does not have.
func TestApiKeyConfigValidation(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)

	for _, role := range []string{"admin", "noc", "webhook", "workflowrunner"} {
		if errs := s.validate(s.config("ok-name_1", role, nil)); errs != "" {
			t.Errorf("role %q is refused: %s", role, errs)
		}
	}
	for _, tc := range []struct{ name, role, want string }{
		{"my key", "noc", "spaces"},
		{" lead", "noc", "spaces"},
		{"trail ", "noc", "spaces"},
		{"", "noc", "length"},
		{"hermes", "root", "role"},
		{"hermes", "", "role"},
		{"hermes", "Admin", "role"},
	} {
		errs := s.validate(s.config(tc.name, tc.role, nil))
		if errs == "" {
			t.Errorf("name %q, role %q must be refused at plan time", tc.name, tc.role)
		} else if !strings.Contains(strings.ToLower(errs), tc.want) {
			t.Errorf("name %q, role %q: %q does not mention %q", tc.name, tc.role, errs, tc.want)
		}
	}
	if len(f.requests) != 0 {
		t.Errorf("validation called Keep: %v", f.requests)
	}

	// What Keep would do with a space, so that the check is needed: it stores
	// another name than the configured one.
	h := newHarnessFor(t, context.Background(), f.client(), NewAPIKeyResource())
	spaced, errs := h.create(h.object(map[string]any{"id": unknown, "name": "my key", "role": "noc", "secret": unknown}))
	if errs != "" {
		t.Fatal(errs)
	}
	if id := h.attr(spaced, "id"); id == h.attr(spaced, "name") {
		t.Errorf("the fake no longer shows that Keep strips the spaces (id %v)", id)
	}
}

// Keep keeps a deleted key's row: the name cannot be used again. Rotating
// with regenerate_version works, a replace (role change) fails on the create.
func TestApiKeyDeletedNameCannotBeReused(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	st := s.mustUp(s.null(), s.config("hermes", "noc", nil))

	// Rotation is the way.
	rotated := s.mustUp(st, s.config("hermes", "noc", int64(1)))
	if s.str(rotated, "secret") == s.str(st, "secret") {
		t.Error("regenerate_version did not rotate")
	}

	// A role change replaces: the destroy works, the create is refused by Keep and its text is shown.
	want := s.config("hermes", "admin", nil)
	p := s.plan(rotated, want)
	if !hasReplace(p.replace, "role") {
		t.Fatalf("a role change must replace: %v", p.replace)
	}
	if errs := s.destroy(rotated); errs != "" {
		t.Fatal(errs)
	}
	_, errs := s.up(s.null(), want)
	for _, part := range []string{"HTTP 400", "API key already exists", "regenerate_version", "another name"} {
		if !strings.Contains(errs, part) {
			t.Errorf("the error of a create with a deleted name lacks %q: %s", part, errs)
		}
	}
	eq(t, "keys listed after the failed replace", len(f.listedAPIKeys()), 0)

	// A new name works.
	if _, errs := s.up(s.null(), s.config("hermes-admin", "admin", nil)); errs != "" {
		t.Errorf("a new name: %s", errs)
	}

	// The key of KEEP_DEFAULT_API_KEYS (a system key, not listed) cannot be created over either.
	f.seedSystemKey("keep-config", "admin")
	if _, errs := s.up(s.null(), s.config("keep-config", "admin", nil)); !strings.Contains(errs, "already exists") {
		t.Errorf("creating a key with a system key's name: %q, want \"already exists\"", errs)
	}
}

func TestApiKeyErrorsAreReported(t *testing.T) {
	f := newFakeKeep(t)
	s := newTFSim(t, f)
	st := s.mustUp(s.null(), s.config("a", "noc", nil))

	// The noc role: reads work, writes are a 403 that names the admin role.
	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	s.mustRead(st)
	for what, errs := range map[string]string{
		"create":     second(s.up(s.null(), s.config("b", "noc", nil))),
		"regenerate": second(s.up(st, s.config("a", "noc", int64(1)))),
		"delete":     s.destroy(st),
	} {
		if !strings.Contains(errs, "403") || !strings.Contains(errs, "admin") {
			t.Errorf("%s with a read-only key: %q, want a 403 that names the admin role", what, errs)
		}
	}
	eq(t, "keys on the server", len(f.listedAPIKeys()), 1)
}

func second(_ tftypes.Value, s string) string { return s }

// A 401 is an error, not a key that is gone.
func TestApiKeyA401IsAnErrorNotAGoneKey(t *testing.T) {
	f := newFakeKeep(t)
	good := newHarnessFor(t, context.Background(), f.client(), NewAPIKeyResource())
	st := good.mustCreate(keyPlan(good, "a", "noc", nil))

	bad := newHarnessFor(t, context.Background(), newAPIClient(f.srv.Client(), f.srv.URL, "wrong-"+testKey), NewAPIKeyResource())
	if _, errs := bad.create(keyPlan(bad, "b", "noc", nil)); !strings.Contains(errs, "401") {
		t.Errorf("create with a wrong key: %q, want a 401", errs)
	}
	gone, errs := bad.read(st)
	if !strings.Contains(errs, "401") {
		t.Errorf("read with a wrong key: %q, want a 401", errs)
	}
	if gone.IsNull() {
		t.Error("a 401 must not remove the key from the state")
	}
	if errs := bad.delete(st); !strings.Contains(errs, "401") {
		t.Errorf("delete with a wrong key: %q, want a 401", errs)
	}
	if _, errs := bad.importState("a"); !strings.Contains(errs, "401") {
		t.Errorf("import with a wrong key: %q, want a 401", errs)
	}
	if got := f.listedAPIKeys(); len(got) != 1 {
		t.Errorf("keys on the server = %v, want one: a 401 changed something", got)
	}
}

// keyPlan is the plan of a new key: the computed attributes unknown.
func keyPlan(h *harness, name, role string, version any) tftypes.Value {
	attrs := map[string]any{"id": unknown, "name": name, "role": role, "secret": unknown}
	if version != nil {
		attrs["regenerate_version"] = version
	}
	return h.object(attrs)
}

// Neither the provider's key nor the secrets of the API keys reach a log line
// or an error text, also when the server echoes the key in an error body.
func TestApiKeySecretsReachNeitherLogsNorErrors(t *testing.T) {
	var logs bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &logs)

	f := newFakeKeep(t)
	good := newHarnessFor(t, ctx, f.client(), NewAPIKeyResource())
	st := good.mustCreate(keyPlan(good, "a", "noc", nil))
	old := good.attr(st, "secret").(string)
	// A regenerate with the right key: its new secret is one of the secrets to look for.
	st = good.mustUpdate(regeneratePlan(good, st, 1), st)
	fresh := good.attr(st, "secret").(string)
	good.mustRead(st)
	if old == fresh || old == "" {
		t.Fatalf("setup: secrets %q and %q", old, fresh)
	}

	f.hostile = true // every error body echoes the X-API-KEY it was sent
	wrong := "wrong-" + testKey
	h := newHarnessFor(t, ctx, newAPIClient(f.srv.Client(), f.srv.URL, wrong), NewAPIKeyResource())
	var all []string
	_, e := h.create(keyPlan(h, "b", "noc", nil))
	all = append(all, e)
	_, e = h.read(st)
	all = append(all, e)
	_, e = h.update(regeneratePlan(good, st, 2), st)
	all = append(all, e)
	all = append(all, h.delete(st))
	_, e = h.importState("a")
	all = append(all, e)

	// The right key but a 403 that echoes it, and a 400 for a name that is taken.
	f.mu.Lock()
	f.readOnly = true
	f.mu.Unlock()
	h2 := newHarnessFor(t, ctx, f.client(), NewAPIKeyResource())
	_, e = h2.create(keyPlan(h2, "c", "noc", nil))
	all = append(all, e)
	_, e = h2.update(regeneratePlan(good, st, 3), st)
	all = append(all, e)
	f.mu.Lock()
	f.readOnly = false
	f.mu.Unlock()
	_, e = h2.create(keyPlan(h2, "a", "noc", nil)) // taken: Keep's 400
	all = append(all, e)

	// A transport error.
	h3 := newHarnessFor(t, ctx, newAPIClient(f.srv.Client(), "http://127.0.0.1:1", testKey), NewAPIKeyResource())
	_, e = h3.create(keyPlan(h3, "d", "noc", nil))
	all = append(all, e)
	_, e = h3.update(regeneratePlan(good, st, 4), st)
	all = append(all, e)

	secrets := []string{testKey, wrong, old, fresh}
	for i, text := range all {
		if text == "" {
			t.Errorf("case %d produced no error text, so it proves nothing", i)
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("case %d: the error text contains a secret: %s", i, text)
			}
		}
	}
	if !strings.Contains(all[0], "[redacted]") {
		t.Errorf("the echoed key was not replaced by [redacted]: %s", all[0])
	}
	if !strings.Contains(all[len(all)-3], "API key already exists") {
		t.Errorf("Keep's 400 text is not in the error: %s", all[len(all)-3])
	}
	for _, route := range []string{"POST /settings/apikey", "PUT /settings/apikey", "GET /settings/apikeys"} {
		if !strings.Contains(logs.String(), strings.Fields(route)[1]) {
			t.Errorf("the test captured no log line of %s, so it proves nothing", route)
		}
	}
	if !strings.Contains(logs.String(), "Keep API request") {
		t.Fatalf("the test captured no provider log line, so it proves nothing: %q", logs.String())
	}
	for _, secret := range secrets {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log contains a secret:\n%s", logs.String())
		}
	}
}

// The client methods themselves: the routes and what they send.
func TestApiKeyClientRoutes(t *testing.T) {
	f := newFakeKeep(t)
	c := f.client()
	ctx := context.Background()

	k, err := c.createAPIKey(ctx, "a b", "webhook")
	must(t, err)
	eq(t, "reference_id (the server strips the space)", k.ReferenceID, "ab")
	if k.Secret == "" {
		t.Error("no secret from create")
	}
	if _, err := c.createAPIKey(ctx, "ab", "webhook"); !isStatus(err, http.StatusBadRequest) {
		t.Errorf("a name that is taken: %v, want HTTP 400", err)
	}
	if _, err := c.createAPIKey(ctx, "x", "root"); !isStatus(err, http.StatusBadRequest) {
		t.Errorf("an unknown role: %v, want HTTP 400", err)
	}
	if _, err := c.regenerateAPIKey(ctx, "nobody"); err != errAPIKeyNotFound {
		t.Errorf("regenerate of an unknown key: %v, want errAPIKeyNotFound", err)
	}
	if _, err := c.getAPIKey(ctx, "nobody"); err != errAPIKeyNotFound {
		t.Errorf("get of an unknown key: %v, want errAPIKeyNotFound", err)
	}
	if err := c.deleteAPIKey(ctx, "nobody"); err != errAPIKeyNotFound {
		t.Errorf("delete of an unknown key: %v, want errAPIKeyNotFound", err)
	}
	// An id with a slash is one path segment, not a route of its own.
	if err := c.deleteAPIKey(ctx, "a/b"); err == nil {
		t.Error("delete of a/b must not succeed")
	}
	must(t, c.deleteAPIKey(ctx, "ab"))
	if _, err := c.getAPIKey(ctx, "ab"); err != errAPIKeyNotFound {
		t.Errorf("get of a deleted key: %v, want errAPIKeyNotFound", err)
	}
}

// regeneratePlan is the plan of a new regenerate_version for the key in state,
// the secret unknown. (harness.planFrom writes into the state it is given.)
func regeneratePlan(h *harness, state tftypes.Value, version int64) tftypes.Value {
	m := map[string]tftypes.Value{}
	for k, v := range h.attrs(state) {
		m[k] = v
	}
	m["regenerate_version"] = tftypes.NewValue(tftypes.Number, version)
	m["secret"] = tftypes.NewValue(tftypes.String, unknown)
	return tftypes.NewValue(h.typ, m)
}
