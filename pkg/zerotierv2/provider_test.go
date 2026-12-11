package zerotierv2

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/zerotier/terraform-provider-zerotier/pkg/providerschema"
)

func providerBlock(url, key string) string {
	return fmt.Sprintf(`
provider "zerotier" {
  zerotier_central_v2_url     = %q
  zerotier_central_v2_api_key = %q
}
`, url, key)
}

const startupGroup = `
resource "zerotier_v2_network_group" "g" {
  org_id = "` + testOrgID + `"
  name   = "lab"
}
`

// startupCase makes a group with a good config, then applies a bad provider
// block and expects an error. A last step checks that the state is intact.
func startupCase(t *testing.T, f *fakeCentral, badProvider, errPattern string) {
	t.Helper()
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: providerConfig(f) + startupGroup},
			{
				Config:      badProvider + startupGroup,
				ExpectError: regexp.MustCompile(errPattern),
			},
			{
				Config: providerConfig(f) + startupGroup,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: func(*terraform.State) error {
					f.mu.Lock()
					defer f.mu.Unlock()
					if len(f.groups) != 1 {
						return fmt.Errorf("expected 1 group in the fake, got %d", len(f.groups))
					}
					return nil
				},
			},
		},
	})
}

func TestWrongURLKeepsState(t *testing.T) {
	f := newFakeCentral(t)
	startupCase(t, f, providerBlock(f.srv.URL+"/api/v2", testAPIKey), "Invalid Central V2 URL")
}

func TestNotCentralKeepsState(t *testing.T) {
	f := newFakeCentral(t)
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	startupCase(t, f, providerBlock(other.URL, testAPIKey), "Not a Central V2 API")
}

func TestBadKeyRejected(t *testing.T) {
	f := newFakeCentral(t)
	startupCase(t, f, providerBlock(f.srv.URL, "nope"), "Central V2 API key was rejected")
}

func TestTrailingSlashAccepted(t *testing.T) {
	f := newFakeCentral(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: providerBlock(f.srv.URL+"/", testAPIKey) + startupGroup},
		},
	})
}

func TestNoRoleKeyPassesStartup(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("k-none", roleNone)
	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: providerBlock(f.srv.URL, "k-none") + `resource "zerotier_identity" "node" {}`},
		},
	})
}

func TestNormalizeURL(t *testing.T) {
	good := map[string]string{
		"https://central.zerotier.com":  "https://central.zerotier.com",
		"https://central.zerotier.com/": "https://central.zerotier.com",
		"http://localhost:8080/":        "http://localhost:8080",
	}
	for in, want := range good {
		got, err := normalizeURL(in)
		if err != nil || got != want {
			t.Errorf("normalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"https://x.com/api/v2", "https://x.com/api", "ftp://x.com", "central.zerotier.com", "https://"} {
		if _, err := normalizeURL(in); err == nil {
			t.Errorf("normalizeURL(%q) expected an error", in)
		}
	}
	// A URL with user information is refused, and no error shows it. With
	// no scheme, Go reads "user" as the scheme and the rest as opaque data.
	for _, in := range []string{
		"https://user:secret@central.zerotier.com",
		"https://secret@central.zerotier.com",
		"ftp://user:secret@central.zerotier.com",
		"https://user:secret@central.zerotier.com/api/v2",
		"http://user:secret@[bad",
		"https://user:secret@host:99999x",
		"user:secret@central.zerotier.com",
		"https://central.zerotier.com/?token=secret",
	} {
		_, err := normalizeURL(in)
		if err == nil {
			t.Errorf("normalizeURL(%q) expected an error", in)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("normalizeURL error shows a secret: %v", err)
		}
		for _, d := range configure(t, in, testAPIKey).Diagnostics {
			if strings.Contains(d.Summary()+d.Detail(), "secret") {
				t.Errorf("a diagnostic shows a secret: %s: %s", d.Summary(), d.Detail())
			}
		}
	}
}

// A 200 with a body that is not JSON does not come from Central.
func TestNotJSONFailsStartup(t *testing.T) {
	f := newFakeCentral(t)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>login</html>"))
	}))
	t.Cleanup(page.Close)
	startupCase(t, f, providerBlock(page.URL, testAPIKey), "Not a Central V2 API")
}

// Plain HTTP to a host that is not the local machine gives a warning. The
// test sends every connection to the fake, so a real host name can be used.
func TestPlainHTTPWarning(t *testing.T) {
	f := newFakeCentral(t)
	addr := f.srv.Listener.Addr().String()
	old := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	t.Cleanup(func() { http.DefaultTransport = old })

	for _, tc := range []struct {
		url  string
		warn bool
	}{
		{"http://central.example.com", true},
		{"http://localhost", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			resp := configure(t, tc.url, testAPIKey)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			warned := false
			for _, d := range resp.Diagnostics.Warnings() {
				if d.Summary() == "Central V2 URL is not HTTPS" && strings.Contains(d.Detail(), "clear text") {
					warned = true
				}
			}
			if warned != tc.warn {
				t.Errorf("warning = %v, want %v: %v", warned, tc.warn, resp.Diagnostics)
			}
			if resp.ResourceData.(*providerData).client == nil {
				t.Error("no client after a passing startup check")
			}
		})
	}
}

