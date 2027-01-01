package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests of keep_mapping_rule: see correlation_rule_acc_test.go for
// what they need (a throwaway Keep, an admin API key, a terraform CLI) and what
// they touch (mapping rules named tfacc-*). Skipped without TF_ACC; NOT run by CI.

func testAccMappingConfig(name, body string) string {
	return fmt.Sprintf(`provider "keep" {}

resource "keep_mapping_rule" "test" {
  name = %q
%s}
`, name, body)
}

// testAccCheckMappingOnServer passes when GET /mapping/{id} has the rule of the
// resource with the name, the type and the priority.
func testAccCheckMappingOnServer(resourceName, name, typ string, priority int64) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s is not in the state", resourceName)
		}
		c, err := testAccClient()
		if err != nil {
			return err
		}
		rule, err := c.getMapping(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("mapping rule %s: %w", rs.Primary.ID, err)
		}
		if rule.Name != name || rule.Type != typ || rule.Priority != priority {
			return fmt.Errorf("on the server: name %q, type %q, priority %d; want %q, %q, %d",
				rule.Name, rule.Type, rule.Priority, name, typ, priority)
		}
		return nil
	}
}

func testAccCheckMappingDestroy(s *terraform.State) error {
	c, err := testAccClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "keep_mapping_rule" {
			continue
		}
		if _, err := c.getMapping(context.Background(), rs.Primary.ID); err == nil {
			return fmt.Errorf("mapping rule %s is still on the server", rs.Primary.ID)
		} else if !errors.Is(err, errMappingNotFound) {
			return err
		}
	}
	return nil
}

// A topology rule: create, import by id, update in place, destroy. The plan
// after each apply is checked to be empty by the framework.
func TestAccMappingRule(t *testing.T) {
	name := testAccName()
	renamed := name + "-b"
	const res = "keep_mapping_rule.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckMappingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccMappingConfig(name, "  type     = \"topology\"\n  matchers = [[\"service\"]]\n"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(res, "id"),
					resource.TestCheckResourceAttr(res, "name", name),
					resource.TestCheckResourceAttr(res, "type", "topology"),
					resource.TestCheckResourceAttr(res, "priority", "0"),
					resource.TestCheckResourceAttr(res, "matchers.#", "1"),
					resource.TestCheckResourceAttr(res, "matchers.0.0", "service"),
					testAccCheckMappingOnServer(res, name, "topology", 0),
				),
			},
			{
				// Import by rule id: every attribute is read back from Keep.
				ResourceName:      res,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// What PUT /mapping/{id} can change: in place, same id.
				Config: testAccMappingConfig(renamed, "  type        = \"topology\"\n  description = \"alerts to topology services\"\n  priority    = 5\n  matchers    = [[\"service\"], [\"labels.host\"]]\n"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "name", renamed),
					resource.TestCheckResourceAttr(res, "description", "alerts to topology services"),
					resource.TestCheckResourceAttr(res, "priority", "5"),
					resource.TestCheckResourceAttr(res, "matchers.#", "2"),
					resource.TestCheckResourceAttr(res, "matchers.1.0", "labels.host"),
					testAccCheckMappingOnServer(res, renamed, "topology", 5),
				),
			},
			{
				// The plan after an apply is empty.
				Config:   testAccMappingConfig(renamed, "  type        = \"topology\"\n  description = \"alerts to topology services\"\n  priority    = 5\n  matchers    = [[\"service\"], [\"labels.host\"]]\n"),
				PlanOnly: true,
			},
		},
	})
}

// A csv rule: the rows come back through GET /mapping/{id} (GET /mapping does
// not list them), and a change of the rows is an update in place.
func TestAccMappingRuleCsv(t *testing.T) {
	name := testAccName()
	const res = "keep_mapping_rule.test"
	rows := func(host string) string {
		return fmt.Sprintf("  type     = \"csv\"\n  matchers = [[\"host\"]]\n  rows = [\n    { host = %q, service = \"nomad\" },\n    { host = \"pg-1\", service = \"postgres\" },\n  ]\n", host)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckMappingDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccMappingConfig(name, rows("nomad-1")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "type", "csv"),
					resource.TestCheckResourceAttr(res, "rows.#", "2"),
					resource.TestCheckResourceAttr(res, "rows.0.host", "nomad-1"),
					testAccCheckMappingOnServer(res, name, "csv", 0),
				),
			},
			{
				ResourceName:      res,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: testAccMappingConfig(name, rows("nomad-2")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "rows.0.host", "nomad-2"),
					testAccCheckMappingOnServer(res, name, "csv", 0),
				),
			},
			{
				Config:   testAccMappingConfig(name, rows("nomad-2")),
				PlanOnly: true,
			},
		},
	})
}
