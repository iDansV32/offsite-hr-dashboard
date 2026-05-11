// hr_dashboard_migrate applies versioned SQL migrations from the migrations/ directory.
//
// Connects via DATABASE_URL (must point at hr_dashboard_migration credentials).
// Each *.sql file is applied in lexical order inside a single transaction, and its
// version is recorded in schema_migrations.
//
// ${VAR} placeholders in SQL files are expanded from environment variables before
// execution, so secrets (e.g. role passwords) never live in committed SQL.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// braceVarRe matches ${VAR} placeholders. Crucially, it does NOT match bare $$
// or $name patterns, so Postgres dollar-quoted strings (DO $$ ... $$;) survive
// substitution intact. Standard os.Expand would eat them.
var braceVarRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expectedModuleLine is the module declaration we expect in this repo's go.mod.
// resolveMigrationsDir uses it to refuse to guess at the migrations directory
// when invoked from the wrong repository.
const expectedModuleLine = "module offsite.com/hr-dashboard"

// resolveMigrationsDir returns the migrations directory to use. If
// MIGRATIONS_DIR is set, it is trusted (the caller is being explicit). If not,
// the default is "migrations" — but only when the cwd's go.mod declares this
// repository's module, so we don't silently pick up an adjacent project's
// migrations/ directory.
func resolveMigrationsDir() (string, error) {
	if dir := os.Getenv("MIGRATIONS_DIR"); dir != "" {
		return dir, nil
	}
	raw, err := os.ReadFile("go.mod")
	if err != nil {
		return "", fmt.Errorf("MIGRATIONS_DIR not set and no go.mod in cwd; refuse to guess at migrations directory: %w", err)
	}
	firstLine := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
	if firstLine != expectedModuleLine {
		return "", fmt.Errorf("MIGRATIONS_DIR not set and cwd go.mod declares %q (expected %q); refuse to guess at migrations directory", firstLine, expectedModuleLine)
	}
	return "migrations", nil
}

// expandBraceVars substitutes ${VAR} placeholders from the environment. Fails
// closed: an unset env var produces an error, not a silent empty string. This
// matters for migrations like 001_roles.sql where a missing HR_APP_PASSWORD
// would otherwise create a role with a blank password. An explicitly empty
// value (env var set to "") is allowed and substitutes as empty.
func expandBraceVars(s string) (string, error) {
	seen := map[string]bool{}
	var missing []string
	out := braceVarRe.ReplaceAllStringFunc(s, func(match string) string {
		name := match[2 : len(match)-1]
		val, ok := os.LookupEnv(name)
		if !ok {
			if !seen[name] {
				seen[name] = true
				missing = append(missing, name)
			}
			return match
		}
		return val
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("missing env vars: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

const schemaMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version TEXT PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);`

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := context.Background()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}

	migrationsDir, err := resolveMigrationsDir()
	if err != nil {
		return err
	}
	absMigrationsDir, err := filepath.Abs(migrationsDir)
	if err != nil {
		return fmt.Errorf("resolve migrations dir: %w", err)
	}
	fmt.Printf("migrations dir: %s\n", absMigrationsDir)

	// Force simple query protocol so multi-statement migrations (DO blocks,
	// multiple DDL statements per file) execute as Postgres expects. Extended
	// protocol treats each query as a single prepared statement and fails at
	// the first statement boundary inside a file.
	cfg, err := pgx.ParseConfig(dbURL)
	if err != nil {
		return fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, schemaMigrationsTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	files, err := collectMigrations(migrationsDir)
	if err != nil {
		return err
	}

	for _, name := range files {
		version := strings.TrimSuffix(name, ".sql")

		var exists bool
		err := conn.QueryRow(ctx,
			"SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)",
			version,
		).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check %s: %w", version, err)
		}
		if exists {
			fmt.Printf("skip    %s\n", version)
			continue
		}

		path := filepath.Join(migrationsDir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		sqlText, err := expandBraceVars(string(raw))
		if err != nil {
			return fmt.Errorf("expand %s: %w", version, err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin %s: %w", version, err)
		}

		if _, err := tx.Exec(ctx, sqlText); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply %s: %w", version, err)
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO schema_migrations (version) VALUES ($1)",
			version,
		); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record %s: %w", version, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit %s: %w", version, err)
		}

		fmt.Printf("applied %s\n", version)
	}

	return nil
}

func collectMigrations(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations dir %q: %w", dir, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out, nil
}
