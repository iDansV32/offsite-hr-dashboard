// hr_dashboard_demo_check is a read-only sanity probe for the M5.1
// demo walk. It prints a concise, secret-free summary of the
// deploy's invite + bulk-pulse readiness so an operator doesn't
// surface a missing env var mid-walk.
//
// What it prints:
//   - Server public URL (HR_DASHBOARD_PUBLIC_URL, or the fallback)
//   - Listen address (HR_DASHBOARD_ADDR)
//   - HR_ENV value
//   - DEV_AUTH_ENABLED yes/no
//   - Google OAuth configured yes/no
//   - Google OAuth hosted-domain value (NOT a secret; it's the
//     domain restriction, not the client secret)
//   - SMTP configured yes/no
//   - Expected mailer mode (console vs smtp)
//   - Madison seed row exists yes/no + her UUID
//   - Madison has invite_manager yes/no
//   - Schema migration max version (should be 037 for M5.1)
//
// What it deliberately does NOT print:
//   - Any *_SECRET / *_PASSWORD / *_API_KEY value.
//   - The DB password (taken from DATABASE_URL).
//   - The session encryption key.
//
// Exit status: 0 in all readiness states — the goal is to inform
// the operator, not block them. A "missing" line is a hint, not a
// failure. Set MEDIA_BLOCK_ON_GAP=1 (post-acceptance hardening,
// reserved) for a future strict mode.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// madisonUUID matches the seeded lead row from
// cmd/hr_dashboard_seed/main.go. We hardcode it here rather than
// import the seed package because the seed package is a main
// (binary); duplicating the value is the smaller evil.
var madisonUUID = uuid.MustParse("5eed1ead-0000-0000-0000-000000000001")

const expectedMigrationMax = "038_person_profiles_managed_photo_paths"

func main() {
	fmt.Println()
	fmt.Println("=========================================================")
	fmt.Println("  HR Coaching Dashboard — M5.1 demo readiness probe")
	fmt.Println("  (Read-only. No secrets are printed.)")
	fmt.Println("=========================================================")
	fmt.Println()

	checkBootEnv()
	checkOAuthEnv()
	checkSMTPEnv()
	checkMailerMode()
	fmt.Println()

	if err := checkDB(); err != nil {
		fmt.Printf("  DB:               UNREACHABLE — %v\n", err)
		fmt.Println()
		fmt.Println("  (DATABASE_URL must be set + the migration role must")
		fmt.Println("   be able to connect. The rest of the check needs the DB.)")
		fmt.Println("=========================================================")
		return
	}

	fmt.Println()
	fmt.Println("  Demo readiness summary:")
	printReadinessHints()
	fmt.Println("=========================================================")
}

// ---- env-only checks ----

func checkBootEnv() {
	publicURL := os.Getenv("HR_DASHBOARD_PUBLIC_URL")
	addr := os.Getenv("HR_DASHBOARD_ADDR")
	env := os.Getenv("HR_ENV")
	dev := os.Getenv("DEV_AUTH_ENABLED")

	if publicURL == "" {
		fallback := "http://" + addr
		if addr == "" {
			fallback = "http://127.0.0.1:8090 (default)"
		}
		fmt.Printf("  Public URL:       (unset) → falls back to %s\n", fallback)
	} else {
		fmt.Printf("  Public URL:       %s\n", publicURL)
	}
	if addr == "" {
		fmt.Println("  Listen addr:      (unset) → 127.0.0.1:8090")
	} else {
		fmt.Printf("  Listen addr:      %s\n", addr)
	}

	envLabel := env
	if envLabel == "" {
		envLabel = "(unset)"
	}
	fmt.Printf("  HR_ENV:           %s\n", envLabel)
	fmt.Printf("  DEV_AUTH_ENABLED: %s\n", boolish(dev))
}

func checkOAuthEnv() {
	cid := os.Getenv("GOOGLE_OAUTH_CLIENT_ID")
	cs := os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET")
	red := os.Getenv("GOOGLE_OAUTH_REDIRECT_URL")
	hd := os.Getenv("GOOGLE_OAUTH_HOSTED_DOMAIN")

	configured := cid != "" && cs != "" && red != ""
	fmt.Printf("  Google OAuth:     %s\n", yesNo(configured))
	if configured {
		fmt.Printf("    redirect URL:   %s\n", red) // NOT a secret
		if hd == "" {
			fmt.Println("    hosted domain:  (unset) — any verified Google account will be accepted")
		} else {
			fmt.Printf("    hosted domain:  %s\n", hd)
		}
	} else {
		// Surface which specific pieces are missing without ever
		// echoing the values themselves.
		var missing []string
		if cid == "" {
			missing = append(missing, "GOOGLE_OAUTH_CLIENT_ID")
		}
		if cs == "" {
			missing = append(missing, "GOOGLE_OAUTH_CLIENT_SECRET")
		}
		if red == "" {
			missing = append(missing, "GOOGLE_OAUTH_REDIRECT_URL")
		}
		fmt.Printf("    missing:        %s\n", strings.Join(missing, ", "))
	}
}

