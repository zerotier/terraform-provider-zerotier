package zerotierv2

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

var cannotDelete = regexp.MustCompile(`cannot delete`)

// expectNone fails the test if the fake still has objects.
func (f *fakeCentral) expectNone(t *testing.T) {
	t.Helper()
	if err := f.expectCounts(0, 0, 0, 0, 0)(nil); err != nil {
		t.Error(err)
	}
}

// A read-only key can read every object but cannot delete one. The destroy
// must fail, and each object must stay in Central and in the state. A later
// destroy as the admin then finds the objects and deletes them.
func TestDestroyWithReadOnlyKeyFails(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("ro", roleReadOnly)
	objects := goneGroup + goneNetwork("prod") + goneMember + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + objects},
			{
				Config:      goneProvider(f, "ro") + objects,
				Destroy:     true,
				ExpectError: cannotDelete,
			},
			{
				PreConfig: func() {
					if err := f.expectCounts(1, 1, 1, 1, 1)(nil); err != nil {
						t.Errorf("after the failed destroy: %v", err)
					}
				},
				Config:  goneProvider(f, testAPIKey) + objects,
				Destroy: true,
			},
		},
	})
	f.expectNone(t)
}

// An API key that Terraform fails to delete is a live secret. It must stay
// in the state, so that a later destroy can still delete it.
func TestDestroyAPIKeyWithReadOnlyKey(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("ro", roleReadOnly)
	var secret string

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config: goneProvider(f, testAPIKey) + goneAccountAndKey,
				Check: func(s *terraform.State) error {
					secret = s.RootModule().Resources["zerotier_v2_api_key.k"].Primary.Attributes["key"]
					return nil
				},
			},
			{
				Config:      goneProvider(f, "ro") + goneAccountAndKey,
				Destroy:     true,
				ExpectError: cannotDelete,
			},
			{
				// Do not show the secret in the test output.
				PreConfig: func() {
					if status, _ := f.call(t, secret, "GET", "/api/v2/org", nil); status != http.StatusOK {
						t.Errorf("the key secret got %d after the failed destroy, want 200", status)
					}
				},
				Config: goneProvider(f, testAPIKey) + goneAccountAndKey,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.TestCheckResourceAttrSet("zerotier_v2_api_key.k", "key"),
			},
			{
				Config:  goneProvider(f, testAPIKey) + goneAccountAndKey,
				Destroy: true,
			},
		},
	})
	f.expectNone(t)
	if status, _ := f.call(t, secret, "GET", "/api/v2/org", nil); status != http.StatusUnauthorized {
		t.Errorf("the key secret got %d after the destroy, want 401", status)
	}
}

// The destroy plan skips the refresh here. So Delete, not Read, finds that
// the network and its member are gone. The admin key proves it with the
// permission check, and the destroy passes.
func TestDestroyAlreadyDeleted(t *testing.T) {
	f := newFakeCentral(t)
	objects := goneGroup + goneNetwork("prod") + goneMember
	var mark int

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		AdditionalCLIOptions:     &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + objects},
			{
				PreConfig: func() {
					f.adminDelete(t, "/api/v2/network/"+onlyID(t, f, func() map[string]*fakeNetwork { return f.networks }))
					mark = f.mark()
				},
				Config:  goneProvider(f, testAPIKey) + objects,
				Destroy: true,
			},
		},
	})
	f.expectNone(t)
	if f.countSince(mark, "POST "+checkPermissionsPath) == 0 {
		t.Error("no permission check ran: Delete did not see the 403")
	}
}

// A key with no role gets 403 for every object. The destroy plan skips the
// refresh, because Read would stop first with the same error. Delete cannot
// prove that the objects are gone, so the destroy fails and they stay.
func TestDestroyWithNoRoleKeyFails(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("none", roleNone)
	objects := goneGroup + goneNetwork("prod") + goneMember + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		AdditionalCLIOptions:     &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + objects},
			{
				Config:      goneProvider(f, "none") + objects,
				Destroy:     true,
				ExpectError: unableToConfirm,
			},
			{
				PreConfig: func() {
					if err := f.expectCounts(1, 1, 1, 1, 1)(nil); err != nil {
						t.Errorf("after the failed destroy: %v", err)
					}
				},
				Config:  goneProvider(f, testAPIKey) + objects,
				Destroy: true,
			},
		},
	})
	f.expectNone(t)
}

