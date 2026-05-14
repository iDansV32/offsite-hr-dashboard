package api_test

import (
	"strings"
	"testing"
)

// profile_photo_static_test.go — M5.x slice 3 static tripwires
// over the served editor HTML + JS.
//
// What the editor pass landed:
//
//   * A file-input + Upload button + Remove button on the
//     profile editor, anchored by stable DOM ids so future
//     refactors that drop or rename them fail loudly.
//
//   * The old "Photo URL" label is no longer the primary
//     control — it now reads as "advanced" and lives below
//     the upload group.
//
//   * The generated-avatar fallback is still present (the
//     paintAvatar() function in app.js falls back to
//     generatedAvatar() on an empty URL or load error).
//
// These tripwires scan the SERVED bytes via fetchEmbed so a
// future refactor that moves the markup elsewhere but breaks
// the on-the-wire DOM still fails the test.

func TestProfilePhoto_EditorHasFileInput(t *testing.T) {
	html := fetchEmbed(t, "/")
	for _, anchor := range []string{
		`id="profile-editor-photo-file"`,
		`id="profile-editor-photo-upload-btn"`,
		`id="profile-editor-photo-remove-btn"`,
		`id="profile-editor-photo-preview"`,
		`id="profile-editor-photo-status"`,
		`type="file"`,
		// accept attribute must scope to image types only.
		`accept="image/jpeg,image/png"`,
	} {
		if !strings.Contains(html, anchor) {
			t.Errorf("M5.x editor: served index.html missing DOM anchor %q", anchor)
		}
	}
}

func TestProfilePhoto_EditorURLFieldIsAdvanced(t *testing.T) {
	html := fetchEmbed(t, "/")
	// The bare "Photo URL (HTTPS, optional)" label was the v1
	// primary control; after the upload UI lands it must read
	// as advanced.  We grep for the literal v1 label (gone)
	// and for the new label (present).
	if strings.Contains(html, ">Photo URL (HTTPS, optional)<") {
		t.Errorf("M5.x editor: served HTML still labels Photo URL as the primary control; expected the 'advanced' framing")
	}
	if !strings.Contains(html, "advanced") {
		t.Errorf("M5.x editor: served HTML missing the 'advanced' framing for the URL fallback")
	}
	// The URL input itself stays — it's the fallback path —
	// just not the primary label.
	if !strings.Contains(html, `id="profile-editor-photo-url"`) {
		t.Errorf("M5.x editor: advanced URL input dropped (id=profile-editor-photo-url should still exist)")
	}
}

func TestProfilePhoto_GeneratedFallbackStillPresent(t *testing.T) {
	js := fetchEmbed(t, "/app.js")
	// paintAvatar + generatedAvatar are the two anchors that
	// keep the fallback path: empty URL → generated initials.
	for _, anchor := range []string{
		"function paintAvatar",
		"generatedAvatar",
	} {
		if !strings.Contains(js, anchor) {
			t.Errorf("M5.x editor: served app.js missing generated-avatar fallback anchor %q", anchor)
		}
	}
}

func TestProfilePhoto_UploadFetchInJS(t *testing.T) {
	js := fetchEmbed(t, "/app.js")
	for _, anchor := range []string{
		"/api/me/profile/photo",
		"FormData",
		"URL.createObjectURL",
		"wireProfileEditorPhotoControls",
	} {
		if !strings.Contains(js, anchor) {
			t.Errorf("M5.x editor: served app.js missing upload-wiring anchor %q", anchor)
		}
	}
}
