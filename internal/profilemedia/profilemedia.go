// Package profilemedia stores user-uploaded profile photos on
// disk and returns a canonical /api/profile-photos/... path
// the caller can persist in person_profiles.profile_photo_url.
//
// Pipeline for an upload:
//
//  1. Read at most MaxUploadBytes from the request stream
//     (one extra byte over the limit triggers ErrTooLarge so
//     truncated-then-stored is impossible).
//  2. image.Decode the bytes.  JPEG + PNG are supported via
//     the stdlib's image/jpeg + image/png drivers (registered
//     via the side-effect imports in this file).
//  3. Center-crop to a square.
//  4. CatmullRom-resample to OutputSize × OutputSize.
//  5. Re-encode as JPEG at quality JPEGQuality.  The re-encode
//     strips ALL metadata (EXIF, GPS, ICC) because we encode
//     a brand-new image from RGBA pixels — none of the source
//     PNG/JPEG chunks survive.
//  6. Compute filename = sha256(personID || timestamp || bytes)
//     truncated to FilenameHashChars hex chars + ".jpg".
//  7. Write atomically to disk under
//     {baseDir}/profile-photos/{personID}/{filename}.
//
// The returned StoredImage carries Path — the URL-shape suffix
// (no domain) — which the caller writes to the DB column.
//
// This package does NOT handle authentication or authorization;
// the HTTP handler is responsible for those.  It also does NOT
// garbage-collect old uploads: an unused file remains on disk
// until a future cleanup job retires it.  The serving handler
// only returns the file currently pointed at by the profile
// row, so leftover files are inaccessible via the public API.
package profilemedia

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png" // register PNG decoder
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	xdraw "golang.org/x/image/draw"
)

// Tunables. Exported so tests and operator config can override.
const (
	// MaxUploadBytes is the inclusive byte ceiling on the
	// inbound multipart file part.  Inputs strictly larger
	// than this trigger ErrTooLarge.  5 MB is generous for a
	// profile photo — phone-camera JPEGs are typically
	// 2-4 MB; modest PNG screenshots are well under it.
	MaxUploadBytes int64 = 5 * 1024 * 1024

	// MaxImageDimension / MaxDecodedImageBytes bound the DECODE, which
	// MaxUploadBytes does not: image.Decode allocates the FULL pixel
	// buffer sized from the header's DECLARED dimensions, so a small,
	// highly-compressed file can drive a multi-GB allocation and OOM the
	// (single) replica — a decompression bomb (REL-004). We read the
	// header with image.DecodeConfig and reject before decoding.
	//
	// MaxDecodedImageBytes budgets the ESTIMATED decoded size
	// (pixels × bytes-per-pixel). Bytes-per-pixel matters: Go's PNG
	// decoder produces 8-byte pixels for 16-bit-depth images, so a raw
	// pixel count under-bounds memory by 2x. ~48 MiB keeps a single
	// source decode to a sane multiple of a real photo — an 8-bit image
	// up to ~12 MP (a typical phone photo passes), a 16-bit one up to
	// ~6 MP — while hard-bounding a bomb from GBs down to tens of MB.
	// MaxImageDimension is a coarse per-side guard against skewed inputs
	// (e.g. 100000x1). NOTE: this bounds a SINGLE decode; protection
	// against many CONCURRENT uploads also needs a Cloud Run memory limit
	// in the deploy manifest (currently unset — tracked with the deploy
	// work), and remains defense-in-depth alongside this cap.
	MaxImageDimension          = 10000
	MaxDecodedImageBytes int64 = 48 << 20

	// OutputSize is the side length of the final JPEG.  Square
	// avatars at 512px hit the chrome's 56-72px target with
	// 2x DPR headroom; further upsizing has diminishing
	// returns and costs bytes on every page load.
	OutputSize = 512

	// JPEGQuality picks a band that's visually lossless on
	// photographs at 512px without ballooning file size.
	// Empirically a 512x512 portrait at q=88 is ~40-80 KB.
	JPEGQuality = 88

	// FilenameHashChars is the truncation length of the
	// sha256 digest in the on-disk filename.  32 hex chars
	// = 128 bits of collision resistance which is plenty
	// for the per-person namespace.
	FilenameHashChars = 32

	// PhotoSubdir is the leaf folder under the configured
	// base directory.  Hardcoded so the URL prefix and the
	// disk layout stay in sync.
	PhotoSubdir = "profile-photos"
)

