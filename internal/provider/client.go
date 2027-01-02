package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	requestTimeout = 30 * time.Second
	maxErrorLen    = 200
	maxBodyLen     = 4 << 20 // GET /rules returns every rule with its distribution

	contentJSON = "application/json"
	contentYAML = "application/x-yaml" // the body of the workflow routes is the raw document

	// headerAPIKey is the header Keep reads an API key from
	// (keep/identitymanager/authverifierbase.py, APIKeyHeader).
	headerAPIKey = "X-API-KEY"

	// Keep mounts these routers at the root of its API (keep/api/api.py:
	// include_router(..., prefix="/rules" | "/mapping" | "/workflows")). There
	// is no version prefix: a deployment that serves the API under a path (for
	// example /v2 behind a reverse proxy) puts that path in the endpoint.
	routeRules     = "/rules"
	routeMapping   = "/mapping"
	routeWorkflows = "/workflows"

	// The API keys are under /settings (keep/api/routes/settings.py): one key
	// is /settings/apikey (POST creates, PUT regenerates, DELETE takes the id
	// as a path segment), the list is /settings/apikeys.
	routeAPIKey  = "/settings/apikey"
	routeAPIKeys = "/settings/apikeys"
)

// scrub removes the given secrets (and their JSON-escaped form, which is how a
// server that echoes a request would show them) from s. It is applied to
// everything that can reach a diagnostic or a log line.
func scrub(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, "[redacted]")
		if enc, err := json.Marshal(secret); err == nil && len(enc) > 2 {
			s = strings.ReplaceAll(s, string(enc[1:len(enc)-1]), "[redacted]")
		}
	}
	return s
}

func truncate(s string) string {
	if len(s) > maxErrorLen {
		return s[:maxErrorLen] + "..."
	}
	return s
}

// apiURL checks the configured endpoint (the base URL of Keep's API, path
// included when the API is served under one; the routes are <endpoint>/rules,
// <endpoint>/mapping and <endpoint>/workflows) and returns it without a
// trailing slash.
func apiURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "", errors.New("endpoint is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("endpoint must start with http:// or https://")
	}
	if u.Host == "" {
		return "", errors.New("endpoint has no host")
	}
	if u.User != nil {
		return "", errors.New("endpoint must not contain credentials; use the api_key attribute")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("endpoint must not contain a query or fragment")
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

// apiClient talks to the rules, mapping and workflows routes of Keep's API.
type apiClient struct {
	base string
	key  string
	hc   *http.Client
}

func newAPIClient(hc *http.Client, base, key string) *apiClient {
	c := *hc
	// A redirect (for example http to https at a proxy) would be followed as a
	// GET without the body and the key header dropped; report it instead.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &apiClient{base: base, key: key, hc: &c}
}

// apiError is an HTTP answer other than 2xx. Its text is already scrubbed.
type apiError struct {
	method string
	route  string
	status int
	msg    string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.method, e.route, e.msg)
}

func isStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == status
}

// describeStatus explains an HTTP status other than 2xx. The hints name the
// key role because that is the usual cause of a 401/403 on Keep.
func describeStatus(status int, body []byte) string {
	msg := fmt.Sprintf("HTTP %d", status)
	switch {
	case status == http.StatusUnauthorized:
		msg += " Unauthorized: Keep did not accept the api_key (wrong, revoked or not a Keep API key)"
	case status == http.StatusForbidden:
		msg += " Forbidden: the API key's role may not do this. Reading needs read access, creating, updating and deleting rules, mapping rules, workflows and API keys needs the admin role (the noc role is read-only)"
	case status >= 300 && status < 400:
		return msg + ": the endpoint redirects; use the URL it redirects to (for example https://) as the endpoint"
	}
	// What Keep says ({"detail": ...}); the caller scrubs it of the key.
	if text := strings.TrimSpace(string(body)); text != "" {
		msg += ": " + truncate(text)
	}
	return msg
}

