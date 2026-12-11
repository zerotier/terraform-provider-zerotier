package zerotierv2

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

var memberStatuses = []string{"authorized", "not_authorized", "rejected"}

// parallelMembers is a config with 40 members on one network. The status
// of member i is memberStatuses[(i+shift)%3].
func parallelMembers(f *fakeCentral, shift int) string {
	return providerConfig(f) + goneGroup + goneNetwork("prod") + fmt.Sprintf(`
locals {
  statuses = ["authorized", "not_authorized", "rejected"]
}

resource "zerotier_v2_member" "m" {
  count      = 40
  network_id = zerotier_v2_network.n.id
  device_id  = format("%%010x", count.index + 1)
  status     = local.statuses[(count.index + %d) %% 3]
}
`, shift)
}

// expectMemberStatuses checks that the fake has the 40 members of
// parallelMembers, each with its planned status.
func (f *fakeCentral) expectMemberStatuses(shift int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var err error
		f.lock(func() {
			if len(f.networks) != 1 {
				err = fmt.Errorf("fake has %d networks, want 1", len(f.networks))
				return
			}
			for _, members := range f.members {
				if len(members) != 40 {
					err = fmt.Errorf("fake has %d members, want 40", len(members))
					return
				}
				for i := range 40 {
					dev := fmt.Sprintf("%010x", i+1)
					m := members[dev]
					if m == nil {
						err = fmt.Errorf("member %s is missing", dev)
						return
					}
					if want := memberStatuses[(i+shift)%3]; m.Status != want {
						err = fmt.Errorf("member %s is %q, want %q", dev, m.Status, want)
						return
					}
				}
			}
		})
		return err
	}
}

// Terraform writes members in parallel. On one network, Central loses some
// status changes when the writes overlap. The fake does the same, so
// the provider must write one member at a time on each network and check
// the result.
func TestMemberStatusParallel(t *testing.T) {
	f := newFakeCentral(t)
	start := time.Now()
	defer func() { t.Logf("40 members on one network: %s", time.Since(start)) }()

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config: parallelMembers(f, 0),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: f.expectMemberStatuses(0),
			},
			{
				Config: parallelMembers(f, 1),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: f.expectMemberStatuses(1),
			},
		},
	})
}

// statusCalls returns a check that the fake got want authorize calls for
// the member abcdef0123.
func (f *fakeCentral) statusCalls(t *testing.T, want int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		netID := onlyID(t, f, func() map[string]*fakeNetwork { return f.networks })
		call := "POST /api/v2/network/" + netID + "/member/abcdef0123/authorize"
		if got := f.countSince(0, call); got != want {
			return fmt.Errorf("%d authorize calls, want %d", got, want)
		}
		return nil
	}
}

// memberCount returns the number of members in the fake.
func (f *fakeCentral) memberCount() int {
	var n int
	f.lock(func() {
		for _, members := range f.members {
			n += len(members)
		}
	})
	return n
}

// When the status does not change after statusAttempts calls, the apply
// fails and saves no state. A tainted member would make the next apply
// delete a real membership. The next apply adopts the member instead.
func TestMemberStatusStuck(t *testing.T) {
	f := newFakeCentral(t)
	f.stuckStatus = true
	config := providerConfig(f) + goneGroup + goneNetwork("prod") + goneMember

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config:      config,
				ExpectError: regexp.MustCompile(`known Central race`),
			},
			{
				PreConfig: func() {
					if n := f.memberCount(); n != 1 {
						t.Errorf("after the failed apply the fake has %d members, want 1", n)
					}
					f.lock(func() { f.stuckStatus = false })
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					// Create, not replace: the member is not in state.
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_member.m", plancheck.ResourceActionCreate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					f.expectCounts(1, 1, 1, 0, 0),
					resource.TestCheckResourceAttr("zerotier_v2_member.m", "status", "authorized"),
					// statusAttempts calls in the failed apply, one in this apply.
					f.statusCalls(t, statusAttempts+1),
				),
			},
		},
	})
}

