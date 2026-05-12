package api

import (
	"context"

	"offsite.com/hr-dashboard/internal/pulse"
)

// NewTestServerForPreviewGate constructs a minimal Server suitable
// for exercising pulsePreviewURLAllowed() across the env x mailer
// matrix. Bypasses validate() so we can synthesize the
// (production + dev-auth) state that the real boot path would
// refuse — which is precisely the case we need to assert "even
// then, previewUrl is NOT returned."
func NewTestServerForPreviewGate(env string, hasMailer, mailerAllowsPreview bool) *Server {
	s := &Server{env: env}
	if hasMailer {
		s.pulseMailer = testMailerForGate{allows: mailerAllowsPreview}
	}
	return s
}

// PulsePreviewURLAllowedForTest is the test-only accessor for the
// production gate logic.
func (s *Server) PulsePreviewURLAllowedForTest() bool {
	return s.pulsePreviewURLAllowed()
}

// testMailerForGate satisfies pulse.Mailer with the bare minimum
// needed to drive the preview gate's AllowsPreviewURL branch.
type testMailerForGate struct {
	allows bool
}

func (t testMailerForGate) Send(_ context.Context, _ pulse.Message) error { return nil }
func (t testMailerForGate) AllowsPreviewURL() bool                        { return t.allows }
