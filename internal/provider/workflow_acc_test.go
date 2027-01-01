package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests of keep_workflow: see correlation_rule_acc_test.go for what
// they need (a throwaway Keep, an admin API key, a terraform CLI) and what they
// touch (workflows whose id in the document is tfacc-*). Skipped without TF_ACC;
// NOT run by CI.

// testAccWorkflowDoc is a workflow as Keep's own workflow files have it: an
// alert trigger and a console action.
func testAccWorkflowDoc(id, description, message string) string {
	return fmt.Sprintf(`workflow:
  id: %s
  name: %s
  description: %s
  triggers:
    - type: alert
      filters:
        - key: source
          value: grafana
  actions:
    - name: log-alert
      provider:
        type: console
        with:
          message: %q
`, id, id, description, message)
}

// testAccWorkflowConfig is the resource with the document in a heredoc.
func testAccWorkflowConfig(doc string) string {
	indented := strings.ReplaceAll(strings.TrimRight(doc, "\n"), "\n", "\n    ")
	return "provider \"keep\" {}\n\nresource \"keep_workflow\" \"test\" {\n  yaml = <<-EOT\n    " + indented + "\n  EOT\n}\n"
}

// testAccCheckWorkflowOnServer passes when Keep holds the document of the
// resource, whatever its formatting, at the revision of the state.
func testAccCheckWorkflowOnServer(resourceName, doc string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s is not in the state", resourceName)
		}
		c, err := testAccClient()
		if err != nil {
			return err
		}
		w, err := c.getWorkflow(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("workflow %s: %w", rs.Primary.ID, err)
		}
		if !sameWorkflow(w.Raw, doc) {
			return fmt.Errorf("on the server, the document of workflow %s is another one:\n%s", rs.Primary.ID, w.Raw)
		}
		if got := rs.Primary.Attributes["revision"]; got != strconv.FormatInt(w.Revision, 10) {
			return fmt.Errorf("revision in the state %s, on the server %d", got, w.Revision)
		}
		return nil
	}
}

func testAccCheckWorkflowDestroy(s *terraform.State) error {
	c, err := testAccClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "keep_workflow" {
			continue
		}
		if _, err := c.getWorkflow(context.Background(), rs.Primary.ID); err == nil {
			return fmt.Errorf("workflow %s is still on the server", rs.Primary.ID)
		} else if !errors.Is(err, errWorkflowNotFound) {
			return err
		}
	}
	return nil
}

// Create, import by id, update in place (same id, next revision), destroy. The
// plan after each apply is checked to be empty by the framework: Keep stores the
// document in its own formatting and the provider must not see a change in that.
func TestAccWorkflow(t *testing.T) {
	id := testAccName()
	first := testAccWorkflowDoc(id, "Acceptance test of terraform-provider-keep", "Alert {{ alert.name }} is {{ alert.status }}")
	second := testAccWorkflowDoc(id, "Acceptance test, second revision", "Changed: {{ alert.name }}")
	const res = "keep_workflow.test"

	var firstID string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckWorkflowDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccWorkflowConfig(first),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(res, "id"),
					resource.TestCheckResourceAttr(res, "revision", "1"),
					testAccCheckWorkflowOnServer(res, first),
					func(s *terraform.State) error {
						firstID = s.RootModule().Resources[res].Primary.ID
						return nil
					},
				),
			},
			{
				// Import by the id Keep assigned. The state holds the canonical text of the
				// server's document, so the text is compared as a document, not as text.
				ResourceName:            res,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"yaml"},
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if len(states) != 1 {
						return fmt.Errorf("imported %d resources, want 1", len(states))
					}
					if !sameWorkflow(states[0].Attributes["yaml"], first) {
						return fmt.Errorf("the imported document is another one:\n%s", states[0].Attributes["yaml"])
					}
					return nil
				},
			},
			{
				// PUT /workflows/{id}: in place, the same id, the next revision.
				Config: testAccWorkflowConfig(second),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "revision", "2"),
					testAccCheckWorkflowOnServer(res, second),
					func(s *terraform.State) error {
						if got := s.RootModule().Resources[res].Primary.ID; got != firstID {
							return fmt.Errorf("the workflow id changed from %s to %s: the update was not in place", firstID, got)
						}
						return nil
					},
				),
			},
			{
				// The plan after an apply is empty.
				Config:   testAccWorkflowConfig(second),
				PlanOnly: true,
			},
		},
	})
}
