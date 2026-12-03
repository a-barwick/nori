package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/pkg/nori"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var _ store.Store = (*Store)(nil)

// Options configures a Postgres 18 Store instance.
type Options struct {
	MigratorURL      string
	AppURL           string
	ListenURL        string
	MaxConns         int32
	MinConns         int32
	StatementTimeout time.Duration
}

// Store implements store.Store over Postgres 18 under a non-superuser,
// NOBYPASSRLS application role (nori_app) with FORCE ROW LEVEL SECURITY.
type Store struct {
	pool      *pgxpool.Pool
	appURL    string
	listenURL string

	mu       sync.Mutex
	closed   bool
	closeCtx context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// Open connects to Postgres using opts.AppURL and refuses to start if the
// application role is a superuser, has BYPASSRLS enabled, is (or inherits from)
// nori_migrator, or owns the current database or nori_records table.
func Open(ctx context.Context, opts Options) (*Store, error) {
	if strings.TrimSpace(opts.AppURL) == "" {
		return nil, fmt.Errorf("postgres: AppURL is required")
	}

	cfg, err := pgxpool.ParseConfig(opts.AppURL)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse AppURL: %w", err)
	}
	if opts.MaxConns > 0 {
		cfg.MaxConns = opts.MaxConns
	}
	if opts.MinConns > 0 {
		cfg.MinConns = opts.MinConns
	}
	if opts.StatementTimeout > 0 {
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = make(map[string]string)
		}
		cfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(opts.StatementTimeout.Milliseconds(), 10)
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: open pool: %w", err)
	}

	var roleName string
	var isSuper, bypassRLS, isMigrator, isMigratorMember, isDBOwner, isTableOwner bool
	if err := pool.QueryRow(ctx, `
		SELECT
			r.rolname,
			r.rolsuper,
			r.rolbypassrls,
			r.rolname = 'nori_migrator',
			EXISTS (
				SELECT 1
				  FROM pg_roles m
				 WHERE m.rolname = 'nori_migrator'
				   AND pg_has_role(r.oid, m.oid, 'MEMBER')
			),
			EXISTS (
				SELECT 1
				  FROM pg_database d
				 WHERE d.datname = current_database()
				   AND (d.datdba = r.oid OR pg_has_role(r.oid, d.datdba, 'MEMBER'))
			),
			CASE
				WHEN to_regclass('public.nori_records') IS NULL THEN false
				ELSE EXISTS (
					SELECT 1
					  FROM pg_class c
					 WHERE c.oid = to_regclass('public.nori_records')
					   AND (c.relowner = r.oid OR pg_has_role(r.oid, c.relowner, 'MEMBER'))
				)
			END
		  FROM pg_roles r
		 WHERE r.rolname = current_user
	`).Scan(&roleName, &isSuper, &bypassRLS, &isMigrator, &isMigratorMember, &isDBOwner, &isTableOwner); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: verify application role security: %w", err)
	}

	if isSuper || bypassRLS || isMigrator || isMigratorMember || isDBOwner || isTableOwner {
		pool.Close()
		return nil, fmt.Errorf(
			"postgres: refusing to open Store as privileged or owner role %q (rolsuper=%v, rolbypassrls=%v, is_migrator=%v, migrator_member=%v, db_owner=%v, table_owner=%v)",
			roleName, isSuper, bypassRLS, isMigrator, isMigratorMember, isDBOwner, isTableOwner,
		)
	}

	listenURL := strings.TrimSpace(opts.ListenURL)
	if listenURL == "" {
		listenURL = opts.AppURL
	}

	closeCtx, cancel := context.WithCancel(context.Background())
	return &Store{
		pool:      pool,
		appURL:    opts.AppURL,
		listenURL: listenURL,
		closeCtx:  closeCtx,
		cancel:    cancel,
	}, nil
}

// AppPool exposes the underlying nori_app pgxpool.Pool (for health checks and
// RLS verification suites).
func (s *Store) AppPool() *pgxpool.Pool {
	return s.pool
}

// Close cancels all active event listeners, waits for them to exit, and closes
// the connection pool.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.cancel()
	s.mu.Unlock()

	s.wg.Wait()
	if s.pool != nil {
		s.pool.Close()
	}
	return nil
}

// WithTx executes fn inside a transaction strictly scoped to scope via
// transaction-local RLS GUC settings.
func (s *Store) WithTx(ctx context.Context, scope nori.Scope, fn func(tx store.Tx) error) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("postgres: WithTx callback is nil")
	}

	pgTx, err := s.pool.Begin(ctx)
	if err != nil {
		return mapPgError(err)
	}
	defer func() {
		_ = pgTx.Rollback(context.Background())
	}()

	isAdmin := "false"
	if scope.IsAdmin {
		isAdmin = "true"
	}

	if _, err := pgTx.Exec(ctx, `
		SELECT
			set_config('app.current_namespace', $1, true),
			set_config('app.current_agent',     $2, true),
			set_config('app.current_actor',     $3, true),
			set_config('app.current_audience',  $4, true),
			set_config('app.current_is_admin',  $5, true)
	`,
		scope.NamespaceID,
		scope.AgentID,
		scope.ActorID,
		string(scope.EffectiveAudience()),
		isAdmin,
	); err != nil {
		return mapPgError(err)
	}

	t := &pgStoreTx{
		tx:    pgTx,
		scope: scope,
	}
	if err := fn(t); err != nil {
		_ = pgTx.Rollback(ctx)
		return err
	}
	if err := pgTx.Commit(ctx); err != nil {
		return mapPgError(err)
	}
	return nil
}

