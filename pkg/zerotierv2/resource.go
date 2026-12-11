package zerotierv2

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
	"github.com/zerotier/terraform-provider-zerotier/pkg/providerschema"
)

const missingKeySummary = "Central V2 API key not configured"

var missingKeyDetail = fmt.Sprintf("%s must be set in the provider block, or ZEROTIER_CENTRAL_V2_API_KEY in the environment, to use zerotier_v2_* resources.", providerschema.CentralV2APIKey)

// baseResource carries the Central V2 client into each resource.
type baseResource struct {
	client     *centralv2.ClientWithResponses
	keyUnknown bool
}

func (r *baseResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *providerData, got %T", req.ProviderData))
		return
	}

	r.client = data.client
	r.keyUnknown = data.keyUnknown
}

// api returns the client, or records an error if no V2 API key is configured.
func (r *baseResource) api(diags *diag.Diagnostics) *centralv2.ClientWithResponses {
	if r.client == nil {
		diags.AddError(missingKeySummary, missingKeyDetail)
	}
	return r.client
}

// ModifyPlan reports a missing API key at plan time. The key is optional in
// the provider schema, so the schema cannot check it. A destroy plan and a
// plan with an unknown key or URL pass.
func (r *baseResource) ModifyPlan(_ context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	if r.client == nil && !r.keyUnknown {
		resp.Diagnostics.AddError(missingKeySummary, missingKeyDetail)
	}
}

// skipRefresh is true when the key or the URL is not known yet. Read then
// leaves the state as it is and adds a warning.
func (r *baseResource) skipRefresh(resp *resource.ReadResponse) bool {
	if r.client != nil || !r.keyUnknown {
		return false
	}
	resp.Diagnostics.AddWarning(
		"Central V2 API key or URL is not known yet",
		"The state of this resource was not refreshed.",
	)
	return true
}

func timeString(t time.Time) types.String {
	if t.IsZero() {
		return types.StringValue("")
	}
	return types.StringValue(t.UTC().Format(time.RFC3339))
}

func ptr[T any](v T) *T {
	return &v
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
