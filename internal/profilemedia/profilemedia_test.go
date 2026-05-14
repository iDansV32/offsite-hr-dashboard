package profilemedia

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// profilemedia_test.go — package-local unit tests for the
// upload pipeline.  These tests don't touch the HTTP layer
// or the DB; they just exercise the on-disk store + image
// re-encode logic.

const testPersonID = "5eed1ead-0000-0000-0000-000000000001"

func mustParseUUID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatalf("uuid parse %q: %v", s, err)
	}
	return id
}

// makePNG returns a w×h PNG of solid orange.  Used as a
// neutral test fixture for the upload pipeline.
func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	c := color.RGBA{R: 243, G: 119, B: 38, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// makeJPEG returns a w×h JPEG of solid teal.
func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	c := color.RGBA{R: 14, G: 150, B: 174, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestNewStore_CreatesPhotoSubdir(t *testing.T) {
	base := t.TempDir()
	s, err := NewStore(base)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	want := filepath.Join(base, PhotoSubdir)
	if s.BaseDir() != want {
		t.Errorf("BaseDir = %q, want %q", s.BaseDir(), want)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("photo subdir not created: %v", err)
	}
	if !info.IsDir() {
		t.Errorf("photo subdir exists but is not a dir")
	}
}

func TestNewStore_EmptyBaseDir(t *testing.T) {
	if _, err := NewStore(""); err == nil {
		t.Errorf("expected error for empty base dir")
	}
}

func TestStoreUpload_PNG_RoundTrip(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	src := makePNG(t, 800, 1200)

	stored, err := s.StoreUpload(personID, bytes.NewReader(src))
	if err != nil {
		t.Fatalf("StoreUpload: %v", err)
	}

	// Path shape is the URL-suffix the DB column expects.
	wantPrefix := "/api/profile-photos/" + personID.String() + "/"
	if !strings.HasPrefix(stored.Path, wantPrefix) {
		t.Errorf("Path = %q, want prefix %q", stored.Path, wantPrefix)
	}
	if !strings.HasSuffix(stored.Filename, ".jpg") {
		t.Errorf("Filename = %q, want .jpg suffix", stored.Filename)
	}
	if stored.Bytes <= 0 {
		t.Errorf("Bytes = %d, want > 0", stored.Bytes)
	}

	// DiskPath should exist and be a JPEG.
	body, err := os.ReadFile(stored.DiskPath)
	if err != nil {
		t.Fatalf("read disk path: %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode stored bytes: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("stored format = %q, want jpeg", format)
	}
	if img.Bounds().Dx() != OutputSize || img.Bounds().Dy() != OutputSize {
		t.Errorf("stored size = %dx%d, want %dx%d",
			img.Bounds().Dx(), img.Bounds().Dy(), OutputSize, OutputSize)
	}
}

func TestStoreUpload_JPEG_RoundTrip(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	src := makeJPEG(t, 1600, 900)

	stored, err := s.StoreUpload(personID, bytes.NewReader(src))
	if err != nil {
		t.Fatalf("StoreUpload: %v", err)
	}
	body, err := os.ReadFile(stored.DiskPath)
	if err != nil {
		t.Fatalf("read disk: %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if format != "jpeg" {
		t.Errorf("format = %q, want jpeg", format)
	}
	if img.Bounds().Dx() != OutputSize {
		t.Errorf("not square %dx%d", img.Bounds().Dx(), img.Bounds().Dy())
	}
}

func TestStoreUpload_TooLargeRejected(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	// Build a buffer 1 byte over the limit of decoder-free
	// junk; the size check fires before the decode attempt.
	overflow := bytes.Repeat([]byte{0xFF}, int(MaxUploadBytes)+1)
	_, err := s.StoreUpload(personID, bytes.NewReader(overflow))
	if err == nil {
		t.Fatalf("expected ErrTooLarge")
	}
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("want ErrTooLarge, got %v", err)
	}
}

func TestStoreUpload_GarbageRejectedAsUnsupportedType(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	garbage := bytes.Repeat([]byte("not an image "), 200)
	_, err := s.StoreUpload(personID, bytes.NewReader(garbage))
	if err == nil {
		t.Fatalf("expected ErrUnsupportedType")
	}
	if !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("want ErrUnsupportedType, got %v", err)
	}
}

func TestStoreUpload_TooSmallImage(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	tiny := makePNG(t, 16, 16) // below the 64px floor
	_, err := s.StoreUpload(personID, bytes.NewReader(tiny))
	if !errors.Is(err, ErrTooSmall) {
		t.Errorf("want ErrTooSmall, got %v", err)
	}
}

func TestStoreUpload_StripsMetadata(t *testing.T) {
	// The pipeline decodes the source into a fresh RGBA
	// buffer and encodes a brand-new JPEG, so by
	// construction no source metadata (EXIF, ICC, GPS,
	// XMP) survives.  We assert that with two proxy
	// checks against the encoded bytes:
	//
	//   1. The output starts with the canonical JPEG
	//      Start-of-Image marker (FF D8).  Sanity.
	//
	//   2. The output contains no APP1 marker carrying
	//      "Exif\x00\x00".  The stdlib jpeg.Encode never
	//      emits APP1; if this fires we're somehow
	//      passing source bytes through.
	//
	// We don't assert anything about other metadata
	// segments (APP0 JFIF, APP14 Adobe) — stdlib emits
	// APP14 by default and that's expected.
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	src := makeJPEG(t, 600, 600)
	stored, err := s.StoreUpload(personID, bytes.NewReader(src))
	if err != nil {
		t.Fatalf("StoreUpload: %v", err)
	}
	body, _ := os.ReadFile(stored.DiskPath)

	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Errorf("re-encoded output does not start with JPEG SOI marker (FF D8); first 4 bytes = % X", body[:min(4, len(body))])
	}
	// APP1 EXIF marker: FF E1 + 2-byte length + "Exif\x00\x00".
	// Search for the "Exif\x00\x00" tail — finding it would
	// mean either the encoder leaked the source segment or
	// some unlikely pixel coincidence collided with the
	// magic bytes (vanishingly improbable on a solid-colour
	// fixture).
	if bytes.Contains(body, []byte("Exif\x00\x00")) {
		t.Errorf("re-encoded JPEG carries EXIF APP1 marker — metadata not stripped")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestStoreUpload_FilenameDifferent_ForReuploadOfSameBytes(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	src := makePNG(t, 600, 600)

	a, err := s.StoreUpload(personID, bytes.NewReader(src))
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	b, err := s.StoreUpload(personID, bytes.NewReader(src))
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	if a.Filename == b.Filename {
		t.Errorf("re-uploading the same bytes must produce a different filename (cache-bust contract); both = %q", a.Filename)
	}
}

func TestOpen_HappyPath(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	stored, err := s.StoreUpload(personID, bytes.NewReader(makePNG(t, 500, 500)))
	if err != nil {
		t.Fatalf("StoreUpload: %v", err)
	}
	rc, n, err := s.Open(personID, stored.Filename)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	if n != stored.Bytes {
		t.Errorf("Open size = %d, store wrote %d", n, stored.Bytes)
	}
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if int64(len(body)) != stored.Bytes {
		t.Errorf("read len %d != stored Bytes %d", len(body), stored.Bytes)
	}
}

func TestOpen_InvalidFilenameRejected(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)

	for _, bad := range []string{
		"",
		"../../../etc/passwd",
		"hello.jpg",                                              // not hex
		"DEADBEEFDEADBEEFDEADBEEFDEADBEEF.jpg",                   // uppercase
		strings.Repeat("a", 31) + ".jpg",                         // too short
		strings.Repeat("a", 65) + ".jpg",                         // too long
		strings.Repeat("a", 32) + ".png",                         // wrong ext
		strings.Repeat("a", 32) + ".jpg/",                        // trailing
		strings.Repeat("a", 32) + ".jpg?x=1",                     // query
		strings.Repeat("a", 32) + ".jpg" + string([]byte{0x00}),  // null
	} {
		_, _, err := s.Open(personID, bad)
		if !errors.Is(err, ErrInvalidFilename) {
			t.Errorf("filename %q: expected ErrInvalidFilename, got %v", bad, err)
		}
	}
}

func TestOpen_NotFoundForMissingFile(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)
	missing := strings.Repeat("a", 32) + ".jpg"
	_, _, err := s.Open(personID, missing)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}
