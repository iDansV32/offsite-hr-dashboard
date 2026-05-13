package api

import "testing"

// TestLoadM4ClientsFlag pins the post-G default-on contract:
// the M4.3 surface is enabled UNLESS the env var is set to a
// case-insensitive "false" (with TrimSpace). Anything else —
// unset, empty, "true", "1", "yes", a typo'd "ture", whatever —
// leaves the feature enabled. Fail-OPEN is the load-bearing
// property: a misconfigured env var must not silently take the
// product surface offline.
//
// Historical (commits A–F): inverse semantics, "true" required
// to opt in; everything else dark. Flipped in commit G after
// end-to-end smoke acceptance.
func TestLoadM4ClientsFlag(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{
		// Default-on: every value other than literal "false"
		// leaves the surface enabled.
		{"", true},
		{"true", true},
		{"TRUE", true},
		{"True", true},
		{"1", true},
		{"yes", true},
		{"on", true},
		{"ture", true}, // typo → fail open
		{"anything", true},

		// Kill switch: case-insensitive "false" (with
		// TrimSpace) disables.
		{"false", false},
		{"FALSE", false},
		{"False", false},
		{"fAlSe", false},
		{" false ", false}, // padded
		{"false\n", false}, // trailing newline trimmed
	}
	for _, c := range cases {
		got := loadM4ClientsFlag(func(k string) string {
			if k == "M4_CLIENTS_ENABLED" {
				return c.env
			}
			return ""
		})
		if got != c.want {
			t.Errorf("loadM4ClientsFlag(M4_CLIENTS_ENABLED=%q): got %v, want %v", c.env, got, c.want)
		}
	}
}