// A status call that fails on create (here 402, the device limit) fails the
// apply and saves no state. The upsert already made the member in Central.
// The provider does not delete it: the member can have existed before the
// upsert. The next apply adopts it. This is the documented behavior.
func TestMemberStatusCallFailsOnCreate(t *testing.T) {
	f := newFakeCentral(t)
	f.failStatus = 402
	network := providerConfig(f) + goneGroup + goneNetwork("prod")

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config:      network + goneMember,
				ExpectError: regexp.MustCompile(`Central V2 API returned 402`),
			},
			{
				// Nothing to destroy: the member is not in state.
				Config: network,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				// The failed status call is not repeated.
				Check: resource.ComposeAggregateTestCheckFunc(
					f.expectCounts(1, 1, 1, 0, 0),
					f.statusCalls(t, 1),
				),
			},
			{
				PreConfig: func() { f.lock(func() { f.failStatus = 0 }) },
				Config:    network + goneMember,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_member.m", plancheck.ResourceActionCreate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					f.expectCounts(1, 1, 1, 0, 0),
					resource.TestCheckResourceAttr("zerotier_v2_member.m", "status", "authorized"),
				),
			},
		},
	})
}

// A member write that fails must release the lock of its network.
// Otherwise every later member change on that network waits for ever.
func TestMemberLockReleasedOnError(t *testing.T) {
	f := newFakeCentral(t)
	f.failUpserts = 1
	config := providerConfig(f) + goneGroup + goneNetwork("prod") + goneMember
	var start time.Time

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{
				Config:      config,
				ExpectError: regexp.MustCompile(`fake: member upsert failed`),
			},
			{
				PreConfig: func() {
					netID := onlyID(t, f, func() map[string]*fakeNetwork { return f.networks })
					locked := make(chan func(), 1)
					go func() { locked <- lockNetwork(netID) }()
					select {
					case unlock := <-locked:
						unlock()
					case <-time.After(30 * time.Second):
						t.Fatal("the lock of the network is still held 30 s after the failed apply")
					}
					start = time.Now()
				},
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					f.expectCounts(1, 1, 1, 0, 0),
					resource.TestCheckResourceAttr("zerotier_v2_member.m", "status", "authorized"),
					func(*terraform.State) error {
						if d := time.Since(start); d > 30*time.Second {
							return fmt.Errorf("the second apply took %s, want less than 30 s", d)
						}
						return nil
					},
				),
			},
		},
	})
}

// The wait between two status calls stops when the context is done.
func TestMemberStatusWaitStopsOnCancel(t *testing.T) {
	f := newFakeCentral(t)
	f.stuckStatus = true
	g := f.mustCreate(t, "/api/v2/org/"+testOrgID+"/network-group", map[string]string{"name": "g"})
	n := f.mustCreate(t, "/api/v2/network-group/"+g+"/network", map[string]string{"name": "n"})
	f.call(t, testAPIKey, "POST", "/api/v2/network/"+n+"/member/abcdef0123", map[string]string{"name": "m"})
	api, err := newClient(f.srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}

	// A long wait, so that the deadline surely comes during it.
	old := statusBackoff
	statusBackoff = [statusAttempts - 1]time.Duration{time.Minute, time.Minute}
	t.Cleanup(func() { statusBackoff = old })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = setMemberStatus(ctx, api, n, "abcdef0123", "authorized")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d >= 30*time.Second {
		t.Errorf("setMemberStatus returned after %s, want soon after the 100 ms deadline", d)
	}
}

// resetOutages clears the outage marks before and after a test. The marks
// are global, and the fakes reuse network IDs. newFakeCentral calls it.
func resetOutages(t *testing.T) {
	reset := func() {
		outages.Lock()
		defer outages.Unlock()
		outages.at = map[string]time.Time{}
	}
	reset()
	t.Cleanup(reset)
}