// deleteDirect calls r.Delete the way the framework does.
func deleteDirect(r fwresource.Resource, st tfsdk.State) *fwresource.DeleteResponse {
	resp := &fwresource.DeleteResponse{State: tfsdk.State{Schema: st.Schema, Raw: st.Raw.Copy()}}
	r.Delete(context.Background(), fwresource.DeleteRequest{State: st}, resp)
	return resp
}

// Each Delete must fail when a read-only key gets 403 and the object is
// still there, and when the DELETE gets a JSON 404. A destroy stops at the
// first failure, so each sub-test covers the wiring of one resource on its
// own.
func TestEachDeleteFailsWithoutProof(t *testing.T) {
	saPath := "/api/v2/org/" + testOrgID + "/service-account"
	saID := "ci-bot@org-" + testOrgID + ".ztsa"
	newGroup := func(t *testing.T, f *fakeCentral) string {
		return f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "lab"})
	}
	newNetwork := func(t *testing.T, f *fakeCentral) (string, string) {
		g := newGroup(t, f)
		return g, f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "prod"})
	}

	// Each setup makes the object as the admin. It returns the state
	// attributes, the summary, the kind and ID in the detail, and the
	// DELETE request.
	tests := []struct {
		name  string
		res   func(baseResource) fwresource.Resource
		setup func(*testing.T, *fakeCentral) (attrs map[string]string, summary, object, del string)
	}{
		{
			name: "network group",
			res:  func(b baseResource) fwresource.Resource { return &networkGroupResource{b} },
			setup: func(t *testing.T, f *fakeCentral) (map[string]string, string, string, string) {
				g := newGroup(t, f)
				return map[string]string{"id": g, "org_id": testOrgID, "name": "lab"},
					"Unable to delete network group", "Network group " + g, "DELETE /api/v2/network-group/" + g
			},
		},
		{
			name: "network",
			res:  func(b baseResource) fwresource.Resource { return &networkResource{b} },
			setup: func(t *testing.T, f *fakeCentral) (map[string]string, string, string, string) {
				g, n := newNetwork(t, f)
				return map[string]string{"id": n, "network_group_id": g, "name": "prod"},
					"Unable to delete network", "Network " + n, "DELETE /api/v2/network/" + n
			},
		},
		{
			name: "member",
			res:  func(b baseResource) fwresource.Resource { return &memberResource{b} },
			setup: func(t *testing.T, f *fakeCentral) (map[string]string, string, string, string) {
				_, n := newNetwork(t, f)
				if status, out := f.call(t, testAPIKey, "POST", "/api/v2/network/"+n+"/member/abcdef0123", map[string]string{}); status != http.StatusOK {
					t.Fatalf("member create: %d %s", status, out)
				}
				id := n + "/abcdef0123"
				return map[string]string{"id": id, "network_id": n, "device_id": "abcdef0123"},
					"Unable to delete member", "Member " + id, "DELETE /api/v2/network/" + n + "/member"
			},
		},
		{
			name: "service account",
			res:  func(b baseResource) fwresource.Resource { return &serviceAccountResource{b} },
			setup: func(t *testing.T, f *fakeCentral) (map[string]string, string, string, string) {
				f.mustCreate(t, saPath, map[string]string{"id": saID, "name": "CI bot"})
				return map[string]string{"id": saID, "org_id": testOrgID, "slug": "ci-bot", "name": "CI bot"},
					"Unable to delete service account", "Service account " + saID, "DELETE /api/v2/service-account/" + saID
			},
		},
		{
			name: "API key",
			res:  func(b baseResource) fwresource.Resource { return &apiKeyResource{b} },
			setup: func(t *testing.T, f *fakeCentral) (map[string]string, string, string, string) {
				f.mustCreate(t, saPath, map[string]string{"id": saID, "name": "CI bot"})
				k := f.mustCreate(t, "/api/v2/service-account/"+saID+"/api-key", map[string]string{"expires": "2030-01-01T00:00:00Z"})
				return map[string]string{"id": k, "service_account_id": saID, "expires": "2030-01-01T00:00:00Z"},
					"Unable to delete API key", "API key " + k, "DELETE /api/v2/api-key/" + k
			},
		},
	}

	// The second case: an admin key, and a gateway that answers each object
	// route with a JSON 404. The permission check would say "allowed", but a
	// 404 is never proof, so no check runs.
	cases := []struct {
		name     string
		key      string
		route404 bool
		detail   string
	}{
		{name: "read-only key", key: "ro", detail: "cannot delete"},
		{name: "JSON 404", key: testAPIKey, route404: true, detail: "404"},
	}

	for _, c := range cases {
		for _, tc := range tests {
			t.Run(c.name+"/"+tc.name, func(t *testing.T) {
				f := newFakeCentral(t)
				f.addKey("ro", roleReadOnly)
				attrs, summary, object, del := tc.setup(t, f)
				var before [5]int
				f.lock(func() {
					before = f.objectCounts()
					f.route404 = c.route404
				})
				client, err := newClient(f.srv.URL, c.key, "test", nil)
				if err != nil {
					t.Fatal(err)
				}
				r := tc.res(baseResource{client: client})
				mark := f.mark()

				resp := deleteDirect(r, stateFor(t, r, attrs))

				if len(resp.Diagnostics) != 1 {
					t.Fatalf("got %d diagnostics, want 1: %v", len(resp.Diagnostics), resp.Diagnostics)
				}
				d := resp.Diagnostics[0]
				if d.Severity() != diag.SeverityError || d.Summary() != summary {
					t.Errorf("diagnostic = %v %q, want an error %q", d.Severity(), d.Summary(), summary)
				}
				for _, w := range []string{c.detail, object} {
					if !strings.Contains(d.Detail(), w) {
						t.Errorf("detail %q does not contain %q", d.Detail(), w)
					}
				}
				if resp.State.Raw.IsNull() {
					t.Error("Delete removed the resource from state")
				}
				var after [5]int
				f.lock(func() { after = f.objectCounts() })
				if after != before {
					t.Errorf("objects in the fake = %v after Delete, want %v", after, before)
				}
				if n := f.countSince(mark, del); n != 1 {
					t.Errorf("sent %q %d times, want 1", del, n)
				}
				if n := f.countSince(mark, "POST "+checkPermissionsPath); n != 0 {
					t.Errorf("sent %d permission checks, want 0", n)
				}
			})
		}
	}
}

