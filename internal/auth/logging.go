package auth

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// RequestInfo is the per-request scratchpad shared between the
// request-log middleware (which installs it) and any inner middleware
// or handler that wants to enrich the eventual log line. Pointer
// semantics: inner code mutates fields; the log middleware reads them
// once after ServeHTTP returns.
//
// The struct only carries data already legitimate to log. There is no
// path for note bodies, justifications, CSRF tokens, session tokens,
// OAuth codes or ID tokens to enter this struct.
type RequestInfo struct {
	RequestID    string
	AuthMode     string     // "anonymous" until auth middleware decides otherwise
	ActorID      string     // empty for anonymous
	RateLimited  bool       // set by writeRateLimited when the limiter denies
}

type requestInfoKey struct{}

// RequestInfoFrom returns the scratchpad bound by RequestLogMiddleware.
// Returns nil if no middleware has installed one (e.g., direct
// handler tests). Callers must nil-check before mutating.
func RequestInfoFrom(ctx context.Context) *RequestInfo {
	if v, ok := ctx.Value(requestInfoKey{}).(*RequestInfo); ok {
		return v
	}
	return nil
}

// WithRequestInfo binds a scratchpad into a request context. Exported
// so the api package can construct one if it wants to log routes that
// live outside the auth middleware chain.
func WithRequestInfo(ctx context.Context, info *RequestInfo) context.Context {
	return context.WithValue(ctx, requestInfoKey{}, info)
}

// statusRecorder wraps http.ResponseWriter to capture the response
// status for the log line. Defaults to 200 — matching net/http's
// implicit behaviour when WriteHeader is never called.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.status = http.StatusOK
		s.wroteHeader = true
	}
	return s.ResponseWriter.Write(b)
}

// RequestLogMiddleware emits one structured log line per HTTP request.
//
// Fields:
//   method, path, status, duration_ms, request_id, actor_id,
//   auth_mode, rate_limited
//
// What this middleware deliberately does NOT log:
//   - request bodies (note text, redaction justification text, etc.)
//   - response bodies
//   - any header value (cookies, X-CSRF-Token, X-Dev-Actor-Id, Authorization)
//   - URL query parameters (could carry sensitive ids in future routes;
//     M2.0c chooses path-only logging for simplicity)
//
// request_id is freshly generated here. We deliberately do NOT trust
// an inbound X-Request-Id header — at the prototype stage there is no
// concept of a trusted proxy, so honouring inbound IDs would let any
// client spoof correlation. When a trusted reverse proxy is added,
// revisit this.
//
// The operational request_id has no relationship to the audit-layer
// request IDs that coaching reads/writes generate. The two ID spaces
// are intentionally distinct: operational IDs help debug HTTP
// behaviour; audit IDs are the immutable record of who-did-what.
func RequestLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := &RequestInfo{
			RequestID: uuid.NewString(),
			AuthMode:  "anonymous",
		}
		// Surface the request id to clients (and to upstream proxies'
		// access logs) so a user-reported issue is correlatable.
		w.Header().Set("X-Request-Id", info.RequestID)

		ctx := WithRequestInfo(r.Context(), info)
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		start := time.Now()
		next.ServeHTTP(sr, r.WithContext(ctx))
		duration := time.Since(start)

		slog.Info("http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sr.status,
			"duration_ms", duration.Milliseconds(),
			"request_id", info.RequestID,
			"actor_id", info.ActorID,
			"auth_mode", info.AuthMode,
			"rate_limited", info.RateLimited,
		)
	})
}

// stampActorOnRequestInfo is a small helper used by the auth middleware
// to record the resolved actor + auth mode on the request scratchpad.
// No-ops if no scratchpad is installed (e.g., direct middleware
// testing outside the full server chain).
func stampActorOnRequestInfo(ctx context.Context, a SessionActor, mode string) {
	if info := RequestInfoFrom(ctx); info != nil {
		info.ActorID = a.PersonID.String()
		info.AuthMode = mode
	}
}

// stampRateLimitedOnRequestInfo marks the current request as
// rate-limited so the log line reflects it. Called by writeRateLimited.
func stampRateLimitedOnRequestInfo(ctx context.Context) {
	if info := RequestInfoFrom(ctx); info != nil {
		info.RateLimited = true
	}
}

// suppress unused-import warning when slog isn't otherwise referenced
// from this file in some builds.
var _ = slog.LevelInfo
