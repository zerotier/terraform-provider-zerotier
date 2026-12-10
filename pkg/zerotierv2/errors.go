package zerotierv2

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// APIError is a non-2xx response from Central V2.
type APIError struct {
	StatusCode int
	Code       int // Central's error code, when the body has one
	Message    string
	Details    []string

	// centralBody is true when the body was a Central JSON error with a
	// message. A wrong path gets plain text instead.
	centralBody bool
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	if len(e.Details) > 0 {
		msg += " (" + strings.Join(e.Details, "; ") + ")"
	}
	if e.StatusCode == http.StatusPaymentRequired {
		// Central sends no detail with a 402. It means a plan feature is
		// missing (code 7001) or a plan limit would be exceeded (code 7002).
		msg += ". The organization's plan doesn't allow this change: either it doesn't include the feature " +
			"(for example public networks, custom routes or custom DNS), or the change would exceed a plan limit, " +
			"such as the number of authorized devices"
	}
	return fmt.Sprintf("Central V2 API returned %d: %s", e.StatusCode, msg)
}

// newAPIError builds an APIError from a response the generated client did not
// decode as a success. Central V2 error bodies are {"message": ...}, with
// {"code", "message", "details": [{"field", "message"}]} for 400s.
func newAPIError(resp *http.Response, body []byte) error {
	if resp == nil {
		return errors.New("Central V2 API returned no response")
	}

	apiErr := &APIError{StatusCode: resp.StatusCode}

	var parsed struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Details []struct {
			Field   string `json:"field"`
			Message string `json:"message"`
		} `json:"details"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		apiErr.centralBody = parsed.Message != ""
		apiErr.Code = parsed.Code
		apiErr.Message = parsed.Message
		for _, d := range parsed.Details {
			apiErr.Details = append(apiErr.Details, strings.TrimSpace(d.Field+": "+d.Message))
		}
	} else {
		apiErr.Message = cut(strings.TrimSpace(string(body)), maxPlainBody)
	}

	return apiErr
}

// maxPlainBody is the most characters of a plain-text error body that an
// error shows. A proxy can send a whole HTML page.
const maxPlainBody = 200

// cut returns s, or its first n characters and "..." when s is longer.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "..."
}

// Central V2's "unknown <object>" error codes, returned with a 400
// (core/common/errorcodes.go in central-v2).
var unknownObjectCodes = map[int]bool{
	2001: true, // org
	3001: true, // network group
	4001: true, // network
	4101: true, // network member
	5101: true, // service account
	5201: true, // api key
}

// errClass sorts an error from a Read or a Delete for gone detection.
type errClass int

const (
	// errOther: the error says nothing about whether the object exists.
	errOther errClass = iota
	// errGone: Central says that the object does not exist.
	errGone
	// errForbidden: a 403, or a 404 with a JSON body. Central returns a 403
	// for a deleted object, for an ID that never existed and for an object
	// the key cannot access. Central never sent a JSON 404, but a gateway
	// sends one for an unknown route. Neither proves that the object is gone.
	errForbidden
)

// classify sorts err. Only a 400 with an "unknown <object>" code is gone. A
// 404 with plain text comes from a wrong path, so it is errOther.
// classify(nil) is errOther: the callers check for nil first.
func classify(err error) errClass {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return errOther
	}
	switch apiErr.StatusCode {
	case http.StatusForbidden:
		return errForbidden
	case http.StatusBadRequest:
		if unknownObjectCodes[apiErr.Code] {
			return errGone
		}
	case http.StatusNotFound:
		if apiErr.centralBody {
			return errForbidden
		}
	}
	return errOther
}

// statusOf returns the HTTP status of an API error, or 0 for another error.
func statusOf(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// check returns nil when the request succeeded (json200 != nil), otherwise
// the transport error or the API error.
func check[T any](err error, json200 *T, resp *http.Response, body []byte) (*T, error) {
	if err != nil {
		return nil, err
	}
	if json200 == nil {
		if resp != nil && resp.StatusCode == http.StatusOK {
			// The body can hold a secret, such as a new API key. Do not print it.
			return nil, errors.New("Central V2 API returned an unexpected response body")
		}
		return nil, newAPIError(resp, body)
	}
	return json200, nil
}

// checkNoBody is check for operations whose success body is not needed.
func checkNoBody(err error, resp *http.Response, body []byte) error {
	if err != nil {
		return err
	}
	if resp == nil || resp.StatusCode/100 != 2 {
		return newAPIError(resp, body)
	}
	return nil
}
