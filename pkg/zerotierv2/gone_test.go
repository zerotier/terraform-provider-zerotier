package zerotierv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestClassify(t *testing.T) {
	resp := func(status int) *http.Response { return &http.Response{StatusCode: status} }

	tests := []struct {
		name   string
		status int
		body   string
		want   errClass
	}{
		{"403", http.StatusForbidden, `{"message":"403 Forbidden"}`, errForbidden},
		{"400 unknown member", http.StatusBadRequest, `{"code":4101,"message":"unknown network member"}`, errGone},
		{"400 other code", http.StatusBadRequest, `{"code":1000,"message":"invalid request"}`, errOther},
		// A 404 of any kind is an ordinary error. Production never sent a
		// JSON 404, and a gateway sends one for an unknown route.
		{"404 Central JSON", http.StatusNotFound, `{"message":"not found"}`, errOther},
		{"404 gateway JSON", http.StatusNotFound, `{"message":"no Route matched with those values"}`, errOther},
		{"404 plain text", http.StatusNotFound, "404 page not found", errOther},
		{"500", http.StatusInternalServerError, `{"message":"500 Internal error"}`, errOther},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(newAPIError(resp(tc.status), []byte(tc.body))); got != tc.want {
				t.Errorf("classify = %v, want %v", got, tc.want)
			}
		})
	}

	if got := classify(errors.New("connection refused")); got != errOther {
		t.Errorf("classify(transport error) = %v, want errOther", got)
	}
}

// groupReadResponse is the ReadResponse that the framework gives to a
// network group Read, with the group in state.
func groupReadResponse(t *testing.T) *fwresource.ReadResponse {
	t.Helper()
	ctx := context.Background()
	var sr fwresource.SchemaResponse
	(&networkGroupResource{}).Schema(ctx, fwresource.SchemaRequest{}, &sr)
	raw := tftypes.NewValue(sr.Schema.Type().TerraformType(ctx), map[string]tftypes.Value{
		"id":          tftypes.NewValue(tftypes.String, "g1"),
		"org_id":      tftypes.NewValue(tftypes.String, testOrgID),
		"name":        tftypes.NewValue(tftypes.String, "lab"),
		"description": tftypes.NewValue(tftypes.String, ""),
	})
	return &fwresource.ReadResponse{State: tfsdk.State{Schema: sr.Schema, Raw: raw}}
}

