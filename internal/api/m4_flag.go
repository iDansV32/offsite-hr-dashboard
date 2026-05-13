package api

import (
	"os"
	"strings"
)

// m4_flag.go — M4.3 feature gate (`M4_CLIENTS_ENABLED`).
//
// Per amendment A1 of `docs/M4.3-clients-events-ledger-design.md`,
// every new lead + contractor Clients/Events/Ledger UI route and
// every new /api/clients, /api/events, /api/me/client-events
// route MUST return uniform 404 when the env var is unset or not
// equal to "true". This file is the single source of truth for
// that check.
//
// Same env-read pattern as gate_status.go: production reads via
// os.Getenv on every call; tests drive loadM4ClientsFlag with a
// fake getenv. No boot-time caching — the flag is a deploy-time
// configuration that the operator can toggle by restarting the
// process with the env var set.
//
// The flag is removed in commit G (M4.3 acceptance) once the
// access-control matrix + tests land. Until then, every M4.3
// route handler MUST call m4ClientsEnabled() at the top and
// writeNotFound when the flag is false.

// loadM4ClientsFlag reports whether the M4.3 Clients surface is
// enabled in the current deploy. Strict equality on "true" so a
// typo'd "1" or "yes" doesn't accidentally enable the dark
// surface — operators must opt in explicitly.
func loadM4ClientsFlag(getenv func(string) string) bool {
	return strings.EqualFold(getenv("M4_CLIENTS_ENABLED"), "true")
}

// m4ClientsEnabled is the production caller — reads os.Getenv.
// Tests drive loadM4ClientsFlag directly with a fake getenv.
func m4ClientsEnabled() bool {
	return loadM4ClientsFlag(os.Getenv)
}
