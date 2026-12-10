package zerotierv2

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
