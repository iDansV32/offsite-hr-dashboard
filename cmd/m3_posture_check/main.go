// m3_posture_check is the CI gate for the M3.0 AI shadow-mode
// build. When `M3_AI_ENABLED=true`, the gate refuses to pass
// unless every configured provider posture file exists, parses,
// is signed off, has not expired, and matches the configured
// deployment model id.
//
// When `M3_AI_ENABLED` is unset or any value other than `true`,
// the gate exits 0 immediately — the rest of the system has no
// AI dependency and CI should not block on a posture file that
// isn't relevant yet.
//
// This binary is the entire gate. There is no AI runtime, no
// model client, no schema, no UI behind it. It only reads
// markdown files and checks their YAML frontmatter.
//
// # Modes
//
// Two modes are supported.
//
//  1. SINGLE-POSTURE (the original M3.0a contract). Activated
//     when `M3_REQUIRED_POSTURES` is empty or unset. Reads the
//     legacy env trio:
//     - M3_PROVIDER_POSTURE_PATH
//     - M3_MODEL_ID
//     Validates exactly one posture file. Preserved verbatim
//     for backward compatibility.
//
//  2. MULTI-POSTURE (added in M3.4.0a). Activated when
//     `M3_REQUIRED_POSTURES` is set to a comma-separated list of
//     names. For each name N (case-insensitive in env-var
//     spelling), the binary reads:
//     - M3_POSTURE_<N>_PATH
//     - M3_POSTURE_<N>_MODEL_ID
//     and validates the posture at that path with that model id.
//     All postures are validated and every failure is collected
//     into a single joined error so CI shows the whole picture
//     at once.
//
// # Exit codes
//
//   - 0 — gate passes (either AI not enabled, or every posture
//     loads + validates cleanly).
//   - 1 — at least one posture file failed validation (missing
//     file, bad frontmatter, expired, model_id mismatch,
//     retention flag false, missing required field).
//   - 2 — misconfiguration (e.g., AI enabled but no posture
//     path provided, or `M3_REQUIRED_POSTURES` lists a name
//     with no path / no model id).
//
// Exit code 2 is reserved for "the CI config is wrong"; exit
// code 1 is reserved for "the postures themselves don't pass."
// CI dashboards can distinguish the two without parsing
// stderr.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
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

	// Multi-posture mode is active iff M3_REQUIRED_POSTURES is set
	// to a non-empty list. Empty / unset falls through to
	// single-posture mode for backward compatibility.
	if names := parsePostureNames(os.Getenv("M3_REQUIRED_POSTURES")); len(names) > 0 {
		os.Exit(runMultiPosture(names))
	}
	os.Exit(runSinglePosture())
}

// runSinglePosture is the legacy M3.0a code path. Untouched in
// behavior; refactored only so main.go dispatches cleanly.
func runSinglePosture() int {
	posturePath := os.Getenv("M3_PROVIDER_POSTURE_PATH")
	if posturePath == "" {
		fmt.Fprintln(os.Stderr, "m3_posture_check: M3_AI_ENABLED=true but M3_PROVIDER_POSTURE_PATH is not set; refusing to pass.")
		return 2
	}
	modelID := os.Getenv("M3_MODEL_ID")
	if modelID == "" {
		fmt.Fprintln(os.Stderr, "m3_posture_check: M3_AI_ENABLED=true but M3_MODEL_ID is not set; refusing to pass.")
		return 2
	}

	posture, err := m3posture.Load(posturePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "m3_posture_check: load posture: %v\n", err)
		return 1
	}

	if err := posture.Validate(m3posture.ValidateOptions{
		ConfiguredModelID: modelID,
		Now:               time.Now().UTC(),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "m3_posture_check: posture failed validation:")
		fmt.Fprintf(os.Stderr, "  %v\n", err)
		return 1
	}

	fmt.Fprintf(os.Stdout,
		"m3_posture_check: gate passed (provider=%s model=%s approved_by=%q expires=%s)\n",
		posture.Provider, posture.ModelID, posture.ApprovedBy,
		posture.ExpiresAt.Format(time.RFC3339),
	)
	return 0
}

