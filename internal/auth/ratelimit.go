package auth

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Limiter is a per-key token-bucket rate limiter intended for the
// short-list of state-changing / auth-flow endpoints in this prototype.
// It's in-process and in-memory — adequate for a single-instance
// deployment, NOT for a real multi-replica production. Replacing this
// with a shared backing store (Redis, postgres advisory locks, etc.)
// is on the M2.0c+ list and explicitly out of scope here.
//
// Bucket math: each key holds at most `burst` tokens. A request
// consumes one. Tokens refill at `rate` per second. Idle keys are
// evicted from memory after `idleTTL` to keep the map bounded.
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	rate    float64 // tokens per second
	burst   float64 // bucket capacity
	idleTTL time.Duration
	now     func() time.Time
}

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// NewLimiter constructs a Limiter. rate and burst are both in tokens;
// e.g. NewLimiter(10/60.0, 10) is 10 tokens/minute with a 10-token
// burst capacity. idleTTL governs eviction of unused buckets.
func NewLimiter(rate, burst float64, idleTTL time.Duration) *Limiter {
	return &Limiter{
		buckets: make(map[string]*bucket),
		rate:    rate,
		burst:   burst,
		idleTTL: idleTTL,
		now:     func() time.Time { return time.Now() },
	}
}

// Allow returns true if the request keyed by `key` should proceed.
// On allow, one token is consumed. On deny, no token is consumed.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, lastSeen: now}
		l.buckets[key] = b
	}

	// Refill since lastSeen.
	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	b.lastSeen = now

	if b.tokens >= 1 {
		b.tokens--
		// Opportunistic eviction sweep — bounded work, runs at most
		// once per Allow when the map is large enough to be worth it.
		if len(l.buckets) > 256 {
			l.evictLocked(now)
		}
		return true
	}
	return false
}

// evictLocked drops idle buckets. Caller holds l.mu.
func (l *Limiter) evictLocked(now time.Time) {
	cutoff := now.Add(-l.idleTTL)
	for k, b := range l.buckets {
		if b.lastSeen.Before(cutoff) {
			delete(l.buckets, k)
		}
	}
}

// ============================================================
// Middleware
// ============================================================

// RateLimitByIP wraps `next` with a per-IP token-bucket limit. Use for
// unauthenticated endpoints — /auth/login, /auth/callback — where the
// caller has no session yet so we can't rate-limit per actor.
//
// IP extraction is conservative: r.RemoteAddr's host portion only. We
// deliberately do NOT honour X-Forwarded-For unless the deployment
// explicitly configures a trusted proxy (which it doesn't yet).
// Spoofing the source IP via XFF would otherwise let an attacker
// trivially bypass per-IP limits.
func (l *Limiter) RateLimitByIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := remoteIP(r)
		if !l.Allow(key) {
			stampRateLimitedOnRequestInfo(r.Context())
			writeRateLimited(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RateLimitByActor wraps `next` with a per-actor token-bucket limit.
// Reads the actor from request context, so chain it AFTER
// RequireSession. Dev-auth actors are bucketed by their person UUID
// — same shape as session-auth actors.
func (l *Limiter) RateLimitByActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := ActorFromContext(r.Context())
		if !ok {
			// Fall back to per-IP if context binding got skipped —
			// fail closed rather than open.
			if !l.Allow("noactor:" + remoteIP(r)) {
				stampRateLimitedOnRequestInfo(r.Context())
				writeRateLimited(w)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		key := actorRateKey(actor)
		if !l.Allow(key) {
			stampRateLimitedOnRequestInfo(r.Context())
			writeRateLimited(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// actorRateKey returns a stable bucket key for an actor.
//
// PR A: keyed on PersonID. The threat the actor-rate-limit defends
// against is "one human bulk-mutating the system." A person with
// multiple browser sessions is still one human, so all of their
// sessions share a single bucket. The middleware previously
// preferred SessionID when present, which meant N sessions =
// N × the documented budget — a contract drift from the README's
// "per actor" claim.
//
// SessionID is intentionally not part of the key. It remains a
// useful observability dimension (which session burned the
// bucket) but observability is a logging concern, not a keying
// one. Dev-auth actors have no SessionID and key on PersonID
// the same way.
func actorRateKey(a SessionActor) string {
	return "person:" + a.PersonID.String()
}

// remoteIP extracts the host portion of r.RemoteAddr. RemoteAddr is
// host:port; SplitHostPort handles both IPv4 and bracketed IPv6.
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// Bare host (no port) — common in tests and some proxies.
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

func writeRateLimited(w http.ResponseWriter) {
	// Retry-After is advisory — most clients won't honour it, but the
	// header is cheap to emit.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "30")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    "rate_limited",
		"message": "Too many requests — slow down and try again.",
	})
}