// Errors returned by Store.  Callers Is-check these to map
// onto HTTP responses.
var (
	// ErrTooLarge: the inbound stream exceeded MaxUploadBytes.
	ErrTooLarge = errors.New("profile photo: upload exceeds maximum allowed size")
	// ErrUnsupportedType: the decoder couldn't recognise the
	// stream as a supported image format.  We surface this as
	// invalid_input rather than 415 to match the existing
	// validator vocabulary.
	ErrUnsupportedType = errors.New("profile photo: file is not a recognised JPEG or PNG image")
	// ErrTooSmall: the source image is too small to crop
	// meaningfully (e.g. a 1x1 pixel decoy).
	ErrTooSmall = errors.New("profile photo: image dimensions too small (must be at least 64x64)")
	// ErrImageTooLarge: the image's DECLARED dimensions / estimated
	// decoded size exceed MaxImageDimension / MaxDecodedImageBytes.
	// Distinct from ErrTooLarge (byte size) so the handler can give an
	// accurate "resolution too large" message rather than "exceeds 5 MB"
	// (REL-004).
	ErrImageTooLarge = errors.New("profile photo: image resolution exceeds the maximum")
	// ErrInvalidFilename: the requested filename doesn't
	// match the canonical {hex}.jpg shape.  Returned by Open
	// so the GET handler doesn't have to re-implement the
	// regex.
	ErrInvalidFilename = errors.New("profile photo: requested filename does not match the canonical shape")
	// ErrNotFound: the requested file isn't on disk.  Maps
	// onto a uniform 404 at the handler.
	ErrNotFound = errors.New("profile photo: file not found")
)

// bytesPerPixel is the in-memory cost of one pixel for the image Go's
// decoders produce from cfg.ColorModel. 16-bit-depth models decode to
// 8-byte pixels; unknown models are charged the conservative maximum so
// the budget never under-counts.
func bytesPerPixel(m color.Model) int64 {
	switch m {
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	case color.RGBAModel, color.NRGBAModel, color.CMYKModel:
		return 4
	case color.YCbCrModel:
		return 3
	case color.Gray16Model:
		return 2
	case color.GrayModel:
		return 1
	default:
		return 8
	}
}

// checkImageBounds rejects an image whose declared dimensions or
// estimated decoded size would drive an oversized in-memory decode
// (REL-004). Called with the image.Config from DecodeConfig — BEFORE
// image.Decode allocates. A per-side dimension cap and an
// estimated-decoded-bytes budget (pixels × bytes-per-pixel, int64 to
// avoid overflow) both apply. Non-positive dimensions are a malformed
// header, surfaced as unsupported.
func checkImageBounds(cfg image.Config) error {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("%w: non-positive image dimensions", ErrUnsupportedType)
	}
	if cfg.Width > MaxImageDimension || cfg.Height > MaxImageDimension {
		return ErrImageTooLarge
	}
	if int64(cfg.Width)*int64(cfg.Height)*bytesPerPixel(cfg.ColorModel) > MaxDecodedImageBytes {
		return ErrImageTooLarge
	}
	return nil
}

// filenameRE matches the canonical on-disk filename shape:
// {hex 32..64 chars}.jpg.  Anchored.  Used by Open() to refuse
// any path component that didn't come out of this package.
var filenameRE = regexp.MustCompile(`^[0-9a-f]{32,64}\.jpg$`)

// Store writes + serves profile-photo files rooted at a
// configured base directory.  Concurrent use is safe: every
// operation builds its own paths from the personID + filename.
type Store struct {
	baseDir string // absolute or working-dir-relative
}

// NewStore returns a Store rooted at baseDir/profile-photos.
// The directory is mkdir-all'd so a fresh deploy lands on a
// usable layout.  Returns an error if baseDir is empty or the
// directory cannot be created.
func NewStore(baseDir string) (*Store, error) {
	if baseDir == "" {
		return nil, errors.New("profilemedia: NewStore requires a non-empty base directory")
	}
	root := filepath.Join(baseDir, PhotoSubdir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("profilemedia: mkdir %q: %w", root, err)
	}
	return &Store{baseDir: root}, nil
}

// BaseDir returns the leaf directory (baseDir/profile-photos)
// where per-person folders live.  Exposed so tests + diagnostic
// surfaces can introspect storage layout without re-deriving
// the path.
func (s *Store) BaseDir() string { return s.baseDir }

// StoredImage describes a successfully-persisted upload.  Path
// is the URL-shape suffix to persist in
// person_profiles.profile_photo_url; DiskPath is the absolute
// file location for diagnostics.
type StoredImage struct {
	PersonID uuid.UUID
	Filename string // {hex}.jpg
	Path     string // /api/profile-photos/{personID}/{filename}
	DiskPath string
	Bytes    int64
}