func TestReadGone(t *testing.T) {
	forbiddenErr := newAPIError(&http.Response{StatusCode: http.StatusForbidden}, []byte(`{"message":"403 Forbidden"}`))
	notFoundErr := newAPIError(&http.Response{StatusCode: http.StatusNotFound}, []byte(`{"message":"no Route matched with those values"}`))
	unknownMember := newAPIError(&http.Response{StatusCode: http.StatusBadRequest}, []byte(`{"code":4101,"message":"unknown network member"}`))
	serverErr := newAPIError(&http.Response{StatusCode: http.StatusInternalServerError}, []byte(`{"message":"500 Internal error"}`))

	tests := []struct {
		name        string
		key         fakeRole
		permFail    bool
		err         error
		containers  []container
		recheck     error // the answer to the second GET; nil means "found"
		wantHandled bool
		wantRemoved bool
		wantProbe   bool
		wantRecheck bool
		wantDiag    diag.Severity
		wantSummary string
		wantDetail  []string
	}{
		{
			name: "unknown object code is gone without a probe", key: roleAdmin, err: unknownMember,
			containers:  []container{orgContainer(testOrgID)},
			wantHandled: true, wantRemoved: true, wantProbe: false,
			wantDiag: diag.SeverityWarning, wantSummary: "Network group g1 no longer found",
		},
		{
			name: "403 and the key can create in the parent", key: roleAdmin, err: forbiddenErr,
			containers: []container{orgContainer(testOrgID)}, recheck: forbiddenErr,
			wantHandled: true, wantRemoved: true, wantProbe: true, wantRecheck: true,
			wantDiag: diag.SeverityWarning, wantSummary: "Network group g1 no longer found",
			wantDetail: []string{"returned 403"},
		},
		{
			name: "403, the key can create, and the second read says gone", key: roleAdmin, err: forbiddenErr,
			containers: []container{orgContainer(testOrgID)}, recheck: unknownMember,
			wantHandled: true, wantRemoved: true, wantProbe: true, wantRecheck: true,
			wantDiag: diag.SeverityWarning, wantSummary: "Network group g1 no longer found",
		},
		{
			name: "403, the key can create, and the second read finds the object", key: roleAdmin, err: forbiddenErr,
			containers: []container{orgContainer(testOrgID)}, recheck: nil,
			wantHandled: true, wantRemoved: false, wantProbe: true, wantRecheck: true,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that Network group g1 was deleted",
			wantDetail: []string{foundAgainDetail},
		},
		{
			name: "403, the key can create, and the second read fails", key: roleAdmin, err: forbiddenErr,
			containers: []container{orgContainer(testOrgID)}, recheck: serverErr,
			wantHandled: true, wantRemoved: false, wantProbe: true, wantRecheck: true,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that Network group g1 was deleted",
			wantDetail: []string{"500"},
		},
		{
			// Not handled: the caller reports the 404 and the state stays.
			name: "JSON 404 and the key can create in the parent", key: roleAdmin, err: notFoundErr,
			containers:  []container{orgContainer(testOrgID)},
			wantHandled: false, wantRemoved: false, wantProbe: false,
		},
		{
			name: "JSON 404 and the key cannot create in the parent", key: roleNone, err: notFoundErr,
			containers:  []container{orgContainer(testOrgID)},
			wantHandled: false, wantRemoved: false, wantProbe: false,
		},
		{
			name: "403, the key can create, and the second read returns a JSON 404", key: roleAdmin, err: forbiddenErr,
			containers: []container{orgContainer(testOrgID)}, recheck: notFoundErr,
			wantHandled: true, wantRemoved: false, wantProbe: true, wantRecheck: true,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that Network group g1 was deleted",
			wantDetail: []string{"404"},
		},
		{
			name: "403 and the key cannot create in the parent", key: roleNone, err: forbiddenErr,
			containers:  []container{orgContainer(testOrgID)},
			wantHandled: true, wantRemoved: false, wantProbe: true,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that Network group g1 was deleted",
			wantDetail: []string{notSureDetail},
		},
		{
			name: "403 with no known parent", key: roleAdmin, err: forbiddenErr,
			containers:  []container{orgContainer(""), groupContainer("")},
			wantHandled: true, wantRemoved: false, wantProbe: false,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that Network group g1 was deleted",
			// No check ran, so the text must not say that the key cannot create.
			wantDetail: []string{notSureDetail, "could not confirm that the API key can create objects in its parent"},
		},
		{
			name: "403 and the probe fails", key: roleAdmin, permFail: true, err: forbiddenErr,
			containers:  []container{orgContainer(testOrgID)},
			wantHandled: true, wantRemoved: false, wantProbe: true,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that Network group g1 was deleted",
			wantDetail: []string{notSureDetail, "500"},
		},
		{
			name: "other errors are not handled", key: roleAdmin, err: serverErr,
			containers:  []container{orgContainer(testOrgID)},
			wantHandled: false, wantRemoved: false, wantProbe: false,
		},
	}

	setRetryBudget(t, 100*time.Millisecond)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			f.addKey("k", tc.key)
			f.lock(func() { f.permCheckFail = tc.permFail })
			client, err := newClient(f.srv.URL, "k", "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			r := &baseResource{client: client}
			resp := groupReadResponse(t)
			var rechecks int
			get := func(context.Context) error { rechecks++; return tc.recheck }

			handled := r.readGone(context.Background(), tc.err, "Network group", "g1", get, tc.containers, resp)

			if handled != tc.wantHandled {
				t.Errorf("handled = %v, want %v", handled, tc.wantHandled)
			}
			if removed := resp.State.Raw.IsNull(); removed != tc.wantRemoved {
				t.Errorf("removed = %v, want %v", removed, tc.wantRemoved)
			}
			var probed bool
			f.lock(func() { probed = slices.Contains(f.requests, "POST "+checkPermissionsPath) })
			if probed != tc.wantProbe {
				t.Errorf("probe sent = %v, want %v", probed, tc.wantProbe)
			}
			if want := map[bool]int{true: 1}[tc.wantRecheck]; rechecks != want {
				t.Errorf("second read ran %d times, want %d", rechecks, want)
			}
			if !tc.wantHandled {
				if len(resp.Diagnostics) != 0 {
					t.Errorf("unexpected diagnostics: %v", resp.Diagnostics)
				}
				return
			}
			if len(resp.Diagnostics) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %v", len(resp.Diagnostics), resp.Diagnostics)
			}
			d := resp.Diagnostics[0]
			if d.Severity() != tc.wantDiag || d.Summary() != tc.wantSummary {
				t.Errorf("diagnostic = %v %q, want %v %q", d.Severity(), d.Summary(), tc.wantDiag, tc.wantSummary)
			}
			for _, w := range tc.wantDetail {
				if !strings.Contains(d.Detail(), w) {
					t.Errorf("detail %q does not contain %q", d.Detail(), w)
				}
			}
		})
	}
}

func goneProvider(f *fakeCentral, key string) string {
	return fmt.Sprintf(`
provider "zerotier" {
  zerotier_central_v2_url     = %q
  zerotier_central_v2_api_key = %q
}
`, f.srv.URL, key)
}

