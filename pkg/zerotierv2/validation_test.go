package zerotierv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const validationGroup = `
resource "zerotier_v2_network_group" "g" {
  org_id = "0123456789abcdefghijkl"
  name   = "lab"
}
`

func validationNetwork(body string) string {
	return validationGroup + `
resource "zerotier_v2_network" "n" {
  network_group_id = zerotier_v2_network_group.g.id
  name             = "net"
` + body + `
}
`
}

// noCreates fails the test when the fake got a create request.
func (f *fakeCentral) noCreates(t *testing.T) {
	t.Helper()
	f.lock(func() {
		for _, req := range f.requests {
			if strings.HasPrefix(req, "POST ") && !strings.HasSuffix(req, checkPermissionsPath) {
				t.Errorf("the fake got a write request: %s", req)
			}
		}
	})
}

// Each bad config fails at plan time, before any create request.
func TestValidationRejectsAtPlanTime(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	tests := []struct {
		name   string
		config string
		want   string
	}{
		{"subnet without pools", validationNetwork(`v4_subnet = "10.99.0.0/24"`),
			`v4_assignment_pools is required when v4_subnet is set`},
		{"bad subnet", validationNetwork(`v4_subnet = "10.99.0.0"`), `not a CIDR block`},
		{"pool start outside subnet", validationNetwork(`
  v4_subnet           = "10.99.0.0/24"
  v4_assignment_pools = [{ start = "10.98.0.1", end = "10.99.0.9" }]`), `Pool start 10\.98\.0\.1 is not inside`},
		{"pool end outside subnet", validationNetwork(`
  v4_subnet           = "10.99.0.0/24"
  v4_assignment_pools = [{ start = "10.99.0.1", end = "10.99.1.9" }]`), `Pool end 10\.99\.1\.9 is not inside`},
		{"pool start after end", validationNetwork(`
  v4_subnet           = "10.99.0.0/24"
  v4_assignment_pools = [{ start = "10.99.0.9", end = "10.99.0.1" }]`), `is after pool end`},
		{"pool start not an address", validationNetwork(`
  v4_subnet           = "10.99.0.0/24"
  v4_assignment_pools = [{ start = "nope", end = "10.99.0.1" }]`), `"nope" is not an IPv4 address`},
		{"dns servers without domain", validationNetwork(`dns_servers = ["10.99.0.53"]`),
			`dns_domain is required when dns_servers is set`},
		{"dns server not an address", validationNetwork(`
  dns_domain  = "lab.example.com"
  dns_servers = ["not-an-ip"]`), `"not-an-ip" is not an IP address`},
		{"route without via", validationNetwork(`routes = [{ target = "10.147.20.0/24", via = null }]`),
			`Central V2 requires via in each route`},
		{"route with empty via", validationNetwork(`routes = [{ target = "10.147.20.0/24", via = "" }]`),
			`Central V2 requires via in each route`},
		{"route target not a CIDR", validationNetwork(`routes = [{ target = "10.147.20.0", via = "10.99.0.1" }]`),
			`Route target "10.147.20.0" is not a CIDR block`},
		{"route via not an address", validationNetwork(`routes = [{ target = "10.147.20.0/24", via = "gw" }]`),
			`Route via "gw" is not an IP address`},
		{"group name too short", `
resource "zerotier_v2_network_group" "g" {
  org_id = "0123456789abcdefghijkl"
  name   = "ab"
}`, `Invalid Attribute Value Length`},
		{"group name too long", fmt.Sprintf(`
resource "zerotier_v2_network_group" "g" {
  org_id = "0123456789abcdefghijkl"
  name   = %q
}`, long(256)), `Invalid Attribute Value Length`},
		{"group description too long", fmt.Sprintf(`
resource "zerotier_v2_network_group" "g" {
  org_id      = "0123456789abcdefghijkl"
  name        = "lab"
  description = %q
}`, long(1025)), `at most 1024`},
		{"network description too long", validationNetwork(fmt.Sprintf(`description = %q`, long(1025))), `at most 1024`},
		{"member name too long", fmt.Sprintf(`
resource "zerotier_v2_member" "m" {
  network_id = "0123456789abcdef"
  device_id  = "abcdef0123"
  name       = %q
}`, long(128)), `at most 127`},
		{"member description too long", fmt.Sprintf(`
resource "zerotier_v2_member" "m" {
  network_id  = "0123456789abcdef"
  device_id   = "abcdef0123"
  description = %q
}`, long(1025)), `at most 1024`},
		{"account description too long", fmt.Sprintf(`
resource "zerotier_v2_service_account" "sa" {
  org_id      = "0123456789abcdefghijkl"
  slug        = "ci-bot"
  name        = "CI bot"
  description = %q
}`, long(1025)), `at most 1024`},
		{"key description too long", fmt.Sprintf(`
resource "zerotier_v2_api_key" "k" {
  service_account_id = "ci-bot@org-0123456789abcdefghijkl.ztsa"
  expires            = "2030-01-01T00:00:00Z"
  description        = %q
}`, long(256)), `at most 255`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV5ProviderFactories: providerFactories,
				Steps: []resource.TestStep{{
					Config:      providerConfig(f) + tc.config,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
			f.noCreates(t)
		})
	}
}

// A good config with all the new rules in play still applies.
func TestValidationAcceptsGoodConfig(t *testing.T) {
	f := newFakeCentral(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(f) + validationNetwork(`
  v4_subnet           = "10.99.0.0/24"
  v4_assignment_pools = [{ start = "10.99.0.10", end = "10.99.0.250" }]
  routes              = [
    { target = "192.168.50.0/24", via = "10.99.0.1" },
    { target = "fd00::/64", via = "fd00::1" },
  ]
  dns_domain  = "lab.example.com"
  dns_servers = ["10.99.0.53"]`),
			Check: resource.TestCheckResourceAttr("zerotier_v2_network.n", "routes.#", "2"),
		}},
	})
}

