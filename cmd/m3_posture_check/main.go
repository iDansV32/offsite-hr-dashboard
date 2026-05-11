// m3_posture_check is the CI gate for the M3.0 AI shadow-mode
// build. When `M3_AI_ENABLED=true`, the gate refuses to pass
// unless a provider posture file exists, parses, and validates.
//
// When `M3_AI_ENABLED` is unset or any value other than `true`,
// the gate exits 0 immediately — the rest of the system has no
// AI dependency and CI should not block on a posture file that
// isn't relevant yet.
//
// This binary is the entire gate. There is no AI runtime, no
// model client, no schema, no UI behind it. It only reads a
// markdown file and checks its frontmatter.
//
// Env vars:
//
//   M3_AI_ENABLED                must be "true" to require a posture
//   M3_PROVIDER_POSTURE_PATH     path to the posture file (e.g. providers/openai/posture.md)
//   M3_MODEL_ID                  the model id the deployment will
//                                use. The posture file's model_id
//                                must equal this exactly.
//
// Exit codes:
//
//   0   gate passes (either AI not enabled, or posture is valid)
//   1   gate fails (missing file, bad frontmatter, expired, mismatch, etc.)
//   2   misconfiguration (e.g., AI enabled but no posture path provided)
package main

import (
	"fmt"
	"os"
	"time"

	"offsite.com/hr-dashboard/internal/m3posture"
)

func main() {
	enabled := os.Getenv("M3_AI_ENABLED") == "true"
	if !enabled {
		// AI not enabled in this environment — gate is a no-op.
		// Print a tiny line so it's obvious in CI that the gate
		// ran and was skipped, not that it silently passed.
		fmt.Fprintln(os.Stdout, "m3_posture_check: M3_AI_ENABLED not set; gate skipped.")
		os.Exit(0)
	}

	posturePath := os.Getenv("M3_PROVIDER_POSTURE_PATH")
	if posturePath == "" {
		fmt.Fprintln(os.Stderr, "m3_posture_check: M3_AI_ENABLED=true but M3_PROVIDER_POSTURE_PATH is not set; refusing to pass.")
		os.Exit(2)
	}
	modelID := os.Getenv("M3_MODEL_ID")
	if modelID == "" {
		fmt.Fprintln(os.Stderr, "m3_posture_check: M3_AI_ENABLED=true but M3_MODEL_ID is not set; refusing to pass.")
		os.Exit(2)
	}

	posture, err := m3posture.Load(posturePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m3_posture_check: load posture: %v\n", err)
		os.Exit(1)
	}

	if err := posture.Validate(m3posture.ValidateOptions{
		ConfiguredModelID: modelID,
		Now:               time.Now().UTC(),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "m3_posture_check: posture failed validation:")
		fmt.Fprintf(os.Stderr, "  %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stdout,
		"m3_posture_check: gate passed (provider=%s model=%s approved_by=%q expires=%s)\n",
		posture.Provider, posture.ModelID, posture.ApprovedBy,
		posture.ExpiresAt.Format(time.RFC3339),
	)
	os.Exit(0)
}
