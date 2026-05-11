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
