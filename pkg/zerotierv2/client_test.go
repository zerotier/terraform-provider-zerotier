package zerotierv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflogtest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
)

// setRetryBudget changes the retry budget for one test.
func setRetryBudget(t *testing.T, d time.Duration) {
	old := retryBudget
	retryBudget = d
	t.Cleanup(func() { retryBudget = old })
}

// A network that was deleted outside Terraform makes Central answer 500 for
// a short time. The retry waits for the 403 and the network is re-created.
// The error window is long, so that the first GET surely gets a 500.
func TestRetryAfterDelete500(t *testing.T) {
	f := newFakeCentral(t)
	f.errorWindow = time.Second
	var oldID string

	config := providerConfig(f) + fmt.Sprintf(`
resource "zerotier_v2_network_group" "g" {
  org_id = %q
  name   = "lab"
}

resource "zerotier_v2_network" "n" {
  network_group_id = zerotier_v2_network_group.g.id
  name             = "doomed"
}
`, testOrgID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					oldID = onlyID(t, f, func() map[string]*fakeNetwork { return f.networks })
					f.lock(func() {
						delete(f.networks, oldID)
						f.markDeleted(oldID)
						f.wasRead[oldID] = true
						f.requests = nil
					})
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("zerotier_v2_network.n", plancheck.ResourceActionCreate),
					},
				},
			},
		},
	})

	get := "GET /api/v2/network/" + oldID
	var errors500 int
	f.lock(func() { errors500 = countIn(f.windowErrors, get) })
	if errors500 == 0 {
		t.Fatalf("the fake sent no 500 for %s: the test proves nothing", get)
	}
	if gets := f.countSince(0, get); gets <= errors500 {
		t.Fatalf("%d GETs and %d answers 500: the GET was not sent again after the 500", gets, errors500)
	}
}

func TestNoRetryOnCreate(t *testing.T) {
	f := newFakeCentral(t)
	f.lock(func() { f.failCreates = 1 })

	config := providerConfig(f) + fmt.Sprintf(`
resource "zerotier_v2_network_group" "g" {
  org_id = %q
  name   = "lab"
}
`, testOrgID)

	resource.UnitTest(t, resource.TestCase{
		ProtoV5ProviderFactories: providerFactories,
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile(`500|Internal`)},
		},
	})

	var posts int
	f.lock(func() {
		for _, r := range f.requests {
			if r == "POST /api/v2/org/"+testOrgID+"/network-group" {
				posts++
			}
		}
	})
	if posts != 1 {
		t.Fatalf("expected exactly one create request, got %d", posts)
	}
}

func TestRetryBudgetExhausted(t *testing.T) {
	setRetryBudget(t, 300*time.Millisecond)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = c.GetNetworkWithResponse(context.Background(), "abc")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "after retries") {
		t.Fatalf("unexpected error text: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s, expected less than 2s", d)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected a retry, got %d calls", calls.Load())
	}
}

// A long Retry-After is cut to the budget. A value too large for a
// time.Duration must not end the retry either.
func TestRetryAfterIsCapped(t *testing.T) {
	setRetryBudget(t, 300*time.Millisecond)
	for _, header := range []string{"3600", "9300000000"} {
		t.Run(header, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", header)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer srv.Close()

			c, err := newClient(srv.URL, testAPIKey, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = c.GetNetworkWithResponse(context.Background(), "abc")
			if err == nil {
				t.Fatal("expected an error")
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("took %s, expected less than 2s", d)
			}
			if n := calls.Load(); n < 2 {
				t.Fatalf("got %d calls, want a retry", n)
			}
		})
	}
}

func TestRetryResendsBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		mu.Lock()
		bodies = append(bodies, buf.String())
		mu.Unlock()
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	name := "x"
	if _, err := c.UpdateNetworkGroupWithResponse(context.Background(), "abc", centralv2.UpdateNetworkGroupJSONRequestBody{Name: &name}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || bodies[0] == "" || bodies[0] != bodies[1] {
		t.Fatalf("expected the same body twice, got %q", bodies)
	}
}

