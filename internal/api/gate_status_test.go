package api

import "testing"

// fakeGetenv returns a getenv-shaped func backed by a map. The
// gate-status helper is parameterised on getenv so unit tests can
// drive every env-var combination without touching os.Setenv.
func fakeGetenv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// TestLoadGateStatus_NotEnabled: M3_AI_ENABLED unset (or any value
// other than "true") means the gate is a no-op for this deploy.
// Neither posture reports signed.
func TestLoadGateStatus_NotEnabled(t *testing.T) {
	cases := []map[string]string{
		{}, // empty env
		{"M3_AI_ENABLED": ""},
		{"M3_AI_ENABLED": "false"},
		{"M3_AI_ENABLED": "1"},
		{"M3_AI_ENABLED": "yes"},
		// Even with posture vars set, M3_AI_ENABLED != "true" wins.
		{
			"M3_POSTURE_FIREFLIES_PATH":     "/p/fireflies.md",
			"M3_POSTURE_FIREFLIES_MODEL_ID": "fireflies-transcript-api",
		},
	}
	for i, env := range cases {
		got := loadGateStatus(fakeGetenv(env))
		if got.FirefliesPostureSigned || got.LLMPostureSigned {
			t.Errorf("case %d (env=%v): expected both false, got %+v", i, env, got)
		}
	}
}

// TestLoadGateStatus_MultiPostureBoth: multi-posture mode with both
// names having their PATH + MODEL_ID env vars set reports both
// postures signed. This is the M3.4 deploy contract.
func TestLoadGateStatus_MultiPostureBoth(t *testing.T) {
	env := fakeGetenv(map[string]string{
		"M3_AI_ENABLED":                 "true",
		"M3_REQUIRED_POSTURES":          "fireflies,llm",
		"M3_POSTURE_FIREFLIES_PATH":     "/p/fireflies.md",
		"M3_POSTURE_FIREFLIES_MODEL_ID": "fireflies-transcript-api",
		"M3_POSTURE_LLM_PATH":           "/p/llm.md",
		"M3_POSTURE_LLM_MODEL_ID":       "claude-3-test",
	})
	got := loadGateStatus(env)
	if !got.FirefliesPostureSigned {
		t.Errorf("expected Fireflies signed; got %+v", got)
	}
	if !got.LLMPostureSigned {
		t.Errorf("expected LLM signed; got %+v", got)
	}
}

// TestLoadGateStatus_MultiPostureFirefliesOnly: M3.1b deploy
// shape — Fireflies signed, LLM not configured. Stages 2/3 land
// on this state.
func TestLoadGateStatus_MultiPostureFirefliesOnly(t *testing.T) {
	env := fakeGetenv(map[string]string{
		"M3_AI_ENABLED":                 "true",
		"M3_REQUIRED_POSTURES":          "fireflies",
		"M3_POSTURE_FIREFLIES_PATH":     "/p/fireflies.md",
		"M3_POSTURE_FIREFLIES_MODEL_ID": "fireflies-transcript-api",
	})
	got := loadGateStatus(env)
	if !got.FirefliesPostureSigned {
		t.Errorf("expected Fireflies signed; got %+v", got)
	}
	if got.LLMPostureSigned {
		t.Errorf("expected LLM NOT signed; got %+v", got)
	}
}

// TestLoadGateStatus_MultiPostureMissingModelID: a name with only
// PATH set (no MODEL_ID) does NOT report signed — mirrors the CI
// gate's gatherRequiredPostures contract which requires BOTH.
func TestLoadGateStatus_MultiPostureMissingModelID(t *testing.T) {
	env := fakeGetenv(map[string]string{
		"M3_AI_ENABLED":             "true",
		"M3_REQUIRED_POSTURES":      "fireflies",
		"M3_POSTURE_FIREFLIES_PATH": "/p/fireflies.md",
		// no M3_POSTURE_FIREFLIES_MODEL_ID
	})
	got := loadGateStatus(env)
	if got.FirefliesPostureSigned {
		t.Errorf("expected Fireflies NOT signed (model id missing); got %+v", got)
	}
}

// TestLoadGateStatus_SinglePostureMode: single-posture mode is
// treated as the Fireflies posture for footer-copy purposes (the
// M3.1b path the original M3.0a gate was designed for). LLM
// posture is multi-posture-only.
func TestLoadGateStatus_SinglePostureMode(t *testing.T) {
	env := fakeGetenv(map[string]string{
		"M3_AI_ENABLED":            "true",
		"M3_PROVIDER_POSTURE_PATH": "/p/fireflies.md",
		"M3_MODEL_ID":              "fireflies-transcript-api",
	})
	got := loadGateStatus(env)
	if !got.FirefliesPostureSigned {
		t.Errorf("expected Fireflies signed in single-posture mode; got %+v", got)
	}
	if got.LLMPostureSigned {
		t.Errorf("expected LLM NOT signed (single-posture mode); got %+v", got)
	}
}

// TestLoadGateStatus_SinglePostureModeMissingModelID: single-posture
// mode requires both PATH + MODEL_ID. Missing MODEL_ID → not signed.
func TestLoadGateStatus_SinglePostureModeMissingModelID(t *testing.T) {
	env := fakeGetenv(map[string]string{
		"M3_AI_ENABLED":            "true",
		"M3_PROVIDER_POSTURE_PATH": "/p/fireflies.md",
		// no M3_MODEL_ID
	})
	got := loadGateStatus(env)
	if got.FirefliesPostureSigned {
		t.Errorf("expected Fireflies NOT signed (single-posture missing model id); got %+v", got)
	}
}