var goneGroup = fmt.Sprintf(`
resource "zerotier_v2_network_group" "g" {
  org_id = %q
  name   = "lab"
}
`, testOrgID)

func goneNetwork(name string) string {
	return fmt.Sprintf(`
resource "zerotier_v2_network" "n" {
  network_group_id = zerotier_v2_network_group.g.id
  name             = %q
}
`, name)
}

const goneMember = `
resource "zerotier_v2_member" "m" {
  network_id = zerotier_v2_network.n.id
  device_id  = "abcdef0123"
}
`

var goneAccountAndKey = fmt.Sprintf(`
resource "zerotier_v2_service_account" "sa" {
  org_id = %q
  slug   = "ci-bot"
  name   = "CI bot"
}

resource "zerotier_v2_api_key" "k" {
  service_account_id = zerotier_v2_service_account.sa.id
  expires            = "2030-01-01T00:00:00Z"
}
`, testOrgID)

// expectCounts checks the number of objects in the fake.
func (f *fakeCentral) expectCounts(groups, networks, members, accounts, keys int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var got [5]int
		f.lock(func() { got = f.objectCounts() })
		if want := [5]int{groups, networks, members, accounts, keys}; got != want {
			return fmt.Errorf("groups, networks, members, accounts, keys = %v, want %v", got, want)
		}
		return nil
	}
}

// onlyID returns the ID of the single object in m.
func onlyID[T any](t *testing.T, f *fakeCentral, m func() map[string]T) string {
	t.Helper()
	var ids []string
	f.lock(func() {
		for id := range m() {
			ids = append(ids, id)
		}
	})
	if len(ids) != 1 {
		t.Fatalf("expected one object, got %v", ids)
	}
	return ids[0]
}

// adminDelete deletes an object through the API, as a user outside
// Terraform does.
func (f *fakeCentral) adminDelete(t *testing.T, path string) {
	t.Helper()
	if status, body := f.call(t, testAPIKey, "DELETE", path, nil); status != http.StatusOK {
		t.Fatalf("DELETE %s: %d %s", path, status, body)
	}
}

// mark returns the number of requests so far.
func (f *fakeCentral) mark() int {
	var n int
	f.lock(func() { n = len(f.requests) })
	return n
}

// countSince counts the requests equal to req after mark.
func (f *fakeCentral) countSince(mark int, req string) int {
	var n int
	f.lock(func() {
		for _, r := range f.requests[mark:] {
			if r == req {
				n++
			}
		}
	})
	return n
}

var unableToConfirm = regexp.MustCompile(`Unable to confirm that`)

// A key with no role gets 403 for every object. The provider cannot prove
// a delete, so it stops and keeps the state.
func TestNoRoleKeyKeepsState(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("none", roleNone)
	objects := goneGroup + goneNetwork("prod") + goneMember + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + objects},
			{
				Config:      goneProvider(f, "none") + objects,
				ExpectError: unableToConfirm,
			},
			{
				Config: goneProvider(f, testAPIKey) + objects,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: f.expectCounts(1, 1, 1, 1, 1),
			},
		},
	})
}

func TestNetworkDeletedIsRecreated(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod")
	var oldID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					oldID = onlyID(t, f, func() map[string]*fakeNetwork { return f.networks })
					f.adminDelete(t, "/api/v2/network/"+oldID)
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network_group.g", plancheck.ResourceActionNoop),
						plancheck.ExpectResourceAction("zerotier_v2_network.n", plancheck.ResourceActionCreate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					f.expectCounts(1, 1, 0, 0, 0),
					resource.TestCheckResourceAttrWith("zerotier_v2_network.n", "id", func(id string) error {
						if id == oldID {
							return fmt.Errorf("network ID did not change")
						}
						return nil
					}),
				),
			},
		},
	})
}

// A group delete also deletes its networks. The network and the member
// learn this through the org check, because their group is gone too.
func TestGroupDeletedCascades(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod") + goneMember

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					f.adminDelete(t, "/api/v2/network-group/"+onlyID(t, f, func() map[string]*fakeGroup { return f.groups }))
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network_group.g", plancheck.ResourceActionCreate),
						plancheck.ExpectResourceAction("zerotier_v2_network.n", plancheck.ResourceActionCreate),
						plancheck.ExpectResourceAction("zerotier_v2_member.m", plancheck.ResourceActionCreate),
					},
				},
				Check: f.expectCounts(1, 1, 1, 0, 0),
			},
		},
	})
}

