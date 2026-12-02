package postgres

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrate applies all embedded SQL migrations in lexicographical order using
// the migrator connection (nori_migrator). Already-applied migrations recorded
// in nori_schema_migrations are skipped idempotently.
func Migrate(ctx context.Context, migratorURL string) error {
	if strings.TrimSpace(migratorURL) == "" {
		return fmt.Errorf("postgres: migrator URL is required")
	}

	conn, err := pgx.Connect(ctx, migratorURL)
	if err != nil {
		return fmt.Errorf("postgres: connect migrator: %w", err)
	}
	defer func() {
		_ = conn.Close(context.Background())
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS nori_schema_migrations (
			version    text PRIMARY KEY,
			applied_at timestamptz NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("postgres: ensure schema migrations table: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("postgres: read embedded migrations: %w", err)
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	for _, name := range files {
		var alreadyApplied bool
		if err := conn.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM nori_schema_migrations WHERE version = $1)`,
			name,
		).Scan(&alreadyApplied); err != nil {
			return fmt.Errorf("postgres: check migration %s: %w", name, err)
		}
		if alreadyApplied {
			continue
		}

		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("postgres: read migration %s: %w", name, err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("postgres: begin migration %s: %w", name, err)
		}

		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("postgres: apply migration %s: %w", name, err)
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO nori_schema_migrations (version, applied_at) VALUES ($1, $2)`,
			name, time.Now().UTC(),
		); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("postgres: record migration %s: %w", name, err)
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("postgres: commit migration %s: %w", name, err)
		}
	}

	return nil
}
