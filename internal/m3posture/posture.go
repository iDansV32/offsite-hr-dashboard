// Package m3posture implements the M3.0 provider-posture CI gate.
//
// Scope is intentionally narrow:
//
//   - Parse YAML frontmatter at a configured markdown path.
//   - Validate that the required fields are present, that
//     approval is non-empty, that the model id matches a
//     configured env var, that the zero-retention-or-no-training
//     flag is true, and that the approval has not expired.
//
// This package has no AI dependencies, no model schema, no
// runtime calls, and no UI hooks. It is a CI gate file
// validator. The intent is to fail the M3.0 AI build pipeline
// closed unless a provider posture file has been written down,
// signed off, and is still valid.
//
// Pre-M3.0 release: this package exists so the gate is in place
// BEFORE any AI runtime code lands. When (and only when) the
// posture file is approved + the gate passes, downstream M3
// slices may begin landing.
package m3posture

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Posture is the validated provider posture record. Field names
// mirror the YAML frontmatter contract documented in
// docs/m3-provider-posture-template.md.
type Posture struct {
	Provider                  string    `yaml:"provider"`
	ModelID                   string    `yaml:"model_id"`
	ZeroRetentionOrNoTraining bool      `yaml:"zero_retention_or_no_training"`
	ApprovedBy                string    `yaml:"approved_by"`
	ApprovedAt                time.Time `yaml:"approved_at"`
	ExpiresAt                 time.Time `yaml:"expires_at"`
	// Notes is optional free-form context; not validated. Captured
	// only so a future audit / review can read what was on the
	// approver's mind.
	Notes string `yaml:"notes,omitempty"`
}

// ErrMissingFrontmatter is returned when the posture file does
// not begin with a `---`-delimited YAML frontmatter block.
var ErrMissingFrontmatter = errors.New("m3posture: file does not begin with YAML frontmatter")

// Load reads the markdown file at path, extracts the YAML
// frontmatter block delimited by leading `---` and a trailing
// `---` line, and unmarshals it into a Posture.
func Load(path string) (*Posture, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("m3posture: read posture file: %w", err)
	}
	fm, err := extractFrontmatter(raw)
	if err != nil {
		return nil, err
	}
	var p Posture
	if err := yaml.Unmarshal(fm, &p); err != nil {
		return nil, fmt.Errorf("m3posture: parse frontmatter: %w", err)
	}
	return &p, nil
}

// extractFrontmatter returns the bytes between the opening `---`
// line and the next `---` line. The opening fence must be the
// first non-empty line.
func extractFrontmatter(raw []byte) ([]byte, error) {
	s := string(raw)
	// Trim a leading UTF-8 BOM (EF BB BF) if present.
	s = strings.TrimPrefix(s, "\ufeff")
	lines := strings.SplitAfter(s, "\n")
	// Find the opening fence.
	startIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == "---" {
			startIdx = i
		}
		break
	}
	if startIdx == -1 {
		return nil, ErrMissingFrontmatter
	}
	// Walk to the closing fence.
	var buf strings.Builder
	for i := startIdx + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return []byte(buf.String()), nil
		}
		buf.WriteString(lines[i])
	}
	return nil, ErrMissingFrontmatter
}

// ValidateOptions carries the inputs the gate compares against.
// Test code builds these explicitly; the CLI fills them from env.
type ValidateOptions struct {
	// ConfiguredModelID is what the deployment is wired to use
	// (the M3 model env var value). The posture file's model_id
	// must equal this exactly — drift means the approved model is
	// not the one that will run.
	ConfiguredModelID string
	// Now is the comparison instant for expiry. Tests pin it;
	// the CLI uses time.Now().UTC().
	Now time.Time
}

