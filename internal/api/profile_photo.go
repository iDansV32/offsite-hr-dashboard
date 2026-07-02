package api

import (
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/profilemedia"
	"offsite.com/hr-dashboard/internal/profiles"
)

// profileFilenameRE matches the canonical photo-filename
// shape: {32-64-hex}.jpg.  Same regex profilemedia.Open uses
// internally, duplicated here so the GET handler can early-404
// on a malformed path without writing an audit-row side effect.
var profileFilenameRE = regexp.MustCompile(`^[0-9a-f]{32,64}\.jpg$`)

// profile_photo.go — M5.x slice 2 HTTP surface.
//
// Two routes:
//
//   POST /api/me/profile/photo
//       Multipart upload.  Authenticated + CSRF-protected by
//       the apiChain middleware.  Field name is "photo" (a
//       single file).  Pipeline: profilemedia.StoreUpload
//       writes the JPEG to disk, then profiles.UpdateMyProfile
//       persists the managed path into the actor's own
//       person_profiles.profile_photo_url.  Returns the new
//       path so the UI can swap the avatar without a refresh.
//
//   GET /api/profile-photos/{personId}/{filename}
//       Authenticated photo-byte server.  Authorization is
//       delegated to profiles.ReadPersonProfileAudited — if the
//       actor can read the profile, they can fetch the photo;
//       otherwise we return a uniform 404.  We also confirm
//       the requested {filename} matches the profile row's
//       current profile_photo_url, so a freshly-cleared photo
//       URL invalidates any cached deep-link to the old file.
//
// File serving never streams raw bytes from disk based on
// path arithmetic — every component is validated by regex
// before touching the filesystem (see profilemedia.Open).
//
// Cache headers: the photo path embeds a content hash, so
// each new upload produces a different URL.  We can set a
// modest private max-age so re-renders within the same session
// don't re-fetch.

// uploadPhotoMaxMemory is the in-memory portion of
// ParseMultipartForm.  Anything beyond this is spooled to
// temp files; with our 5 MB ceiling on the file part itself
// (enforced inside profilemedia.StoreUpload) the runtime never
// has to spool large files.  Setting this to MaxUploadBytes
// keeps everything in memory.
const uploadPhotoMaxMemory = profilemedia.MaxUploadBytes

// uploadPhotoResponse is the JSON shape returned by the POST
// upload handler.  Keeps the contract narrow so the frontend
// only has to know about profilePhotoUrl.
type uploadPhotoResponse struct {
	ProfilePhotoURL string `json:"profilePhotoUrl"`
}

// handleUploadMyProfilePhoto serves
// POST /api/me/profile/photo.
//
// Auth + CSRF are enforced by the apiChain middleware on the
// /api/ mux.  Body is multipart/form-data with a single file
// field named "photo".
func (s *Server) handleUploadMyProfilePhoto(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	// Cap the inbound body so a malicious client can't push
	// gigabytes through MaxBytesReader before the multipart
	// parser sees them.  +4 KiB headroom covers the multipart
	// boundary + filename headers overhead.
	r.Body = http.MaxBytesReader(w, r.Body, uploadPhotoMaxMemory+4096)

	if err := r.ParseMultipartForm(uploadPhotoMaxMemory); err != nil {
		// Either too large or malformed.  Distinguish purely
		// for the user-visible message — both go to 400.
		if errors.Is(err, http.ErrNotMultipart) || errors.Is(err, http.ErrMissingBoundary) {
			writeInvalidInput(w, "expected multipart/form-data body")
			return
		}
		// http.MaxBytesReader returns "http: request body too
		// large" as a non-typed error; matching by string is
		// brittle so we just bucket all parse errors as
		// invalid input.  The 5 MB limit is documented at the
		// editor UI.
		writeInvalidInput(w, "could not parse upload: "+err.Error())
		return
	}

	file, header, err := r.FormFile("photo")
	if err != nil {
		writeInvalidInput(w, "form field 'photo' is required and must carry a file")
		return
	}
	defer file.Close()
	_ = header // filename + size are advisory; we re-encode

	stored, err := s.photoStore.StoreUpload(actor.PersonID, file)
	if err != nil {
		switch {
		case errors.Is(err, profilemedia.ErrTooLarge):
			writeInvalidInput(w, "photo exceeds the 5 MB upload limit")
			return
		case errors.Is(err, profilemedia.ErrImageTooLarge):
			writeInvalidInput(w, "photo resolution is too large; please upload a smaller image (roughly 12 megapixels or less)")
			return
		case errors.Is(err, profilemedia.ErrUnsupportedType):
			writeInvalidInput(w, "photo must be a JPEG or PNG image")
			return
		case errors.Is(err, profilemedia.ErrTooSmall):
			writeInvalidInput(w, "photo must be at least 64×64 pixels")
			return
		default:
			writeServerError(w, err)
			return
		}
	}

	// Persist the new managed path to the actor's own profile.
	// The PATCH path uses *string semantics to distinguish
	// "omitted" from "cleared"; we pass a pointer to the path
	// so the column is set (not left untouched).
	path := stored.Path
	in := profiles.UpdateProfileInput{
		ActorID:         actor.PersonID,
		RequestID:       uuid.New(),
		ProfilePhotoURL: &path,
	}
	if _, err := profiles.UpdateMyProfile(r.Context(), s.pool, in); err != nil {
		switch {
		case errors.Is(err, profiles.ErrInvalidInput):
			// Shouldn't happen — the path we just generated
			// matches the validator's managed-path regex by
			// construction.  Return the error to make the
			// failure visible if it ever does.
			writeInvalidInput(w, err.Error())
		case errors.Is(err, profiles.ErrUniformNotFound):
			writeNotFound(w)
		default:
			writeServerError(w, err)
		}
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, uploadPhotoResponse{ProfilePhotoURL: stored.Path})
}

