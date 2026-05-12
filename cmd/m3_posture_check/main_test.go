package main

import (
	"strings"
	"testing"
)

// TestParsePostureNames pins the env-list parse behavior. Empty
// input → nil (the trigger to fall through to single-posture
// mode). Whitespace + commas with no real names → nil. Real
// names are trimmed; duplicates are preserved (validating the
// same posture twice is wasteful but not incorrect).
func TestParsePostureNames(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"empty", "", nil},
		{"whitespace only", "   ", nil},
		{"commas only", ",,,", nil},
		{"single", "fireflies", []string{"fireflies"}},
		{"two trimmed", " fireflies , llm ", []string{"fireflies", "llm"}},
		{"trailing comma", "fireflies,llm,", []string{"fireflies", "llm"}},
		{"duplicates preserved", "fireflies,fireflies", []string{"fireflies", "fireflies"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePostureNames(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("len: got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("[%d]: got %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestPostureEnvVars: the convention for env-var spelling. Names
// are uppercased; characters outside [A-Z0-9_] become '_' so a
// user-supplied name like "fireflies-v2" still produces a legal
// env var. The PATH + MODEL_ID pair are returned in that order.
func TestPostureEnvVars(t *testing.T) {
	cases := []struct {
		name         string
		wantPath     string
		wantModelID  string
	}{
		{"fireflies", "M3_POSTURE_FIREFLIES_PATH", "M3_POSTURE_FIREFLIES_MODEL_ID"},
		{"llm", "M3_POSTURE_LLM_PATH", "M3_POSTURE_LLM_MODEL_ID"},
		{"fireflies-v2", "M3_POSTURE_FIREFLIES_V2_PATH", "M3_POSTURE_FIREFLIES_V2_MODEL_ID"},
		{"openai.gpt5", "M3_POSTURE_OPENAI_GPT5_PATH", "M3_POSTURE_OPENAI_GPT5_MODEL_ID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPath, gotModelID := postureEnvVars(tc.name)
			if gotPath != tc.wantPath {
				t.Errorf("path var: got %q, want %q", gotPath, tc.wantPath)
			}
			if gotModelID != tc.wantModelID {
				t.Errorf("model var: got %q, want %q", gotModelID, tc.wantModelID)
			}
		})
	}
}

// fakeEnv returns a getenv-shaped func backed by a map. Tests use
// it instead of touching the process env so they don't conflict
// with parallel test runs or with other tests' os.Setenv calls.
func fakeEnv(m map[string]string) func(string) string {
	return func(key string) string { return m[key] }
}

// TestGatherRequiredPostures_HappyPath: both names have their
// path + model_id env vars set; we get two RequiredPosture
// entries and zero config errors.
func TestGatherRequiredPostures_HappyPath(t *testing.T) {
	env := fakeEnv(map[string]string{
		"M3_POSTURE_FIREFLIES_PATH":     "/p/fireflies.md",
		"M3_POSTURE_FIREFLIES_MODEL_ID": "fireflies-transcript-api",
		"M3_POSTURE_LLM_PATH":           "/p/llm.md",
		"M3_POSTURE_LLM_MODEL_ID":       "claude-3-test",
	})
	reqs, cfgErrs := gatherRequiredPostures([]string{"fireflies", "llm"}, env)
	if len(cfgErrs) != 0 {
		t.Fatalf("expected no config errors; got %v", cfgErrs)
	}
	if len(reqs) != 2 {
		t.Fatalf("expected 2 reqs; got %d", len(reqs))
	}
	if reqs[0].Name != "fireflies" || reqs[0].Path != "/p/fireflies.md" || reqs[0].ModelID != "fireflies-transcript-api" {
		t.Errorf("reqs[0] unexpected: %+v", reqs[0])
	}
	if reqs[1].Name != "llm" || reqs[1].Path != "/p/llm.md" || reqs[1].ModelID != "claude-3-test" {
		t.Errorf("reqs[1] unexpected: %+v", reqs[1])
	}
}

// TestGatherRequiredPostures_MissingPath: a required name with no
// _PATH env var produces a config error AND drops the name from
// the assembled reqs slice (so validation isn't attempted with
// half-config).
func TestGatherRequiredPostures_MissingPath(t *testing.T) {
	env := fakeEnv(map[string]string{
		"M3_POSTURE_FIREFLIES_MODEL_ID": "fireflies-transcript-api",
		// no M3_POSTURE_FIREFLIES_PATH
	})
	reqs, cfgErrs := gatherRequiredPostures([]string{"fireflies"}, env)
	if len(reqs) != 0 {
		t.Errorf("expected zero reqs when path is missing; got %v", reqs)
	}
	if len(cfgErrs) != 1 {
		t.Fatalf("expected exactly one config error; got %v", cfgErrs)
	}
	got := cfgErrs[0].Error()
	if !strings.Contains(got, "[fireflies]") || !strings.Contains(got, "M3_POSTURE_FIREFLIES_PATH") {
		t.Errorf("config error missing posture-name prefix or var name: %q", got)
	}
	if !strings.Contains(got, "is not set") {
		t.Errorf("config error missing 'is not set' wording: %q", got)
	}
}

// TestGatherRequiredPostures_MissingModelID: same shape as
// MissingPath but for the _MODEL_ID env var.
func TestGatherRequiredPostures_MissingModelID(t *testing.T) {
	env := fakeEnv(map[string]string{
		"M3_POSTURE_FIREFLIES_PATH": "/p/fireflies.md",
		// no M3_POSTURE_FIREFLIES_MODEL_ID
	})
	reqs, cfgErrs := gatherRequiredPostures([]string{"fireflies"}, env)
	if len(reqs) != 0 {
		t.Errorf("expected zero reqs when model_id is missing; got %v", reqs)
	}
	if len(cfgErrs) != 1 {
		t.Fatalf("expected exactly one config error; got %v", cfgErrs)
	}
	got := cfgErrs[0].Error()
	if !strings.Contains(got, "M3_POSTURE_FIREFLIES_MODEL_ID") {
		t.Errorf("config error missing var name: %q", got)
	}
	if !strings.Contains(got, "[fireflies]") {
		t.Errorf("config error missing posture-name prefix: %q", got)
	}
}

// TestGatherRequiredPostures_MissingBoth: a name whose path AND
// model_id are both missing produces TWO config errors so the
// operator sees the full picture in one CI run.
func TestGatherRequiredPostures_MissingBoth(t *testing.T) {
	reqs, cfgErrs := gatherRequiredPostures([]string{"fireflies"}, fakeEnv(map[string]string{}))
	if len(reqs) != 0 {
		t.Errorf("expected zero reqs when both vars missing; got %v", reqs)
	}
	if len(cfgErrs) != 2 {
		t.Fatalf("expected exactly two config errors; got %d: %v", len(cfgErrs), cfgErrs)
	}
}

// TestGatherRequiredPostures_PartialConfigAcrossNames: one name
// is fully configured and another is missing both vars. The
// fully-configured name lands in reqs; the missing-config name
// produces two cfg errors. The two return values let the caller
// distinguish "some posture configs invalid" (exit 2) from
// "every config is present but some postures fail to validate"
// (exit 1).
func TestGatherRequiredPostures_PartialConfigAcrossNames(t *testing.T) {
	env := fakeEnv(map[string]string{
		"M3_POSTURE_LLM_PATH":     "/p/llm.md",
		"M3_POSTURE_LLM_MODEL_ID": "claude-3-test",
		// fireflies vars both missing
	})
	reqs, cfgErrs := gatherRequiredPostures([]string{"fireflies", "llm"}, env)
	if len(reqs) != 1 || reqs[0].Name != "llm" {
		t.Errorf("expected exactly one req (llm); got %v", reqs)
	}
	if len(cfgErrs) != 2 {
		t.Fatalf("expected exactly two config errors for fireflies; got %v", cfgErrs)
	}
	for _, e := range cfgErrs {
		if !strings.Contains(e.Error(), "[fireflies]") {
			t.Errorf("config error should be prefixed with [fireflies]: %q", e.Error())
		}
	}
}
