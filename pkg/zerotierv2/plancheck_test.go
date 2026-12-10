package zerotierv2

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// The API key of the aliased provider comes from another resource. The key is
// not known at plan time. The plan must pass and must show the group. The
// provider must not use the key from the environment in its place.
func TestUnknownKeyPlans(t *testing.T) {
	f := newFakeCentral(t)
	t.Setenv("ZEROTIER_CENTRAL_V2_API_KEY", "wrong-env-key")

	config := fmt.Sprintf(`
provider "zerotier" {
  zerotier_central_v2_url     = %[1]q
  zerotier_central_v2_api_key = %[2]q
}

provider "zerotier" {
  alias                       = "child"
  zerotier_central_v2_url     = %[1]q
  zerotier_central_v2_api_key = zerotier_v2_api_key.k.key
}

resource "zerotier_v2_service_account" "sa" {
  org_id = %[3]q
  slug   = "ci-bot"
  name   = "CI bot"
}

resource "zerotier_v2_api_key" "k" {
  service_account_id = zerotier_v2_service_account.sa.id
  description        = "child key"
  expires            = "2030-01-01T00:00:00Z"
}

resource "zerotier_v2_network_group" "g" {
  provider = zerotier.child
  org_id   = %[3]q
  name     = "lab"
}
`, f.srv.URL, testAPIKey, testOrgID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config:             config,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// A plan check cannot run in a PlanOnly step. This step
				// plans again and checks that the plan has the group. The
				// fake gives a new key no role, so the apply gets a 403.
				// The 403 shows that the apply ran with the new key.
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network_group.g", plancheck.ResourceActionCreate),
					},
				},
				ExpectError: regexp.MustCompile(`403`),
			},
		},
	})

	if f.unauthorized != 0 {
		t.Fatalf("the provider sent %d requests with a wrong key, want 0", f.unauthorized)
	}
}
