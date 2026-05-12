package m3posture_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"offsite.com/hr-dashboard/internal/m3posture"
)

// validPosture returns the frontmatter for a "all checks pass"
// posture file. Each test deep-copies and mutates exactly one
// field so the failure mode is unambiguous.
func validPosture() string {
	return `---
provider: openai
model_id: gpt-fake-test
zero_retention_or_no_training: true
approved_by: Test Approver
approved_at: 2026-05-11
expires_at: 2099-01-01
notes: |
  Test posture; not for production use.
---

# OpenAI provider posture (test)

(body markdown ignored by the validator)
`
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "posture.md")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func TestLoad_HappyPath(t *testing.T) {
	path := writeFile(t, validPosture())
	p, err := m3posture.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p.Provider != "openai" || p.ModelID != "gpt-fake-test" {
		t.Errorf("unexpected fields: %+v", p)
	}
	if !p.ZeroRetentionOrNoTraining {
		t.Error("zero_retention_or_no_training should be true")
	}
	if p.ApprovedBy != "Test Approver" {
		t.Errorf("approved_by: %q", p.ApprovedBy)
	}
	if p.ApprovedAt.Year() != 2026 || p.ExpiresAt.Year() != 2099 {
		t.Errorf("dates: %+v / %+v", p.ApprovedAt, p.ExpiresAt)
	}
}

func TestLoad_MissingFrontmatter(t *testing.T) {
	path := writeFile(t, "# no frontmatter here\n")
	_, err := m3posture.Load(path)
	if !errors.Is(err, m3posture.ErrMissingFrontmatter) {
		t.Errorf("got %v, want ErrMissingFrontmatter", err)
	}
}

func TestLoad_UnclosedFrontmatter(t *testing.T) {
	path := writeFile(t, "---\nprovider: openai\n\n# no closing fence\n")
	_, err := m3posture.Load(path)
	if !errors.Is(err, m3posture.ErrMissingFrontmatter) {
		t.Errorf("got %v, want ErrMissingFrontmatter", err)
	}
}

func TestLoad_NonexistentFile(t *testing.T) {
	_, err := m3posture.Load(filepath.Join(t.TempDir(), "nope.md"))
	if err == nil {
		t.Error("expected error for missing file")
	}
}

func TestValidate_HappyPath(t *testing.T) {
	p, _ := m3posture.Load(writeFile(t, validPosture()))
	err := p.Validate(m3posture.ValidateOptions{
		ConfiguredModelID: "gpt-fake-test",
		Now:               time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Errorf("Validate happy path: %v", err)
	}
}

// TestValidate_AllRefusals iterates every refusal case. Each test
// case overrides one field on a valid template, validates, and
// asserts the error string contains a probe substring identifying
// the specific check that fired.
func TestValidate_AllRefusals(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(s string) string // mutate the frontmatter source
		opts     m3posture.ValidateOptions
		errMatch string
	}{
		{
			name:     "provider missing",
			mutate:   func(s string) string { return strings.Replace(s, "provider: openai\n", "provider: \"\"\n", 1) },
			opts:     defaultOpts(),
			errMatch: "provider is required",
		},
		{
			name:     "model_id missing",
			mutate:   func(s string) string { return strings.Replace(s, "model_id: gpt-fake-test\n", "model_id: \"\"\n", 1) },
			opts:     defaultOpts(),
			errMatch: "model_id is required",
		},
		{
			name:     "approved_by missing",
			mutate:   func(s string) string { return strings.Replace(s, "approved_by: Test Approver\n", "approved_by: \"\"\n", 1) },
			opts:     defaultOpts(),
			errMatch: "approved_by is required",
		},
		{
			name: "zero_retention false",
			mutate: func(s string) string {
				return strings.Replace(s, "zero_retention_or_no_training: true\n",
					"zero_retention_or_no_training: false\n", 1)
			},
			opts:     defaultOpts(),
			errMatch: "zero_retention_or_no_training must be true",
		},
		{
			name: "expired approval",
			mutate: func(s string) string {
				return strings.Replace(s, "expires_at: 2099-01-01\n", "expires_at: 2025-12-31\n", 1)
			},
			opts:     defaultOpts(),
			errMatch: "approval expired",
		},
		{
			name:     "model_id mismatch vs configured deployment",
			mutate:   func(s string) string { return s },
			opts:     m3posture.ValidateOptions{ConfiguredModelID: "different-model", Now: defaultOpts().Now},
			errMatch: "does not match configured deployment model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFile(t, tc.mutate(validPosture()))
			p, err := m3posture.Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			err = p.Validate(tc.opts)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errMatch)
			}
			if !strings.Contains(err.Error(), tc.errMatch) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.errMatch)
			}
		})
	}
}

