package zerotierv2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Role names. The server policy (recon/central-v2-src/policy.fga) uses
// Network, ReadOnly and ReadOnly. The published spec uses NetworkGroupEditor,
// NetworkViewer and Viewer for the same three roles. The staging server
// accepted the policy names (see staging/iam-run2.log), so the constants use them.
const (
	roleOnGroup   = "Network"  // on network group 1, for account A (spec: NetworkGroupEditor)
	roleOnNetwork = "ReadOnly" // on network 1, for account B (spec: NetworkViewer)
	roleOnOrg     = "ReadOnly" // on the org, for account C (spec: Viewer)
)

const iamPrefix = "tfrv-f-iam-"

// iamAPI makes raw HTTP calls with one key and returns the status and the
// decoded JSON body (nil when the body is not JSON). The test never prints a key.
type iamAPI struct {
	t       *testing.T
	baseURL string
}

func (a iamAPI) call(key, method, path string, body any) (int, any) {
	a.t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			a.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, a.baseURL+path, r)
	if err != nil {
		a.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// create makes an object with the admin key and fails the test on any other
// answer than 200. It never retries. It returns the "id" or "key" field.
func (a iamAPI) create(admin, path string, body any, field string) string {
	a.t.Helper()
	status, out := a.call(admin, http.MethodPost, path, body)
	m, _ := out.(map[string]any)
	value, _ := m[field].(string)
	if status != http.StatusOK || value == "" {
		a.t.Fatalf("POST %s returned %d with no %q in the body; look for a leftover object named %s*", path, status, field, iamPrefix)
	}
	return value
}

// del removes an object and logs a failure. Cleanup uses it, so it must not stop the test.
func (a iamAPI) del(admin, path string, body any) {
	a.t.Helper()
	if status, _ := a.call(admin, http.MethodDelete, path, body); status != http.StatusOK && status != http.StatusNotFound {
		a.t.Errorf("cleanup: DELETE %s returned %d", path, status)
	}
}

// grant adds one role for one principal. It uses only POST (add) and DELETE
// (remove). Never use PUT: on this server PUT replaces the whole role list of the object.
func (a iamAPI) grant(admin, iamPath, principal, role string) {
	a.t.Helper()
	body := []map[string]any{{"principal": principal, "roles": []string{role}}}
	if status, _ := a.call(admin, http.MethodPost, iamPath, body); status != http.StatusOK {
		a.t.Fatalf("POST %s (role %s) returned %d", iamPath, role, status)
	}
	a.t.Cleanup(func() { a.del(admin, iamPath, body) })
}

func (a iamAPI) serviceAccount(admin, orgID, slug string) (id, key string) {
	a.t.Helper()
	id = fmt.Sprintf("%s%s@org-%s.ztsa", iamPrefix, slug, orgID)
	saPath := "/api/v2/service-account/" + url.PathEscape(id)
	// The ID is known in advance, so the cleanup exists before the POST can fail.
	a.t.Cleanup(func() { a.del(admin, saPath, nil) })
	a.create(admin, "/api/v2/org/"+orgID+"/service-account", map[string]any{"id": id, "name": iamPrefix + slug}, "id")
	key = a.create(admin, saPath+"/api-key", map[string]any{
		"description": iamPrefix + slug,
		"expires":     time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339),
	}, "key")
	return id, key
}

// allowed asks Central if the key may do one thing.
func (a iamAPI) allowed(key, resourceType, id, permission string) bool {
	a.t.Helper()
	status, out := a.call(key, http.MethodPost, "/api/v2/user/check-permissions",
		[]map[string]string{{"resourceType": resourceType, "resourceId": id, "permission": permission}})
	list, _ := out.([]any)
	if status != http.StatusOK || len(list) != 1 {
		a.t.Fatalf("check-permissions %s on %s returned %d", permission, resourceType, status)
	}
	item, _ := list[0].(map[string]any)
	return item["allowed"] == true
}

// iamURLProblem returns why a URL is not safe for this test, or "" when it is
// safe. A zerotier.com host is safe only when its first DNS label contains "staging".
func iamURLProblem(rawURL string) string {
	if strings.Contains(strings.ToLower(rawURL), "central.zerotier.com") {
		return "the URL contains central.zerotier.com"
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "the URL is not valid"
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "the URL has no host"
	}
	if host == "zerotier.com" || strings.HasSuffix(host, ".zerotier.com") {
		if !strings.Contains(strings.SplitN(host, ".", 2)[0], "staging") {
			return "the host is a production zerotier.com host"
		}
	}
	return ""
}

// iamProductionGuard fails the test when the URL may be a production Central.
func iamProductionGuard(t *testing.T, rawURL string) {
	t.Helper()
	if problem := iamURLProblem(rawURL); problem != "" {
		t.Fatalf("ZEROTIER_CENTRAL_V2_URL is not safe: %s. This test changes IAM roles and must not run against production Central", problem)
	}
}

func TestIAMURLProblem(t *testing.T) {
	for url, safe := range map[string]bool{
		"":                                          false,
		"https://central.zerotier.com":              false,
		"https://CENTRAL.ZEROTIER.COM":              false,
		"https://central.zerotier.com.":             false,
		"https://zerotier.com":                      false,
		"https://my.zerotier.com":                   false,
		"https://developer.zerotier.com":            false,
		"https://x-staging.zerotier.com":            true,
		"http://127.0.0.1:8080":                     true,
		"https://central.example.test":              true,
		"https://example.test/central.zerotier.com": false,
	} {
		if got := iamURLProblem(url) == ""; got != safe {
			t.Errorf("iamURLProblem(%q) safe = %v, want %v", url, got, safe)
		}
	}
}

