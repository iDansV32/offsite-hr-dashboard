package llm

import (
	"strings"
	"testing"
)

// TestReadLimited covers the REL-002 bounded reader for the LLM client:
// under the cap the full body comes back, exactly at the cap is allowed,
// and over the cap fails fast instead of reading unboundedly.
func TestReadLimited(t *testing.T) {
	t.Run("under cap returns full body", func(t *testing.T) {
		got, err := readLimited(strings.NewReader("hello"), 1024)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != "hello" {
			t.Errorf("got %q, want %q", got, "hello")
		}
	})
	t.Run("exactly at cap is allowed", func(t *testing.T) {
		got, err := readLimited(strings.NewReader("abcd"), 4)
		if err != nil {
			t.Fatalf("at-cap read should be allowed, got: %v", err)
		}
		if len(got) != 4 {
			t.Errorf("got %d bytes, want 4", len(got))
		}
	})
	t.Run("over cap errors", func(t *testing.T) {
		_, err := readLimited(strings.NewReader("abcde"), 4)
		if err == nil {
			t.Fatal("over-cap read should error, got nil")
		}
		if !strings.Contains(err.Error(), "limit") {
			t.Errorf("error should mention the limit, got: %v", err)
		}
	})
}
