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
	codeNotFound       = "not_found"
	codeInvalidInput   = "invalid_input"
	codeUnauthenticated = "unauthenticated"
	codeServerError    = "server_error"

	messageNotFound       = "Resource not found or access denied."
	messageInvalidInput   = "Request was rejected as invalid."
	messageUnauthenticated = "Authentication required."
	messageServerError    = "An unexpected server error occurred."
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

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("api: failed to encode response", "err", err)
	}
}
