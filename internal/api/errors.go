package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// APIError is the on-the-wire JSON shape for every error response.
// The Message text is identical for any 404 — true reasons live in the
// audit log, never the response body. Code is a coarse machine-readable
// category for the client (the UI maps this to user-facing copy).
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Canonical client-facing messages. The "not_found" message is reused
// for every uniform-not-found response (no grant, no access, record
// doesn't exist, consent missing, etc.) so the bytes on the wire never
// distinguish between them.
const (
	codeNotFound        = "not_found"
	codeInvalidInput    = "invalid_input"
	codeUnauthenticated = "unauthenticated"
	codeServerError     = "server_error"

	messageNotFound        = "Resource not found or access denied."
	messageInvalidInput    = "Request was rejected as invalid."
	messageUnauthenticated = "Authentication required."
	messageServerError     = "An unexpected server error occurred."
)

// writeNotFound emits the uniform 404 used for every access denial.
func writeNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, APIError{Code: codeNotFound, Message: messageNotFound})
}

func writeInvalidInput(w http.ResponseWriter, detail string) {
	// Detail is a generic hint about which field was wrong; never
	// includes server-side state. Safe to surface.
	msg := messageInvalidInput
	if detail != "" {
		msg = msg + " " + detail
	}
	writeJSON(w, http.StatusBadRequest, APIError{Code: codeInvalidInput, Message: msg})
}

func writeUnauthenticated(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, APIError{Code: codeUnauthenticated, Message: messageUnauthenticated})
}

func writeServerError(w http.ResponseWriter, err error) {
	// Server errors get logged with detail server-side but only a
	// generic message reaches the client.
	slog.Error("api server error", "err", err)
	writeJSON(w, http.StatusInternalServerError, APIError{Code: codeServerError, Message: messageServerError})
}

// writeConflict emits a 409 with the same APIError envelope used
// everywhere else in the API. Unlike the canonical 404, conflict
// errors carry feature-specific machine codes (e.g. OFFER_FROZEN
// for M4.3 commit D) because the caller needs to discriminate the
// failure class to render the right UI affordance.
//
// Code is intentionally caller-supplied verbatim — the canonical
// 404/400/500 use lower_snake constants, but the M4.3 design
// specifies the 409 code as exactly `OFFER_FROZEN`. Code values
// for 409 are part of the feature contract and live with the
// feature, not in this file.
func writeConflict(w http.ResponseWriter, code, message string) {
	writeJSON(w, http.StatusConflict, APIError{Code: code, Message: message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	// M5.x PR C: defend against MIME-sniffing. Browsers
	// (older IE quirks, certain CDN/proxy paths) may
	// reinterpret a JSON response as HTML/script if the
	// Content-Type label is missing or ambiguous; nosniff
	// makes the label authoritative. Setting it here
	// propagates automatically to every callsite that routes
	// through writeJSON — writeNotFound, writeInvalidInput,
	// writeUnauthenticated, writeServerError, writeConflict,
	// plus per-handler success-shape calls.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("api: failed to encode response", "err", err)
	}
}
