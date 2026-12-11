package zerotierv2

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// call sends one request to the fake with a bearer key. It returns the
// status and the body. Call it only from the test goroutine: it uses
// t.Fatal. Other goroutines use send.
func (f *fakeCentral) call(t *testing.T, key, method, path string, body any) (int, string) {
	t.Helper()
	status, out, err := f.send(key, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return status, out
}

// send is call without a *testing.T. It returns an error instead.
func (f *fakeCentral) send(key, method, path string, body any) (int, string, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, "", err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, f.srv.URL+path, rdr)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(out)), nil
}

// mustCreate makes an object as the admin and returns its ID.
func (f *fakeCentral) mustCreate(t *testing.T, path string, body any) string {
	t.Helper()
	status, out := f.call(t, testAPIKey, "POST", path, body)
	if status != 200 {
		t.Fatalf("POST %s: %d %s", path, status, out)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatal(err)
	}
	return obj.ID
}

func expectStatus(t *testing.T, label string, got, want int) {
	t.Helper()
	if got != want {
		t.Errorf("%s: status %d, want %d", label, got, want)
	}
}

func TestFakeNoRoleKey(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("none", roleNone)
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})

	status, body := f.call(t, "none", "GET", "/api/v2/org", nil)
	expectStatus(t, "none GET org", status, 200)
	if body != `{"items":[]}` {
		t.Errorf("none GET org body %s", body)
	}
	status, body = f.call(t, "none", "GET", "/api/v2/network", nil)
	expectStatus(t, "none GET network list", status, 200)
	if body != `{"items":[]}` {
		t.Errorf("none GET network body %s", body)
	}
	status, body = f.call(t, testAPIKey, "GET", "/api/v2/org", nil)
	expectStatus(t, "admin GET org", status, 200)
	if want := fmt.Sprintf(`{"items":[{"id":%q,"name":"test"}]}`, testOrgID); body != want {
		t.Errorf("admin GET org body %s, want %s", body, want)
	}
	status, _ = f.call(t, "none", "GET", "/api/v2/network-group/"+g, nil)
	expectStatus(t, "none GET group", status, 403)
	status, _ = f.call(t, "none", "GET", "/api/v2/org/"+testOrgID+"/subscription", nil)
	expectStatus(t, "none GET subscription", status, 403)
	status, _ = f.call(t, "none", "POST", "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "x"})
	expectStatus(t, "none POST group", status, 403)
	status, _ = f.call(t, "bad", "GET", "/api/v2/org", nil)
	expectStatus(t, "bad key", status, 401)
	f.lock(func() {
		if f.unauthorized != 1 {
			t.Errorf("unauthorized = %d, want 1", f.unauthorized)
		}
	})
}

func TestFakeReadOnlyKey(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("ro", roleReadOnly)
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})

	status, _ := f.call(t, "ro", "GET", "/api/v2/network-group/"+g, nil)
	expectStatus(t, "ro GET group", status, 200)
	status, _ = f.call(t, "ro", "DELETE", "/api/v2/network-group/"+g, nil)
	expectStatus(t, "ro DELETE group", status, 403)
	status, _ = f.call(t, "ro", "POST", "/api/v2/network-group/"+g, map[string]string{"name": "x"})
	expectStatus(t, "ro POST group", status, 403)
	f.lock(func() {
		if _, ok := f.groups[g]; !ok {
			t.Error("group was deleted by a read-only key")
		}
	})
}

func (f *fakeCentral) permissions(t *testing.T, key string, items ...[3]string) (int, []bool) {
	t.Helper()
	var req []map[string]string
	for _, i := range items {
		req = append(req, map[string]string{"resourceType": i[0], "resourceId": i[1], "permission": i[2]})
	}
	status, body := f.call(t, key, "POST", "/api/v2/user/check-permissions", req)
	var resp []struct {
		Allowed bool `json:"allowed"`
	}
	var out []bool
	if status == 200 {
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		for _, r := range resp {
			out = append(out, r.Allowed)
		}
	}
	return status, out
}