// Validate runs the gate checks. Returns nil if the posture is
// approved, current, and matches the configured deployment.
// Errors are joined so the operator sees every failure at once,
// not one at a time.
//
// Validate is a thin wrapper over ValidateErrors that joins the
// returned slice. Callers in multi-posture mode use ValidateErrors
// directly so each failure can be prefixed with its posture name
// before joining (see LoadAndValidateRequired).
func (p *Posture) Validate(opts ValidateOptions) error {
	errs := p.ValidateErrors(opts)
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// ValidateErrors returns one error per failed check, or nil when
// every check passes. The slice form lets multi-posture mode
// prefix each error with its posture name before joining; the
// existing single-posture caller wraps this through Validate.
//
// The set of checks is the canonical contract of the gate; adding
// or removing a check here is the only place that contract
// changes.
func (p *Posture) ValidateErrors(opts ValidateOptions) []error {
	var errs []error
	if strings.TrimSpace(p.Provider) == "" {
		errs = append(errs, errors.New("posture: provider is required"))
	}
	if strings.TrimSpace(p.ModelID) == "" {
		errs = append(errs, errors.New("posture: model_id is required"))
	}
	if strings.TrimSpace(p.ApprovedBy) == "" {
		errs = append(errs, errors.New("posture: approved_by is required (no anonymous approvals)"))
	}
	if p.ApprovedAt.IsZero() {
		errs = append(errs, errors.New("posture: approved_at is required"))
	}
	if p.ExpiresAt.IsZero() {
		errs = append(errs, errors.New("posture: expires_at is required"))
	}
	if !p.ZeroRetentionOrNoTraining {
		errs = append(errs, errors.New("posture: zero_retention_or_no_training must be true (set explicitly; default false)"))
	}
	if !p.ExpiresAt.IsZero() && !opts.Now.Before(p.ExpiresAt) {
		errs = append(errs, fmt.Errorf("posture: approval expired on %s (now %s)",
			p.ExpiresAt.Format(time.RFC3339), opts.Now.Format(time.RFC3339)))
	}
	if opts.ConfiguredModelID != "" && p.ModelID != "" && p.ModelID != opts.ConfiguredModelID {
		errs = append(errs, fmt.Errorf("posture: model_id %q does not match configured deployment model %q",
			p.ModelID, opts.ConfiguredModelID))
	}
	return errs
}

// RequiredPosture is one entry in a multi-posture validation. Name
// is a free-form label used in error-line prefixes (e.g.
// "fireflies", "llm") so a CI failure across several postures is
// readable without further parsing. Path is the markdown file to
// load. ModelID is the expected model_id; the loaded posture's
// model_id must equal this exactly.
//
// Multi-posture mode exists for slices like M3.4 that depend on
// TWO external content vendors at once (e.g. Fireflies for
// transcript content + an analytical model vendor for the
// review). The single-posture API (Load + Validate) is preserved
// unchanged for backward compatibility.
type RequiredPosture struct {
	Name    string
	Path    string
	ModelID string
}

// LoadAndValidateRequired loads + validates every entry in reqs
// against the supplied "now" instant. Every load failure and
// every per-check validation failure is collected; the returned
// error is the join of all of them, so a CI run shows all
// failures at once instead of one-per-rerun.
//
// Each error line is prefixed with "[<name>] " so an operator can
// tell which posture produced which failure. Returns nil iff
// every posture loads cleanly AND validates cleanly.
//
// reqs may be empty; in that case the function returns nil and
// the CLI treats it as "nothing to validate" (the caller is
// expected to refuse misconfigured inputs BEFORE calling this).
func LoadAndValidateRequired(reqs []RequiredPosture, now time.Time) error {
	var errs []error
	for _, r := range reqs {
		p, err := Load(r.Path)
		if err != nil {
			errs = append(errs, fmt.Errorf("[%s] %w", r.Name, err))
			continue
		}
		for _, ve := range p.ValidateErrors(ValidateOptions{
			ConfiguredModelID: r.ModelID,
			Now:               now,
		}) {
			errs = append(errs, fmt.Errorf("[%s] %w", r.Name, ve))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}