func checkSMTPEnv() {
	host := os.Getenv("SMTP_HOST")
	port := os.Getenv("SMTP_PORT")
	user := os.Getenv("SMTP_USERNAME")
	pass := os.Getenv("SMTP_PASSWORD")
	from := os.Getenv("SMTP_FROM_ADDR")
	tls := os.Getenv("SMTP_REQUIRE_TLS")

	full := host != "" && port != "" && user != "" && pass != "" && from != ""
	fmt.Printf("  SMTP:             %s\n", yesNo(full))
	if full {
		fmt.Printf("    host:port:      %s:%s\n", host, port)
		fmt.Printf("    from addr:      %s\n", from)
		tlsLabel := tls
		if tlsLabel == "" {
			tlsLabel = "(unset; defaults to true)"
		}
		fmt.Printf("    require TLS:    %s\n", tlsLabel)
	} else {
		var missing []string
		for _, kv := range []struct{ k, v string }{
			{"SMTP_HOST", host},
			{"SMTP_PORT", port},
			{"SMTP_USERNAME", user},
			{"SMTP_PASSWORD", pass},
			{"SMTP_FROM_ADDR", from},
		} {
			if kv.v == "" {
				missing = append(missing, kv.k)
			}
		}
		fmt.Printf("    missing:        %s\n", strings.Join(missing, ", "))
	}
}

func checkMailerMode() {
	env := os.Getenv("HR_ENV")
	smtpConfigured := os.Getenv("SMTP_HOST") != "" &&
		os.Getenv("SMTP_PORT") != "" &&
		os.Getenv("SMTP_USERNAME") != "" &&
		os.Getenv("SMTP_PASSWORD") != "" &&
		os.Getenv("SMTP_FROM_ADDR") != ""

	expected := "console"
	if smtpConfigured {
		expected = "smtp"
	}
	fmt.Printf("  Mailer mode:      %s (expected at boot)\n", expected)

	// Production deploy with ConsoleMailer would refuse to boot.
	// Surface the warning even when env=local — operators sometimes
	// flip HR_ENV mid-debug and forget the gate.
	if expected == "console" && (env == "production" || env == "prod") {
		fmt.Println("    ⚠ HR_ENV=production with no SMTP env — server will refuse to start.")
	}
}

// ---- DB-bound checks ----

func checkDB() error {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return fmt.Errorf("DATABASE_URL unset")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	ctx := context.Background()
	if err := pool.Ping(ctx); err != nil {
		return err
	}

	// Schema migration max — the highest version recorded.
	var migMax string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(version), '(none applied)') FROM schema_migrations
	`).Scan(&migMax); err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	var migLabel string
	if migMax == expectedMigrationMax {
		migLabel = migMax + "  ✓ matches M5.1 expected"
	} else if migMax > expectedMigrationMax {
		migLabel = migMax + "  (newer than M5.1's 037 — post-M5.1 work)"
	} else {
		migLabel = migMax + "  ⚠ behind M5.1 expected " + expectedMigrationMax
	}
	fmt.Printf("  Schema migration: %s\n", migLabel)

	// Madison seed row.
	var madisonName, madisonRole, madisonEmail string
	err = pool.QueryRow(ctx, `
		SELECT display_name, role::text, COALESCE(email, '')
		  FROM people WHERE id = $1
	`, madisonUUID).Scan(&madisonName, &madisonRole, &madisonEmail)
	if err != nil {
		fmt.Printf("  Madison seed:     NO — run `make seed` (lead UUID %s not found)\n", madisonUUID)
		// Keep going — the rest of the probes still print.
	} else {
		fmt.Printf("  Madison seed:     YES — %q (%s)\n", madisonName, madisonEmail)
		fmt.Printf("    UUID:           %s\n", madisonUUID)
		fmt.Printf("    role:           %s\n", madisonRole)
	}

	// invite_manager capability.
	var hasCap bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM person_capabilities
			 WHERE person_id  = $1
			   AND capability = 'invite_manager'
			   AND revoked_at IS NULL
		)
	`, madisonUUID).Scan(&hasCap); err != nil {
		fmt.Printf("  invite_manager:   UNKNOWN — %v\n", err)
	} else {
		fmt.Printf("  invite_manager:   %s\n", yesNo(hasCap))
	}

	return nil
}

// ---- readiness summary ----

func printReadinessHints() {
	dev := boolishTrue(os.Getenv("DEV_AUTH_ENABLED"))
	oauth := os.Getenv("GOOGLE_OAUTH_CLIENT_ID") != "" &&
		os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET") != "" &&
		os.Getenv("GOOGLE_OAUTH_REDIRECT_URL") != ""
	smtp := os.Getenv("SMTP_HOST") != "" &&
		os.Getenv("SMTP_PORT") != "" &&
		os.Getenv("SMTP_USERNAME") != "" &&
		os.Getenv("SMTP_PASSWORD") != "" &&
		os.Getenv("SMTP_FROM_ADDR") != ""

	switch {
	case dev && !smtp:
		fmt.Println("    Console/dev mode — invite emails write to stdout.")
		fmt.Println("    previewUrl is echoed on /api/invites + bulk-pulse responses.")
		fmt.Println("    See docs/M5.1-demo-checklist.md Console/dev section.")
	case !dev && oauth && smtp:
		fmt.Println("    Real-email mode — invites leave the building via SMTP.")
		fmt.Println("    Madison signs in with the seed email shown above via Google.")
		fmt.Println("    See docs/M5.1-demo-checklist.md Real-email section.")
	case !dev && !oauth:
		fmt.Println("    INCOMPLETE — DEV_AUTH_ENABLED=false but Google OAuth not configured.")
		fmt.Println("    Either set DEV_AUTH_ENABLED=true (Console/dev) or fill in Google OAuth + ngrok.")
	case !dev && oauth && !smtp:
		fmt.Println("    Real-OAuth + Console-mailer hybrid: invites still write to stdout; Madison signs in with the seed email shown above.")
		fmt.Println("    Useful for first-pass OAuth verification before standing up SMTP.")
	default:
		fmt.Println("    Mixed-mode configuration — review the sections above.")
	}
}

// ---- helpers ----

func boolishTrue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func boolish(s string) string {
	if boolishTrue(s) {
		return "true"
	}
	if strings.TrimSpace(s) == "" {
		return "(unset)"
	}
	return s
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