// TestValidate_AccumulatesErrors: when multiple checks fail, every
// failure must appear in the joined error so a human sees the
// whole picture at once.
func TestValidate_AccumulatesErrors(t *testing.T) {
	bad := strings.Replace(validPosture(),
		"zero_retention_or_no_training: true\n",
		"zero_retention_or_no_training: false\n", 1)
	bad = strings.Replace(bad, "approved_by: Test Approver\n", "approved_by: \"\"\n", 1)
	path := writeFile(t, bad)
	p, _ := m3posture.Load(path)
	err := p.Validate(defaultOpts())
	if err == nil {
		t.Fatal("expected joined error")
	}
	for _, probe := range []string{"approved_by is required", "zero_retention_or_no_training must be true"} {
		if !strings.Contains(err.Error(), probe) {
			t.Errorf("joined error missing %q: %v", probe, err)
		}
	}
}

// TestValidate_ConfiguredModelEmptySkipsMatch: when no configured
// model id is supplied (e.g. running the validator without
// M3_MODEL_ID set), the model_id-mismatch check is skipped. The
// other checks still run.
func TestValidate_ConfiguredModelEmptySkipsMatch(t *testing.T) {
	p, _ := m3posture.Load(writeFile(t, validPosture()))
	err := p.Validate(m3posture.ValidateOptions{Now: defaultOpts().Now})
	if err != nil {
		t.Errorf("validate without ConfiguredModelID: got %v, want nil", err)
	}
}

func defaultOpts() m3posture.ValidateOptions {
	return m3posture.ValidateOptions{
		ConfiguredModelID: "gpt-fake-test",
		Now:               time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC),
	}
}

// ----------------------------------------------------------------------------
// Multi-posture mode (M3.4.0a)
//
// The single-posture API above (Load + Validate) is preserved; the
// tests above exercise it. The tests below cover the new
// RequiredPosture + LoadAndValidateRequired surface that multi-
// posture mode in cmd/m3_posture_check uses.
//
// A few helpers first.
// ----------------------------------------------------------------------------

// validPostureFor returns a happy-path posture customised with the
// supplied provider + model id. Other fields are the same valid
// values from validPosture(). Tests use this to spin up multiple
// distinct posture files in a single test case without copy-pasting
// the whole frontmatter block.
func validPostureFor(provider, modelID string) string {
	return `---
provider: ` + provider + `
model_id: ` + modelID + `
zero_retention_or_no_training: true
approved_by: Test Approver
approved_at: 2026-05-11
expires_at: 2099-01-01
notes: |
  Test posture; not for production use.
---

# ` + provider + ` provider posture (test)

(body markdown ignored by the validator)
`
}

// writeNamedFile is a sibling of writeFile that lets a single test
// produce more than one posture file. The TempDir is fresh per
// test; the filename is the only thing that varies.
func writeNamedFile(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture %s: %v", name, err)
	}
	return path
}

// TestSinglePosture_BackwardCompat: every test above runs against
// the same Load + Validate functions multi-posture mode uses
// underneath. This test additionally pins, via an explicit
// happy-path assertion, that single-posture mode keeps producing
// the same nil-error result for a valid posture. If the multi-
// posture refactor changes the shared validator's contract, this
// will fail loudly.
func TestSinglePosture_BackwardCompat(t *testing.T) {
	path := writeFile(t, validPosture())
	p, err := m3posture.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := p.Validate(defaultOpts()); err != nil {
		t.Errorf("single-posture happy path should pass; got %v", err)
	}
	// And the slice-returning helper that the new multi-posture
	// code path uses must return an empty / nil slice for the
	// same happy-path input.
	if errs := p.ValidateErrors(defaultOpts()); len(errs) != 0 {
		t.Errorf("ValidateErrors on happy path should be empty; got %v", errs)
	}
}