// useKey makes the provider read this key from the environment. No key goes
// into a config string, because Terraform can print config text in an error.
func useKey(t *testing.T, key string) func() {
	return func() { t.Setenv("ZEROTIER_CENTRAL_V2_API_KEY", key) }
}

// Records the staging measurement of the permission rules (design section 9)
// for three kinds of key: a role on one network group, a read-only role on one
// network, and a read-only role on the org. Run it only against a
// non-production Central.
func TestAccScopedAndReadOnlyKeys(t *testing.T) {
	if os.Getenv("TF_ACC") != "1" {
		t.Skip("set TF_ACC=1 to run acceptance tests against Central V2")
	}
	if os.Getenv("ZEROTIER_CENTRAL_V2_IAM_TESTS") != "1" {
		t.Skip("set ZEROTIER_CENTRAL_V2_IAM_TESTS=1 to run the IAM test (it changes roles)")
	}
	iamProductionGuard(t, os.Getenv("ZEROTIER_CENTRAL_V2_URL"))
	env := accPreCheck(t)
	api := iamAPI{t: t, baseURL: strings.TrimRight(env.url, "/")}
	admin := env.apiKey

	// Two groups with one network each. Cleanup runs last-in first-out, so
	// the grants go first, then the accounts, then the networks, then the groups.
	var groups, nets []string
	for _, n := range []string{"1", "2"} {
		g := api.create(admin, "/api/v2/org/"+env.orgID+"/network-group", map[string]any{"name": iamPrefix + "g" + n}, "id")
		groups = append(groups, g)
		t.Cleanup(func() {
			time.Sleep(11 * time.Second) // Central needs time to release the group after its network is deleted
			api.del(admin, "/api/v2/network-group/"+g, nil)
		})
		nw := api.create(admin, "/api/v2/network-group/"+g+"/network", map[string]any{"name": iamPrefix + "n" + n}, "id")
		nets = append(nets, nw)
		t.Cleanup(func() { api.del(admin, "/api/v2/network/"+nw, nil) })
	}
	group1, group2, net1 := groups[0], groups[1], nets[0]

	accountA, keyA := api.serviceAccount(admin, env.orgID, "a")
	accountB, keyB := api.serviceAccount(admin, env.orgID, "b")
	accountC, keyC := api.serviceAccount(admin, env.orgID, "c")
	api.grant(admin, "/api/v2/network-group/"+group1+"/iam", accountA, roleOnGroup)
	api.grant(admin, "/api/v2/network/"+net1+"/iam", accountB, roleOnNetwork)
	api.grant(admin, "/api/v2/org/"+env.orgID+"/iam", accountC, roleOnOrg)
	time.Sleep(2 * time.Second) // Central needs a moment to apply new roles

	expect := func(what string, got, want any) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got %v, want %v", what, got, want)
		}
	}

	// Key A: a role on group 1 only.
	expect("A createNetwork on group 1", api.allowed(keyA, "network_group", group1, "createNetwork"), true)
	expect("A createNetwork on group 2", api.allowed(keyA, "network_group", group2, "createNetwork"), false)
	expect("A createNetworkGroup on org", api.allowed(keyA, "org", env.orgID, "createNetworkGroup"), false)

	// Key B: read-only on network 1.
	expect("B createNetwork on group 1", api.allowed(keyB, "network_group", group1, "createNetwork"), false)

	// Key C: read-only on the org.
	status, _ := api.call(keyC, http.MethodGet, "/api/v2/network/"+net1, nil)
	expect("C GET network 1", status, http.StatusOK)
	status, _ = api.call(keyC, http.MethodDelete, "/api/v2/network/"+net1, nil)
	expect("C DELETE network 1", status, http.StatusForbidden)

	// Terraform with these keys. Terraform owns a network in group 2. Key A
	// cannot read it, so the plan must say "Unable to confirm" and keep the
	// state. Key C can read it but cannot delete it, so the destroy must stop.
	network := fmt.Sprintf("\nresource \"zerotier_v2_network\" \"n\" {\n  network_group_id = %q\n  name             = %q\n}\n", group2, iamPrefix+"tf")
	var tfNetworkID string
	// The final destroy of resource.Test uses the last step that ran. If a
	// step fails half way, the key of that step may not delete the network.
	// This cleanup runs before the group cleanups because it is registered later.
	t.Cleanup(func() {
		if tfNetworkID != "" {
			api.del(admin, "/api/v2/network/"+tfNetworkID, nil)
		}
	})
	resource.Test(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				PreConfig: useKey(t, admin),
				Config:    accProvider + network,
				Check: func(s *terraform.State) error {
					tfNetworkID = s.RootModule().Resources["zerotier_v2_network.n"].Primary.ID
					return nil
				},
			},
			{
				PreConfig:   useKey(t, keyA),
				Config:      accProvider + network,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Unable\s+to\s+confirm`),
			},
			{
				PreConfig:   useKey(t, keyC),
				Config:      accProvider + network,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`cannot\s+delete`),
			},
			{
				// The state still holds the same network, so the plan is empty.
				// The admin key sees the network and the final destroy removes it.
				PreConfig: func() {
					useKey(t, admin)()
					status, _ := api.call(admin, http.MethodGet, "/api/v2/network/"+tfNetworkID, nil)
					expect("network after refused destroy (admin GET)", status, http.StatusOK)
				},
				Config: accProvider + network,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.TestCheckResourceAttrPtr("zerotier_v2_network.n", "id", &tfNetworkID),
			},
		},
	})
}
