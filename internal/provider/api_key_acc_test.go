package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// Acceptance tests of keep_api_key: see correlation_rule_acc_test.go for what
// they need (a throwaway Keep, an admin API key, a terraform CLI). They create
// API keys named tfacc-*. Keep only flags a deleted key (the row stays, and
// its name cannot be used again), so every run leaves deleted tfacc-* rows
// behind; the names are random, so the next run is not in their way. Skipped
// without TF_ACC; NOT run by CI.
//
// Not run against a Keep when this was written: the fork's routes were read in
// its source (software-dev/keep, branch yp-provider), and the unit tests use
// a fake of them.

func testAccAPIKeyConfig(name, role, extra string) string {
	return fmt.Sprintf(`provider "keep" {}

resource "keep_api_key" "test" {
  name = %q
  role = %q
%s}
`, name, role, extra)
}

// testAccKeyListed is true when GET /settings/apikeys lists the key.
func testAccKeyListed(id string) (bool, error) {
	c, err := testAccClient()
	if err != nil {
		return false, err
	}
	if _, err := c.getAPIKey(context.Background(), id); err != nil {
		if errors.Is(err, errAPIKeyNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// testAccCheckKeyOnServer passes when GET /settings/apikeys lists the key of
// the resource with the role.
func testAccCheckKeyOnServer(resourceName, name, role string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s is not in the state", resourceName)
		}
		c, err := testAccClient()
		if err != nil {
			return err
		}
		key, err := c.getAPIKey(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("API key %s: %w", rs.Primary.ID, err)
		}
		if key.ReferenceID != name || key.Role != role {
			return fmt.Errorf("on the server: name %q, role %q; want %q, %q", key.ReferenceID, key.Role, name, role)
		}
		return nil
	}
}

// testAccRememberSecret stores the secret of the resource in *into.
func testAccRememberSecret(resourceName string, into *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s is not in the state", resourceName)
		}
		*into = rs.Primary.Attributes["secret"]
		return nil
	}
}

// testAccCheckSecretChanged passes when the secret of the resource is not
// *previous.
func testAccCheckSecretChanged(resourceName string, previous *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s is not in the state", resourceName)
		}
		got := rs.Primary.Attributes["secret"]
		if got == "" {
			return errors.New("the secret is empty after the regenerate")
		}
		if got == *previous {
			return errors.New("the secret is the same after regenerate_version changed")
		}
		return nil
	}
}

func testAccCheckAPIKeyDestroy(s *terraform.State) error {
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "keep_api_key" {
			continue
		}
		listed, err := testAccKeyListed(rs.Primary.ID)
		if err != nil {
			return err
		}
		if listed {
			return fmt.Errorf("API key %s is still listed by GET /settings/apikeys", rs.Primary.ID)
		}
	}
	return nil
}

// Create (a non-empty, sensitive secret), an empty second plan, a new
// regenerate_version (an in-place update with a different secret), import by
// name, destroy (the key is not listed any more).
func TestAccApiKey(t *testing.T) {
	name := testAccName()
	const res = "keep_api_key.test"
	var first string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckAPIKeyDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccAPIKeyConfig(name, "noc", "  regenerate_version = 1\n"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(res, plancheck.ResourceActionCreate),
					plancheck.ExpectSensitiveValue(res, tfjsonpath.New("secret")),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", name),
					resource.TestCheckResourceAttr(res, "name", name),
					resource.TestCheckResourceAttr(res, "role", "noc"),
					resource.TestCheckResourceAttr(res, "regenerate_version", "1"),
					resource.TestCheckResourceAttrSet(res, "secret"), // set means non-empty
					testAccCheckKeyOnServer(res, name, "noc"),
					testAccRememberSecret(res, &first),
				),
			},
			{
				// The plan after an apply is empty: the Read after the create
				// kept the secret.
				Config:   testAccAPIKeyConfig(name, "noc", "  regenerate_version = 1\n"),
				PlanOnly: true,
			},
			{
				// A new regenerate_version: PUT /settings/apikey, in place, the
				// same id and a different secret.
				Config: testAccAPIKeyConfig(name, "noc", "  regenerate_version = 2\n"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", name),
					resource.TestCheckResourceAttr(res, "regenerate_version", "2"),
					testAccCheckSecretChanged(res, &first),
					testAccCheckKeyOnServer(res, name, "noc"),
				),
			},
			{
				Config:   testAccAPIKeyConfig(name, "noc", "  regenerate_version = 2\n"),
				PlanOnly: true,
			},
			{
				// Import by name. regenerate_version is not on the server. The
				// secret is read from GET /settings/apikeys, which the fork
				// answers with it; a Keep that does not would need
				// "secret" here as well.
				ResourceName:            res,
				ImportState:             true,
				ImportStateId:           name,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"regenerate_version"},
			},
		},
	})
}

// The plan-time checks need no Keep to answer, but the test runs with the others.
func TestAccApiKeyRejectsSpacesAndUnknownRoles(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      testAccAPIKeyConfig("tfacc-with space", "noc", ""),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)Invalid API key name.*spaces`),
			},
			{
				Config:      testAccAPIKeyConfig("tfacc-role", "root", ""),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`(?s)role.*one\s+of`),
			},
		},
	})
}
