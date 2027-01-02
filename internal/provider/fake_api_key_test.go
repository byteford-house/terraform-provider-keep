package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The /settings/apikey(s) part of fakeKeep. It behaves like the fork
// software-dev/keep, branch yp-provider (keep/api/routes/settings.py,
// keep/api/utils/tenant_utils.py):
//
//   - POST /settings/apikey {name, role}: the id (reference_id) is the name
//     without its spaces; an unknown role or a body without name and role is
//     400 "Invalid request body"; an id that is in the table, a deleted key's
//     included, is 400 "Error creating API key: API key already exists.";
//     the answer has reference_id, role, created_by, secret, ...
//   - GET /settings/apikeys: {"apiKeys": [...]} without the system keys and
//     the deleted ones, each with its secret (hideSecrets leaves the secret
//     out, as a Keep build that does not return it would);
//   - PUT /settings/apikey {apiKeyId}: a new secret, answered as
//     {"message", "apiKey"}; 404 for an id that is not in the table;
//   - DELETE /settings/apikey/{id}: flags the key as deleted and keeps the
//     row; 404 for an unknown or an already deleted key.
type fakeAPIKey struct {
	ID      string
	Role    string
	Secret  string
	System  bool
	Deleted bool
}

// fakeKeepRoles are the roles of keep/identitymanager/rbac.py.
var fakeKeepRoles = map[string]bool{"admin": true, "noc": true, "webhook": true, "workflowrunner": true}

// handleAPIKey serves /settings/apikey and /settings/apikeys and reports
// whether the path was one of theirs. The caller holds f.mu.
func (f *fakeKeep) handleAPIKey(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	switch {
	case path == "/settings/apikeys" && r.Method == http.MethodGet:
		keys := []map[string]any{}
		for _, k := range f.apiKeys {
			if k.System || k.Deleted {
				continue
			}
			e := map[string]any{"reference_id": k.ID, "tenant": "keep", "is_deleted": false,
				"created_at": "2026-12-31T10:00:00", "created_by": "keep-api-key-user", "last_used": nil, "role": k.Role}
			if !f.hideSecrets {
				e["secret"] = k.Secret
			}
			keys = append(keys, e)
		}
		f.reply(w, http.StatusOK, map[string]any{"apiKeys": keys})
		return true

	case path == "/settings/apikey" && (r.Method == http.MethodPost || r.Method == http.MethodPut):
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			f.fail(w, r, http.StatusBadRequest, "Invalid request body")
			return true
		}
		f.bodies = append(f.bodies, body)
		if r.Method == http.MethodPut {
			f.regenerateAPIKey(w, r, body)
		} else {
			f.createAPIKey(w, r, body)
		}
		return true

	case strings.HasPrefix(path, "/settings/apikey/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/settings/apikey/")
		k := f.apiKey(id)
		if k == nil || k.Deleted {
			f.fail(w, r, http.StatusNotFound, fmt.Sprintf("Api key (%s) not found", id))
			return true
		}
		k.Deleted = true
		f.reply(w, http.StatusOK, map[string]any{"message": "Api key has been deactivated"})
		return true
	}
	return false
}

func (f *fakeKeep) createAPIKey(w http.ResponseWriter, r *http.Request, body map[string]any) {
	name, _ := body["name"].(string)
	role, _ := body["role"].(string)
	if _, ok := body["name"].(string); !ok || !fakeKeepRoles[role] {
		f.fail(w, r, http.StatusBadRequest, "Invalid request body")
		return
	}
	id := strings.ReplaceAll(name, " ", "")
	if f.apiKey(id) != nil { // the table is unique on (tenant, reference_id), deleted rows included
		f.fail(w, r, http.StatusBadRequest, "Error creating API key: API key already exists.")
		return
	}
	k := &fakeAPIKey{ID: id, Role: role, Secret: f.newSecret()}
	f.apiKeys = append(f.apiKeys, k)
	f.reply(w, http.StatusOK, map[string]any{
		"reference_id": k.ID, "tenant": "keep", "is_deleted": false, "created_at": "2026-12-31T10:00:00",
		"created_by": "keep-api-key-user", "last_used": nil, "secret": k.Secret, "role": k.Role,
	})
}

func (f *fakeKeep) regenerateAPIKey(w http.ResponseWriter, r *http.Request, body map[string]any) {
	id, ok := body["apiKeyId"].(string)
	if !ok {
		f.fail(w, r, http.StatusBadRequest, "Invalid request body")
		return
	}
	k := f.apiKey(id) // Keep does not look at is_deleted here
	if k == nil {
		f.fail(w, r, http.StatusNotFound, fmt.Sprintf("API key (%s) not found", id))
		return
	}
	k.Secret = f.newSecret()
	f.reply(w, http.StatusOK, map[string]any{"message": "API key secret updated", "apiKey": k.Secret})
}

// apiKey is the row with the id, deleted or not. The caller holds f.mu.
func (f *fakeKeep) apiKey(id string) *fakeAPIKey {
	for _, k := range f.apiKeys {
		if k.ID == id {
			return k
		}
	}
	return nil
}

// newSecret is a new secret in the shape of a uuid4, which is what Keep
// makes; it differs on every call.
func (f *fakeKeep) newSecret() string {
	f.nextSecret++
	return fmt.Sprintf("5ec7e700-0000-4000-8000-%012d", f.nextSecret)
}

// storedAPIKey is the row with the id (nil when there is none), for the tests.
func (f *fakeKeep) storedAPIKey(id string) *fakeAPIKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.apiKey(id)
}

// listedAPIKeys is the reference ids GET /settings/apikeys lists now.
func (f *fakeKeep) listedAPIKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, k := range f.apiKeys {
		if !k.System && !k.Deleted {
			ids = append(ids, k.ID)
		}
	}
	return ids
}

// seedSystemKey stores a key that Keep provisions itself (KEEP_DEFAULT_API_KEYS,
// as far as the fork's source shows): a row that is never listed.
func (f *fakeKeep) seedSystemKey(id, role string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apiKeys = append(f.apiKeys, &fakeAPIKey{ID: id, Role: role, Secret: f.newSecret(), System: true})
}
