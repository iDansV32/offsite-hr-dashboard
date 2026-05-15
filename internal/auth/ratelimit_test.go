package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLimiter_BurstThenDeny(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter(1.0, 3, time.Minute) // 1/sec, burst 3
	l.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if !l.Allow("k") {
			t.Errorf("Allow #%d should pass (within burst)", i+1)
		}
	}
	// 4th in the same instant should be denied — bucket is empty.
	if l.Allow("k") {
		t.Errorf("Allow #4 should fail — bucket empty")
	}
}

func TestLimiter_RefillsOverTime(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter(1.0, 1, time.Minute) // 1/sec, burst 1
	l.now = func() time.Time { return now }

	if !l.Allow("k") {
		t.Fatal("first call should pass")
	}
	if l.Allow("k") {
		t.Fatal("second call same instant should fail")
	}
	// 1 second later: 1 token refilled.
	now = now.Add(time.Second)
	if !l.Allow("k") {
		t.Errorf("after 1s of refill, call should pass")
	}
	if l.Allow("k") {
		t.Errorf("only 1 token refilled — second call should fail")
	}
}

func TestLimiter_PerKeyIsolation(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter(1.0, 1, time.Minute)
	l.now = func() time.Time { return now }

	if !l.Allow("a") {
		t.Fatal("first call for a should pass")
	}
	if !l.Allow("b") {
		t.Fatal("first call for b should pass — independent bucket")
	}
	if l.Allow("a") {
		t.Error("second call for a same instant should fail")
	}
	if l.Allow("b") {
		t.Error("second call for b same instant should fail")
	}
}

// TestActorRateKey_PerPersonNotPerSession is the PR A regression
// guard. The middleware previously preferred SessionID, so a user
// with N simultaneous sessions got N × the documented per-actor
// budget. The contract is per-actor (one human → one bucket); both
// sessions of the same person must collapse to the same key.
//
// Dev-auth actors have no SessionID; they must key by PersonID as
// well, exercising the same code path.
func TestActorRateKey_PerPersonNotPerSession(t *testing.T) {
	person := uuid.New()
	sessA := uuid.New()
	sessB := uuid.New()

	actorA := SessionActor{PersonID: person, SessionID: sessA}
	actorB := SessionActor{PersonID: person, SessionID: sessB}

	keyA := actorRateKey(actorA)
	keyB := actorRateKey(actorB)

	if keyA != keyB {
		t.Errorf("two sessions for the same person produced different bucket keys:\n  sessionA → %q\n  sessionB → %q\nPR A: per-actor means per-person; SessionID must not be part of the key.",
			keyA, keyB)
	}

	// Dev-auth actor (no session row) must collapse to the same key.
	actorDev := SessionActor{PersonID: person, SessionID: uuid.Nil}
	keyDev := actorRateKey(actorDev)
	if keyDev != keyA {
		t.Errorf("dev-auth actor for same person produced a different bucket key: %q vs %q", keyDev, keyA)
	}

	// Different person must get a different key.
	other := SessionActor{PersonID: uuid.New(), SessionID: sessA}
	if actorRateKey(other) == keyA {
		t.Errorf("different persons sharing the same SessionID got the same key — keying is broken")
	}
}

// TestRateLimitByActor_TwoSessionsSameBucket is the end-to-end
// proof that two simultaneous sessions for one person share a
// single token bucket. Burst is 2; two requests as session A
// consume both tokens; a third request as session B (same
// PersonID, different SessionID) must hit 429 because the bucket
// is exhausted at the actor level, not per session.
func TestRateLimitByActor_TwoSessionsSameBucket(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter(0, 2, time.Minute) // burst 2, no refill in the test window
	l.now = func() time.Time { return now }

	person := uuid.New()
	sessA := SessionActor{PersonID: person, SessionID: uuid.New()}
	sessB := SessionActor{PersonID: person, SessionID: uuid.New()}

	makeReq := func(actor SessionActor) *http.Request {
		req := httptest.NewRequest("POST", "/api/test", nil)
		req = req.WithContext(WithActor(req.Context(), actor))
		return req
	}

	handler := l.RateLimitByActor(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Consume both tokens via session A.
	for i := 1; i <= 2; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, makeReq(sessA))
		if rec.Code != http.StatusOK {
			t.Fatalf("sessA req #%d: got %d, want 200", i, rec.Code)
		}
	}

	// Session B (same PersonID) must now be denied — the bucket
	// is shared at the actor level.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, makeReq(sessB))
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("sessB after sessA exhausted bucket: got %d, want 429 (PR A: per-actor = per-person; if sessB sees its own bucket, the fix has regressed)",
			rec.Code)
	}
}

func TestRateLimitByIP_429AfterBurst(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter(1.0, 2, time.Minute) // burst 2
	l.now = func() time.Time { return now }

	handler := l.RateLimitByIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	for i := 1; i <= 2; i++ {
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatalf("req #%d: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("req #%d: got %d, want 200", i, resp.StatusCode)
		}
	}
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("third req: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("req #3: got %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Errorf("429 response missing Retry-After header")
	}
}
