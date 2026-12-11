// Package zerotierv2 implements the Central V2 resources (zerotier_v2_*) on
// the Terraform plugin framework. It is served alongside the Central V1
// resources in pkg/zerotier through terraform-plugin-mux.
package zerotierv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
	"github.com/zerotier/terraform-provider-zerotier/pkg/providerschema"
)

// DefaultURL is the Central V2 API endpoint used when none is configured.
const DefaultURL = "https://central.zerotier.com"

type zerotierProvider struct {
	version string
}

type providerModel struct {
	CentralURL      types.String `tfsdk:"zerotier_central_url"`
	CentralToken    types.String `tfsdk:"zerotier_central_token"`
	CentralV2URL    types.String `tfsdk:"zerotier_central_v2_url"`
	CentralV2APIKey types.String `tfsdk:"zerotier_central_v2_api_key"`
}

// providerData is handed to every resource. client is nil when no V2 API key
// is configured, so a V1-only configuration still works. keyUnknown is true
// when the key is not known yet, for example at plan time.
type providerData struct {
	client     *centralv2.ClientWithResponses
	keyUnknown bool
}

// New returns the Central V2 half of the provider.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &zerotierProvider{version: version}
	}
}

func (p *zerotierProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "zerotier"
	resp.Version = p.version
}

// Schema must match the SDKv2 provider schema in pkg/zerotier exactly.
func (p *zerotierProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			providerschema.CentralURL: schema.StringAttribute{
				Optional:    true,
				Description: providerschema.CentralURLDescription,
			},
			providerschema.CentralToken: schema.StringAttribute{
				Optional:    true,
				Description: providerschema.CentralTokenDescription,
			},
			providerschema.CentralV2URL: schema.StringAttribute{
				Optional:    true,
				Description: providerschema.CentralV2URLDescription,
			},
			providerschema.CentralV2APIKey: schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: providerschema.CentralV2APIKeyDescription,
			},
		},
	}
}

func (p *zerotierProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	data := &providerData{}
	resp.ResourceData = data
	resp.DataSourceData = data

	// An unknown URL is handled like an unknown key. Falling back to the
	// default URL could send the key to the wrong host.
	if !startupInputsKnown(cfg.CentralV2URL, cfg.CentralV2APIKey) {
		data.keyUnknown = true
		return
	}

	apiKey := stringOrEnv(cfg.CentralV2APIKey, "ZEROTIER_CENTRAL_V2_API_KEY", "")
	if apiKey == "" {
		return
	}

	rawURL := stringOrEnv(cfg.CentralV2URL, "ZEROTIER_CENTRAL_V2_URL", DefaultURL)
	url, err := normalizeURL(rawURL)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Central V2 URL", err.Error())
		return
	}
	if warnInsecureURL(url) {
		resp.Diagnostics.AddWarning(
			"Central V2 URL is not HTTPS",
			fmt.Sprintf("%s is %q. The API key is sent in clear text over plain HTTP.", providerschema.CentralV2URL, url),
		)
	}

	client, err := newClient(url, apiKey, fmt.Sprintf("terraform-provider-zerotier/%s", p.version), nil)
	if err != nil {
		resp.Diagnostics.AddError("Unable to create Central V2 client", err.Error())
		return
	}

	// Check the URL and the key once, before any resource runs. A wrong URL
	// would otherwise look like "object deleted" and empty the state.
	var statusErr *statusError
	if err := verifyAccess(ctx, client); err != nil {
		switch {
		case errors.Is(err, errKeyRejected):
			resp.Diagnostics.AddError("Central V2 API key was rejected",
				fmt.Sprintf("%s answered 401. Check %s.", url, providerschema.CentralV2APIKey))
		case errors.Is(err, errNotCentral):
			resp.Diagnostics.AddError("Not a Central V2 API",
				fmt.Sprintf("%s did not answer like Central V2. %s must be the host only, for example %s.", url, providerschema.CentralV2URL, DefaultURL))
		case errors.As(err, &statusErr):
			resp.Diagnostics.AddError("Central V2 startup check failed",
				fmt.Sprintf("%s answered status %d.", url, statusErr.code))
		default:
			resp.Diagnostics.AddError("Unable to reach Central V2", fmt.Sprintf("%s: %s", url, err))
		}
		return
	}

	data.client = client
}

// normalizeURL removes one trailing "/" and checks the URL. The URL must be
// the host only, because the client adds the /api/v2 prefix itself. A URL
// with user information is refused, and no error shows that information.
func normalizeURL(raw string) (string, error) {
	trimmed := strings.TrimSuffix(raw, "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		// The parse error holds the whole URL. Show only its reason.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return "", fmt.Errorf("%s is not a valid URL: %w", providerschema.CentralV2URL, err)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not contain a user name or a password. The API key goes in %s.",
			providerschema.CentralV2URL, providerschema.CentralV2APIKey)
	}
	// The errors below use fixed texts. The value can hold a secret in a
	// place that the parser does not see as user information: with no
	// scheme, Go reads "user:secret@host" as the scheme "user".
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%s must start with http:// or https://, for example %s.", providerschema.CentralV2URL, DefaultURL)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%s has no host. Use a URL such as %s.", providerschema.CentralV2URL, DefaultURL)
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s must be the host only, for example %s. Remove the path, the query and the fragment.", providerschema.CentralV2URL, DefaultURL)
	}
	return trimmed, nil
}

// warnInsecureURL reports whether the URL uses plain HTTP to a host that is
// not the local machine.
func warnInsecureURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return false
	}
	return true
}

// startupInputsKnown reports whether the URL and the key are both known. If
// one is unknown, the provider builds no client and makes no check call.
func startupInputsKnown(url, key types.String) bool {
	return !url.IsUnknown() && !key.IsUnknown()
}

// statusError is an HTTP status that the client or the startup check does not
// accept. The transport returns it with retried set when retries run out.
type statusError struct {
	code    int
	retried bool
}

func (e *statusError) Error() string {
	if e.retried {
		return fmt.Sprintf("status %d after retries", e.code)
	}
	return fmt.Sprintf("status %d", e.code)
}

// Is makes errors.Is(err, errRetriesRanOut) true when retries ran out.
func (e *statusError) Is(target error) bool { return e.retried && target == errRetriesRanOut }

var (
	errKeyRejected = errors.New("API key rejected")
	errNotCentral  = errors.New("not a Central V2 API")
)

// verifyAccess makes one GET /api/v2/org. It returns errKeyRejected for 401
// and errNotCentral for 404 or a 200 that is not JSON. A key with no role
// gets an empty list, which passes. Its retries use startupBudget.
func verifyAccess(ctx context.Context, c *centralv2.ClientWithResponses) error {
	res, err := c.ListOrgsWithResponse(withRetryBudget(ctx, startupBudget), nil)
	if err != nil {
		return err
	}
	switch res.StatusCode() {
	case http.StatusOK:
		if res.JSON200 == nil {
			return errNotCentral
		}
		return nil
	case http.StatusUnauthorized:
		return errKeyRejected
	case http.StatusNotFound:
		return errNotCentral
	default:
		return &statusError{code: res.StatusCode()}
	}
}

func (p *zerotierProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		newNetworkGroupResource,
		newNetworkResource,
		newMemberResource,
		newServiceAccountResource,
		newAPIKeyResource,
	}
}

func (p *zerotierProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return nil
}

func stringOrEnv(v types.String, env, def string) string {
	if !v.IsNull() && !v.IsUnknown() && v.ValueString() != "" {
		return v.ValueString()
	}
	if e := os.Getenv(env); e != "" {
		return e
	}
	return def
}