// After an API key delete, the service account no longer lists the key.
func TestAPIKeyDeletedIsRecreated(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					f.adminDelete(t, "/api/v2/api-key/"+onlyID(t, f, func() map[string]*fakeKey { return f.keys }))
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_service_account.sa", plancheck.ResourceActionNoop),
						plancheck.ExpectResourceAction("zerotier_v2_api_key.k", plancheck.ResourceActionCreate),
					},
				},
				Check: f.expectCounts(0, 0, 0, 1, 1),
			},
		},
	})
}

func TestServiceAccountDeletedIsRecreated(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					f.adminDelete(t, "/api/v2/service-account/"+onlyID(t, f, func() map[string]*fakeAccount { return f.accounts }))
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_service_account.sa", plancheck.ResourceActionCreate),
						plancheck.ExpectResourceAction("zerotier_v2_api_key.k", plancheck.ResourceActionCreate),
					},
				},
				Check: f.expectCounts(0, 0, 0, 1, 1),
			},
		},
	})
}

// The API key returns 403, but its service account still lists it. So the
// key exists, and the provider must not drop it.
func TestAPIKeyForbiddenButListed(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:   func() { f.lock(func() { f.forbidKeyRead = true }) },
				Config:      config,
				ExpectError: regexp.MustCompile(`Unable to confirm that API key`),
			},
			{
				PreConfig: func() { f.lock(func() { f.forbidKeyRead = false }) },
				Config:    config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: f.expectCounts(0, 0, 0, 1, 1),
			},
		},
	})
}

// takeNetwork removes the only network from the fake without a delete
// record, and returns a function that puts it back.
func takeNetwork(t *testing.T, f *fakeCentral) (restore func()) {
	t.Helper()
	id := onlyID(t, f, func() map[string]*fakeNetwork { return f.networks })
	var n *fakeNetwork
	var members map[string]*fakeMember
	f.lock(func() {
		n, members = f.networks[id], f.members[id]
		delete(f.networks, id)
		delete(f.members, id)
	})
	return func() {
		f.lock(func() {
			f.networks[id], f.members[id] = n, members
		})
	}
}

// A read-only key can read but cannot create. It always gets "not sure"
// for a 403, and the state stays.
func TestReadOnlyKeyIsNotSure(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("ro", roleReadOnly)
	objects := goneGroup + goneNetwork("prod")
	var restore func()

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + objects},
			{
				PreConfig:   func() { restore = takeNetwork(t, f) },
				Config:      goneProvider(f, "ro") + objects,
				ExpectError: regexp.MustCompile(`Unable to confirm that Network`),
			},
			{
				// The network comes back: the state still has it.
				PreConfig: func() { restore() },
				Config:    goneProvider(f, testAPIKey) + objects,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// If the permission check fails, the provider is not sure and says why.
func TestProbeFailureKeepsState(t *testing.T) {
	setRetryBudget(t, 200*time.Millisecond)
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod")
	var restore func()

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					restore = takeNetwork(t, f)
					f.lock(func() { f.permCheckFail = true })
				},
				Config:      config,
				ExpectError: regexp.MustCompile(`(?s)Unable to confirm that Network.*500`),
			},
			{
				PreConfig: func() {
					f.lock(func() { f.permCheckFail = false })
					restore()
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// An import knows only the ID, so the provider has no parent to check. A
// 403 is then "not sure", and nothing goes into the state.
func TestImportThen403IsNotSure(t *testing.T) {
	f := newFakeCentral(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + goneGroup},
			{
				Config:             goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod"),
				ResourceName:       "zerotier_v2_network.n",
				ImportState:        true,
				ImportStateId:      "00000000deadbeef",
				ImportStatePersist: true,
				ExpectError:        unableToConfirm,
			},
			{
				Config: goneProvider(f, testAPIKey) + goneGroup,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// The Read after an import saves the network's org ID. Later reads do not
// look it up again, and a group delete is then detected through the org.
func TestAncestorsBackfilled(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod")
	var groupID, networkID string
	var mark int
	getGroup := func() string { return "GET /api/v2/network-group/" + groupID }
	getNetwork := func() string { return "GET /api/v2/network/" + networkID }

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + goneGroup},
			{
				// The network exists in Central, but not in Terraform.
				PreConfig: func() {
					groupID = onlyID(t, f, func() map[string]*fakeGroup { return f.groups })
					networkID = f.mustCreate(t, "/api/v2/network-group/"+groupID+"/network", map[string]string{"name": "prod"})
					mark = f.mark()
				},
				Config:             config,
				ResourceName:       "zerotier_v2_network.n",
				ImportState:        true,
				ImportStateIdFunc:  func(*terraform.State) (string, error) { return networkID, nil },
				ImportStatePersist: true,
			},
			{
				PreConfig: func() {
					if n := f.countSince(mark, getNetwork()); n != 1 {
						t.Errorf("import read the network %d times, want 1", n)
					}
					if n := f.countSince(mark, getGroup()); n != 1 {
						t.Errorf("import read the group %d times, want 1 (the backfill)", n)
					}
					mark = f.mark()
				},
				RefreshState: true,
			},
			{
				// Each refresh reads the group once for the group resource.
				// A second read would be a backfill that did not stay.
				PreConfig: func() {
					nets, groups := f.countSince(mark, getNetwork()), f.countSince(mark, getGroup())
					if nets == 0 || groups != nets {
						t.Errorf("refresh read the network %d times and the group %d times, want equal counts", nets, groups)
					}
					f.adminDelete(t, "/api/v2/network-group/"+groupID)
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network_group.g", plancheck.ResourceActionCreate),
						plancheck.ExpectResourceAction("zerotier_v2_network.n", plancheck.ResourceActionCreate),
					},
				},
				Check: f.expectCounts(1, 1, 0, 0, 0),
			},
		},
	})
}