// ClaimDueWake atomically claims one due wake across namespaces via the narrow
// SECURITY DEFINER function nori_claim_due_wake, using only the injected now
// timestamp and returning zero payload columns.
func (s *Store) ClaimDueWake(ctx context.Context, now time.Time, workerID string, leaseTTL time.Duration) (nori.WakeClaim, bool, error) {
	if strings.TrimSpace(workerID) == "" {
		return nori.WakeClaim{}, false, fmt.Errorf("%w: worker_id is required", nori.ErrInvalidID)
	}
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}

	var claim nori.WakeClaim
	err := s.pool.QueryRow(ctx,
		`SELECT namespace_id, agent_id, lane_key, lease_token FROM nori_claim_due_wake($1, $2, $3::interval)`,
		now.UTC(),
		workerID,
		fmt.Sprintf("%d microseconds", leaseTTL.Microseconds()),
	).Scan(&claim.NamespaceID, &claim.AgentID, &claim.LaneKey, &claim.LeaseToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return nori.WakeClaim{}, false, nil
	}
	if err != nil {
		return nori.WakeClaim{}, false, mapPgError(err)
	}
	return claim, true, nil
}

// SubscribeEvents opens a dedicated LISTEN nori_events connection and emits
// lightweight store.EventNotification values until ctx is cancelled or Store closes.
func (s *Store) SubscribeEvents(ctx context.Context) (<-chan store.EventNotification, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fmt.Errorf("postgres: store is closed")
	}
	listenCtx, cancel := context.WithCancel(s.closeCtx)
	s.wg.Add(1)
	s.mu.Unlock()

	conn, err := pgx.Connect(ctx, s.listenURL)
	if err != nil {
		cancel()
		s.wg.Done()
		return nil, fmt.Errorf("postgres: connect listener: %w", err)
	}

	if _, err := conn.Exec(ctx, `LISTEN nori_events`); err != nil {
		_ = conn.Close(context.Background())
		cancel()
		s.wg.Done()
		return nil, fmt.Errorf("postgres: LISTEN nori_events: %w", err)
	}

	ch := make(chan store.EventNotification, 256)

	go func() {
		defer s.wg.Done()
		defer cancel()
		defer close(ch)
		defer func() {
			_ = conn.Close(context.Background())
		}()

		// Cancel listenCtx when caller ctx completes.
		stopWatch := context.AfterFunc(ctx, cancel)
		defer stopWatch()

		for {
			n, err := conn.WaitForNotification(listenCtx)
			if err != nil {
				return
			}
			var ev store.EventNotification
			if err := json.Unmarshal([]byte(n.Payload), &ev); err != nil {
				continue
			}
			select {
			case ch <- ev:
			case <-listenCtx.Done():
				return
			}
		}
	}()

	return ch, nil
}

// DeleteNamespace cascades deletion across all nori tables for scope.NamespaceID.
// Requires scope.IsAdmin == true.
func (s *Store) DeleteNamespace(ctx context.Context, scope nori.Scope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if !scope.IsAdmin {
		return nori.ErrUnauthorized
	}
	return s.WithTx(ctx, scope, func(tx store.Tx) error {
		pgt := tx.(*pgStoreTx)
		_, err := pgt.tx.Exec(ctx, `SELECT nori_delete_namespace($1)`, scope.NamespaceID)
		return mapPgError(err)
	})
}

// ResetNamespaceData deletes records, leases, wakes, outbox entries, and events
// for scope.NamespaceID while strictly preserving usage ledger rows, quota
// buckets, and quota reservations. Requires scope.IsAdmin == true.
func (s *Store) ResetNamespaceData(ctx context.Context, scope nori.Scope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if !scope.IsAdmin {
		return nori.ErrUnauthorized
	}
	return s.WithTx(ctx, scope, func(tx store.Tx) error {
		pgt := tx.(*pgStoreTx)
		_, err := pgt.tx.Exec(ctx, `SELECT nori_reset_namespace_data($1)`, scope.NamespaceID)
		return mapPgError(err)
	})
}

type pgStoreTx struct {
	tx    pgx.Tx
	scope nori.Scope
}

func mapPgError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nori.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return fmt.Errorf("%w: %s", nori.ErrConflict, pgErr.Message)
		case "42501": // insufficient_privilege (including RLS WITH CHECK / helper failures)
			return fmt.Errorf("%w: %s", nori.ErrUnauthorized, pgErr.Message)
		case "23514": // check_violation
			return fmt.Errorf("%w: %s", nori.ErrInvalidID, pgErr.Message)
		}
	}
	return err
}

func normalizeJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return json.RawMessage(buf.Bytes())
	}
	cp := make(json.RawMessage, len(raw))
	copy(cp, raw)
	return cp
}
