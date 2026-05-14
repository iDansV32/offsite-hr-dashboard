package profiles

import (
	"errors"
	"strings"
	"testing"
)

// photo_url_test.go — M5.x slice 1 unit tests for the
// validateProfilePhotoURL extension that landed alongside
// migration 038.  Two shapes are now accepted:
//
//   * 'https://...' with a host on the v1 allowlist.
//   * '/api/profile-photos/{uuid}/{hex}.jpg' managed paths.
//
// Anything else is rejected with ErrInvalidInput.

func TestValidateProfilePhotoURL_EmptyAccepted(t *testing.T) {
	out, err := validateProfilePhotoURL("")
	if err != nil {
		t.Fatalf("empty input should be accepted, got err=%v", err)
	}
	if out != "" {
		t.Errorf("expected empty round-trip, got %q", out)
	}
	out, err = validateProfilePhotoURL("   ")
	if err != nil {
		t.Fatalf("whitespace input should be accepted as empty, got err=%v", err)
	}
	if out != "" {
		t.Errorf("expected whitespace to normalise to empty, got %q", out)
	}
}

func TestValidateProfilePhotoURL_HTTPSAllowlist(t *testing.T) {
	cases := []struct {
		name  string
		input string
		ok    bool
	}{
		{"gravatar exact", "https://gravatar.com/avatar/abc", true},
		{"gravatar subdomain", "https://secure.gravatar.com/avatar/abc", true},
		{"googleusercontent subdomain", "https://lh3.googleusercontent.com/a/xyz", true},
		{"offsite", "https://offsite.com/img.png", true},
		{"http rejected", "http://gravatar.com/avatar/abc", false},
		{"offlist host", "https://evil.com/avatar.png", false},
		{"lookalike host", "https://notgravatar.com/avatar.png", false},
		{"suffix trick", "https://gravatar.com.evil.example/avatar.png", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateProfilePhotoURL(tc.input)
			if tc.ok && err != nil {
				t.Errorf("expected ok for %q, got err=%v", tc.input, err)
			}
			if !tc.ok && err == nil {
				t.Errorf("expected rejection for %q, got nil err", tc.input)
			}
			if !tc.ok && err != nil && !errors.Is(err, ErrInvalidInput) {
				t.Errorf("expected ErrInvalidInput for %q, got err=%v", tc.input, err)
			}
		})
	}
}

func TestValidateProfilePhotoURL_ManagedPath(t *testing.T) {
	// A canonical UUID + 32-hex filename that matches the regex.
	const goodUUID = "5eed1ead-0000-0000-0000-000000000001"
	const goodHash = "0123456789abcdef0123456789abcdef"
	goodPath := "/api/profile-photos/" + goodUUID + "/" + goodHash + ".jpg"

	cases := []struct {
		name  string
		input string
		ok    bool
	}{
		{"canonical managed path", goodPath, true},
		{"64-char hash", "/api/profile-photos/" + goodUUID + "/" + strings.Repeat("a", 64) + ".jpg", true},
		{"missing extension", "/api/profile-photos/" + goodUUID + "/" + goodHash, false},
		{"png extension", "/api/profile-photos/" + goodUUID + "/" + goodHash + ".png", false},
		{"non-uuid segment", "/api/profile-photos/not-a-uuid/" + goodHash + ".jpg", false},
		{"directory traversal", "/api/profile-photos/" + goodUUID + "/../../../etc/passwd", false},
		{"query string", goodPath + "?foo=bar", false},
		{"extra segment", "/api/profile-photos/" + goodUUID + "/sub/" + goodHash + ".jpg", false},
		{"uppercase hash", "/api/profile-photos/" + goodUUID + "/0123456789ABCDEF0123456789ABCDEF.jpg", false},
		{"non-hex hash", "/api/profile-photos/" + goodUUID + "/" + strings.Repeat("z", 32) + ".jpg", false},
		{"wrong prefix", "/api/profile-photo/" + goodUUID + "/" + goodHash + ".jpg", false},
		{"trailing slash", "/api/profile-photos/" + goodUUID + "/" + goodHash + ".jpg/", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := validateProfilePhotoURL(tc.input)
			if tc.ok {
				if err != nil {
					t.Errorf("expected ok for %q, got err=%v", tc.input, err)
				}
				if out != tc.input {
					t.Errorf("expected round-trip %q, got %q", tc.input, out)
				}
			} else {
				if err == nil {
					t.Errorf("expected rejection for %q, got nil err", tc.input)
				}
				if err != nil && !errors.Is(err, ErrInvalidInput) {
					t.Errorf("expected ErrInvalidInput for %q, got %v", tc.input, err)
				}
			}
		})
	}
}

func TestIsManagedProfilePhotoPath_Exported(t *testing.T) {
	// Exported guard — the GET handler uses this to refuse
	// any path that doesn't match the strict shape before
	// touching the filesystem.
	const goodUUID = "5eed1ead-0000-0000-0000-000000000001"
	const goodHash = "abcdef0123456789abcdef0123456789"
	good := "/api/profile-photos/" + goodUUID + "/" + goodHash + ".jpg"
	if !IsManagedProfilePhotoPath(good) {
		t.Errorf("expected canonical path to be accepted: %q", good)
	}
	for _, bad := range []string{
		"",
		"/api/profile-photos/",
		"/api/profile-photos/foo/bar.jpg",
		good + "?x=1",
		"https://gravatar.com/avatar/abc",
	} {
		if IsManagedProfilePhotoPath(bad) {
			t.Errorf("expected rejection for %q", bad)
		}
	}
}
