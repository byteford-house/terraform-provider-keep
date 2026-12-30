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
	maxBodyLen     = 4 << 20 // GET /v2/rules returns every rule with its distribution

	// headerAPIKey is the header Keep reads an API key from
	// (keep/identitymanager/authverifierbase.py, APIKeyHeader).
	headerAPIKey = "X-API-KEY"

	routeRules = "/v2/rules"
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

// apiURL checks the configured endpoint (the base URL of Keep's API; the
// routes are <endpoint>/v2/...) and returns it without a trailing slash.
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

// apiClient talks to the rules routes of Keep's API.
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
		msg += " Forbidden: the API key's role may not do this. Reading rules needs read access, creating, updating and deleting them needs the admin role (the noc role is read-only for rules)"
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
	var body io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s %s: encoding the request: %s", method, route, scrub(err.Error(), c.key))
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+route, body)
	if err != nil {
		return fmt.Errorf("%s %s: %s", method, route, scrub(err.Error(), c.key))
	}
	req.Header.Set(headerAPIKey, c.key)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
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

// listRules is GET /v2/rules: every rule of the tenant (Keep has no GET by id).
func (c *apiClient) listRules(ctx context.Context) ([]apiRule, error) {
	var rules []apiRule
	if err := c.do(ctx, http.MethodGet, routeRules, nil, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// errRuleNotFound is returned when the rule is not (or no longer) on the server.
var errRuleNotFound = errors.New("the rule does not exist")

// getRule finds the rule with the id in GET /v2/rules. The ids are UUIDs and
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

// createRule is POST /v2/rules. The answer is the stored rule.
func (c *apiClient) createRule(ctx context.Context, dto ruleDTO) (apiRule, error) {
	var out apiRule
	if err := c.do(ctx, http.MethodPost, routeRules, dto, &out); err != nil {
		return apiRule{}, err
	}
	return out, nil
}

// updateRule is PUT /v2/rules/{id}. A 404 is errRuleNotFound.
func (c *apiClient) updateRule(ctx context.Context, id string, dto ruleDTO) error {
	err := c.do(ctx, http.MethodPut, routeRules+"/"+url.PathEscape(id), dto, nil)
	if isStatus(err, http.StatusNotFound) {
		return errRuleNotFound
	}
	return err
}

// deleteRule is DELETE /v2/rules/{id}. A 404 is errRuleNotFound.
func (c *apiClient) deleteRule(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, routeRules+"/"+url.PathEscape(id), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return errRuleNotFound
	}
	return err
}
