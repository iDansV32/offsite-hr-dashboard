package main

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeEnv returns a getenv-shaped closure over a map. Tests use
// it to drive every env-var combination without touching the
// process env. Same pattern the m3_posture_check + gate_status
// tests use elsewhere in the repo.
func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// TestLoadConfig_HappyPath: minimum-viable env produces a valid
// Config with the documented defaults applied (15m interval,
// 0 max-meetings, uuid.Nil actor-id fallback).
func TestLoadConfig_HappyPath(t *testing.T) {
	cfg, err := LoadConfig(fakeEnv(map[string]string{
		"HR_FIREFLIES_API_KEY": "ff-key-test",
		"APP_DATABASE_URL":     "postgres://localhost/test",
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.APIKey != "ff-key-test" {
		t.Errorf("APIKey: got %q, want ff-key-test", cfg.APIKey)
	}
	if cfg.DatabaseURL != "postgres://localhost/test" {
		t.Errorf("DatabaseURL: got %q", cfg.DatabaseURL)
	}
	if cfg.Interval != DefaultInterval {
		t.Errorf("Interval: got %v, want %v (default)", cfg.Interval, DefaultInterval)
	}
	if cfg.MaxMeetings != 0 {
		t.Errorf("MaxMeetings: got %d, want 0 (unlimited)", cfg.MaxMeetings)
	}
	if cfg.ServiceActorID != uuid.Nil {
		t.Errorf("ServiceActorID: got %v, want uuid.Nil", cfg.ServiceActorID)
	}
}

// TestLoadConfig_MissingAPIKey: API key is required; missing →
// boot-time refusal with a clear error.
func TestLoadConfig_MissingAPIKey(t *testing.T) {
	_, err := LoadConfig(fakeEnv(map[string]string{
		"APP_DATABASE_URL": "postgres://localhost/test",
	}))
	if err == nil {
		t.Fatal("expected error for missing HR_FIREFLIES_API_KEY")
	}
	if !strings.Contains(err.Error(), "HR_FIREFLIES_API_KEY") {
		t.Errorf("error should name the missing env var: %v", err)
	}
}

// TestLoadConfig_MissingDatabaseURL: APP_DATABASE_URL required.
func TestLoadConfig_MissingDatabaseURL(t *testing.T) {
	_, err := LoadConfig(fakeEnv(map[string]string{
		"HR_FIREFLIES_API_KEY": "ff-key-test",
	}))
	if err == nil {
		t.Fatal("expected error for missing APP_DATABASE_URL")
	}
	if !strings.Contains(err.Error(), "APP_DATABASE_URL") {
		t.Errorf("error should name the missing env var: %v", err)
	}
}

// TestLoadConfig_IntervalBelowFloor (M3.7 amendment 2): a
// configured interval below 5 minutes is refused at boot.
// Boundary test at the floor + below + above.
func TestLoadConfig_IntervalBelowFloor(t *testing.T) {
	cases := []struct {
		name        string
		interval    string
		wantRefused bool
	}{
		{name: "30 seconds — refused", interval: "30s", wantRefused: true},
		{name: "1 minute — refused", interval: "1m", wantRefused: true},
		{name: "4m59s — refused", interval: "4m59s", wantRefused: true},
		{name: "exactly 5m — allowed (boundary)", interval: "5m", wantRefused: false},
		{name: "5m1s — allowed", interval: "5m1s", wantRefused: false},
		{name: "15m — allowed", interval: "15m", wantRefused: false},
		{name: "1h — allowed", interval: "1h", wantRefused: false},
	}
	base := map[string]string{
		"HR_FIREFLIES_API_KEY": "ff-key-test",
		"APP_DATABASE_URL":     "postgres://localhost/test",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			env["HR_FIREFLIES_SYNC_INTERVAL"] = tc.interval
			cfg, err := LoadConfig(fakeEnv(env))
			if tc.wantRefused {
				if err == nil {
					t.Fatalf("expected refusal for interval=%s; got cfg=%+v", tc.interval, cfg)
				}
				if !strings.Contains(err.Error(), "5m") {
					t.Errorf("refusal error should mention the floor: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected refusal for interval=%s: %v", tc.interval, err)
			}
			want, _ := time.ParseDuration(tc.interval)
			if cfg.Interval != want {
				t.Errorf("interval: got %v, want %v", cfg.Interval, want)
			}
		})
	}
}

// TestLoadConfig_InvalidIntervalSyntax: junk in the interval var
// is refused with a parseable error.
func TestLoadConfig_InvalidIntervalSyntax(t *testing.T) {
	_, err := LoadConfig(fakeEnv(map[string]string{
		"HR_FIREFLIES_API_KEY":       "ff-key-test",
		"APP_DATABASE_URL":           "postgres://localhost/test",
		"HR_FIREFLIES_SYNC_INTERVAL": "not-a-duration",
	}))
	if err == nil {
		t.Fatal("expected error for invalid interval syntax")
	}
	if !strings.Contains(err.Error(), "HR_FIREFLIES_SYNC_INTERVAL") {
		t.Errorf("error should name the env var: %v", err)
	}
}

// TestLoadConfig_MaxMeetings: accepts 0 (unlimited), positive
// integers, refuses non-numeric.
func TestLoadConfig_MaxMeetings(t *testing.T) {
	base := map[string]string{
		"HR_FIREFLIES_API_KEY": "ff-key-test",
		"APP_DATABASE_URL":     "postgres://localhost/test",
	}
	cases := []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{raw: "0", want: 0},
		{raw: "1", want: 1},
		{raw: "100", want: 100},
		{raw: "abc", wantErr: true},
		{raw: "-5", wantErr: true}, // negative is not non-negative-integer
		{raw: "5.5", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			env["HR_FIREFLIES_SYNC_MAX_MEETINGS"] = tc.raw
			cfg, err := LoadConfig(fakeEnv(env))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if cfg.MaxMeetings != tc.want {
				t.Errorf("MaxMeetings: got %d, want %d", cfg.MaxMeetings, tc.want)
			}
		})
	}
}

// TestLoadConfig_ServiceActorID: empty → uuid.Nil; valid uuid
// → parsed; invalid uuid → refused.
func TestLoadConfig_ServiceActorID(t *testing.T) {
	base := map[string]string{
		"HR_FIREFLIES_API_KEY": "ff-key-test",
		"APP_DATABASE_URL":     "postgres://localhost/test",
	}
	t.Run("empty → uuid.Nil", func(t *testing.T) {
		cfg, err := LoadConfig(fakeEnv(base))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.ServiceActorID != uuid.Nil {
			t.Errorf("ServiceActorID: got %v, want uuid.Nil", cfg.ServiceActorID)
		}
	})
	t.Run("valid uuid → parsed", func(t *testing.T) {
		const overrideID = "5e7e1ce0-1111-2222-3333-444444444444"
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		env["HR_FIREFLIES_SERVICE_ACTOR_ID"] = overrideID
		cfg, err := LoadConfig(fakeEnv(env))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.ServiceActorID.String() != overrideID {
			t.Errorf("ServiceActorID: got %v, want %s", cfg.ServiceActorID, overrideID)
		}
	})
	t.Run("invalid uuid → refused", func(t *testing.T) {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		env["HR_FIREFLIES_SERVICE_ACTOR_ID"] = "not-a-uuid"
		_, err := LoadConfig(fakeEnv(env))
		if err == nil {
			t.Fatal("expected error for invalid actor id")
		}
	})
}