// configure runs the V2 provider's Configure with a URL and a key.
func configure(t *testing.T, url, key string) *provider.ConfigureResponse {
	t.Helper()
	p := &zerotierProvider{version: "test"}
	ctx := context.Background()
	var sch provider.SchemaResponse
	p.Schema(ctx, provider.SchemaRequest{}, &sch)
	typ := sch.Schema.Type().TerraformType(ctx).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		vals[name] = tftypes.NewValue(at, nil)
	}
	vals["zerotier_central_v2_url"] = tftypes.NewValue(tftypes.String, url)
	vals["zerotier_central_v2_api_key"] = tftypes.NewValue(tftypes.String, key)
	var resp provider.ConfigureResponse
	p.Configure(ctx, provider.ConfigureRequest{
		Config: tfsdk.Config{Schema: sch.Schema, Raw: tftypes.NewValue(typ, vals)},
	}, &resp)
	return &resp
}

// The descriptions that the docs show.
func TestDescriptions(t *testing.T) {
	ctx := context.Background()
	var member, network fwresource.SchemaResponse
	(&memberResource{}).Schema(ctx, fwresource.SchemaRequest{}, &member)
	(&networkResource{}).Schema(ctx, fwresource.SchemaRequest{}, &network)

	want := "The provider changes the members of one network one at a time. The lock is in one provider process only."
	if !strings.Contains(member.Schema.Description, want) {
		t.Errorf("member description %q does not introduce the lock", member.Schema.Description)
	}
	if d := network.Schema.Attributes["v4_assignment_pools"].GetDescription(); !strings.Contains(d, "`[]`") {
		t.Errorf("v4_assignment_pools description %q does not say that an empty list is valid", d)
	}
	if d := providerschema.CentralV2URLDescription; !strings.Contains(d, "host only") {
		t.Errorf("URL description %q does not say \"host only\"", d)
	}
}

// setStartupBudget changes the retry budget of the startup check for one
// test.
func setStartupBudget(t *testing.T, d time.Duration) {
	old := startupBudget
	startupBudget = d
	t.Cleanup(func() { startupBudget = old })
}

func TestUnreachableURL(t *testing.T) {
	setStartupBudget(t, 0)
	f := newFakeCentral(t)
	startupCase(t, f, providerBlock("http://127.0.0.1:1", testAPIKey), "Unable to reach Central V2")
}

func TestOtherStatusFailsStartup(t *testing.T) {
	f := newFakeCentral(t)
	teapot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(teapot.Close)
	startupCase(t, f, providerBlock(teapot.URL, testAPIKey), "Central V2 startup check failed")
}

func TestServerErrorFailsStartup(t *testing.T) {
	setStartupBudget(t, 0)
	f := newFakeCentral(t)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	startupCase(t, f, providerBlock(broken.URL, testAPIKey), "Central V2 startup check failed")
}

func TestStartupInputsKnown(t *testing.T) {
	known, unknown := types.StringValue("x"), types.StringUnknown()
	cases := []struct {
		url, key types.String
		want     bool
	}{
		{known, known, true},
		{unknown, known, false},
		{known, unknown, false},
		{unknown, unknown, false},
		{types.StringNull(), known, true},
	}
	for i, c := range cases {
		if got := startupInputsKnown(c.url, c.key); got != c.want {
			t.Errorf("case %d: got %v, want %v", i, got, c.want)
		}
	}
}

// TestUnknownURLMakesNoRequest runs Configure with an unknown URL and a known
// key. No request may reach any server, and no client may be built.
func TestUnknownURLMakesNoRequest(t *testing.T) {
	f := newFakeCentral(t)
	t.Setenv("ZEROTIER_CENTRAL_V2_URL", f.srv.URL)

	p := &zerotierProvider{version: "test"}
	ctx := context.Background()
	var sch provider.SchemaResponse
	p.Schema(ctx, provider.SchemaRequest{}, &sch)
	typ := sch.Schema.Type().TerraformType(ctx).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		vals[name] = tftypes.NewValue(at, nil)
	}
	vals["zerotier_central_v2_url"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	vals["zerotier_central_v2_api_key"] = tftypes.NewValue(tftypes.String, testAPIKey)

	var resp provider.ConfigureResponse
	p.Configure(ctx, provider.ConfigureRequest{
		Config: tfsdk.Config{Schema: sch.Schema, Raw: tftypes.NewValue(typ, vals)},
	}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected error: %v", resp.Diagnostics)
	}
	data := resp.ResourceData.(*providerData)
	if data.client != nil || !data.keyUnknown {
		t.Fatalf("expected no client and keyUnknown, got %+v", data)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 0 {
		t.Fatalf("expected no request, got %v", f.requests)
	}
}

// The startup check has its own short retry budget, carried in the request
// context. The budget of the other requests does not change.
func TestStartupCheckHasItsOwnBudget(t *testing.T) {
	setRetryBudget(t, 5*time.Second)
	setStartupBudget(t, 300*time.Millisecond)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = verifyAccess(context.Background(), c)

	var statusErr *statusError
	if !errors.As(err, &statusErr) || statusErr.code != http.StatusServiceUnavailable {
		t.Errorf("got %v, want status 503 after retries", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the startup check took %s, want about 300ms", d)
	}
	if n := calls.Load(); n < 2 {
		t.Errorf("got %d calls, want a retry", n)
	}
	if retryBudget != 5*time.Second {
		t.Errorf("retryBudget is %s after the check, want 5s", retryBudget)
	}
}