func TestRequestTimeout(t *testing.T) {
	c, err := newClient("http://127.0.0.1:1", testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	inner, ok := c.ClientInterface.(*centralv2.Client)
	if !ok {
		t.Fatalf("unexpected client type %T", c.ClientInterface)
	}
	hc, ok := inner.Client.(*http.Client)
	if !ok {
		t.Fatalf("unexpected doer type %T", inner.Client)
	}
	if hc.Timeout != requestTimeout {
		t.Fatalf("timeout is %s, expected %s", hc.Timeout, requestTimeout)
	}
}

// The provider runs in the test process, so TF_LOG_PATH does not hold its
// log. This test uses a test logger on the request context instead.
func TestKeyNotInLogs(t *testing.T) {
	f := newFakeCentral(t)
	var buf bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &buf)

	c, err := newClient(f.srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	accountID := "bot@org-" + testOrgID + ".ztsa"
	saBody := fmt.Sprintf(`{"id":%q,"name":"bot"}`, accountID)
	if _, err := c.CreateServiceAccountWithBodyWithResponse(ctx, testOrgID, "application/json", strings.NewReader(saBody)); err != nil {
		t.Fatal(err)
	}
	keyBody := `{"expires":"2099-01-01T00:00:00Z"}`
	res, err := c.CreateApiKeyWithBodyWithResponse(ctx, accountID, "application/json", strings.NewReader(keyBody))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.Body), "secret-") {
		t.Fatalf("the fake did not return a key secret: %s", res.Body)
	}
	if _, err := c.ListOrgsWithResponse(ctx, nil); err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	if !strings.Contains(out, "duration_ms") {
		t.Fatalf("the log has no duration_ms field:\n%s", out)
	}
	if strings.Contains(out, testAPIKey) || strings.Contains(out, "secret-") {
		t.Fatalf("the log holds a secret:\n%s", out)
	}
}

func TestCreateContextSurvivesCancel(t *testing.T) {
	f := newFakeCentral(t)
	f.lock(func() { f.failCreates = 1 })

	parent, cancel := context.WithCancel(context.Background())
	ctx, cancelCreate := createContext(parent)
	defer cancelCreate()
	cancel()

	if ctx.Err() != nil {
		t.Fatalf("the create context ended with the parent: %v", ctx.Err())
	}
	dl, ok := ctx.Deadline()
	if !ok || time.Until(dl) > 2*time.Minute {
		t.Fatalf("expected a deadline within 2 minutes, got %v %v", dl, ok)
	}

	c, err := newClient(f.srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	name := "g"
	if _, err := c.CreateNetworkGroupWithResponse(ctx, testOrgID, centralv2.CreateNetworkGroupJSONRequestBody{Name: name}); err != nil {
		t.Fatal(err)
	}
	var posts int
	f.lock(func() {
		for _, r := range f.requests {
			if strings.HasPrefix(r, "POST ") {
				posts++
			}
		}
	})
	// failCreates makes the fake answer 500. The create is not retried.
	if posts != 1 {
		t.Fatalf("expected one POST, got %d", posts)
	}
}

// Retry-After: 0 falls back to the normal backoff. It must not end the retry.
func TestRetryAfterZeroRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetNetworkWithResponse(context.Background(), "abc"); err != nil {
		t.Fatalf("got %v, want a retry that passes", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("got %d calls, want 2", n)
	}
}

// A connection that closes before an answer is retried.
func TestConnectionErrorIsRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetNetworkWithResponse(context.Background(), "abc"); err != nil {
		t.Fatalf("got %v, want a retry that passes", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("got %d calls, want 2", n)
	}
}

// A small Retry-After is obeyed: the second attempt comes no earlier.
func TestRetryAfterIsObeyed(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		first := len(times) == 1
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetNetworkWithResponse(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(times) != 2 {
		t.Fatalf("got %d calls, want 2", len(times))
	}
	if gap := times[1].Sub(times[0]); gap < time.Second {
		t.Fatalf("the second attempt came after %s, want at least 1s", gap)
	}
}

// A cancel during the wait between two attempts returns at once.
func TestCancelDuringBackoff(t *testing.T) {
	answered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A wait of 10 s. The cancel comes 500 ms after the answer, so it
		// comes during the wait.
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		select {
		case answered <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	c, err := newClient(srv.URL, testAPIKey, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-answered
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err = c.GetNetworkWithResponse(ctx, "abc")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("returned after %s, want at once after the cancel", d)
	}
}