// An update keeps the ancestors in private state. The apply that updates
// the network writes the state that the next step reads, so a lost org ID
// would make the group delete below "not sure".
func TestAncestorsSurviveUpdate(t *testing.T) {
	f := newFakeCentral(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod")},
			{
				Config: goneProvider(f, testAPIKey) + goneGroup + goneNetwork("renamed"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network.n", plancheck.ResourceActionUpdate),
					},
				},
			},
			{
				PreConfig: func() {
					f.adminDelete(t, "/api/v2/network-group/"+onlyID(t, f, func() map[string]*fakeGroup { return f.groups }))
				},
				Config: goneProvider(f, testAPIKey) + goneGroup + goneNetwork("renamed"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network.n", plancheck.ResourceActionCreate),
					},
				},
				Check: f.expectCounts(1, 1, 0, 0, 0),
			},
		},
	})
}

// stateFor builds the state of resource r with the given string attributes.
// The other attributes are null.
func stateFor(t *testing.T, r fwresource.Resource, attrs map[string]string) tfsdk.State {
	t.Helper()
	ctx := context.Background()
	var sr fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &sr)
	st := tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(sr.Schema.Type().TerraformType(ctx), nil)}
	for name, v := range attrs {
		if diags := st.SetAttribute(ctx, path.Root(name), v); diags.HasError() {
			t.Fatalf("setting %s: %v", name, diags)
		}
	}
	return st
}

// readDirect calls r.Read the way the framework does: the response starts
// with a copy of the prior state.
func readDirect(r fwresource.Resource, st tfsdk.State) *fwresource.ReadResponse {
	resp := &fwresource.ReadResponse{State: tfsdk.State{Schema: st.Schema, Raw: st.Raw.Copy()}}
	r.Read(context.Background(), fwresource.ReadRequest{State: st}, resp)
	return resp
}

// Each Read must keep its state when a key with no role gets 403. Each
// sub-test covers the wiring of one resource on its own.
func TestEachReadKeepsStateOn403(t *testing.T) {
	saID := "ci-bot@org-" + testOrgID + ".ztsa"
	tests := []struct {
		name  string
		res   func(baseResource) fwresource.Resource
		attrs map[string]string
		want  string
		probe bool // false for a member: a direct call has no private state
	}{
		{
			name:  "network group",
			res:   func(b baseResource) fwresource.Resource { return &networkGroupResource{b} },
			attrs: map[string]string{"id": "g1", "org_id": testOrgID, "name": "lab"},
			want:  "Unable to confirm that Network group g1 was deleted",
			probe: true,
		},
		{
			name:  "network",
			res:   func(b baseResource) fwresource.Resource { return &networkResource{b} },
			attrs: map[string]string{"id": "00000000000000aa", "network_group_id": "g1", "name": "prod"},
			want:  "Unable to confirm that Network 00000000000000aa was deleted",
			probe: true,
		},
		{
			name:  "member",
			res:   func(b baseResource) fwresource.Resource { return &memberResource{b} },
			attrs: map[string]string{"id": "00000000000000aa/abcdef0123", "network_id": "00000000000000aa", "device_id": "abcdef0123"},
			want:  "Unable to confirm that Member 00000000000000aa/abcdef0123 was deleted",
		},
		{
			name:  "service account",
			res:   func(b baseResource) fwresource.Resource { return &serviceAccountResource{b} },
			attrs: map[string]string{"id": saID, "org_id": testOrgID, "slug": "ci-bot", "name": "CI bot"},
			want:  "Unable to confirm that Service account " + saID + " was deleted",
			probe: true,
		},
		{
			name:  "API key",
			res:   func(b baseResource) fwresource.Resource { return &apiKeyResource{b} },
			attrs: map[string]string{"id": "k1", "service_account_id": saID, "expires": "2030-01-01T00:00:00Z"},
			want:  "Unable to confirm that API key k1 was deleted",
			probe: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			f.addKey("none", roleNone)
			client, err := newClient(f.srv.URL, "none", "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			r := tc.res(baseResource{client: client})

			resp := readDirect(r, stateFor(t, r, tc.attrs))

			if resp.State.Raw.IsNull() {
				t.Error("Read removed the resource from state")
			}
			if len(resp.Diagnostics) != 1 || resp.Diagnostics[0].Severity() != diag.SeverityError || resp.Diagnostics[0].Summary() != tc.want {
				t.Errorf("diagnostics = %v, want one error %q", resp.Diagnostics, tc.want)
			}
			var probed bool
			f.lock(func() { probed = slices.Contains(f.requests, "POST "+checkPermissionsPath) })
			if probed != tc.probe {
				t.Errorf("probe sent = %v, want %v", probed, tc.probe)
			}
		})
	}
}

