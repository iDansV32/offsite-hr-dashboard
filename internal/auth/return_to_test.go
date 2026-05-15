package auth

import "testing"

// TestSanitizeReturnTo exercises the post-login redirect validator.
// PR A: previously the gate was strings.HasPrefix(returnTo, "/"),
// which accepted "//evil.example" — a scheme-relative URL that
// http.Redirect treats as off-site. Every attacker-shaped variant
// must collapse to the fallback "/", and every legitimate
// app-local path must round-trip unchanged.
func TestSanitizeReturnTo(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		// ---- attacker-shaped inputs: must fall back to "/" ----
		{
			name: "scheme_relative_double_slash",
			in:   "//evil.example",
			want: "/",
		},
		{
			name: "scheme_relative_double_slash_with_path",
			in:   "//evil.example/dashboard",
			want: "/",
		},
		{
			name: "absolute_https",
			in:   "https://evil.example",
			want: "/",
		},
		{
			name: "absolute_http",
			in:   "http://evil.example/dashboard",
			want: "/",
		},
		{
			name: "javascript_scheme",
			in:   "javascript:alert(1)",
			want: "/",
		},
		{
			name: "data_scheme",
			in:   "data:text/html,<script>alert(1)</script>",
			want: "/",
		},
		{
			name: "percent_encoded_double_slash_prefix",
			// %2f%2fevil.example — note url.Parse decodes path
			// percent-escapes, but the literal input still starts
			// with "%2f", which does not start with "/" → fallback.
			in:   "%2f%2fevil.example",
			want: "/",
		},
		{
			name: "backslash_after_slash",
			// Some clients fold "\" → "/" before redirecting, which
			// reconstructs "//evil" from "/\evil". Reject up front.
			in:   "/\\evil.example",
			want: "/",
		},
		{
			name: "backslash_in_path",
			in:   "/dashboard\\evil",
			want: "/",
		},
		{
			name: "control_char_cr",
			in:   "/dashboard\r\nLocation: https://evil.example",
			want: "/",
		},
		{
			name: "control_char_lf",
			in:   "/dashboard\nfoo",
			want: "/",
		},
		{
			name: "control_char_nul",
			in:   "/dashboard\x00",
			want: "/",
		},
		{
			name: "control_char_del",
			in:   "/dashboard\x7f",
			want: "/",
		},
		{
			name: "empty_string",
			in:   "",
			want: "/",
		},
		{
			name: "no_leading_slash",
			in:   "dashboard",
			want: "/",
		},
		{
			name: "protocol_relative_with_authority_userinfo",
			in:   "//user:pass@evil.example/x",
			want: "/",
		},

		// ---- legitimate app-local paths: must round-trip ----
		{
			name: "root",
			in:   "/",
			want: "/",
		},
		{
			name: "single_segment",
			in:   "/dashboard",
			want: "/dashboard",
		},
		{
			name: "nested_path",
			in:   "/dashboard/profile",
			want: "/dashboard/profile",
		},
		{
			name: "path_with_query",
			in:   "/dashboard?tab=team",
			want: "/dashboard?tab=team",
		},
		{
			name: "path_with_query_and_fragment",
			in:   "/dashboard?tab=team#section",
			want: "/dashboard?tab=team#section",
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeReturnTo(tc.in)
			if got != tc.want {
				t.Errorf("sanitizeReturnTo(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
