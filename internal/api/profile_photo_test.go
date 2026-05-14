package api_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// profile_photo_test.go — M5.x slice 2 HTTP tests.
//
// Covers the two new routes:
//
//   POST /api/me/profile/photo
//   GET  /api/profile-photos/{personId}/{filename}
//
// Test isolation is via newTestServer's t.TempDir() upload
// directory so each test starts with a clean filesystem.

// ---- multipart helpers ----

// uploadPhoto POSTs a multipart body with field name `photo`,
// content type `ct`, and bytes `body` to /api/me/profile/photo
// as actor `actor`.  Returns the raw response.
func uploadPhoto(t *testing.T, srv *httptest.Server, actor uuid.UUID, filename, ct string, body []byte) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(map[string][]string)
	hdr["Content-Disposition"] = []string{
		`form-data; name="photo"; filename="` + filename + `"`,
	}
	hdr["Content-Type"] = []string{ct}
	fw, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	if _, err := fw.Write(body); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("mw close: %v", err)
	}
	req, err := http.NewRequest("POST", srv.URL+"/api/me/profile/photo", &buf)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if actor != uuid.Nil {
		req.Header.Set("X-Dev-Actor-Id", actor.String())
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	return resp
}

// makePhotoPNG returns a tiny solid-colour PNG suitable as an
// upload fixture.  600x600 clears the 64×64 floor.
func makePhotoPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 600, 600))
	c := color.RGBA{R: 14, G: 150, B: 174, A: 255}
	for y := 0; y < 600; y++ {
		for x := 0; x < 600; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makePhotoJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 700, 500))
	c := color.RGBA{R: 243, G: 119, B: 38, A: 255}
	for y := 0; y < 500; y++ {
		for x := 0; x < 700; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// ---- POST /api/me/profile/photo ----

func TestProfilePhoto_UploadJPEGSucceeds(t *testing.T) {
	srv, fx := newTestServer(t)
	resp := uploadPhoto(t, srv, fx.lead1, "selfie.jpg", "image/jpeg", makePhotoJPEG(t))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, body)
	}

	var got map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	path := got["profilePhotoUrl"]
	if path == "" {
		t.Fatalf("response missing profilePhotoUrl: %+v", got)
	}
	wantPrefix := "/api/profile-photos/" + fx.lead1.String() + "/"
	if !strings.HasPrefix(path, wantPrefix) {
		t.Errorf("profilePhotoUrl=%q, want prefix %q", path, wantPrefix)
	}
	if !strings.HasSuffix(path, ".jpg") {
		t.Errorf("profilePhotoUrl=%q, want .jpg suffix", path)
	}

	// /api/me/profile should now reflect the uploaded URL.
	mb := doRequest(t, srv, "GET", "/api/me/profile", fx.lead1, nil)
	var mp map[string]any
	if err := json.Unmarshal(mb, &mp); err != nil {
		t.Fatalf("unmarshal /api/me/profile: %v", err)
	}
	if mp["profilePhotoUrl"] != path {
		t.Errorf("after upload /api/me/profile.profilePhotoUrl=%v, want %q", mp["profilePhotoUrl"], path)
	}
}

func TestProfilePhoto_UploadPNGSucceeds(t *testing.T) {
	srv, fx := newTestServer(t)
	resp := uploadPhoto(t, srv, fx.lead1, "photo.png", "image/png", makePhotoPNG(t))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, body)
	}
}

func TestProfilePhoto_OversizedUploadRejected(t *testing.T) {
	srv, fx := newTestServer(t)
	// Build a 6 MB blob — over the 5 MB MaxBytesReader cap.
	big := bytes.Repeat([]byte{0xFF}, 6*1024*1024)
	resp := uploadPhoto(t, srv, fx.lead1, "big.png", "image/png", big)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		body, _ := io.ReadAll(resp.Body)
		t.Errorf("status=%d (want 400 invalid_input); body=%s", resp.StatusCode, body)
	}
}

func TestProfilePhoto_NonImageRejected(t *testing.T) {
	srv, fx := newTestServer(t)
	resp := uploadPhoto(t, srv, fx.lead1, "evil.exe", "application/octet-stream",
		[]byte("MZ\x00\x00 not an image — just bytes"))
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		body, _ := io.ReadAll(resp.Body)
		t.Errorf("status=%d (want 400); body=%s", resp.StatusCode, body)
	}
}

func TestProfilePhoto_MissingFormFieldRejected(t *testing.T) {
	srv, fx := newTestServer(t)
	// Multipart body with a DIFFERENT field name.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("wrong_field", "x.png")
	_, _ = fw.Write(makePhotoPNG(t))
	_ = mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/api/me/profile/photo", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Dev-Actor-Id", fx.lead1.String())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("status=%d, want 400", resp.StatusCode)
	}
}

// ---- GET /api/profile-photos/{personId}/{filename} ----

func TestProfilePhoto_SelfCanFetch(t *testing.T) {
	srv, fx := newTestServer(t)
	uploadResp := uploadPhoto(t, srv, fx.lead1, "x.jpg", "image/jpeg", makePhotoJPEG(t))
	defer uploadResp.Body.Close()
	var got map[string]string
	_ = json.NewDecoder(uploadResp.Body).Decode(&got)

	resp := rawRequest(t, srv, "GET", got["profilePhotoUrl"], fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("self fetch: status=%d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("self fetch: Content-Type=%q, want image/jpeg", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "private") {
		t.Errorf("self fetch: Cache-Control=%q, want private", cc)
	}
	body, _ := io.ReadAll(resp.Body)
	if len(body) < 100 {
		t.Errorf("self fetch: body too small (%d bytes)", len(body))
	}
	// JPEG SOI marker — sanity check on bytes.
	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Errorf("self fetch: first 2 bytes = %X %X, want FF D8 (JPEG SOI)", body[0], body[1])
	}
}