// objectCounts returns the number of groups, networks, members, service
// accounts and API keys. Call it inside f.lock.
func (f *fakeCentral) objectCounts() [5]int {
	got := [5]int{len(f.groups), len(f.networks), 0, len(f.accounts), len(f.keys)}
	for _, m := range f.members {
		got[2] += len(m)
	}
	return got
}

// The rules of deleteGone, one case each.
func TestDeleteGone(t *testing.T) {
	apiErr := func(status int, body string) error {
		return newAPIError(&http.Response{StatusCode: status}, []byte(body))
	}
	forbiddenErr := apiErr(http.StatusForbidden, `{"message":"403 Forbidden"}`)
	notFoundErr := apiErr(http.StatusNotFound, `{"message":"no Route matched with those values"}`)
	unknownMember := apiErr(http.StatusBadRequest, `{"code":4101,"message":"unknown network member"}`)
	serverErr := apiErr(http.StatusInternalServerError, `{"message":"500 Internal error"}`)
	found := error(nil)

	tests := []struct {
		name      string
		key       fakeRole
		permFail  bool
		deleteErr error
		gets      []error // the answer to each GET, in order; nil means "found"
		wantProbe bool
		want      string // "" for nil, else a part of the error
		wantSure  bool   // false when the error is "not sure"
	}{
		{name: "delete passed", key: roleAdmin, deleteErr: nil},
		{name: "delete says gone", key: roleAdmin, deleteErr: unknownMember},
		{name: "delete fails", key: roleAdmin, deleteErr: serverErr, want: "500", wantSure: true},
		{
			name: "403 and the object is still there", key: roleAdmin, deleteErr: forbiddenErr, gets: []error{found},
			want: "the API key cannot delete this object (403)", wantSure: true,
		},
		{name: "403 and the get says gone", key: roleAdmin, deleteErr: forbiddenErr, gets: []error{unknownMember}},
		{
			name: "403 twice and the key can create in the parent", key: roleAdmin, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr, forbiddenErr}, wantProbe: true,
		},
		{
			name: "403 twice, the key can create, and the second get says gone", key: roleAdmin, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr, unknownMember}, wantProbe: true,
		},
		{
			name: "403 twice, the key can create, and the second get finds the object", key: roleAdmin, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr, found}, wantProbe: true, want: "the API key cannot delete this object (403)", wantSure: true,
		},
		{
			name: "403 twice, the key can create, and the second get fails", key: roleAdmin, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr, serverErr}, wantProbe: true, want: "500", wantSure: true,
		},
		{
			name: "403 twice and the key cannot create in the parent", key: roleNone, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr}, wantProbe: true, want: notSureDetail,
		},
		{
			name: "403 twice and the check fails", key: roleAdmin, permFail: true, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr}, wantProbe: true, want: "500 after retries",
		},
		{
			name: "403 and the get fails", key: roleAdmin, deleteErr: forbiddenErr, gets: []error{serverErr},
			want: "500", wantSure: true,
		},
		// A 404 of any kind is an ordinary error, never a step of a proof.
		{name: "JSON 404 on the delete", key: roleAdmin, deleteErr: notFoundErr, want: "404", wantSure: true},
		{
			name: "403 and the get returns a JSON 404", key: roleAdmin, deleteErr: forbiddenErr,
			gets: []error{notFoundErr}, want: "404", wantSure: true,
		},
		{
			name: "403 twice, the key can create, and the second get returns a JSON 404", key: roleAdmin, deleteErr: forbiddenErr,
			gets: []error{forbiddenErr, notFoundErr}, wantProbe: true, want: "404", wantSure: true,
		},
	}

	setRetryBudget(t, 100*time.Millisecond)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCentral(t)
			f.addKey("k", tc.key)
			f.lock(func() { f.permCheckFail = tc.permFail })
			g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "lab"})
			client, err := newClient(f.srv.URL, "k", "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			r := &baseResource{client: client}
			var gets int
			get := func(context.Context) error {
				gets++
				if gets > len(tc.gets) {
					t.Errorf("get ran %d times, want at most %d", gets, len(tc.gets))
					return nil
				}
				return tc.gets[gets-1]
			}
			mark := f.mark()

			err = r.deleteGone(context.Background(), tc.deleteErr, get, []container{groupContainer(g)})

			if gets != len(tc.gets) {
				t.Errorf("get ran %d times, want %d", gets, len(tc.gets))
			}
			if probed := f.countSince(mark, "POST "+checkPermissionsPath) > 0; probed != tc.wantProbe {
				t.Errorf("probe sent = %v, want %v", probed, tc.wantProbe)
			}
			if tc.want == "" {
				if err != nil {
					t.Errorf("deleteGone = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("deleteGone = %v, want an error with %q", err, tc.want)
			}
			var ns *notSureError
			if sure := !errors.As(err, &ns); sure != tc.wantSure {
				t.Errorf("sure = %v, want %v", sure, tc.wantSure)
			}
		})
	}
}