// runMultiPosture handles the M3.4.0a multi-posture path. For each
// configured name, both the path and model-id env vars must be
// set; missing config is exit 2 (misconfiguration). Once configs
// are gathered, m3posture.LoadAndValidateRequired validates them
// all and the joined error reports every failure.
func runMultiPosture(names []string) int {
	reqs, cfgErrs := gatherRequiredPostures(names, os.Getenv)
	if len(cfgErrs) > 0 {
		fmt.Fprintln(os.Stderr, "m3_posture_check: multi-posture mode misconfigured (M3_REQUIRED_POSTURES is set):")
		fmt.Fprintf(os.Stderr, "  %v\n", errors.Join(cfgErrs...))
		return 2
	}
	if err := m3posture.LoadAndValidateRequired(reqs, time.Now().UTC()); err != nil {
		fmt.Fprintln(os.Stderr, "m3_posture_check: multi-posture gate failed:")
		fmt.Fprintf(os.Stderr, "  %v\n", err)
		return 1
	}
	for _, r := range reqs {
		fmt.Fprintf(os.Stdout,
			"m3_posture_check: [%s] OK (path=%s model=%s)\n",
			r.Name, r.Path, r.ModelID,
		)
	}
	fmt.Fprintf(os.Stdout, "m3_posture_check: multi-posture gate passed (%d postures).\n", len(reqs))
	return 0
}

// gatherRequiredPostures resolves each name in names into a
// RequiredPosture by looking up its (path, model_id) env vars
// via getenv. Names with EITHER missing env var produce a
// config-error entry; names with BOTH present produce a
// RequiredPosture entry. The two return values are intentionally
// separate: the caller wants exit code 2 (misconfiguration) when
// config errors exist, and exit code 1 (gate failure) when
// validation fails — those are different categories.
//
// getenv is parameterised so unit tests can drive this without
// touching the process environment.
func gatherRequiredPostures(names []string, getenv func(string) string) ([]m3posture.RequiredPosture, []error) {
	var (
		reqs    []m3posture.RequiredPosture
		cfgErrs []error
	)
	for _, name := range names {
		pathVar, modelVar := postureEnvVars(name)
		path := getenv(pathVar)
		model := getenv(modelVar)
		if path == "" {
			cfgErrs = append(cfgErrs, fmt.Errorf("[%s] %s is not set", name, pathVar))
		}
		if model == "" {
			cfgErrs = append(cfgErrs, fmt.Errorf("[%s] %s is not set", name, modelVar))
		}
		if path != "" && model != "" {
			reqs = append(reqs, m3posture.RequiredPosture{
				Name: name, Path: path, ModelID: model,
			})
		}
	}
	return reqs, cfgErrs
}

// parsePostureNames splits the M3_REQUIRED_POSTURES env value on
// commas, trims whitespace around each entry, and drops empty
// names. Returns a nil slice when the input is effectively empty
// (which is the trigger to fall through to single-posture mode).
//
// Names are preserved as supplied (case-sensitive in error
// messages); only the env-var spelling derived from each name is
// uppercased. Duplicates are kept — validating the same posture
// twice is wasteful but not incorrect.
func parsePostureNames(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if name := strings.TrimSpace(part); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// postureEnvVars returns the (path, model-id) env-var names for a
// given posture name. The name is upper-cased and any
// non-alphanumeric characters are replaced with `_` so a user-
// supplied name like "fireflies-v2" still produces a legal env
// var.
//
// The pair is the canonical convention for multi-posture mode:
//
//	M3_POSTURE_FIREFLIES_PATH      M3_POSTURE_FIREFLIES_MODEL_ID
//	M3_POSTURE_LLM_PATH            M3_POSTURE_LLM_MODEL_ID
func postureEnvVars(name string) (pathVar, modelVar string) {
	upper := strings.ToUpper(name)
	var b strings.Builder
	for _, r := range upper {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	canon := b.String()
	return "M3_POSTURE_" + canon + "_PATH", "M3_POSTURE_" + canon + "_MODEL_ID"
}