func TestProfilePhoto_LeadCanFetchContractor(t *testing.T) {
	srv, fx := newTestServer(t)
	// contractorA is led by lead1 per fixture; have A upload
	// their own photo, then have lead1 fetch it.
	uploadResp := uploadPhoto(t, srv, fx.contractorA, "ca.jpg", "image/jpeg", makePhotoJPEG(t))
	defer uploadResp.Body.Close()
	var got map[string]string
	_ = json.NewDecoder(uploadResp.Body).Decode(&got)

	resp := rawRequest(t, srv, "GET", got["profilePhotoUrl"], fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Errorf("lead fetch contractor photo: status=%d, want 200, body=%s", resp.StatusCode, body)
	}
}

func TestProfilePhoto_StrangerGets404(t *testing.T) {
	srv, fx := newTestServer(t)
	// contractorA uploads; lead2 (who does not lead A) tries
	// to fetch.  Should 404 uniformly — no oracle.
	uploadResp := uploadPhoto(t, srv, fx.contractorA, "ca.jpg", "image/jpeg", makePhotoJPEG(t))
	defer uploadResp.Body.Close()
	var got map[string]string
	_ = json.NewDecoder(uploadResp.Body).Decode(&got)

	resp := rawRequest(t, srv, "GET", got["profilePhotoUrl"], fx.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		body, _ := io.ReadAll(resp.Body)
		t.Errorf("stranger fetch: status=%d, want 404, body=%s", resp.StatusCode, body)
	}
}

func TestProfilePhoto_CrossPersonPathRejected(t *testing.T) {
	srv, fx := newTestServer(t)
	// lead1 uploads.  Then try to fetch with the SAME filename
	// but under lead2's UUID — should 404 (the row pointing at
	// the file is on lead1, not lead2).
	uploadResp := uploadPhoto(t, srv, fx.lead1, "x.jpg", "image/jpeg", makePhotoJPEG(t))
	defer uploadResp.Body.Close()
	var got map[string]string
	_ = json.NewDecoder(uploadResp.Body).Decode(&got)

	// Re-derive the filename — last segment after the last /.
	parts := strings.Split(got["profilePhotoUrl"], "/")
	filename := parts[len(parts)-1]

	mismatched := "/api/profile-photos/" + fx.lead2.String() + "/" + filename
	resp := rawRequest(t, srv, "GET", mismatched, fx.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cross-person fetch: status=%d, want 404", resp.StatusCode)
	}
}

func TestProfilePhoto_MalformedFilename404s(t *testing.T) {
	srv, fx := newTestServer(t)
	for _, bad := range []string{
		"/api/profile-photos/" + fx.lead1.String() + "/foo.png",
		"/api/profile-photos/" + fx.lead1.String() + "/UPPERCASE12345678901234567890ABCD.jpg",
		"/api/profile-photos/" + fx.lead1.String() + "/short.jpg",
	} {
		resp := rawRequest(t, srv, "GET", bad, fx.lead1, nil)
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Errorf("%s: status=%d, want 404", bad, resp.StatusCode)
		}
	}
}

func TestProfilePhoto_NotFoundAfterRemoval(t *testing.T) {
	srv, fx := newTestServer(t)
	uploadResp := uploadPhoto(t, srv, fx.lead1, "x.jpg", "image/jpeg", makePhotoJPEG(t))
	defer uploadResp.Body.Close()
	var got map[string]string
	_ = json.NewDecoder(uploadResp.Body).Decode(&got)
	url := got["profilePhotoUrl"]

	// Self-fetch works.
	r1 := rawRequest(t, srv, "GET", url, fx.lead1, nil)
	r1.Body.Close()
	if r1.StatusCode != 200 {
		t.Fatalf("pre-removal: status=%d", r1.StatusCode)
	}

	// Clear the URL via PATCH /api/me/profile.
	patch := []byte(`{"profilePhotoUrl":""}`)
	doRequest(t, srv, "PATCH", "/api/me/profile", fx.lead1, patch)

	// Now the GET should 404 — file may still exist on
	// disk but the profile row no longer points at it.
	r2 := rawRequest(t, srv, "GET", url, fx.lead1, nil)
	r2.Body.Close()
	if r2.StatusCode != 404 {
		t.Errorf("post-removal: status=%d, want 404", r2.StatusCode)
	}
}

func TestProfilePhoto_UnauthenticatedGetIs401(t *testing.T) {
	srv, fx := newTestServer(t)
	uploadResp := uploadPhoto(t, srv, fx.lead1, "x.jpg", "image/jpeg", makePhotoJPEG(t))
	defer uploadResp.Body.Close()
	var got map[string]string
	_ = json.NewDecoder(uploadResp.Body).Decode(&got)

	// No X-Dev-Actor-Id header — middleware should 401.
	resp := rawRequest(t, srv, "GET", got["profilePhotoUrl"], uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated GET: status=%d, want 401", resp.StatusCode)
	}
}

func TestProfilePhoto_UnauthenticatedPostIs401(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := uploadPhoto(t, srv, uuid.Nil, "x.jpg", "image/jpeg", makePhotoJPEG(t))
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated POST: status=%d, want 401", resp.StatusCode)
	}
}