// do sends one request. in (when not nil) is the JSON body; a 2xx answer is
// decoded into out (when not nil). Nothing that reaches an error or a log
// line holds the API key: errors are scrubbed, and only the method, the route
// and the status are logged, never a header or a body.
func (c *apiClient) do(ctx context.Context, method, route string, in, out any) error {
	if in == nil {
		return c.send(ctx, method, route, "", nil, out)
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("%s %s: encoding the request: %s", method, route, scrub(err.Error(), c.key))
	}
	return c.send(ctx, method, route, contentJSON, payload, out)
}

// send is do with a body that is already encoded: contentType is its media
// type, and empty when the request has no body.
func (c *apiClient) send(ctx context.Context, method, route, contentType string, payload []byte, out any) error {
	var body io.Reader
	if contentType != "" {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+route, body)
	if err != nil {
		return fmt.Errorf("%s %s: %s", method, route, scrub(err.Error(), c.key))
	}
	req.Header.Set(headerAPIKey, c.key)
	req.Header.Set("Accept", contentJSON)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	tflog.Debug(ctx, "Keep API request", map[string]any{"method": method, "route": route})
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %s", method, route, scrub(err.Error(), c.key))
	}
	defer resp.Body.Close()
	tflog.Debug(ctx, "Keep API response", map[string]any{"method": method, "route": route, "status": resp.StatusCode})

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyLen))
	if err != nil {
		return fmt.Errorf("%s %s: reading the answer: %s", method, route, scrub(err.Error(), c.key))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Scrub before describeStatus truncates: a key cut in two by the
		// truncation would no longer be recognised.
		return &apiError{method: method, route: route, status: resp.StatusCode,
			msg: scrub(describeStatus(resp.StatusCode, []byte(scrub(string(raw), c.key))), c.key)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: the answer is not the JSON of the Keep API (is the endpoint Keep's API URL?): %s",
			method, route, scrub(err.Error(), c.key))
	}
	return nil
}

// listRules is GET /rules: every rule of the tenant (Keep has no GET by id).
func (c *apiClient) listRules(ctx context.Context) ([]apiRule, error) {
	var rules []apiRule
	if err := c.do(ctx, http.MethodGet, routeRules, nil, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// errRuleNotFound is returned when the rule is not (or no longer) on the server.
var errRuleNotFound = errors.New("the rule does not exist")

// getRule finds the rule with the id in GET /rules. The ids are UUIDs and
// are compared case-insensitively.
func (c *apiClient) getRule(ctx context.Context, id string) (apiRule, error) {
	rules, err := c.listRules(ctx)
	if err != nil {
		return apiRule{}, err
	}
	for _, r := range rules {
		if strings.EqualFold(r.ID, id) {
			return r, nil
		}
	}
	return apiRule{}, errRuleNotFound
}

// createRule is POST /rules. The answer is the stored rule.
func (c *apiClient) createRule(ctx context.Context, dto ruleDTO) (apiRule, error) {
	var out apiRule
	if err := c.do(ctx, http.MethodPost, routeRules, dto, &out); err != nil {
		return apiRule{}, err
	}
	return out, nil
}

// updateRule is PUT /rules/{id}. A 404 is errRuleNotFound.
func (c *apiClient) updateRule(ctx context.Context, id string, dto ruleDTO) error {
	err := c.do(ctx, http.MethodPut, routeRules+"/"+url.PathEscape(id), dto, nil)
	if isStatus(err, http.StatusNotFound) {
		return errRuleNotFound
	}
	return err
}

// deleteRule is DELETE /rules/{id}. A 404 is errRuleNotFound.
func (c *apiClient) deleteRule(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, routeRules+"/"+url.PathEscape(id), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return errRuleNotFound
	}
	return err
}

// errMappingNotFound is returned when the mapping rule is not (or no longer) on the server.
var errMappingNotFound = errors.New("the mapping rule does not exist")

// mappingRoute is /mapping/{id}. The id is the integer Keep assigns.
func mappingRoute(id string) string { return routeMapping + "/" + url.PathEscape(id) }

// getMapping is GET /mapping/{id}. GET /mapping lists the rules without their
// rows (response_model_exclude=["rows"]), so the list cannot be used to read a
// csv rule back; the by-id route returns the rows. A 404 is errMappingNotFound.
func (c *apiClient) getMapping(ctx context.Context, id string) (apiMapping, error) {
	var out apiMapping
	err := c.do(ctx, http.MethodGet, mappingRoute(id), nil, &out)
	if isStatus(err, http.StatusNotFound) {
		return apiMapping{}, errMappingNotFound
	}
	return out, err
}

// createMapping is POST /mapping. The answer is the stored rule, without rows.
func (c *apiClient) createMapping(ctx context.Context, dto mappingDTO) (apiMapping, error) {
	var out apiMapping
	if err := c.do(ctx, http.MethodPost, routeMapping, dto, &out); err != nil {
		return apiMapping{}, err
	}
	return out, nil
}

// updateMapping is PUT /mapping/{id}. A 404 is errMappingNotFound.
func (c *apiClient) updateMapping(ctx context.Context, id string, dto mappingDTO) error {
	err := c.do(ctx, http.MethodPut, mappingRoute(id), dto, nil)
	if isStatus(err, http.StatusNotFound) {
		return errMappingNotFound
	}
	return err
}

// deleteMapping is DELETE /mapping/{id}. A 404 is errMappingNotFound.
func (c *apiClient) deleteMapping(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, mappingRoute(id), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return errMappingNotFound
	}
	return err
}

