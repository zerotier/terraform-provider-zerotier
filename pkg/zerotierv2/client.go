package zerotierv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
)

// requestTimeout is the time limit for one request, with all its retries.
const requestTimeout = 60 * time.Second

const (
	firstBackoff = 500 * time.Millisecond
	maxBackoff   = 8 * time.Second

	// maxRetryAfter is the largest Retry-After in seconds that the provider
	// reads. The retry budget is much shorter, so the value has no effect.
	maxRetryAfter = 24 * 60 * 60

	// createLimit is a second limit on a create request. A create makes
	// one request, and the client timeout of 60 s (requestTimeout) ends it
	// first.
	createLimit = 2 * time.Minute
)

// retryBudget is the total time that one request may wait between attempts.
// Tests change it.
var retryBudget = 30 * time.Second

// startupBudget is the retry budget of the startup check. A wrong host name
// must not cost a long wait at each plan. Tests change it.
var startupBudget = 5 * time.Second

type budgetKey struct{}

// withRetryBudget sets the retry budget of every request made with ctx, in
// place of retryBudget.
func withRetryBudget(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, budgetKey{}, d)
}

// errRetriesRanOut marks the error of a request that failed after its retry
// budget ran out, for a status and for a connection error. Test for it with
// errors.Is.
var errRetriesRanOut = errors.New("after retries")

type noRetryKey struct{}

// noRetry marks every request made with ctx as "do not retry". Use it for
// creates, because a retry can make a second object.
func noRetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, noRetryKey{}, true)
}

// createContext returns a context for a create request. The request is not
// retried, and it does not end when the parent ends. The client timeout of
// 60 s still ends it. A create that Central completed is then not lost to a
// cancel.
func createContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createLimit)
	return noRetry(ctx), cancel
}

// retryTransport retries transient failures and logs each attempt.
type retryTransport struct {
	base http.RoundTripper
}

func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	retry := ctx.Value(noRetryKey{}) == nil

	// Buffer the body so that a retry can send it again.
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}

	budget := retryBudget
	if d, ok := ctx.Value(budgetKey{}).(time.Duration); ok {
		budget = d
	}
	deadline := time.Now().Add(budget)
	backoff := firstBackoff
	for attempt := 1; ; attempt++ {
		attemptReq := req.Clone(ctx)
		if body != nil {
			attemptReq.Body = io.NopCloser(bytes.NewReader(body))
		}

		start := time.Now()
		resp, err := t.base.RoundTrip(attemptReq)
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		tflog.Debug(ctx, "Central V2 request", map[string]any{
			"method":      req.Method,
			"path":        req.URL.Path,
			"status":      status,
			"duration_ms": time.Since(start).Milliseconds(),
			"attempt":     attempt,
		})

		again := err != nil || retryableStatus(status)
		if !retry || !again || ctx.Err() != nil {
			return resp, err
		}

		wait := backoff
		if backoff *= 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
		if resp != nil && status == http.StatusTooManyRequests {
			// A value of 0 or less, or a date, keeps the normal backoff. The
			// budget cuts a long wait, but a very large value overflows
			// time.Duration first. So the bound comes before the multiplication.
			if secs, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && secs > 0 {
				wait = time.Duration(min(secs, maxRetryAfter)) * time.Second
			}
		}
		if remaining := time.Until(deadline); wait > remaining {
			wait = remaining
		}
		if wait <= 0 {
			if resp != nil {
				_ = resp.Body.Close()
				return nil, &statusError{code: status, retried: true}
			}
			return nil, fmt.Errorf("%s %s: %w (%w)", req.Method, req.URL.Path, err, errRetriesRanOut)
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}

		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// newClient builds a Central V2 client that authenticates with a service
// account API key. It adds a time limit, retries and a request log.
// httpClient may be nil. The function copies it and does not change it.
func newClient(url, apiKey, userAgent string, httpClient *http.Client) (*centralv2.ClientWithResponses, error) {
	hc := &http.Client{}
	if httpClient != nil {
		*hc = *httpClient
	}
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = &retryTransport{base: base}
	hc.Timeout = requestTimeout

	return centralv2.NewClientWithResponses(url,
		centralv2.WithHTTPClient(hc),
		centralv2.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("User-Agent", userAgent)
			return nil
		}),
	)
}
