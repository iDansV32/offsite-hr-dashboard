package email

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestLogSafeAddress(t *testing.T) {
	hex8 := regexp.MustCompile(`^[0-9a-f]{8}$`)
	cases := []struct {
		name string
		in   string
	}{
		{name: "plain", in: "madison@offsite.com"},
		{name: "subdomain", in: "a.b@mail.offsite.com"},
		{name: "unicode local", in: "løve@offsite.com"},
		{name: "quoted local with at", in: `"weird@local"@offsite.com`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LogSafeAddress(tc.in)
			at := strings.LastIndex(tc.in, "@")
			local, domain := tc.in[:at], tc.in[at:]
			if !strings.HasSuffix(got, domain) {
				t.Errorf("domain not preserved: %q -> %q", tc.in, got)
			}
			if strings.Contains(got, local) {
				t.Errorf("local part leaked: %q -> %q", tc.in, got)
			}
			if !hex8.MatchString(strings.TrimSuffix(got, domain)) {
				t.Errorf("local replacement is not 8 hex chars: %q", got)
			}
			if again := LogSafeAddress(tc.in); again != got {
				t.Errorf("not stable: %q vs %q", got, again)
			}
		})
	}

	if got := LogSafeAddress(""); got != "" {
		t.Errorf("empty input: got %q, want empty", got)
	}
	if got := LogSafeAddress("not-an-address"); strings.Contains(got, "not-an-address") || !hex8.MatchString(got) {
		t.Errorf("no-@ input must be fully hashed: got %q", got)
	}
	if LogSafeAddress("a@offsite.com") == LogSafeAddress("b@offsite.com") {
		t.Error("distinct locals must not collide in the 8-hex prefix")
	}
}

// TestNoRawRecipientAddressInLogs is the SEC-005 tripwire: no
// production slog call may receive a raw recipient address. Every
// to_email / contractor_email log field must go through
// LogSafeAddress; the full address belongs only in the
// email_deliveries row.
func TestNoRawRecipientAddressInLogs(t *testing.T) {
	root := filepath.Join("..", "..")
	var violations []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if !strings.Contains(line, "slog.") {
					continue
				}
				rawField := strings.Contains(line, ".ToEmail") || strings.Contains(line, ".ContractorEmail")
				namedKey := strings.Contains(line, `"to_email"`) || strings.Contains(line, `"contractor_email"`) || strings.Contains(line, `"recipient_email"`)
				if (rawField || namedKey) && !strings.Contains(line, "LogSafeAddress") {
					violations = append(violations, path+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	for _, v := range violations {
		t.Errorf("raw recipient address in log line (SEC-005): %s", v)
	}
}
