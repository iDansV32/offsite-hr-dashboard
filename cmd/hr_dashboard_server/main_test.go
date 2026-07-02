package main

import (
	"net/http"
	"testing"
	"time"
)

// TestNewHTTPServerTimeouts pins the REL-001 timeout posture. The
// WriteTimeout floor is load-bearing: the synchronous lead-prep LLM
// call needs up to ~240s, so anyone lowering WriteTimeout below that
// must rework lead-prep first (see newHTTPServer's comment).
func TestNewHTTPServerTimeouts(t *testing.T) {
	s := newHTTPServer("127.0.0.1:0", http.NewServeMux())
	if s.ReadHeaderTimeout != 5*time.Second {
		t.Errorf("ReadHeaderTimeout: got %v, want 5s", s.ReadHeaderTimeout)
	}
	if s.ReadTimeout != 60*time.Second {
		t.Errorf("ReadTimeout: got %v, want 60s", s.ReadTimeout)
	}
	if s.WriteTimeout != 300*time.Second {
		t.Errorf("WriteTimeout: got %v, want 300s", s.WriteTimeout)
	}
	if s.WriteTimeout < 240*time.Second {
		t.Errorf("WriteTimeout %v is below the ~240s lead-prep LLM budget", s.WriteTimeout)
	}
	if s.IdleTimeout != 120*time.Second {
		t.Errorf("IdleTimeout: got %v, want 120s", s.IdleTimeout)
	}
}