// fakeKeyCentral answers GET service-account with the given status and
// body. It answers the n-th GET api-key/{id} with keyAnswers[n]: 200, 403,
// 404 or 500. With no answers left it repeats the last one, and with none it
// answers 403. It records the paths it gets.
func fakeKeyCentral(t *testing.T, saStatus int, saBody string, keyAnswers ...int) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		seen := 0 // the requests to this path so far, this one included
		for _, p := range paths {
			if p == r.Method+" "+r.URL.Path {
				seen++
			}
		}
		mu.Unlock()
		keyStatus := http.StatusForbidden
		if n := len(keyAnswers); n > 0 {
			keyStatus = keyAnswers[min(seen, n)-1]
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v2/service-account/") {
			w.WriteHeader(saStatus)
			_, _ = w.Write([]byte(saBody))
			return
		}
		w.WriteHeader(keyStatus)
		switch keyStatus {
		case http.StatusOK:
			_, _ = w.Write([]byte(`{"id":"k1","serviceAccountId":"x","description":"","creationTime":"2026-11-03T12:00:00Z","lastModified":"2026-11-03T12:00:00Z"}`))
		case http.StatusInternalServerError:
			_, _ = w.Write([]byte(`{"message":"500 Internal error"}`))
		case http.StatusNotFound:
			_, _ = w.Write([]byte(`{"message":"no Route matched with those values"}`))
		default:
			_, _ = w.Write([]byte(`{"message":"403 Forbidden"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

// The branches of the API key 403 flow that do not run a permission check.
func TestAPIKeyReadForbiddenBranches(t *testing.T) {
	setRetryBudget(t, 100*time.Millisecond)
	saID := "ci-bot@org-" + testOrgID + ".ztsa"
	account := func(keys string) string {
		return fmt.Sprintf(`{"id":%q,"name":"CI bot","description":"","orgId":%q,"apiKeys":[%s],`+
			`"creationTime":"2026-11-03T12:00:00Z","lastModified":"2026-11-03T12:00:00Z"}`, saID, testOrgID, keys)
	}
	listedKey := fmt.Sprintf(`{"id":"k1","serviceAccountId":%q,"description":"","creationTime":"2026-11-03T12:00:00Z","lastModified":"2026-11-03T12:00:00Z"}`, saID)

	tests := []struct {
		name         string
		saID         string
		saStatus     int
		saBody       string
		keyAnswers   []int
		wantKeyReads int // 0: do not check
		wantRemoved  bool
		wantDiag     diag.Severity
		wantSummary  string
		wantDetail   []string
		wantSARead   bool
	}{
		{
			name: "no service account ID", saID: "", wantKeyReads: 1,
			wantDiag: diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{apiKeyNoAccountDetail}, wantSARead: false,
		},
		{
			name: "service account lists the key", saID: saID, saStatus: http.StatusOK, saBody: account(listedKey),
			wantKeyReads: 1,
			wantDiag:     diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{apiKeyListedDetail}, wantSARead: true,
		},
		{
			name: "service account does not list the key", saID: saID, saStatus: http.StatusOK, saBody: account(""),
			wantKeyReads: 2,
			wantRemoved:  true, wantDiag: diag.SeverityWarning, wantSummary: "API key k1 no longer found",
			wantDetail: []string{"returned 403", "does not list it"}, wantSARead: true,
		},
		{
			name: "service account does not list the key, but a second read finds it", saID: saID,
			saStatus: http.StatusOK, saBody: account(""), keyAnswers: []int{http.StatusForbidden, http.StatusOK},
			wantKeyReads: 2,
			wantDiag:     diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{foundAgainDetail}, wantSARead: true,
		},
		{
			name: "service account answers for another account", saID: saID, saStatus: http.StatusOK,
			saBody:       strings.Replace(account(""), "ci-bot@", "other@", 1),
			wantKeyReads: 1,
			wantDiag:     diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{"another service account"}, wantSARead: true,
		},
		{
			name: "service account is gone", saID: saID, saStatus: http.StatusBadRequest,
			saBody:       `{"code":5101,"message":"unknown service account"}`,
			wantKeyReads: 2,
			wantRemoved:  true, wantDiag: diag.SeverityWarning, wantSummary: "API key k1 no longer found",
			wantDetail: []string{"no longer exists"}, wantSARead: true,
		},
		{
			name: "service account is gone, but the second key read fails", saID: saID, saStatus: http.StatusBadRequest,
			saBody:     `{"code":5101,"message":"unknown service account"}`,
			keyAnswers: []int{http.StatusForbidden, http.StatusInternalServerError},
			wantDiag:   diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{"500"}, wantSARead: true,
		},
		{
			name: "service account is gone, but the second key read returns a JSON 404", saID: saID,
			saStatus: http.StatusBadRequest, saBody: `{"code":5101,"message":"unknown service account"}`,
			keyAnswers:   []int{http.StatusForbidden, http.StatusNotFound},
			wantKeyReads: 2,
			wantDiag:     diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{"404"}, wantSARead: true,
		},
		{
			name: "service account answers a JSON 404", saID: saID, saStatus: http.StatusNotFound,
			saBody:       `{"message":"no Route matched with those values"}`,
			wantKeyReads: 1,
			wantDiag:     diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{"could not read service account " + saID, "404"}, wantSARead: true,
		},
		{
			name: "service account read fails", saID: saID, saStatus: http.StatusInternalServerError,
			saBody:       `{"message":"500 Internal error"}`,
			wantKeyReads: 1,
			wantDiag:     diag.SeverityError, wantSummary: "Unable to confirm that API key k1 was deleted",
			wantDetail: []string{"could not read service account " + saID, "500"}, wantSARead: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, paths := fakeKeyCentral(t, tc.saStatus, tc.saBody, tc.keyAnswers...)
			client, err := newClient(srv.URL, "k", "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			r := &apiKeyResource{baseResource{client: client}}
			attrs := map[string]string{"id": "k1", "expires": "2030-01-01T00:00:00Z"}
			if tc.saID != "" {
				attrs["service_account_id"] = tc.saID
			}

			resp := readDirect(r, stateFor(t, r, attrs))

			if removed := resp.State.Raw.IsNull(); removed != tc.wantRemoved {
				t.Errorf("removed = %v, want %v", removed, tc.wantRemoved)
			}
			if n := countIn(*paths, "GET /api/v2/api-key/k1"); tc.wantKeyReads != 0 && n != tc.wantKeyReads {
				t.Errorf("read the key %d times, want %d", n, tc.wantKeyReads)
			}
			if saRead := slices.Contains(*paths, "GET /api/v2/service-account/"+saID); saRead != tc.wantSARead {
				t.Errorf("service account read = %v, want %v", saRead, tc.wantSARead)
			}
			if slices.Contains(*paths, "POST "+checkPermissionsPath) {
				t.Error("a permission check ran")
			}
			if len(resp.Diagnostics) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %v", len(resp.Diagnostics), resp.Diagnostics)
			}
			d := resp.Diagnostics[0]
			if d.Severity() != tc.wantDiag || d.Summary() != tc.wantSummary {
				t.Errorf("diagnostic = %v %q, want %v %q", d.Severity(), d.Summary(), tc.wantDiag, tc.wantSummary)
			}
			for _, w := range tc.wantDetail {
				if !strings.Contains(d.Detail(), w) {
					t.Errorf("detail %q does not contain %q", d.Detail(), w)
				}
			}
			if strings.Contains(d.Detail(), "cannot create objects in its parent") {
				t.Errorf("detail %q names a permission check that did not run", d.Detail())
			}
		})
	}
}

// A gateway in front of Central can answer a JSON 404 for a live object,
// while the permission check still says "allowed". A 404 is never proof of
// a delete: Read reports the error, runs no check, and the state stays.
func TestRoute404KeepsState(t *testing.T) {
	f := newFakeCentral(t)
	config := goneProvider(f, testAPIKey) + goneGroup + goneNetwork("prod") + goneMember + goneAccountAndKey
	var before []string
	var mark int

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					before = f.objectIDs()
					mark = f.mark()
					f.lock(func() { f.route404 = true })
				},
				Config:      config,
				ExpectError: regexp.MustCompile(`(?s)Unable to read .*404`),
			},
			{
				PreConfig: func() {
					f.lock(func() { f.route404 = false })
					if n := f.countSince(mark, "POST "+checkPermissionsPath); n != 0 {
						t.Errorf("sent %d permission checks after a 404, want 0", n)
					}
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: func(*terraform.State) error {
					if after := f.objectIDs(); !slices.Equal(after, before) {
						return fmt.Errorf("objects in the fake = %v, want the original %v", after, before)
					}
					return nil
				},
			},
		},
	})
}

// objectIDs returns the sorted IDs of all objects in the fake.
func (f *fakeCentral) objectIDs() []string {
	var ids []string
	f.lock(func() {
		for id := range f.groups {
			ids = append(ids, "group "+id)
		}
		for id := range f.networks {
			ids = append(ids, "network "+id)
		}
		for id, members := range f.members {
			for dev := range members {
				ids = append(ids, "member "+id+"/"+dev)
			}
		}
		for id := range f.accounts {
			ids = append(ids, "account "+id)
		}
		for id := range f.keys {
			ids = append(ids, "key "+id)
		}
	})
	slices.Sort(ids)
	return ids
}

// Each Read must keep its state and report an error on a JSON 404, also
// when the permission check would say "allowed".
func TestEachReadKeepsStateOn404(t *testing.T) {
	saID := "ci-bot@org-" + testOrgID + ".ztsa"
	tests := []struct {
		name  string
		res   func(baseResource) fwresource.Resource
		attrs map[string]string
		want  string
	}{
		{
			name:  "network group",
			res:   func(b baseResource) fwresource.Resource { return &networkGroupResource{b} },
			attrs: map[string]string{"id": "g1", "org_id": testOrgID, "name": "lab"},
			want:  "Unable to read network group",
		},
		{
			name:  "network",
			res:   func(b baseResource) fwresource.Resource { return &networkResource{b} },
			attrs: map[string]string{"id": "00000000000000aa", "network_group_id": "g1", "name": "prod"},
			want:  "Unable to read network",
		},
		{
			name:  "member",
			res:   func(b baseResource) fwresource.Resource { return &memberResource{b} },
			attrs: map[string]string{"id": "00000000000000aa/abcdef0123", "network_id": "00000000000000aa", "device_id": "abcdef0123"},
			want:  "Unable to read member",
		},
		{
			name:  "service account",
			res:   func(b baseResource) fwresource.Resource { return &serviceAccountResource{b} },
			attrs: map[string]string{"id": saID, "org_id": testOrgID, "slug": "ci-bot", "name": "CI bot"},
			want:  "Unable to read service account",
		},
		{
			name:  "API key",
			res:   func(b baseResource) fwresource.Resource { return &apiKeyResource{b} },
			attrs: map[string]string{"id": "k1", "service_account_id": saID, "expires": "2030-01-01T00:00:00Z"},
			want:  "Unable to read API key",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			f.lock(func() { f.route404 = true })
			client, err := newClient(f.srv.URL, testAPIKey, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			r := tc.res(baseResource{client: client})

			resp := readDirect(r, stateFor(t, r, tc.attrs))

			if resp.State.Raw.IsNull() {
				t.Error("Read removed the resource from state")
			}
			if len(resp.Diagnostics) != 1 || resp.Diagnostics[0].Severity() != diag.SeverityError ||
				resp.Diagnostics[0].Summary() != tc.want || !strings.Contains(resp.Diagnostics[0].Detail(), "404") {
				t.Errorf("diagnostics = %v, want one error %q with the 404", resp.Diagnostics, tc.want)
			}
			if n := f.countSince(0, "POST "+checkPermissionsPath); n != 0 {
				t.Errorf("sent %d permission checks after a 404, want 0", n)
			}
		})
	}
}

// grantDuringCheck makes the fake give key the admin role when a
// permission check arrives, as an admin who adds a role at that moment.
// The check itself then says "allowed".
func grantDuringCheck(f *fakeCentral, key string, armed *atomic.Bool) {
	f.onRequest = func(_, path string) {
		if armed.Load() && path == checkPermissionsPath {
			f.addKey(key, roleAdmin)
		}
	}
}

// The key gets its role between the first GET and the permission check.
// The check says "allowed", but the object exists. The second GET finds it,
// so the state stays.
func TestAccessGrantedDuringReadCheck(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("late", roleNone)
	var armed atomic.Bool
	grantDuringCheck(f, "late", &armed)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + goneGroup},
			{
				PreConfig:   func() { armed.Store(true) },
				Config:      goneProvider(f, "late") + goneGroup,
				ExpectError: regexp.MustCompile(`(?s)Unable to confirm that Network group.*second read found it`),
			},
			{
				PreConfig: func() { armed.Store(false) },
				Config:    goneProvider(f, "late") + goneGroup,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: f.expectCounts(1, 0, 0, 0, 0),
			},
		},
	})
}

// countIn counts the elements of list equal to s.
func countIn(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}
