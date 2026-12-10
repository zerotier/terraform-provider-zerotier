package zerotierv2

import (
	"bytes"
	"context"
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
	createLimit  = 2 * time.Minute
)

// retryBudget is the total time that one request may wait between attempts.
// Tests change it.
var retryBudget = 30 * time.Second

type noRetryKey struct{}

// noRetry marks every request made with ctx as "do not retry". Use it for
// creates, because a retry can make a second object.
func noRetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, noRetryKey{}, true)
}

// createContext returns a context for a create request. The request is not
// retried, it does not end when the parent ends, and it has its own limit.
// A create that Central completed is then not lost to a cancel.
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

	deadline := time.Now().Add(retryBudget)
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
			if secs, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && secs >= 0 {
				wait = time.Duration(secs) * time.Second
			}
		}
		if remaining := time.Until(deadline); wait > remaining {
			wait = remaining
		}
		if wait <= 0 {
			if resp != nil {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("%s %s: status %d after retries", req.Method, req.URL.Path, status)
			}
			return nil, fmt.Errorf("%s %s: %w (after retries)", req.Method, req.URL.Path, err)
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