// errWorkflowNotFound is returned when the workflow is not (or no longer) on the server.
var errWorkflowNotFound = errors.New("the workflow does not exist")

// workflowRoute is /workflows/{id}[/suffix]. The id is the one Keep assigns
// (a UUID), not the id inside the document.
func workflowRoute(id, suffix string) string {
	return routeWorkflows + "/" + url.PathEscape(id) + suffix
}

// createWorkflow is POST /workflows/json: the body is the YAML document as it
// is (Keep reads the raw body, whatever the route's name says). The answer has
// the id Keep assigns and the revision.
func (c *apiClient) createWorkflow(ctx context.Context, document string) (apiWorkflowWrite, error) {
	var out apiWorkflowWrite
	if err := c.send(ctx, http.MethodPost, routeWorkflows+"/json", contentYAML, []byte(document), &out); err != nil {
		return apiWorkflowWrite{}, err
	}
	return out, nil
}

// updateWorkflow is PUT /workflows/{id} with the YAML document as the body.
// A 404 is errWorkflowNotFound.
func (c *apiClient) updateWorkflow(ctx context.Context, id, document string) (apiWorkflowWrite, error) {
	var out apiWorkflowWrite
	err := c.send(ctx, http.MethodPut, workflowRoute(id, ""), contentYAML, []byte(document), &out)
	if isStatus(err, http.StatusNotFound) {
		return apiWorkflowWrite{}, errWorkflowNotFound
	}
	return out, err
}

// getWorkflow reads a workflow: the document from GET /workflows/{id}/raw (the
// stored text, which is what the provider compares) and the revision from
// GET /workflows/{id} (/raw does not carry it; the document that route returns
// is reordered for the UI and is not used). A 404 is errWorkflowNotFound.
func (c *apiClient) getWorkflow(ctx context.Context, id string) (apiWorkflow, error) {
	var raw struct {
		WorkflowRaw string `json:"workflow_raw"`
	}
	if err := c.do(ctx, http.MethodGet, workflowRoute(id, "/raw"), nil, &raw); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return apiWorkflow{}, errWorkflowNotFound
		}
		return apiWorkflow{}, err
	}
	var meta struct {
		Revision int64 `json:"revision"`
	}
	if err := c.do(ctx, http.MethodGet, workflowRoute(id, ""), nil, &meta); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return apiWorkflow{}, errWorkflowNotFound
		}
		return apiWorkflow{}, err
	}
	return apiWorkflow{Raw: raw.WorkflowRaw, Revision: meta.Revision}, nil
}

