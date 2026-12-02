package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	disposableRoleLockID int64 = 7283910451
	migratorRoleName           = "nori_migrator"
	migratorRolePassword       = "nori_migrator"
	appRoleName                = "nori_app"
	appRolePassword            = "nori_app"
)

// DisposableDB manages an isolated ephemeral Postgres 18 test database owned by
// nori_migrator and accessed by Store strictly under the non-owner nori_app role.
type DisposableDB struct {
	AdminURL    string
	MigratorURL string
	AppURL      string
	DBName      string
	Store       *Store
}

// OpenDisposable idempotently provisions non-superuser NOBYPASSRLS roles
// nori_migrator and nori_app (with nori_app NOT a member of nori_migrator),
// creates a fresh nori_test_<16hex> database owned by nori_migrator, runs
// embedded migrations as nori_migrator, and opens Store as nori_app.
func OpenDisposable(ctx context.Context, adminURL string) (*DisposableDB, error) {
	if strings.TrimSpace(adminURL) == "" {
		return nil, fmt.Errorf("postgres: admin URL is required")
	}

	adminConn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect admin: %w", err)
	}
	defer func() {
		_ = adminConn.Close(context.Background())
	}()

	if err := ensureDisposableRoles(ctx, adminConn); err != nil {
		return nil, err
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("postgres: generate disposable db suffix: %w", err)
	}
	dbName := "nori_test_" + hex.EncodeToString(rnd[:])

	createSQL := fmt.Sprintf("CREATE DATABASE %s OWNER %s",
		pgx.Identifier{dbName}.Sanitize(),
		pgx.Identifier{migratorRoleName}.Sanitize(),
	)
	if _, err := adminConn.Exec(ctx, createSQL); err != nil {
		return nil, fmt.Errorf("postgres: create database %s: %w", dbName, err)
	}

	dropOnErr := func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = adminConn.Exec(dropCtx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pgx.Identifier{dbName}.Sanitize()))
	}

	migratorURL, err := rewriteDatabaseURL(adminURL, migratorRoleName, migratorRolePassword, dbName)
	if err != nil {
		dropOnErr()
		return nil, fmt.Errorf("postgres: build migrator URL: %w", err)
	}
	appURL, err := rewriteDatabaseURL(adminURL, appRoleName, appRolePassword, dbName)
	if err != nil {
		dropOnErr()
		return nil, fmt.Errorf("postgres: build app URL: %w", err)
	}

	if err := Migrate(ctx, migratorURL); err != nil {
		dropOnErr()
		return nil, fmt.Errorf("postgres: migrate disposable db %s: %w", dbName, err)
	}

	st, err := Open(ctx, Options{
		MigratorURL: migratorURL,
		AppURL:      appURL,
		ListenURL:   appURL,
	})
	if err != nil {
		dropOnErr()
		return nil, fmt.Errorf("postgres: open disposable store %s: %w", dbName, err)
	}

	return &DisposableDB{
		AdminURL:    adminURL,
		MigratorURL: migratorURL,
		AppURL:      appURL,
		DBName:      dbName,
		Store:       st,
	}, nil
}

// Close shuts down the Store pool and listeners and drops the disposable database.
func (d *DisposableDB) Close(ctx context.Context) error {
	if d == nil {
		return nil
	}

	var firstErr error
	if d.Store != nil {
		if err := d.Store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.Store = nil
	}

	if d.AdminURL == "" || d.DBName == "" {
		return firstErr
	}

	dropCtx := ctx
	if dropCtx == nil || dropCtx.Err() != nil {
		var cancel context.CancelFunc
		dropCtx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	}

	adminConn, err := pgx.Connect(dropCtx, d.AdminURL)
	if err != nil {
		if firstErr == nil {
			firstErr = fmt.Errorf("postgres: connect admin for drop %s: %w", d.DBName, err)
		}
		return firstErr
	}
	defer func() {
		_ = adminConn.Close(context.Background())
	}()

	dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pgx.Identifier{d.DBName}.Sanitize())
	if _, err := adminConn.Exec(dropCtx, dropSQL); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("postgres: drop database %s: %w", d.DBName, err)
	}
	return firstErr
}

func ensureDisposableRoles(ctx context.Context, adminConn *pgx.Conn) error {
	if _, err := adminConn.Exec(ctx, `SELECT pg_advisory_lock($1)`, disposableRoleLockID); err != nil {
		return fmt.Errorf("postgres: acquire role provisioning lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = adminConn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, disposableRoleLockID)
	}()

	if _, err := adminConn.Exec(ctx, `
		DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'nori_migrator') THEN
				CREATE ROLE nori_migrator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT NOREPLICATION NOBYPASSRLS PASSWORD 'nori_migrator';
			ELSE
				ALTER ROLE nori_migrator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT NOREPLICATION NOBYPASSRLS PASSWORD 'nori_migrator';
			END IF;

			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'nori_app') THEN
				CREATE ROLE nori_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT NOREPLICATION NOBYPASSRLS PASSWORD 'nori_app';
			ELSE
				ALTER ROLE nori_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT NOREPLICATION NOBYPASSRLS PASSWORD 'nori_app';
			END IF;

			IF EXISTS (
				SELECT 1
				  FROM pg_auth_members m
				  JOIN pg_roles r ON r.oid = m.roleid
				  JOIN pg_roles u ON u.oid = m.member
				 WHERE r.rolname = 'nori_migrator'
				   AND u.rolname = 'nori_app'
			) THEN
				REVOKE nori_migrator FROM nori_app;
			END IF;
		END
		$$;
	`); err != nil {
		return fmt.Errorf("postgres: ensure nori_migrator and nori_app roles: %w", err)
	}

	return nil
}

func rewriteDatabaseURL(rawURL, username, password, dbName string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.User = url.UserPassword(username, password)
	u.Path = "/" + dbName
	return u.String(), nil
}
