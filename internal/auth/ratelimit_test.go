package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
