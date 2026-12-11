package zerotierv2

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNewAPIError(t *testing.T) {
	resp := func(status int) *http.Response { return &http.Response{StatusCode: status} }

	tests := []struct {
		name      string
		status    int
		body      string
		want      []string
		wantClass errClass
	}{
		{
			name:   "402 covers missing features and exceeded limits",
			status: http.StatusPaymentRequired,
			body:   `{"message":"402 Payment Required"}`,
			want:   []string{"402", "doesn't include the feature", "public networks", "exceed a plan limit", "authorized devices"},
		},
		{
			name:      "removed member",
			status:    http.StatusBadRequest,
			body:      `{"code":4101,"message":"unknown network member"}`,
			want:      []string{"400", "unknown network member"},
			wantClass: errGone,
		},
		{
			name:   "other 400 keeps field details",
			status: http.StatusBadRequest,
			body:   `{"code":1000,"message":"invalid request","details":[{"field":"name","message":"too short"}]}`,
			want:   []string{"invalid request", "name: too short"},
		},
		{
			name:      "403",
			status:    http.StatusForbidden,
			body:      `{"message":"403 Forbidden"}`,
			want:      []string{"403"},
			wantClass: errForbidden,
		},
		{
			name:   "non-JSON body",
			status: http.StatusBadGateway,
			body:   "upstream unavailable",
			want:   []string{"502", "upstream unavailable"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := newAPIError(resp(tc.status), []byte(tc.body))
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
			if got := classify(err); got != tc.wantClass {
				t.Errorf("classify = %v, want %v", got, tc.wantClass)
			}
		})
	}
}

// A plain-text error body, for example an HTML page from a proxy, is cut to
// 200 characters in the error.
func TestLongPlainBodyIsCut(t *testing.T) {
	body := strings.Repeat("é", 1000)
	err := newAPIError(&http.Response{StatusCode: http.StatusBadGateway}, []byte(body))
	msg := err.(*APIError).Message
	if n := utf8.RuneCountInString(msg); n > 203 {
		t.Errorf("the message has %d characters, want at most 200 and an ellipsis", n)
	}
	if !utf8.ValidString(msg) || !strings.HasSuffix(msg, "...") {
		t.Errorf("message %q is not a clean cut", msg)
	}
	short := newAPIError(&http.Response{StatusCode: http.StatusBadGateway}, []byte("upstream unavailable"))
	if got := short.(*APIError).Message; got != "upstream unavailable" {
		t.Errorf("short message = %q, want it unchanged", got)
	}
}