// deleteWorkflow is DELETE /workflows/{id}. A 404 is errWorkflowNotFound.
func (c *apiClient) deleteWorkflow(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, workflowRoute(id, ""), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return errWorkflowNotFound
	}
	return err
}

// errAPIKeyNotFound is returned when the API key is not (or no longer) on the server.
var errAPIKeyNotFound = errors.New("the API key does not exist")

// apiKeyCreated is the answer of POST /settings/apikey. The secret is in it
// and is stored in the state; Keep's other fields (tenant, created_at, ...)
// are left out.
type apiKeyCreated struct {
	ReferenceID string `json:"reference_id"`
	Role        string `json:"role"`
	Secret      string `json:"secret"`
}

// apiKeyEntry is one element of GET /settings/apikeys. The list only has the
// keys that are not system keys and not deleted. Secret is empty when the
// server does not return it.
type apiKeyEntry struct {
	ReferenceID string `json:"reference_id"`
	Role        string `json:"role"`
	Secret      string `json:"secret"`
	IsDeleted   bool   `json:"is_deleted"`
}

// createAPIKey is POST /settings/apikey. Keep removes the spaces of the name
// and uses the result as the key's reference_id. A name that was ever used
// (a deleted key keeps its row) is HTTP 400 "API key already exists".
func (c *apiClient) createAPIKey(ctx context.Context, name, role string) (apiKeyCreated, error) {
	in := struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}{name, role}
	var out apiKeyCreated
	if err := c.do(ctx, http.MethodPost, routeAPIKey, in, &out); err != nil {
		return apiKeyCreated{}, err
	}
	return out, nil
}

// listAPIKeys is GET /settings/apikeys.
func (c *apiClient) listAPIKeys(ctx context.Context) ([]apiKeyEntry, error) {
	var out struct {
		APIKeys []apiKeyEntry `json:"apiKeys"`
	}
	if err := c.do(ctx, http.MethodGet, routeAPIKeys, nil, &out); err != nil {
		return nil, err
	}
	return out.APIKeys, nil
}

// getAPIKey finds the key with the reference id in GET /settings/apikeys
// (Keep has no GET by id). A key that is not listed is errAPIKeyNotFound.
func (c *apiClient) getAPIKey(ctx context.Context, id string) (apiKeyEntry, error) {
	keys, err := c.listAPIKeys(ctx)
	if err != nil {
		return apiKeyEntry{}, err
	}
	for _, k := range keys {
		if k.ReferenceID == id && !k.IsDeleted {
			return k, nil
		}
	}
	return apiKeyEntry{}, errAPIKeyNotFound
}

// regenerateAPIKey is PUT /settings/apikey: a new secret for the key. The
// answer is {"message": ..., "apiKey": <the new secret>}. A 404 is
// errAPIKeyNotFound.
func (c *apiClient) regenerateAPIKey(ctx context.Context, id string) (string, error) {
	in := struct {
		APIKeyID string `json:"apiKeyId"`
	}{id}
	var out struct {
		APIKey string `json:"apiKey"`
	}
	err := c.do(ctx, http.MethodPut, routeAPIKey, in, &out)
	if isStatus(err, http.StatusNotFound) {
		return "", errAPIKeyNotFound
	}
	return out.APIKey, err
}

// deleteAPIKey is DELETE /settings/apikey/{id}. Keep only flags the key as
// deleted. A 404 is errAPIKeyNotFound.
func (c *apiClient) deleteAPIKey(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, routeAPIKey+"/"+url.PathEscape(id), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return errAPIKeyNotFound
	}
	return err
}