// setOutageWindow changes outageWindow for the rest of the test.
func setOutageWindow(t *testing.T, d time.Duration) {
	outages.Lock()
	defer outages.Unlock()
	old := outageWindow
	outageWindow = d
	t.Cleanup(func() {
		outages.Lock()
		defer outages.Unlock()
		outageWindow = old
	})
}

// outageMembers is a config with n members on one network.
func outageMembers(f *fakeCentral, n int, name string) string {
	return providerConfig(f) + goneGroup + goneNetwork("prod") + fmt.Sprintf(`
resource "zerotier_v2_member" "m" {
  count      = %d
  network_id = zerotier_v2_network.n.id
  device_id  = format("%%010x", count.index + 1)
  name       = %q
}
`, n, name)
}

// In an outage, each member write would use the whole retry budget, one
// after the other on one network. After one write runs out of retries, the
// next writes on that network do not retry. So 6 members fail in about one
// budget, not six, and each member reports its error. The time limit is 4
// budgets: it leaves room for a slow machine, and code without the mark
// takes 6 budgets. The count of retried writes is the exact proof.
func TestMemberOutageFailsFast(t *testing.T) {
	const budget = time.Second
	setRetryBudget(t, budget)
	f := newFakeCentral(t)
	network := providerConfig(f) + goneGroup + goneNetwork("prod")
	var start time.Time
	var elapsed time.Duration
	var mark int
	var netID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: network},
			{
				PreConfig: func() {
					netID = onlyID(t, f, func() map[string]*fakeNetwork { return f.networks })
					f.lock(func() { f.memberOutage = 1000 })
					mark = f.mark()
					start = time.Now()
				},
				Config:      outageMembers(f, 6, "m"),
				ExpectError: regexp.MustCompile(`(?s)(Unable to update member.*503.*){6}`),
			},
			{
				PreConfig: func() {
					elapsed = time.Since(start)
					f.lock(func() { f.memberOutage = 0 })
				},
				Config: network,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	t.Logf("6 member writes in an outage: %s", elapsed)
	if elapsed > 4*budget {
		t.Errorf("6 member writes took %s, want about one budget (%s)", elapsed, budget)
	}
	retried := 0
	for i := range 6 {
		if f.countSince(mark, fmt.Sprintf("POST /api/v2/network/%s/member/%010x", netID, i+1)) > 1 {
			retried++
		}
	}
	if retried != 1 {
		t.Errorf("%d member writes retried, want 1: the first one", retried)
	}
}

// The writes retry again when the outage window has passed, and a write
// that passes clears the outage mark.
func TestMemberOutageWindowEnds(t *testing.T) {
	setRetryBudget(t, 300*time.Millisecond)
	f := newFakeCentral(t)
	network := providerConfig(f) + goneGroup + goneNetwork("prod")

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: network},
			{
				// The write runs out of retries and sets the mark.
				PreConfig:   func() { f.lock(func() { f.memberOutage = 1000 }) },
				Config:      outageMembers(f, 1, "a"),
				ExpectError: regexp.MustCompile(`Unable to update member`),
			},
			{
				// Inside the window, one 503 fails the write: no retry.
				PreConfig:   func() { f.lock(func() { f.memberOutage = 1 }) },
				Config:      outageMembers(f, 1, "a"),
				ExpectError: regexp.MustCompile(`Unable to update member`),
			},
			{
				// After the window, the write retries the 503 and passes.
				PreConfig: func() {
					setOutageWindow(t, time.Millisecond)
					f.lock(func() { f.memberOutage = 1 })
				},
				Config: outageMembers(f, 1, "a"),
				Check:  f.expectCounts(1, 1, 1, 0, 0),
			},
			{
				// The write that passed cleared the mark. With a long window
				// again, the next write still retries.
				PreConfig: func() {
					setOutageWindow(t, time.Hour)
					f.lock(func() { f.memberOutage = 1 })
				},
				Config: outageMembers(f, 1, "b"),
				Check:  resource.TestCheckResourceAttr("zerotier_v2_member.m.0", "name", "b"),
			},
		},
	})
}
