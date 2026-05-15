package api_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// json_lint_test.go — M5.x PR C.
//
// Doc 1 (design principles) "Locked hardening guarantees (M5.x
// PR C)" requires every API JSON decoder to go through the
// shared api.decodeJSON helper, which sets DisallowUnknownFields
// and wraps the request body in http.MaxBytesReader. Bypassing
// the helper re-introduces the over-binding hole the PR closes.
//
// This static lint walks the internal/api/ production Go files
// and fails the build if any of them call json.NewDecoder
// directly. The only legitimate site for json.NewDecoder is
// inside internal/api/json.go itself, which is where the helper
// lives.

// TestNoRawJSONDecoderInAPIHandlers asserts no production Go
// file under internal/api/ calls json.NewDecoder outside the
// json.go helper. New handlers must use api.decodeJSON or
// api.decodeJSONOptional.
//
// Failure mode: the test names every offending file:line so the
// remediation is obvious.
func TestNoRawJSONDecoderInAPIHandlers(t *testing.T) {
	root := findAPIRoot(t)

	// Match any call shape: json.NewDecoder(...).
	pattern := regexp.MustCompile(`\bjson\.NewDecoder\b`)

	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// The helper file is the one legitimate home for the
		// raw decoder; exempt it.
		base := filepath.Base(path)
		if base == "json.go" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for lineNo, line := range strings.Split(string(data), "\n") {
			if pattern.MatchString(line) {
				rel, _ := filepath.Rel(root, path)
				offenders = append(offenders,
					rel+":"+jsonLintItoa(lineNo+1)+" "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if len(offenders) > 0 {
		t.Errorf("raw json.NewDecoder call(s) in production internal/api/ code — Doc 1 hardening guarantee (M5.x PR C) violated:\n  %s\n\nFix by replacing with api.decodeJSON(w, r, &req) (strict — required body) or api.decodeJSONOptional(w, r, &req) (best-effort — empty body OK). See internal/api/json.go for the helper contract.",
			strings.Join(offenders, "\n  "))
	}
}

// findAPIRoot walks up from the test binary's working dir
// looking for go.mod, then returns <repo>/internal/api. Tests
// typically run with cwd = the test package's directory.
func findAPIRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "internal", "api")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not find go.mod from %s", cwd)
		}
		dir = parent
	}
}

// jsonLintItoa avoids importing strconv just for one digit conversion
// in an error message.
func jsonLintItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