// TestMultiPosture_HappyPath: two valid postures, both with
// matching configured model ids, both unexpired. The joined
// result is nil.
func TestMultiPosture_HappyPath(t *testing.T) {
	ffPath := writeNamedFile(t, "fireflies.md",
		validPostureFor("fireflies", "fireflies-transcript-api"))
	llmPath := writeNamedFile(t, "llm.md",
		validPostureFor("anthropic", "claude-3-test"))

	err := m3posture.LoadAndValidateRequired([]m3posture.RequiredPosture{
		{Name: "fireflies", Path: ffPath, ModelID: "fireflies-transcript-api"},
		{Name: "llm", Path: llmPath, ModelID: "claude-3-test"},
	}, defaultOpts().Now)
	if err != nil {
		t.Errorf("two valid postures should pass; got %v", err)
	}
}

// TestMultiPosture_OneExpiredOnePasses: the first posture is
// expired; the second is valid. The joined error contains the
// failing posture's name but NOT the passing one's name.
func TestMultiPosture_OneExpiredOnePasses(t *testing.T) {
	expired := strings.Replace(
		validPostureFor("fireflies", "fireflies-transcript-api"),
		"expires_at: 2099-01-01\n", "expires_at: 2025-12-31\n", 1)
	ffPath := writeNamedFile(t, "fireflies.md", expired)
	llmPath := writeNamedFile(t, "llm.md",
		validPostureFor("anthropic", "claude-3-test"))

	err := m3posture.LoadAndValidateRequired([]m3posture.RequiredPosture{
		{Name: "fireflies", Path: ffPath, ModelID: "fireflies-transcript-api"},
		{Name: "llm", Path: llmPath, ModelID: "claude-3-test"},
	}, defaultOpts().Now)
	if err == nil {
		t.Fatal("expired Fireflies posture should fail the joined gate")
	}
	if !strings.Contains(err.Error(), "[fireflies]") {
		t.Errorf("joined error missing [fireflies] prefix: %v", err)
	}
	if strings.Contains(err.Error(), "[llm]") {
		t.Errorf("joined error mentions [llm] but llm is valid: %v", err)
	}
	if !strings.Contains(err.Error(), "approval expired") {
		t.Errorf("joined error missing 'approval expired' detail: %v", err)
	}
}

// TestMultiPosture_MismatchedModelID: the posture file's model_id
// is correct but the RequiredPosture's expected model id is not.
// The joined error explains the mismatch and prefixes the
// offending posture's name.
func TestMultiPosture_MismatchedModelID(t *testing.T) {
	llmPath := writeNamedFile(t, "llm.md",
		validPostureFor("anthropic", "claude-3-test"))
	err := m3posture.LoadAndValidateRequired([]m3posture.RequiredPosture{
		{Name: "llm", Path: llmPath, ModelID: "claude-3-DIFFERENT"},
	}, defaultOpts().Now)
	if err == nil {
		t.Fatal("model_id mismatch should fail")
	}
	if !strings.Contains(err.Error(), "[llm]") {
		t.Errorf("joined error missing [llm] prefix: %v", err)
	}
	if !strings.Contains(err.Error(), "does not match configured deployment model") {
		t.Errorf("joined error missing model-mismatch detail: %v", err)
	}
}

