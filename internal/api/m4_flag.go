package api

import (
	"os"
	"strings"
)

// m4_flag.go — M4.3 emergency kill switch (`M4_CLIENTS_ENABLED`).
//
// Historical context: commits A–F shipped the Clients surface
// behind a dark-by-default flag — the routes stayed hidden
// until an operator opted in with `M4_CLIENTS_ENABLED=true`.
// That shape gave us a safe rollout: schema landed, then
// service + handlers, then UI, all behind a flag that ops
// could flip per environment.
//
// Commit G (M4.3 acceptance) inverts the default. The feature
// has been smoke-tested end-to-end (lead + contractor; A2/A6/A7/
// A8/A10 all validated live) and is now expected behavior. The
// env var stays in place as an emergency kill switch the
// operator can flip without a code change.
//
// Current semantics:
//
//   - unset, empty, or any value other than literal "false"
//     (case-insensitive) → ENABLED. Includes "true", "yes",
//     "1", a typo'd "ture", or anything else. Defaults fail
//     OPEN — a misconfigured env var shouldn't silently take
//     the product surface offline.
//
//   - literal "false" (case-insensitive) → DISABLED. The
//     handler chain returns the same uniform-404 envelope it
//     did when the feature was dark, so the kill-switch deploy
//     path is byte-identical to the original dark-by-default
//     path. The SPA nav probes (lead + contractor) already
//     interpret 404 as "hide the link" and have since C/E.
//
// The env-var NAME is preserved through the semantic flip so
// the operator's runbook keeps working: the lever is the same;
// only its default position changes.

// loadM4ClientsFlag reports whether the M4.3 Clients surface
// is enabled for the current request. Same env-read pattern as
// gate_status.go: production calls os.Getenv on every request
// so an operator can flip the kill switch by restarting the
// process with the env var set, no rebuild required.
//
// Returns true unless the env var is explicitly set to a
// case-insensitive "false". Empty / unset / any other value
// returns true — fail-open per the G binding.
func loadM4ClientsFlag(getenv func(string) string) bool {
	return !strings.EqualFold(strings.TrimSpace(getenv("M4_CLIENTS_ENABLED")), "false")
}

// m4ClientsEnabled is the production caller — reads os.Getenv.
// Tests drive loadM4ClientsFlag directly with a fake getenv.
func m4ClientsEnabled() bool {
	return loadM4ClientsFlag(os.Getenv)
}
