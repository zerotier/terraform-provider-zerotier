package zerotierv2

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// seededKeyID has the form of a real API key ID.
const seededKeyID = "existingKey01234567890"

func keyConfig(f *fakeCentral, sa, expires string) string {
	return providerConfig(f) + fmt.Sprintf(`
resource "zerotier_v2_api_key" "k" {
  service_account_id = %q
  expires            = %q
}
`, sa, expires)
}

func seedKey(f *fakeCentral, sa, expires string) {
	f.lock(func() {
		f.accounts[sa] = &fakeAccount{ID: sa, Name: "CI bot", OrgID: testOrgID, APIKeys: []any{}, CreationTime: fakeTime, LastModified: fakeTime}
		f.keys[seededKeyID] = &fakeKey{ID: seededKeyID, ServiceAccountID: sa, Expires: expires, CreationTime: fakeTime, LastModified: fakeTime}
	})
}

func TestImportedKeyOffsetSpellingNoReplace(t *testing.T) {
	f := newFakeCentral(t)
	sa := "ci-bot@org-" + testOrgID + ".ztsa"
	seedKey(f, sa, "2027-01-01T00:00:00Z")
	cfg := keyConfig(f, sa, "2027-01-01T01:00:00+01:00")
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config:             cfg,
				ResourceName:       "zerotier_v2_api_key.k",
				ImportState:        true,
				ImportStateId:      seededKeyID,
				ImportStatePersist: true,
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

func TestExpiresDifferentInstantReplaces(t *testing.T) {
	f := newFakeCentral(t)
	sa := "ci-bot@org-" + testOrgID + ".ztsa"
	seedKey(f, sa, "2027-01-01T00:00:00Z")
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config:             keyConfig(f, sa, "2027-01-01T00:00:00Z"),
				ResourceName:       "zerotier_v2_api_key.k",
				ImportState:        true,
				ImportStateId:      seededKeyID,
				ImportStatePersist: true,
			},
			{
				Config: keyConfig(f, sa, "2027-01-02T00:00:00Z"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_api_key.k", plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
			},
		},
	})
}

func TestExpiresMicroseconds(t *testing.T) {
	f := newFakeCentral(t)
	sa := "ci-bot@org-" + testOrgID + ".ztsa"
	f.lock(func() {
		f.accounts[sa] = &fakeAccount{ID: sa, Name: "CI bot", OrgID: testOrgID, APIKeys: []any{}, CreationTime: fakeTime, LastModified: fakeTime}
	})
	good := keyConfig(f, sa, "2027-01-01T00:00:00.123456Z")
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: good},
			{
				Config: good,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	// A separate test case: the destroy at the end would use the bad config.
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{{
			Config:      keyConfig(f, sa, "2027-01-01T00:00:00.1234567Z"),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)expires.*more than 6`),
		}},
	})
}

func TestSlugRules(t *testing.T) {
	cases := []struct{ slug, want string }{
		{"Upper", `slug must be lower case`},
		{"a", `slug must be 2 to 32 characters`},
		{strings.Repeat("a", 33), `slug must be 2 to 32 characters`},
		{"a/b", `slug must not contain "/" or white space`},
		{"a b", `slug must not contain "/" or white space`},
	}
	for _, c := range cases {
		t.Run(c.slug, func(t *testing.T) {
			f := newFakeCentral(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV5ProviderFactories: providerFactories,
				Steps: []resource.TestStep{{
					Config: providerConfig(f) + fmt.Sprintf(`
resource "zerotier_v2_service_account" "s" {
  org_id = %q
  slug   = %q
  name   = "Test SA"
}
`, testOrgID, c.slug),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(regexp.QuoteMeta(c.want)),
				}},
			})
		})
	}
	f := newFakeCentral(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(f) + fmt.Sprintf(`
resource "zerotier_v2_service_account" "a" {
  org_id = %q
  slug   = "a_b.c"
  name   = "Test SA"
}
resource "zerotier_v2_service_account" "b" {
  org_id = %q
  slug   = "ab"
  name   = "Test SA"
}
`, testOrgID, testOrgID),
		}},
	})
}

func TestMaxFractionDigitsValidator(t *testing.T) {
	cases := []struct {
		name    string
		value   types.String
		wantErr bool
	}{
		{"no fraction", types.StringValue("2027-01-01T00:00:00Z"), false},
		{"6 digits dot", types.StringValue("2027-01-01T00:00:00.123456Z"), false},
		{"6 digits comma", types.StringValue("2027-01-01T00:00:00,123456Z"), false},
		{"7 digits dot", types.StringValue("2027-01-01T00:00:00.1234567Z"), true},
		{"7 digits comma", types.StringValue("2027-01-01T00:00:00,1234567Z"), true},
		{"7 digits dot offset", types.StringValue("2027-01-01T00:00:00.1234567+01:00"), true},
		{"6 digits dot offset", types.StringValue("2027-01-01T00:00:00.123456+01:00"), false},
		{"null", types.StringNull(), false},
		{"unknown", types.StringUnknown(), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := validator.StringRequest{Path: path.Root("expires"), ConfigValue: c.value}
			resp := &validator.StringResponse{}
			maxFractionDigits{6}.ValidateString(context.Background(), req, resp)
			if got := resp.Diagnostics.HasError(); got != c.wantErr {
				t.Fatalf("error = %v, want %v: %v", got, c.wantErr, resp.Diagnostics)
			}
		})
	}
}

// A comma fraction is valid RFC 3339 input for Go. The key applies and the
// next plan is empty.
func TestExpiresCommaFraction(t *testing.T) {
	f := newFakeCentral(t)
	sa := "ci-bot@org-" + testOrgID + ".ztsa"
	f.lock(func() {
		f.accounts[sa] = &fakeAccount{ID: sa, Name: "CI bot", OrgID: testOrgID, APIKeys: []any{}, CreationTime: fakeTime, LastModified: fakeTime}
	})
	cfg := keyConfig(f, sa, "2027-01-01T00:00:00,123456Z")
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}
