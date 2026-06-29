package email

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ProductionEnvs is the set of HR_ENV values that flip the mailer
// gate to "production". Mirrors the same name set the API server uses
// for its production-only checks (see api.Server.pulsePreviewURLAllowed).
// Keys are the normalised (lowercased, trimmed) form — callers must
// look up via normalizeEnv so casing/whitespace can't bypass the gate.
var ProductionEnvs = map[string]bool{
	"production": true,
	"prod":       true,
}

// normalizeEnv mirrors api.normalizeEnv. It is duplicated here rather
// than imported because api imports email (not the reverse), so sharing
// would create an import cycle. Casing/whitespace must not be able to
// flip the production mailer gate (e.g. HR_ENV="Production" letting a
// ConsoleMailer through in prod).
func normalizeEnv(env string) string {
	return strings.ToLower(strings.TrimSpace(env))
}

// StartupCheck enforces the slice-C production gate:
//
//   - When HR_ENV is in ProductionEnvs and the configured mailer is a
//     ConsoleMailer (or any mailer whose Name() == "console"),
//     refuse to start. Production must use an SMTPMailer (or a
//     future provider mailer).
//   - When HR_ENV is non-production, ConsoleMailer is permitted —
//     including the dev preview-URL surface, gated separately by
//     api.Server.pulsePreviewURLAllowed.
//
// Returns nil when the configuration is acceptable; returns a typed
// error suitable for printing in the server boot path otherwise.
//
// The posture FILE check (the docs/m5-email-posture.md "verified:
// true" gate per design §5.5) is reserved for a later slice; slice C
// ships the inline check only. The boot path can layer the posture
// file check on top of StartupCheck without changing this function.
func StartupCheck(env string, mailer Mailer) error {
	if mailer == nil {
		return errors.New("email: StartupCheck called with nil mailer")
	}
	if !ProductionEnvs[normalizeEnv(env)] {
		return nil
	}
	if mailer.Name() == "console" {
		return fmt.Errorf("email: refusing to start with ConsoleMailer while HR_ENV=%q (slice C: production requires SMTPMailer)", env)
	}
	if mailer.AllowsPreviewURL() {
		// Belt-and-braces: any future mailer that allows the
		// preview URL is, by definition, a dev tool. Refuse it
		// in production regardless of Name().
		return fmt.Errorf("email: refusing to start with a preview-URL-enabled mailer (%s) while HR_ENV=%q", mailer.Name(), env)
	}
	return nil
}

// SMTPConfigFromEnv reads the SMTP_* env vars and constructs an
// SMTPConfig. Returns an error if any required var is missing.
// SMTP_REQUIRE_TLS defaults to true; an explicit "false" surfaces as
// a validation error from SMTPConfig.validate().
func SMTPConfigFromEnv() (SMTPConfig, error) {
	cfg := SMTPConfig{
		Host:       os.Getenv("SMTP_HOST"),
		Username:   os.Getenv("SMTP_USERNAME"),
		Password:   os.Getenv("SMTP_PASSWORD"),
		FromAddr:   os.Getenv("SMTP_FROM_ADDR"),
		RequireTLS: true, // default; can be overridden by SMTP_REQUIRE_TLS=false (which will then fail validate)
	}
	if v := os.Getenv("SMTP_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("email: SMTP_PORT must be an integer: %w", err)
		}
		cfg.Port = p
	}
	if v := os.Getenv("SMTP_REQUIRE_TLS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("email: SMTP_REQUIRE_TLS must be a bool: %w", err)
		}
		cfg.RequireTLS = b
	}
	return cfg, nil
}

// SMTPEnvConfigured reports whether the minimum SMTP env vars are
// present. The boot path uses this to decide whether to attempt
// SMTPMailer construction at all — when nothing is configured in
// non-prod, the boot path falls back to ConsoleMailer rather than
// fail.
func SMTPEnvConfigured() bool {
	return os.Getenv("SMTP_HOST") != "" &&
		os.Getenv("SMTP_PORT") != "" &&
		os.Getenv("SMTP_USERNAME") != "" &&
		os.Getenv("SMTP_PASSWORD") != "" &&
		os.Getenv("SMTP_FROM_ADDR") != ""
}