func TestFakeCheckPermissions(t *testing.T) {
	f := newFakeCentral(t)
	f.addKey("none", roleNone)
	f.addKey("ro", roleReadOnly)
	live := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "live"})
	dead := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "dead"})
	f.call(t, testAPIKey, "DELETE", "/api/v2/network-group/"+dead, nil)

	check := func(label, key string, item [3]string, want bool) {
		t.Helper()
		status, got := f.permissions(t, key, item)
		if status != 200 || len(got) != 1 || got[0] != want {
			t.Errorf("%s: status %d, allowed %v, want %v", label, status, got, want)
		}
	}
	check("admin live group", testAPIKey, [3]string{"network_group", live, "createNetwork"}, true)
	check("admin list on live group", testAPIKey, [3]string{"network_group", live, "listNetworks"}, true)
	check("admin deleted group", testAPIKey, [3]string{"network_group", dead, "createNetwork"}, false)
	check("admin org", testAPIKey, [3]string{"org", testOrgID, "createServiceAccount"}, true)
	check("admin other org", testAPIKey, [3]string{"org", "other", "createNetworkGroup"}, false)
	check("none live group", "none", [3]string{"network_group", live, "createNetwork"}, false)
	check("read-only create", "ro", [3]string{"network_group", live, "createNetwork"}, false)
	check("read-only list", "ro", [3]string{"network_group", live, "listNetworks"}, true)

	status, _ := f.permissions(t, testAPIKey, [3]string{"network", live, "updateNetwork"})
	expectStatus(t, "wrong permission name", status, 500)
	status, _ = f.permissions(t, testAPIKey, [3]string{"network_group", live, "createNetworkGroup"})
	expectStatus(t, "name for another type", status, 500)

	f.lock(func() { f.permCheckFail = true })
	status, _ = f.permissions(t, testAPIKey, [3]string{"network_group", live, "createNetwork"})
	expectStatus(t, "permCheckFail", status, 500)
}

func TestFakeErrorWindow(t *testing.T) {
	f := newFakeCentral(t)
	f.errorWindow = 200 * time.Millisecond
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})
	read := f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "read"})
	unread := f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "unread"})

	status, _ := f.call(t, testAPIKey, "GET", "/api/v2/network/"+read, nil)
	expectStatus(t, "GET before delete", status, 200)
	status, _ = f.call(t, testAPIKey, "DELETE", "/api/v2/network/"+read, nil)
	expectStatus(t, "DELETE", status, 200)
	status, body := f.call(t, testAPIKey, "GET", "/api/v2/network/"+read, nil)
	expectStatus(t, "GET in window", status, 500)
	if body != `{"message":"500 Internal error"}` {
		t.Errorf("window body %s", body)
	}
	status, _ = f.call(t, testAPIKey, "DELETE", "/api/v2/network/"+read, nil)
	expectStatus(t, "DELETE in window", status, 500)

	status, _ = f.call(t, testAPIKey, "DELETE", "/api/v2/network/"+unread, nil)
	expectStatus(t, "DELETE unread", status, 200)
	status, _ = f.call(t, testAPIKey, "GET", "/api/v2/network/"+unread, nil)
	expectStatus(t, "GET unread in window", status, 403)

	time.Sleep(250 * time.Millisecond)
	status, _ = f.call(t, testAPIKey, "GET", "/api/v2/network/"+read, nil)
	expectStatus(t, "GET after window", status, 403)
}

// The test holds one status call open with holdWrite while a second member
// write runs, so the overlap does not depend on timing.
func TestFakeStatusRace(t *testing.T) {
	f := newFakeCentral(t)
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})
	n := f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "n"})
	member := func(i int) string { return fmt.Sprintf("/api/v2/network/%s/member/%010x", n, i) }
	statusOf := func(i int) string {
		var s string
		f.lock(func() { s = f.members[n][fmt.Sprintf("%010x", i)].Status })
		return s
	}
	f.call(t, testAPIKey, "POST", member(1), map[string]string{"name": "one"})

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.lock(func() {
		f.holdWrite = func() {
			held := false
			once.Do(func() { held = true })
			if held {
				close(entered)
				<-release
			}
		}
	})
	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		status, body, err := f.send(testAPIKey, "POST", member(1)+"/authorize", nil)
		done <- result{status, body, err}
	}()
	select {
	case <-entered:
	case res := <-done:
		t.Fatalf("the status call ended before the fake held it: %+v", res)
	}
	// Use send, not call: the held request must be released before the
	// test can stop, or the server cannot close.
	status2, body2, err2 := f.send(testAPIKey, "POST", member(2), map[string]string{"name": "two"})
	close(release)
	res := <-done
	if err2 != nil || status2 != 200 {
		t.Errorf("second write: %d %s %v", status2, body2, err2)
	}
	if res.err != nil {
		t.Fatal(res.err)
	}
	expectStatus(t, "overlapped status call", res.status, 200)
	if !strings.Contains(res.body, `"status":"not_authorized"`) {
		t.Errorf("overlapped status call changed the status: %s", res.body)
	}
	if got := statusOf(1); got != "not_authorized" {
		t.Errorf("status after the overlapped call = %q, want not_authorized", got)
	}

	f.lock(func() { f.holdWrite = nil })
	for i := 1; i <= 16; i++ {
		f.call(t, testAPIKey, "POST", member(i), map[string]string{"name": "m"})
		f.call(t, testAPIKey, "POST", member(i)+"/authorize", nil)
	}
	for i := 1; i <= 16; i++ {
		if got := statusOf(i); got != "authorized" {
			t.Errorf("serial writes: member %d is %q, want authorized", i, got)
		}
	}
}

