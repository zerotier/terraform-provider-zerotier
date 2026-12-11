package zerotierv2

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// sameInstant keeps the state value when the config value is an RFC 3339
// timestamp for the same instant. Central stores the time in UTC, so another
// spelling of the same instant must not show as a change.
// It must run before RequiresReplace.
type sameInstant struct{}

func (sameInstant) Description(context.Context) string {
	return "Keeps the state value when the new value is the same instant."
}

func (m sameInstant) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (sameInstant) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() || !known(req.ConfigValue) {
		return
	}
	configured, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString())
	if err != nil {
		return
	}
	stored, err := time.Parse(time.RFC3339, req.StateValue.ValueString())
	if err != nil {
		return
	}
	if configured.Equal(stored) {
		resp.PlanValue = req.StateValue
	}
}

// maxFractionDigits rejects an RFC 3339 value with more than n fractional-second
// digits. Central keeps microseconds only.
type maxFractionDigits struct{ n int }

func (v maxFractionDigits) Description(context.Context) string {
	return fmt.Sprintf("The value has at most %d fractional-second digits.", v.n)
}

func (v maxFractionDigits) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v maxFractionDigits) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if !known(req.ConfigValue) {
		return
	}
	s := req.ConfigValue.ValueString()
	if _, err := time.Parse(time.RFC3339, s); err != nil {
		return // rfc3339Validator reports this.
	}
	// Go accepts "." and "," as the fraction separator.
	i := strings.IndexAny(s, ".,")
	if i < 0 {
		return
	}
	frac := s[i+1:]
	digits := 0
	for digits < len(frac) && frac[digits] >= '0' && frac[digits] <= '9' {
		digits++
	}
	if digits > v.n {
		resp.Diagnostics.AddAttributeError(req.Path, "Too many fractional digits",
			fmt.Sprintf("%q has more than %d fractional-second digits. Central keeps microseconds only.", s, v.n))
	}
}

// slugValidator checks a service account slug before Central sees it.
type slugValidator struct{}

func (slugValidator) Description(context.Context) string {
	return "The slug has 2 to 32 characters, in lower case, with no \"/\", \"@\" or white space."
}

func (v slugValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (slugValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if !known(req.ConfigValue) {
		return
	}
	s := req.ConfigValue.ValueString()
	fail := func(msg string) {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid slug", msg)
	}
	if n := utf8.RuneCountInString(s); n < 2 || n > 32 {
		fail("slug must be 2 to 32 characters")
	}
	if strings.ToLower(s) != s {
		fail("slug must be lower case (Central stores it in lower case)")
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r == '/' || unicode.IsSpace(r) }) {
		fail(`slug must not contain "/" or white space`)
	}
	if strings.Contains(s, "@") {
		fail(`slug must not contain "@"`)
	}
}

// cidrValidator checks that a string is a CIDR block, IPv4 or IPv6.
type cidrValidator struct{}

func (cidrValidator) Description(context.Context) string {
	return "The value is a CIDR block, for example 10.0.0.0/24."
}

func (v cidrValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (cidrValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if !known(req.ConfigValue) {
		return
	}
	if _, err := netip.ParsePrefix(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid CIDR block",
			fmt.Sprintf("%q is not a CIDR block, for example 10.0.0.0/24.", req.ConfigValue.ValueString()))
	}
}

// ipValidator checks that a string is an IP address, IPv4 or IPv6.
type ipValidator struct{}

func (ipValidator) Description(context.Context) string {
	return "The value is an IP address."
}

func (v ipValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (ipValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if !known(req.ConfigValue) {
		return
	}
	if _, err := netip.ParseAddr(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid IP address",
			fmt.Sprintf("%q is not an IP address.", req.ConfigValue.ValueString()))
	}
}

var (
	// groupIDPattern also fits API key IDs.
	groupIDPattern   = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)
	accountIDPattern = regexp.MustCompile(`^[^/\s@]{2,32}@org-[A-Za-z0-9]{22}\.ztsa$`)
)

// The forms of the IDs, in words, for the import errors.
const (
	groupIDForm   = "22 letters and digits"
	accountIDForm = "<slug>@org-<org ID>.ztsa, with a slug of 2 to 32 characters and no \"/\", \"@\" or white space"
	networkIDForm = "16 hex characters in lower case"
	deviceIDForm  = "10 hex characters in lower case"
)

// validateImportID adds an error and returns false when id does not match
// pattern. form says the same as pattern, in words. It runs before any
// request, so a bad ID never reaches the API.
func validateImportID(kind, id string, pattern *regexp.Regexp, form string, diags *diag.Diagnostics) bool {
	if pattern.MatchString(id) {
		return true
	}
	diags.AddError("Invalid import ID",
		fmt.Sprintf("%q is not a valid %s ID. The ID must be %s.", id, kind, form))
	return false
}
