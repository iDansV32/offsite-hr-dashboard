package api

import (
	"os"
	"strings"
)

// gateStatusResponse is the runtime view of which M3.0a provider-
// posture gates the deploy declares as configured. It is NOT the
// CI gate — that's `cmd/m3_posture_check`. This is the API
// runtime's honest read of the env vars the deploy SET in order
// to pass the gate.
//
// The runtime does not re-validate the posture file (no file IO,
// no YAML parse on every request). Validation is the CI gate's
// job and the deploy is presumed to have passed it. If a posture
// file expires mid-deploy, the runtime continues to report the
// gate as configured until the env vars are unset OR the deploy
// is restarted; this matches how the rest of the M3 surface
// treats posture as deploy-time configuration.
//
// The field names match what the M3.4.1 design's gate-status
// footer renders. The boolean values feed the page's copy
// branches:
//
//	(false, false) → "Showing meeting metadata only. Provider postures not signed off."
//	(true,  false) → "Showing meeting metadata only. Fireflies posture signed; transcripts and summaries will appear here in a future slice."
//	(true,  true)  → "Showing meeting metadata only. Both provider postures signed off; transcript + lead prep will appear here in a future slice."
//	(false, true)  → same as (false, false) — Fireflies is the prerequisite for any panel in M3.4.1
type gateStatusResponse struct {
	FirefliesPostureSigned bool `json:"firefliesPostureSigned"`
	LLMPostureSigned       bool `json:"llmPostureSigned"`
}

// loadGateStatus snapshots the M3.0a env vars and reports which
// postures the deploy declares as configured. Reads only env
// vars; never touches the filesystem.
//
// Mirrors `cmd/m3_posture_check/main.go`'s mode-detection logic:
//   - If M3_AI_ENABLED != "true", no postures are configured
//     (the CI gate is a no-op for this deploy).
//   - If M3_REQUIRED_POSTURES is set, multi-posture mode is
//     active. We check the per-name PATH + MODEL_ID env vars
//     using the same canonical-name spelling the CI gate uses.
//   - Else single-posture mode. We check
//     M3_PROVIDER_POSTURE_PATH + M3_MODEL_ID. Single-posture
//     mode is treated as the "fireflies" posture for footer-copy
//     purposes — M3.4.1's Fireflies surfaces are the primary
//     M3.1b path the original M3.0a CI gate was designed for.
//     The LLM-vendor posture is multi-posture-only by design
//     (M3.4 requires both).
//
// All env-var checks happen synchronously per call. The volume
// is one snapshot per page load of the meeting detail endpoint;
// no caching needed at this volume.
func loadGateStatus(getenv func(string) string) gateStatusResponse {
	if getenv("M3_AI_ENABLED") != "true" {
		return gateStatusResponse{}
	}

	var status gateStatusResponse

	// Multi-posture mode is active when M3_REQUIRED_POSTURES is
	// non-empty. We don't need to fully parse the list — we just
	// need to know whether each well-known name has its env vars
	// set.
	if names := strings.TrimSpace(getenv("M3_REQUIRED_POSTURES")); names != "" {
		// Per-name env-var spelling matches the CI gate's
		// postureEnvVars rule: name → upper, non-alphanum → '_'.
		// For the two names we care about here ("fireflies",
		// "llm") the spelling is fixed.
		if envPosturePresent(getenv, "M3_POSTURE_FIREFLIES_PATH", "M3_POSTURE_FIREFLIES_MODEL_ID") {
			status.FirefliesPostureSigned = true
		}
		if envPosturePresent(getenv, "M3_POSTURE_LLM_PATH", "M3_POSTURE_LLM_MODEL_ID") {
			status.LLMPostureSigned = true
		}
		return status
	}

	// Single-posture mode. The original M3.0a gate was Fireflies-
	// shaped (M3.1b's AI-content path); single-posture mode is
	// therefore Fireflies-only for footer-copy purposes. LLM
	// posture cannot be configured under single-posture mode.
	if envPosturePresent(getenv, "M3_PROVIDER_POSTURE_PATH", "M3_MODEL_ID") {
		status.FirefliesPostureSigned = true
	}
	return status
}

// envPosturePresent returns true iff BOTH the named env vars are
// set to non-empty values. The CI gate's
// `gatherRequiredPostures` requires both per posture; we mirror
// that contract here so the runtime view matches what the gate
// would accept.
func envPosturePresent(getenv func(string) string, pathVar, modelVar string) bool {
	return getenv(pathVar) != "" && getenv(modelVar) != ""
}

// gateStatus is the production caller — reads os.Getenv. Tests
// drive loadGateStatus directly with a fake getenv.
func gateStatus() gateStatusResponse {
	return loadGateStatus(os.Getenv)
}
