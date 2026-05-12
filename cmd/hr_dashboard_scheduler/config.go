package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// MinInterval is the floor on the sync cycle. Refuses misconfig
// at boot per M3.7 §5 amendment 2: 5 minutes is the minimum;
// Fireflies rate limits can be tight and the product does not
// need near-real-time meeting metadata. Operators with a genuine
// reason to sync more often can lift the floor by editing this
// constant + redeploying.
const MinInterval = 5 * time.Minute

// DefaultInterval is the cycle interval when HR_FIREFLIES_SYNC_INTERVAL
// is unset. 15m matches the M3.7 §5 recommendation: keeps
// dashboard data fresh well below the M3.5 24h staleness threshold
// without hammering Fireflies.
const DefaultInterval = 15 * time.Minute

// Config is the scheduler's parsed runtime configuration. Read
// once at boot from env vars; no hot-reload (operator restarts
// the process if they want a different interval).
type Config struct {
	APIKey         string
	DatabaseURL    string
	Interval       time.Duration
	MaxMeetings    int
	ServiceActorID uuid.UUID
}

// LoadConfig parses the scheduler's env-driven configuration via
// the supplied getenv function. Returns an error on any
// missing-required or invalid value; the caller is expected to
// log + exit non-zero on error (fail-closed boot).
//
// getenv is parameterised so unit tests can drive every
// combination of env values without touching the process env.
// Mirrors the cmd/m3_posture_check pattern.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		APIKey:      getenv("HR_FIREFLIES_API_KEY"),
		DatabaseURL: getenv("APP_DATABASE_URL"),
		Interval:    DefaultInterval,
	}
	if cfg.APIKey == "" {
		return Config{}, errors.New("HR_FIREFLIES_API_KEY is required")
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("APP_DATABASE_URL is required")
	}

	// Interval. Empty = default; non-empty = parse + validate
	// against the 5m floor.
	if raw := getenv("HR_FIREFLIES_SYNC_INTERVAL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("HR_FIREFLIES_SYNC_INTERVAL=%q: %w", raw, err)
		}
		if d < MinInterval {
			return Config{}, fmt.Errorf("HR_FIREFLIES_SYNC_INTERVAL=%s is below the %s floor (Fireflies rate-limit guard; see docs/M3.7-automatic-fireflies-sync-design.md §5)",
				d, MinInterval)
		}
		cfg.Interval = d
	}

	// MaxMeetings. Empty / "0" = unlimited. Anything negative is
	// a misconfig — refuse rather than silently treat as
	// unlimited.
	if raw := getenv("HR_FIREFLIES_SYNC_MAX_MEETINGS"); raw != "" {
		n, err := parsePositiveInt(raw)
		if err != nil {
			return Config{}, fmt.Errorf("HR_FIREFLIES_SYNC_MAX_MEETINGS=%q: %w", raw, err)
		}
		cfg.MaxMeetings = n
	}

	// Service actor id. Optional — defaults to the seeded
	// fireflies-sync service principal at runtime (the same
	// default the existing CLI uses; we leave the field at
	// uuid.Nil here and let meetings.Sync fall back). Validates
	// the override if present.
	if raw := getenv("HR_FIREFLIES_SERVICE_ACTOR_ID"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return Config{}, fmt.Errorf("HR_FIREFLIES_SERVICE_ACTOR_ID=%q: %w", raw, err)
		}
		cfg.ServiceActorID = parsed
	}

	return cfg, nil
}

// parsePositiveInt accepts non-negative integer strings.
// "0" → 0 (unlimited semantic for MaxMeetings); negative or
// non-numeric → error.
func parsePositiveInt(raw string) (int, error) {
	n := 0
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a non-negative integer: %q", raw)
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}
