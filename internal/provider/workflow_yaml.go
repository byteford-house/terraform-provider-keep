package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

// Keep stores a workflow document after it has read it (keep/api/routes/workflows.py,
// keep/workflowmanager/workflowstore.py at v0.55.0) and answers
// GET /workflows/{id}/raw with a different text than the one it was sent:
//
//   - the document is loaded with PyYAML and dumped again with sorted keys, so
//     key order, quoting, indentation, comments and the trailing newline are
//     Keep's, not the author's;
//   - a root key `workflow` (or the older `alert`) is removed when the document
//     is stored, and /raw puts `workflow:` around the document again;
//   - on create, a missing or empty `name` is set to the workflow `id`.
//
// A plan after an apply is only empty when the provider treats both texts as
// the same document. canonicalWorkflow is that comparison: it unwraps the
// document, fills the name the way Keep does and dumps it with sorted keys.
//
// One difference is left: PyYAML reads the YAML 1.1 words yes/no/on/off as
// booleans and this parser does not, so a bare `yes` in a document is a
// string here and `true` in Keep's text. Write booleans as true/false.

// parseWorkflowDocument reads exactly one YAML document, which must be a
// mapping, and returns the workflow in it: what is under a root key `alert` or
// `workflow` when there is one (Keep looks for `alert` first).
func parseWorkflowDocument(text string) (map[string]any, error) {
	dec := yaml.NewDecoder(strings.NewReader(text))
	var doc any
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the workflow document is empty")
		}
		return nil, fmt.Errorf("the workflow document is not valid YAML: %w", err)
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("the workflow document is not valid YAML: %w", err)
		}
		return nil, errors.New("the workflow document holds more than one YAML document")
	}
	m, ok := doc.(map[string]any)
	if !ok {
		return nil, errors.New("the workflow document must be a YAML mapping with string keys (id, triggers, steps, actions, ...)")
	}
	for _, key := range []string{"alert", "workflow"} {
		if inner, present := m[key]; present {
			im, ok := inner.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("the %q key of the workflow document must hold the workflow as a mapping", key)
			}
			return im, nil
		}
	}
	return m, nil
}

// checkWorkflowDocument requires what the provider relies on: one YAML
// mapping with a non-empty string id.
func checkWorkflowDocument(text string) error {
	doc, err := parseWorkflowDocument(text)
	if err != nil {
		return err
	}
	if id, _ := doc["id"].(string); strings.TrimSpace(id) == "" {
		return errors.New(`the workflow document needs a non-empty string "id"`)
	}
	return nil
}

// canonicalWorkflow returns the text two spellings of the same workflow have
// in common (see the top of this file).
func canonicalWorkflow(text string) (string, error) {
	doc, err := parseWorkflowDocument(text)
	if err != nil {
		return "", err
	}
	if name := doc["name"]; name == nil || name == "" {
		if id, _ := doc["id"].(string); id != "" {
			doc["name"] = id
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("the workflow document cannot be written as YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("the workflow document cannot be written as YAML: %w", err)
	}
	return buf.String(), nil
}

// sameWorkflow reports whether two texts are the same workflow. A text that
// cannot be read is not the same as anything.
func sameWorkflow(a, b string) bool {
	ca, err := canonicalWorkflow(a)
	if err != nil {
		return false
	}
	cb, err := canonicalWorkflow(b)
	return err == nil && ca == cb
}
