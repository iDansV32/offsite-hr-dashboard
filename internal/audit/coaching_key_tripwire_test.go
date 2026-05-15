package audit_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// coaching_key_tripwire_test.go — M5.x PR B.
//
// Doc 1 (design principles) "Locked hardening guarantees (M5.x
// PR B)" requires the coaching-note encryption key to be bound
// to the executing transaction via set_config and referenced as
// current_setting('app.coaching_key') in SQL. The literal key
// value MUST NOT appear in any SQL statement string a database
// log layer can capture.
//
// This static tripwire scans the production Go source for the
// shape that would re-introduce the bug: a pgp_sym_encrypt or
// pgp_sym_decrypt call whose key argument is a positional bind
// parameter (e.g. `pgp_sym_encrypt($3, $4)`). The lint catches
// drift at the source level without needing a runtime executor
// intercept.
//
// The allowlisted shape is `current_setting('app.coaching_key')`.
// Anything else triggers a fail; the test names the offending
// file + line so remediation is obvious.

// TestCoachingKey_BoundViaSetConfig asserts every pgp_sym_encrypt
// / pgp_sym_decrypt call in non-test Go source uses
// current_setting('app.coaching_key') as its key argument.
//
// Scope: walks the repo root looking for *.go files in production
// packages (excludes *_test.go and the audit package itself,
// which owns the BindCoachingKey helper). Each pgp_sym_* call
// site is parsed; the call whose second argument is a $N bind
// parameter fails the test.
func TestCoachingKey_BoundViaSetConfig(t *testing.T) {
	root := findRepoRoot(t)

	// Match pgp_sym_encrypt(<anything>, <anything>) and capture
	// the second argument plus the call's filename:line for
	// reporting. Same for pgp_sym_decrypt.
	//
	// We use a permissive regex over single-line content; SQL
	// strings in this codebase that span multiple Go source lines
	// still keep each pgp_sym_* call on one line, so this is
	// good enough as a tripwire.
	callPattern := regexp.MustCompile(`pgp_sym_(?:encrypt|decrypt)\s*\(\s*[^,]+,\s*([^)]+)\)`)

	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Skip vendored / build dirs / worktree metadata.
			base := d.Name()
			if base == ".git" || base == "bin" || base == "node_modules" || base == ".claude" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// The audit package owns the helper + this tripwire; its
		// own files don't issue pgp_sym_* SQL, so we exclude them
		// to keep the scan focused.
		if strings.Contains(path, "/internal/audit/") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for lineNo, line := range strings.Split(string(data), "\n") {
			matches := callPattern.FindAllStringSubmatch(line, -1)
			for _, m := range matches {
				keyArg := strings.TrimSpace(m[1])
				// The captured [^)]+ stops at the first ')',
				// which is the inner close paren of
				// current_setting('app.coaching_key'). So we
				// match the substring up to (and not including)
				// the closing inner paren — that fragment is
				// still unique and unambiguous.
				if !strings.Contains(keyArg, "current_setting('app.coaching_key'") {
					rel, _ := filepath.Rel(root, path)
					offenders = append(offenders,
						rel+":"+itoa(lineNo+1)+" key arg = `"+keyArg+"`")
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if len(offenders) > 0 {
		t.Errorf("pgp_sym_* call(s) bind the coaching key as a SQL parameter instead of using current_setting('app.coaching_key') — Doc 1 hardening guarantee (M5.x PR B) violated:\n  %s\n\nFix by invoking audit.BindCoachingKey(ctx, tx, key) inside the transaction and changing the SQL to `pgp_sym_*(..., current_setting('app.coaching_key'))`. Reference callsite: internal/coaching/coaching.go::applyAuditedWrite.",
			strings.Join(offenders, "\n  "))
	}
}

// findRepoRoot walks up from the test binary's working dir
// looking for go.mod. Tests typically run with cwd = the test
// package's directory; the repo root is wherever go.mod lives.
func findRepoRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not find go.mod from %s", cwd)
		}
		dir = parent
	}
}

// itoa avoids importing strconv just for one digit conversion in
// an error message.
func itoa(n int) string {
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