// A gateway in front of Central can answer a JSON 404 to a DELETE of a live
// object, while the permission check says "allowed". A 404 is never proof,
// so the destroy fails and the objects stay in Central and in the state.
func TestRoute404DestroyFails(t *testing.T) {
	f := newFakeCentral(t)
	objects := goneGroup + goneNetwork("prod") + goneMember + goneAccountAndKey

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		AdditionalCLIOptions:     &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: goneProvider(f, testAPIKey) + objects},
			{
				PreConfig:   func() { f.lock(func() { f.route404 = true }) },
				Config:      goneProvider(f, testAPIKey) + objects,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`(?s)Unable to delete .*404`),
			},
			{
				PreConfig: func() {
					f.lock(func() { f.route404 = false })
					if err := f.expectCounts(1, 1, 1, 1, 1)(nil); err != nil {
						t.Errorf("after the failed destroy: %v", err)
					}
				},
				Config:  goneProvider(f, testAPIKey) + objects,
				Destroy: true,
			},
		},
	})
	f.expectNone(t)
}

// The key gets its role between the GET after the DELETE and the permission
// check. The check says "allowed", but a second GET finds the object. The
// Delete fails and the object stays.
func TestAccessGrantedDuringDeleteCheck(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("late", roleNone)
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "lab"})
	var armed atomic.Bool
	armed.Store(true)
	grantDuringCheck(f, "late", &armed)
	client, err := newClient(f.srv.URL, "late", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &networkGroupResource{baseResource{client: client}}
	mark := f.mark()

	resp := deleteDirect(r, stateFor(t, r, map[string]string{"id": g, "org_id": testOrgID, "name": "lab"}))

	if len(resp.Diagnostics) != 1 || resp.Diagnostics[0].Summary() != "Unable to delete network group" ||
		!strings.Contains(resp.Diagnostics[0].Detail(), "cannot delete") {
		t.Errorf("diagnostics = %v, want one error that says the key cannot delete", resp.Diagnostics)
	}
	if n := f.countSince(mark, "GET /api/v2/network-group/"+g); n != 2 {
		t.Errorf("read the group %d times, want 2", n)
	}
	if err := f.expectCounts(1, 0, 0, 0, 0)(nil); err != nil {
		t.Error(err)
	}
}