// handleServeProfilePhoto serves
// GET /api/profile-photos/{personId}/{filename}.
//
// Authorization: anything the actor would be allowed to read
// via /api/people/{personId}/profile they can also fetch the
// photo for.  We reuse profiles.ReadPersonProfileAudited for
// the gate so the existing self / lead / RLS policy stack
// stays the single source of truth.
//
// On any policy or shape failure we return a uniform 404 with
// an empty body so the response shape doesn't leak whether the
// subject exists, whether the file exists, or which branch of
// the gate denied.
func (s *Server) handleServeProfilePhoto(w http.ResponseWriter, r *http.Request) {
	actor, _ := actorFromContext(r.Context())

	// (1) Parse personID. A malformed UUID is junk-shape —
	// not "intent to access a specific resource" — so we
	// 404 fast with no audit row. Consistent with the PR A
	// principle that audit captures intent, not noise.
	personID, err := uuid.Parse(r.PathValue("personId"))
	if err != nil {
		writeNotFound(w)
		return
	}

	// (2) PR C: audit gate runs IMMEDIATELY after personID
	// parses, BEFORE any structural shape check on the
	// filename. Pre-PR-C the regex check at step (3) fired
	// first; a junk-filename request 404'd instantly while
	// a wrong-person request 404'd only after the DB
	// roundtrip below. Same uniform 404 body either way, but
	// the timing-shape distinguished "no such file" from
	// "you can't see this person," letting an attacker
	// iterate (personID, plausible-filename) tuples to
	// discover which contractors live in the lead's
	// stewardship. Threat model v1.4 "(M5.x PR C) profile-
	// photo 404 oracle."
	//
	// Every subsequent denial path (regex fail, stored-URL
	// mismatch, file-open fail) now takes the same code path
	// — the audited call has already happened — so the
	// timing-shape is uniform regardless of which downstream
	// check rejects.
	//
	// Self-reads short-circuit inside ReadPersonProfileAudited
	// (the actor reading their own profile doesn't audit).
	profile, err := profiles.ReadPersonProfileAudited(
		r.Context(), s.pool, actor.PersonID, uuid.New(), personID,
	)
	if err != nil {
		writeNotFound(w)
		return
	}

	// (3) Structural shape: the filename path component must
	// look like {32-64-hex}.jpg. profilemedia.Open enforces
	// the same regex; checking here lets us 404 cleanly
	// before opening any file handle.
	filename := r.PathValue("filename")
	if filename == "" || !profileFilenameRE.MatchString(filename) {
		writeNotFound(w)
		return
	}

	// (4) Defense in depth: only serve the file the profile
	// row is currently pointing at. A cached deep-link to a
	// prior upload returns 404 once the column is updated or
	// cleared. The "remove photo" guarantee. Migration 041
	// also enforces this binding at the DB layer (the row
	// can no longer reference another person's path), so
	// this check is now redundant-by-design against a
	// well-formed schema — kept as the runtime floor for
	// any drift.
	expected := "/api/profile-photos/" + personID.String() + "/" + filename
	if profile.ProfilePhotoURL != expected {
		writeNotFound(w)
		return
	}

	// (5) Open the file. All errors collapse to 404; if the
	// column says the file exists but the filesystem
	// disagrees, that's an internal consistency bug, not
	// something to surface to the requester.
	rc, size, err := s.photoStore.Open(personID, filename)
	if err != nil {
		writeNotFound(w)
		return
	}
	defer rc.Close()

	// (6) Serve bytes. M5.x PR C: nosniff is explicit
	// alongside the image/jpeg content type — without it a
	// browser is free to MIME-sniff and reinterpret the
	// bytes as HTML / script. The shared writeJSON helper
	// sets nosniff on every JSON response; this is the one
	// non-JSON response surface in the API and must set it
	// explicitly.
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	// Profile photos are people-data: never store them on a
	// shared cache. private + a modest max-age keeps the
	// session-level repaints fast without leaking the bytes
	// to any intermediary.
	w.Header().Set("Cache-Control", "private, max-age=3600")
	// io.Copy + a discard error: if the client disconnects
	// mid-stream there's nothing useful to write.
	_, _ = io.Copy(w, rc)
}