// A value that is unknown at plan time passes. The rules run again at apply.
func TestValidationSkipsUnknownValues(t *testing.T) {
	f := newFakeCentral(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{{
			Config: providerConfig(f) + validationGroup + `
resource "zerotier_v2_network" "other" {
  network_group_id = zerotier_v2_network_group.g.id
  name             = "other"
}
resource "zerotier_v2_network" "n" {
  network_group_id = zerotier_v2_network_group.g.id
  name             = "net"
  v4_subnet           = zerotier_v2_network.other.v4_subnet
  v4_assignment_pools = zerotier_v2_network.other.v4_assignment_pools
  routes              = [{ target = zerotier_v2_network.other.v4_subnet, via = zerotier_v2_network.other.v4_assignment_pools[0].start }]
}
`,
		}},
	})
}

func TestImportIDValidation(t *testing.T) {
	groupID := "0123456789abcdefghijkl"
	saID := "ci-bot@org-" + testOrgID + ".ztsa"
	netID := "0123456789abcdef"
	tests := []struct {
		name string
		res  fwresource.Resource
		id   string
		ok   bool
	}{
		{"network ok", &networkResource{}, netID, true},
		{"network group path", &networkResource{}, "../network-group/" + groupID, false},
		{"network leading space", &networkResource{}, " 0123456789abcdef", false},
		{"network empty", &networkResource{}, "", false},
		{"network 22 characters", &networkResource{}, groupID, false},
		{"network upper case", &networkResource{}, "0123456789ABCDEF", false},
		{"group ok", &networkGroupResource{}, groupID, true},
		{"group path", &networkGroupResource{}, "../network/" + netID, false},
		{"group empty", &networkGroupResource{}, "", false},
		{"group 16 characters", &networkGroupResource{}, netID, false},
		{"account ok", &serviceAccountResource{}, saID, true},
		{"account slash", &serviceAccountResource{}, "../x@org-" + testOrgID + ".ztsa", false},
		{"account no suffix", &serviceAccountResource{}, "ci-bot", false},
		{"account empty", &serviceAccountResource{}, "", false},
		{"account two at signs", &serviceAccountResource{}, "a@b@org-" + testOrgID + ".ztsa", false},
		{"key ok", &apiKeyResource{}, groupID, true},
		{"key path", &apiKeyResource{}, "../service-account/x", false},
		{"key empty", &apiKeyResource{}, "", false},
		{"member slash form", &memberResource{}, netID + "/abcdef0123", true},
		{"member dash form", &memberResource{}, netID + "-abcdef0123", true},
		{"member path", &memberResource{}, "../network-group/" + groupID + "/abcdef0123", false},
		{"member bad device", &memberResource{}, netID + "/abcdef01234", false},
		{"member leading space", &memberResource{}, " " + netID + "/abcdef0123", false},
		{"member empty", &memberResource{}, "", false},
		{"member no separator", &memberResource{}, netID, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var sr fwresource.SchemaResponse
			tc.res.Schema(ctx, fwresource.SchemaRequest{}, &sr)
			// The resource has no client, so a request would fail the call.
			resp := &fwresource.ImportStateResponse{State: tfsdk.State{
				Schema: sr.Schema,
				Raw:    tftypes.NewValue(sr.Schema.Type().TerraformType(ctx), nil),
			}}
			tc.res.(fwresource.ResourceWithImportState).ImportState(ctx, fwresource.ImportStateRequest{ID: tc.id}, resp)

			if tc.ok {
				if resp.Diagnostics.HasError() {
					t.Fatalf("unexpected error: %v", resp.Diagnostics)
				}
				return
			}
			if n := resp.Diagnostics.ErrorsCount(); n != 1 {
				t.Fatalf("got %d errors, want 1: %v", n, resp.Diagnostics)
			}
			if got := resp.Diagnostics[0].Summary(); got != "Invalid import ID" {
				t.Errorf("summary = %q", got)
			}
			// The detail describes the form in words, not as a regular expression.
			if d := resp.Diagnostics[0].Detail(); strings.ContainsAny(d, "^$[]{}\\") {
				t.Errorf("detail %q shows a regular expression", d)
			}
			if !resp.State.Raw.IsNull() {
				t.Error("ImportState wrote state for a bad ID")
			}
		})
	}
}

