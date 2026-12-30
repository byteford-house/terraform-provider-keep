package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests need a real Keep and an API key with the admin role:
// KEEP_ENDPOINT and KEEP_API_KEY, and a terraform CLI. They are skipped unless
// TF_ACC is set (`make testacc` sets it). They create and delete rules named
// tfacc-*; nothing else on the server is touched. NOT run by CI.

var testAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"keep": providerserver.NewProtocol6WithError(New("test")()),
}

// testAccPreCheck refuses to run against anything but a local Keep unless
// KEEP_ACC_ALLOW_REMOTE=1, so a stray environment cannot point the tests at the
// Keep that runs the alerting.
func testAccPreCheck(t *testing.T) {
	t.Helper()
	for _, name := range []string{envEndpoint, envAPIKey} {
		if os.Getenv(name) == "" {
			t.Fatalf("%s must be set (see README \"Development\")", name)
		}
	}
	u, err := url.Parse(os.Getenv(envEndpoint))
	if err != nil {
		t.Fatalf("%s is not a URL: %v", envEndpoint, err)
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		if os.Getenv("KEEP_ACC_ALLOW_REMOTE") != "1" {
			t.Fatalf("acceptance tests run against a local Keep; %q is not local (set KEEP_ACC_ALLOW_REMOTE=1 to run against a throwaway remote one)", u.Hostname())
		}
	}
}

func testAccClient() (*apiClient, error) {
	base, err := apiURL(os.Getenv(envEndpoint))
	if err != nil {
		return nil, err
	}
	return newAPIClient(&http.Client{Timeout: requestTimeout}, base, os.Getenv(envAPIKey)), nil
}

func testAccName() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "tfacc-" + hex.EncodeToString(b)
}

func testAccConfig(name string, timeframe int, extra string) string {
	return fmt.Sprintf(`provider "keep" {}

resource "keep_correlation_rule" "test" {
  name              = %q
  cel_query         = "status == \"firing\""
  timeframe_seconds = %d
  time_unit         = "minutes"
  grouping_criteria = ["labels.instance"]
  resolve_on        = "all_resolved"
%s}
`, name, timeframe, extra)
}

// testAccCheckOnServer passes when GET /v2/rules lists the resource's rule with
// the name and timeframe.
func testAccCheckOnServer(resourceName, name string, timeframe int64) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("%s is not in the state", resourceName)
		}
		c, err := testAccClient()
		if err != nil {
			return err
		}
		rule, err := c.getRule(context.Background(), rs.Primary.ID)
		if err != nil {
			return fmt.Errorf("rule %s: %w", rs.Primary.ID, err)
		}
		if rule.Name != name || rule.Timeframe != timeframe {
			return fmt.Errorf("on the server: name %q, timeframe %d; want %q, %d", rule.Name, rule.Timeframe, name, timeframe)
		}
		return nil
	}
}

func testAccCheckDestroy(s *terraform.State) error {
	c, err := testAccClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "keep_correlation_rule" {
			continue
		}
		if _, err := c.getRule(context.Background(), rs.Primary.ID); err == nil {
			return fmt.Errorf("rule %s is still on the server", rs.Primary.ID)
		} else if err != errRuleNotFound {
			return err
		}
	}
	return nil
}

// Create, import by id, update in place, destroy.
func TestAccCorrelationRule(t *testing.T) {
	name := testAccName()
	renamed := name + "-b"
	const res = "keep_correlation_rule.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccConfig(name, 900, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(res, "id"),
					resource.TestCheckResourceAttr(res, "name", name),
					resource.TestCheckResourceAttr(res, "timeframe_seconds", "900"),
					resource.TestCheckResourceAttr(res, "grouping_criteria.#", "1"),
					resource.TestCheckResourceAttr(res, "create_on", "any"),
					resource.TestCheckResourceAttr(res, "threshold", "1"),
					resource.TestCheckResourceAttrSet(res, "created_by"),
					resource.TestCheckResourceAttrSet(res, "creation_time"),
					testAccCheckOnServer(res, name, 900),
				),
			},
			{
				// Import by rule id: every attribute is read back from GET /v2/rules.
				ResourceName:      res,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// A change that PUT /v2/rules/{id} can make: in place, same id.
				Config: testAccConfig(renamed, 1800, "  threshold = 2\n"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "name", renamed),
					resource.TestCheckResourceAttr(res, "timeframe_seconds", "1800"),
					resource.TestCheckResourceAttr(res, "threshold", "2"),
					testAccCheckOnServer(res, renamed, 1800),
				),
			},
			{
				// The plan after an apply is empty.
				Config:   testAccConfig(renamed, 1800, "  threshold = 2\n"),
				PlanOnly: true,
			},
		},
	})
}