// StoreUpload reads up to MaxUploadBytes from src, decodes the
// image, center-crops to a square, resamples to OutputSize,
// re-encodes as JPEG, and writes it to disk.  The personID is
// the subject the photo belongs to — it appears in both the
// directory layout and the hash so two different people can't
// collide on filename.
//
// The write is atomic: the JPEG is staged to a {filename}.tmp
// sibling and renamed into place.  An interrupted upload
// leaves the .tmp behind but never produces a half-written
// {filename}.jpg the serving handler could pick up.
func (s *Store) StoreUpload(personID uuid.UUID, src io.Reader) (*StoredImage, error) {
	if personID == uuid.Nil {
		return nil, errors.New("profilemedia: StoreUpload requires a non-nil personID")
	}

	// Hard byte cap.  io.LimitReader returns EOF at the
	// limit; we use limit+1 so a strictly-larger stream
	// produces one extra byte we can detect as "too large."
	limited := io.LimitReader(src, MaxUploadBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("profilemedia: read upload: %w", err)
	}
	if int64(len(raw)) > MaxUploadBytes {
		return nil, ErrTooLarge
	}

	// Bound the decode BEFORE allocating (REL-004). image.DecodeConfig
	// reads only the header, so it's cheap and does not allocate pixel
	// buffers. A DecodeConfig error means an unsupported/corrupt format;
	// oversized declared dimensions mean a decompression bomb. Both are
	// rejected here, so image.Decode below only ever runs on an image
	// whose allocation we've already bounded.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedType, err)
	}
	if err := checkImageBounds(cfg); err != nil {
		return nil, err
	}

	// Decode.  image.Decode auto-detects JPEG / PNG via the
	// jpeg + png imports above (the jpeg import registers the
	// JPEG decoder as a side effect; the png import is purely
	// for the decoder).  Unsupported formats (GIF, BMP, TIFF,
	// WebP) come back as a generic decode error which we
	// translate to ErrUnsupportedType.
	srcImg, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedType, err)
	}

	b := srcImg.Bounds()
	if b.Dx() < 64 || b.Dy() < 64 {
		return nil, ErrTooSmall
	}

	// Center-crop to a square.  Take the longer-axis crop
	// equal to the shorter-axis length, centred.
	side := b.Dx()
	if b.Dy() < side {
		side = b.Dy()
	}
	cx := b.Min.X + (b.Dx()-side)/2
	cy := b.Min.Y + (b.Dy()-side)/2
	cropRect := image.Rect(cx, cy, cx+side, cy+side)
	cropped := image.NewRGBA(image.Rect(0, 0, side, side))
	xdraw.Draw(cropped, cropped.Bounds(), srcImg, cropRect.Min, xdraw.Src)

	// Resample to OutputSize × OutputSize.  CatmullRom is the
	// usual quality/speed sweet spot for portrait-style
	// downscales; it preserves edge sharpness better than
	// bilinear without the ringing of Lanczos.
	out := image.NewRGBA(image.Rect(0, 0, OutputSize, OutputSize))
	xdraw.CatmullRom.Scale(out, out.Bounds(), cropped, cropped.Bounds(), xdraw.Src, nil)

	// Encode JPEG.  We deliberately do NOT pipe the original
	// EXIF / ICC / GPS chunks through; the JPEG encoder gets
	// a fresh RGBA buffer so the output has no source metadata.
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, out, &jpeg.Options{Quality: JPEGQuality}); err != nil {
		return nil, fmt.Errorf("profilemedia: jpeg encode: %w", err)
	}
	encBytes := encoded.Bytes()

	// Filename: sha256(personID || nanos || encBytes) truncated.
	// The nanos guarantees a different filename on a re-upload
	// of bit-identical bytes so the URL changes (and stale
	// caches miss) when the subject replaces a photo with the
	// same image.
	h := sha256.New()
	h.Write(personID[:])
	h.Write([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
	h.Write(encBytes)
	filename := hex.EncodeToString(h.Sum(nil))[:FilenameHashChars] + ".jpg"

	// Disk layout: {baseDir}/{personID}/{filename}.
	personDir := filepath.Join(s.baseDir, personID.String())
	if err := os.MkdirAll(personDir, 0o755); err != nil {
		return nil, fmt.Errorf("profilemedia: mkdir person dir: %w", err)
	}
	diskPath := filepath.Join(personDir, filename)
	tmpPath := diskPath + ".tmp"

	if err := os.WriteFile(tmpPath, encBytes, 0o644); err != nil {
		return nil, fmt.Errorf("profilemedia: write tmp: %w", err)
	}
	if err := os.Rename(tmpPath, diskPath); err != nil {
		// Best-effort cleanup of the staging file; ignore
		// the error since the underlying rename error is
		// what matters.
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("profilemedia: atomic rename: %w", err)
	}

	return &StoredImage{
		PersonID: personID,
		Filename: filename,
		Path:     "/api/profile-photos/" + personID.String() + "/" + filename,
		DiskPath: diskPath,
		Bytes:    int64(len(encBytes)),
	}, nil
}

// Open returns a read-handle to the stored JPEG.  Refuses any
// filename that doesn't match the canonical {hex}.jpg shape.
// Callers MUST close the returned reader.
//
// Returns ErrInvalidFilename when the filename shape is wrong,
// and ErrNotFound for missing files.
func (s *Store) Open(personID uuid.UUID, filename string) (io.ReadCloser, int64, error) {
	if personID == uuid.Nil {
		return nil, 0, errors.New("profilemedia: Open requires a non-nil personID")
	}
	if !filenameRE.MatchString(filename) {
		return nil, 0, ErrInvalidFilename
	}
	path := filepath.Join(s.baseDir, personID.String(), filename)
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