// A bad network ID makes no request through the whole provider.
func TestImportBadNetworkIDMakesNoRequest(t *testing.T) {
	f := newFakeCentral(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: providerConfig(f) + validationNetwork(``)},
			{
				ResourceName:  "zerotier_v2_network.n",
				ImportState:   true,
				ImportStateId: "../network-group/0123456789abcdefghijkl",
				ExpectError:   regexp.MustCompile(`not a valid network ID`),
			},
		},
	})
	f.lock(func() {
		for _, req := range f.requests {
			if strings.Contains(req, "..") {
				t.Errorf("the fake got %s", req)
			}
		}
	})
}

func TestUnexpectedBodyNotInError(t *testing.T) {
	const secret = "secret-abc"
	resp := &http.Response{StatusCode: http.StatusOK}
	_, err := check[struct{}](nil, nil, resp, []byte(secret))
	if err == nil || !strings.Contains(err.Error(), "Central V2 API returned an unexpected response body") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("the error has the body: %v", err)
	}
	var apiErr *APIError
	if _, err := check[struct{}](nil, nil, &http.Response{StatusCode: http.StatusBadRequest}, []byte("bad")); !errors.As(err, &apiErr) {
		t.Errorf("a 400 must stay an APIError, got %v", err)
	}
}

// An API key create that gets a 200 with a body that does not decode must not
// print the body.
func TestAPIKeyCreateBodyNotInError(t *testing.T) {
	f := newFakeCentral(t)
	target, _ := url.Parse(f.srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/api-key") {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("secret-abc"))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
provider "zerotier" {
  zerotier_central_v2_url     = %q
  zerotier_central_v2_api_key = %q
}
resource "zerotier_v2_service_account" "sa" {
  org_id = %q
  slug   = "ci-bot"
  name   = "CI bot"
}
resource "zerotier_v2_api_key" "k" {
  service_account_id = zerotier_v2_service_account.sa.id
  expires            = "2030-01-01T00:00:00Z"
}
`, front.URL, testAPIKey, testOrgID),
			ExpectError: regexp.MustCompile(`unexpected response body`),
		}},
	})
}

// Each Read leaves the state alone and warns once when the key or the URL is
// not known yet.
func TestEachReadSkipsRefreshWhenKeyUnknown(t *testing.T) {
	saID := "ci-bot@org-" + testOrgID + ".ztsa"
	tests := []struct {
		name  string
		res   func(baseResource) fwresource.Resource
		attrs map[string]string
	}{
		{"network group", func(b baseResource) fwresource.Resource { return &networkGroupResource{b} },
			map[string]string{"id": "g1", "org_id": testOrgID, "name": "lab"}},
		{"network", func(b baseResource) fwresource.Resource { return &networkResource{b} },
			map[string]string{"id": "00000000000000aa", "network_group_id": "g1", "name": "prod"}},
		{"member", func(b baseResource) fwresource.Resource { return &memberResource{b} },
			map[string]string{"id": "00000000000000aa/abcdef0123", "network_id": "00000000000000aa", "device_id": "abcdef0123"}},
		{"service account", func(b baseResource) fwresource.Resource { return &serviceAccountResource{b} },
			map[string]string{"id": saID, "org_id": testOrgID, "slug": "ci-bot", "name": "CI bot"}},
		{"API key", func(b baseResource) fwresource.Resource { return &apiKeyResource{b} },
			map[string]string{"id": "k1", "service_account_id": saID, "expires": "2030-01-01T00:00:00Z"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			r := tc.res(baseResource{keyUnknown: true})
			st := stateFor(t, r, tc.attrs)

			resp := readDirect(r, st)

			var errs, warns []diag.Diagnostic
			for _, d := range resp.Diagnostics {
				if d.Severity() == diag.SeverityError {
					errs = append(errs, d)
				} else {
					warns = append(warns, d)
				}
			}
			if len(errs) != 0 {
				t.Errorf("unexpected errors: %v", errs)
			}
			if len(warns) != 1 || warns[0].Summary() != "Central V2 API key or URL is not known yet" {
				t.Errorf("warnings = %v, want one %q", warns, "Central V2 API key or URL is not known yet")
			}
			if !resp.State.Raw.Equal(st.Raw) {
				t.Error("the state changed")
			}
			f.lock(func() {
				if len(f.requests) != 0 {
					t.Errorf("the fake got requests: %v", f.requests)
				}
			})
		})
	}
}
