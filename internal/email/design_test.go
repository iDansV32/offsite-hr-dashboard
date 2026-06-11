package email_test

import (
	"strings"
	"testing"

	"offsite.com/hr-dashboard/internal/email"
)

func TestRenderBrandedActionHTML_EscapesDynamicContent(t *testing.T) {
	t.Parallel()
	got := email.RenderBrandedActionHTML(email.BrandedActionEmail{
		BrandInitial:   "<O>",
		BrandName:      "Offsite <HR>",
		Title:          `<script>alert("title")</script>`,
		Lede:           `Keep <strong>tags</strong> literal.`,
		SenderInitials: "<MC>",
		SenderName:     `Madison <script>alert("sender")</script>`,
		Paragraphs: []string{
			`Message with <b>HTML</b> and "quotes".`,
		},
		CTALabel:     "Open",
		CTAURL:       `javascript:alert("link")`,
		DashboardURL: `data:text/html,<script>alert(1)</script>`,
	})

	for _, forbidden := range []string{
		"<script>",
		"<b>HTML</b>",
		"<strong>tags</strong>",
		`javascript:alert`,
		`data:text/html`,
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("rendered HTML contains unescaped or unsafe content %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{
		"&lt;script&gt;",
		"&lt;b&gt;HTML&lt;/b&gt;",
		`href="#"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rendered HTML missing %q:\n%s", want, got)
		}
	}
}

func TestInitials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: "O"},
		{name: "single", in: "madison", want: "M"},
		{name: "two words", in: "Madison Crane", want: "MC"},
		{name: "extra space", in: "  Madison   Crane  Lead ", want: "MC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := email.Initials(tt.in); got != tt.want {
				t.Fatalf("Initials(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
