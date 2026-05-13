package api

import "testing"

// TestLoadM4ClientsFlag pins the strict-equality contract on
// "true": typo'd values ("1", "yes", "TRUE") accept only on the
// EqualFold case-insensitive "true" match; everything else
// disables the M4.3 surface. The dark-by-default posture is the
// load-bearing property — an operator who isn't sure should
// leave it unset.
func TestLoadM4ClientsFlag(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{
		{"true", true},
		{"TRUE", true},
		{"True", true},
		{"false", false},
		{"", false},
		{"1", false},
		{"yes", false},
		{"on", false},
		{" true", false}, // leading whitespace not stripped — strict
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
