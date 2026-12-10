package zerotierv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	centralv2 "github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
)

// cancelOnCreate cancels the parent context when the create request for a
// path suffix arrives. Earlier requests do not cancel it.
func cancelOnCreate(f *fakeCentral, cancel context.CancelFunc, suffix string) {
	f.onRequest = func(method, p string) {
		if method == http.MethodPost && strings.HasSuffix(p, suffix) {
			cancel()
		}
	}
}

// A create request must finish when Terraform is interrupted. Central
// completes the create, so the provider must read the ID from the response.
func TestCreateCompletesAfterCancel(t *testing.T) {
	const saSlug = "ci-bot"
	saID := saSlug + "@org-" + testOrgID + ".ztsa"
	expires := types.StringValue("2030-01-01T00:00:00Z")

	tests := []struct {
		name   string
		suffix string
		seed   func(f *fakeCentral)
		run    func(ctx context.Context, api *centralv2.ClientWithResponses) (string, error)
		count  func(f *fakeCentral) int
	}{
		{
			name:   "network group",
			suffix: "/network-group",
			run: func(ctx context.Context, api *centralv2.ClientWithResponses) (string, error) {
				g, err := (&networkGroupResource{}).create(ctx, api, networkGroupModel{OrgID: types.StringValue(testOrgID), Name: types.StringValue("lab")})
				if err != nil {
					return "", err
				}
				return g.Id, nil
			},
			count: func(f *fakeCentral) int { return len(f.groups) },
		},
		{
			name:   "network",
			suffix: "/network",
			seed:   func(f *fakeCentral) { f.groups["g1"] = &fakeGroup{ID: "g1", OrgID: testOrgID} },
			run: func(ctx context.Context, api *centralv2.ClientWithResponses) (string, error) {
				n, err := (&networkResource{}).create(ctx, api, networkModel{NetworkGroupID: types.StringValue("g1"), Name: types.StringValue("prod")})
				if err != nil {
					return "", err
				}
				return n.Id, nil
			},
			count: func(f *fakeCentral) int { return len(f.networks) },
		},
		{
			name:   "service account",
			suffix: "/service-account",
			run: func(ctx context.Context, api *centralv2.ClientWithResponses) (string, error) {
				sa, err := (&serviceAccountResource{}).create(ctx, api, serviceAccountModel{OrgID: types.StringValue(testOrgID), Slug: types.StringValue(saSlug), Name: types.StringValue("CI bot")})
				if err != nil {
					return "", err
				}
				return sa.Id, nil
			},
			count: func(f *fakeCentral) int { return len(f.accounts) },
		},
		{
			name:   "API key",
			suffix: "/api-key",
			seed:   func(f *fakeCentral) { f.accounts[saID] = &fakeAccount{ID: saID, OrgID: testOrgID} },
			run: func(ctx context.Context, api *centralv2.ClientWithResponses) (string, error) {
				k, err := (&apiKeyResource{}).create(ctx, api, apiKeyModel{ServiceAccountID: types.StringValue(saID), Expires: expires})
				if err != nil {
					return "", err
				}
				return k.Id, nil
			},
			count: func(f *fakeCentral) int { return len(f.keys) },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			if tc.seed != nil {
				f.lock(func() { tc.seed(f) })
			}
			api, err := newClient(f.srv.URL, testAPIKey, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelOnCreate(f, cancel, tc.suffix)

			id, err := tc.run(ctx, api)

			if err != nil {
				t.Fatalf("create returned an error: %v", err)
			}
			if id == "" {
				t.Error("the created object has no ID")
			}
			if ctx.Err() == nil {
				t.Error("the test never cancelled the parent context")
			}
			var n int
			f.lock(func() { n = tc.count(f) })
			if n != 1 {
				t.Errorf("fake holds %d objects, want 1", n)
			}
		})
	}
}

// If the follow-up update fails, Create must return the error and keep the
// network ID in state.
func TestNetworkCreateKeepsIDWhenUpdateFails(t *testing.T) {
	f := newFakeCentral(t)
	f.lock(func() { f.groups["g1"] = &fakeGroup{ID: "g1", OrgID: testOrgID} })
	api, err := newClient(f.srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelOnCreate(f, cancel, "/network")

	r := &networkResource{baseResource{client: api}}
	plan := stateFor(t, r, map[string]string{"network_group_id": "g1", "name": "prod"})
	resp := &fwresource.CreateResponse{State: tfsdk.State{Schema: plan.Schema, Raw: plan.Raw.Copy()}}
	r.Create(ctx, fwresource.CreateRequest{Plan: tfsdk.Plan{Schema: plan.Schema, Raw: plan.Raw}}, resp)

	var hasError bool
	for _, d := range resp.Diagnostics {
		if d.Severity() == diag.SeverityError {
			hasError = true
		}
	}
	if !hasError {
		t.Fatalf("Create returned no error diagnostic: %v", resp.Diagnostics)
	}
	var id types.String
	if d := resp.State.GetAttribute(context.Background(), path.Root("id"), &id); d.HasError() {
		t.Fatal(d)
	}
	var want string
	f.lock(func() {
		for k := range f.networks {
			want = k
		}
	})
	if want == "" || id.ValueString() != want {
		t.Errorf("state id = %q, want %q", id.ValueString(), want)
	}
}