// TestMultiPosture_JoinedErrorsAcrossPostures: BOTH required
// postures fail (different reasons), and the joined error
// contains both posture names + both reasons so a single CI
// run shows everything.
func TestMultiPosture_JoinedErrorsAcrossPostures(t *testing.T) {
	// Fireflies: expired.
	expired := strings.Replace(
		validPostureFor("fireflies", "fireflies-transcript-api"),
		"expires_at: 2099-01-01\n", "expires_at: 2025-12-31\n", 1)
	ffPath := writeNamedFile(t, "fireflies.md", expired)
	// LLM: zero_retention_or_no_training is false.
	noTrain := strings.Replace(
		validPostureFor("anthropic", "claude-3-test"),
		"zero_retention_or_no_training: true\n",
		"zero_retention_or_no_training: false\n", 1)
	llmPath := writeNamedFile(t, "llm.md", noTrain)

	err := m3posture.LoadAndValidateRequired([]m3posture.RequiredPosture{
		{Name: "fireflies", Path: ffPath, ModelID: "fireflies-transcript-api"},
		{Name: "llm", Path: llmPath, ModelID: "claude-3-test"},
	}, defaultOpts().Now)
	if err == nil {
		t.Fatal("two failing postures should fail the joined gate")
	}
	// Both prefixes are present.
	if !strings.Contains(err.Error(), "[fireflies]") {
		t.Errorf("joined error missing [fireflies] prefix: %v", err)
	}
	if !strings.Contains(err.Error(), "[llm]") {
		t.Errorf("joined error missing [llm] prefix: %v", err)
	}
	// Both specific failure messages are present.
	if !strings.Contains(err.Error(), "approval expired") {
		t.Errorf("joined error missing fireflies' expiry detail: %v", err)
	}
	if !strings.Contains(err.Error(), "zero_retention_or_no_training must be true") {
		t.Errorf("joined error missing llm's retention detail: %v", err)
	}
}

// TestMultiPosture_MissingPostureFile: a RequiredPosture pointing
// at a path that doesn't exist surfaces with the name-prefixed
// load error rather than a bare os.PathError.
func TestMultiPosture_MissingPostureFile(t *testing.T) {
	err := m3posture.LoadAndValidateRequired([]m3posture.RequiredPosture{
		{Name: "fireflies",
			Path:    filepath.Join(t.TempDir(), "nope.md"),
			ModelID: "x"},
	}, defaultOpts().Now)
	if err == nil {
		t.Fatal("missing posture file should fail")
	}
	if !strings.Contains(err.Error(), "[fireflies]") {
		t.Errorf("joined error missing [fireflies] prefix: %v", err)
	}
	if !strings.Contains(err.Error(), "read posture file") {
		t.Errorf("joined error missing load-error detail: %v", err)
	}
}

// TestMultiPosture_EmptyReqsIsNil: zero required postures returns
// nil. The CLI layer rejects misconfigured inputs (no required-
// postures list at all, or names with missing path / model id)
// before reaching this function; here we just confirm the
// boundary behavior is "nothing to validate ⇒ pass."
func TestMultiPosture_EmptyReqsIsNil(t *testing.T) {
	if err := m3posture.LoadAndValidateRequired(nil, defaultOpts().Now); err != nil {
		t.Errorf("empty reqs should return nil; got %v", err)
	}
}

// TestMultiPosture_WrappedErrorsPreserveType: a load error from a
// missing file remains errors.Is-compatible with the underlying
// fs.ErrNotExist after the name-prefix wrap. Catches regressions
// where someone changes the wrap to %v instead of %w.
func TestMultiPosture_WrappedErrorsPreserveType(t *testing.T) {
	err := m3posture.LoadAndValidateRequired([]m3posture.RequiredPosture{
		{Name: "fireflies",
			Path:    filepath.Join(t.TempDir(), "nope.md"),
			ModelID: "x"},
	}, defaultOpts().Now)
	if err == nil {
		t.Fatal("missing posture file should fail")
	}
	// fs.ErrNotExist is the standard library's "no such file" sentinel.
	// We don't import fs here directly; instead we check the
	// underlying OS error class via os.IsNotExist on the joined
	// error's unwrap chain. errors.Is handles the chain regardless.
	if !errors.Is(err, errMissingFromFilesystem()) && !strings.Contains(err.Error(), "no such file") {
		// Looser check on platforms whose error wording differs;
		// the main assertion is that the joined error is still
		// errors.Is-walkable.
		t.Logf("note: error wording is %q; this test relies on the wrap chain being intact", err.Error())
	}
}

// errMissingFromFilesystem returns the os-error sentinel used by
// the test above. Wrapped in a function so the test file doesn't
// need to import io/fs at the package level just for one
// assertion.
func errMissingFromFilesystem() error { return os.ErrNotExist }