func TestFakeStatusSwitches(t *testing.T) {
	f := newFakeCentral(t)
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})
	n := f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "n"})
	member := "/api/v2/network/" + n + "/member/0000000001"
	f.call(t, testAPIKey, "POST", member, map[string]string{"name": "m"})

	f.lock(func() { f.stuckStatus = true })
	status, body := f.call(t, testAPIKey, "POST", member+"/authorize", nil)
	expectStatus(t, "stuck", status, 200)
	if !strings.Contains(body, `"status":"not_authorized"`) {
		t.Errorf("stuck status changed: %s", body)
	}
	f.lock(func() { f.stuckStatus = false; f.failStatus = http.StatusBadGateway })
	status, _ = f.call(t, testAPIKey, "POST", member+"/authorize", nil)
	expectStatus(t, "failStatus", status, 502)
	f.lock(func() { f.failStatus = 0 })
	status, body = f.call(t, testAPIKey, "POST", member+"/authorize", nil)
	expectStatus(t, "normal", status, 200)
	if !strings.Contains(body, `"status":"authorized"`) {
		t.Errorf("normal status call did not authorize: %s", body)
	}
}

func TestFakeFailCreatesAndRecords(t *testing.T) {
	f := newFakeCentral(t)
	var seen []string
	f.onRequest = func(method, path string) { seen = append(seen, method+" "+path) }
	f.failCreates = 1
	path := "/api/v2/org/" + testOrgID + "/network-group"
	status, _ := f.call(t, testAPIKey, "POST", path, map[string]string{"name": "a"})
	expectStatus(t, "failed create", status, 500)
	status, _ = f.call(t, testAPIKey, "POST", path, map[string]string{"name": "b"})
	expectStatus(t, "next create", status, 200)
	f.lock(func() {
		if len(f.groups) != 2 {
			t.Errorf("groups = %d, want 2 (the failed create stores its object)", len(f.groups))
		}
		if len(f.requests) != 2 || f.requests[0] != "POST "+path {
			t.Errorf("requests = %v", f.requests)
		}
	})
	if len(seen) != 2 {
		t.Errorf("onRequest saw %v", seen)
	}
}

func TestFakeNormalization(t *testing.T) {
	f := newFakeCentral(t)
	saPath := "/api/v2/org/" + testOrgID + "/service-account"
	suffix := "@org-" + testOrgID + ".ztsa"

	id := f.mustCreate(t, saPath, map[string]string{"id": "Mixed" + suffix, "name": "m"})
	if !strings.HasPrefix(id, "mixed@") {
		t.Errorf("service account ID %q, want lower case slug", id)
	}
	status, _ := f.call(t, testAPIKey, "POST", saPath, map[string]string{"id": strings.Repeat("a", 33) + suffix, "name": "long"})
	expectStatus(t, "33-character slug", status, 400)
	status, _ = f.call(t, testAPIKey, "POST", saPath, map[string]string{"id": "a" + suffix, "name": "short"})
	expectStatus(t, "1-character slug", status, 400)
	status, _ = f.call(t, testAPIKey, "POST", saPath, map[string]string{"id": strings.Repeat("a", 32) + suffix, "name": "max"})
	expectStatus(t, "32-character slug", status, 200)

	status, body := f.call(t, testAPIKey, "POST", "/api/v2/service-account/"+id+"/api-key",
		map[string]string{"expires": "2027-01-01T05:30:00.123456789+05:30"})
	expectStatus(t, "key create", status, 200)
	var key struct {
		Expires string `json:"expires"`
	}
	if err := json.Unmarshal([]byte(body), &key); err != nil {
		t.Fatal(err)
	}
	if want := "2027-01-01T00:00:00.123456Z"; key.Expires != want {
		t.Errorf("expires %q, want %q", key.Expires, want)
	}

	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})
	n := f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "n"})
	status, _ = f.call(t, testAPIKey, "POST", "/api/v2/network/"+n,
		map[string]any{"config": map[string]any{"routes": []map[string]any{{"target": "10.0.0.0/24", "via": nil}}}})
	expectStatus(t, "route with null via", status, 400)
	status, _ = f.call(t, testAPIKey, "POST", "/api/v2/network/"+n,
		map[string]any{"config": map[string]any{"routes": []map[string]any{{"target": "10.0.0.0/24"}}}})
	expectStatus(t, "route with no via", status, 400)
}
