package profilemedia

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"testing"
)

// decode_bounds_test.go — REL-004: image-decode is bounded by DECLARED
// dimensions (via DecodeConfig) before image.Decode allocates, so a small
// file declaring huge dimensions cannot drive an out-of-memory decode.

// craftPNGHeader builds a valid PNG signature + IHDR chunk (with a correct
// CRC) declaring w×h, and NOTHING else — no IDAT pixel data. image.DecodeConfig
// reads the dimensions from the header without allocating pixel buffers, which
// is exactly the path the bound guards. Used to exercise the huge-dimension
// case WITHOUT the test itself allocating a giant image.
func craftPNGHeader(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n") // 8-byte PNG signature

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8  // bit depth
	ihdr[9] = 6  // color type: truecolor + alpha (RGBA)
	ihdr[10] = 0 // compression
	ihdr[11] = 0 // filter
	ihdr[12] = 0 // interlace

	chunk := append([]byte("IHDR"), ihdr...)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(ihdr)))
	buf.Write(chunk)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	return buf.Bytes()
}

// TestCheckImageBounds unit-tests the bound directly with synthetic
// image.Config values — no image allocation, so it can probe the extremes,
// including the bytes-per-pixel (color-model) dimension the byte budget
// depends on.
func TestCheckImageBounds(t *testing.T) {
	cases := []struct {
		name       string
		w, h       int
		model      color.Model
		wantErr    error
		wantReject bool
	}{
		{"small 8-bit", 100, 100, color.NRGBAModel, nil, false},
		{"12MP 8-bit phone photo passes", 4032, 3024, color.NRGBAModel, nil, false},
		{"9MP 8-bit ok", 3000, 3000, color.NRGBAModel, nil, false},
		{"same 9MP but 16-bit exceeds byte budget", 3000, 3000, color.RGBA64Model, ErrImageTooLarge, true},
		{"16MP 8-bit exceeds byte budget", 4000, 4000, color.NRGBAModel, ErrImageTooLarge, true},
		{"unknown model charged conservative 8 bpp", 2600, 2600, nil, ErrImageTooLarge, true},
		{"width over dimension cap", MaxImageDimension + 1, 100, color.NRGBAModel, ErrImageTooLarge, true},
		{"height over dimension cap", 100, MaxImageDimension + 1, color.NRGBAModel, ErrImageTooLarge, true},
		{"zero dimensions", 0, 0, color.NRGBAModel, ErrUnsupportedType, true},
		{"negative width", -1, 100, color.NRGBAModel, ErrUnsupportedType, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkImageBounds(image.Config{Width: tc.w, Height: tc.h, ColorModel: tc.model})
			if tc.wantReject {
				if err == nil {
					t.Fatalf("expected rejection, got nil")
				}
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("got error %v, want wrapping %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Errorf("expected acceptance, got %v", err)
			}
		})
	}
}

// TestStoreUpload_HugeDimensionRejected: a tiny file declaring enormous
// dimensions is rejected as ErrImageTooLarge BEFORE image.Decode — so no
// multi-GB allocation occurs. This is the REL-004 decompression-bomb guard.
func TestStoreUpload_HugeDimensionRejected(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	personID := mustParseUUID(t, testPersonID)

	// ~30-byte file, but the header declares 20000×20000 (~1.6 GB RGBA).
	bomb := craftPNGHeader(t, 20000, 20000)
	if len(bomb) > 100 {
		t.Fatalf("crafted header should be tiny, got %d bytes", len(bomb))
	}

	_, err := s.StoreUpload(personID, bytes.NewReader(bomb))
	if !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected ErrImageTooLarge for a huge-dimension image, got: %v", err)
	}
}
