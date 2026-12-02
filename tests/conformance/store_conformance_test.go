package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-barwick/nori/internal/store"
	"github.com/a-barwick/nori/internal/store/memstore"
	"github.com/a-barwick/nori/internal/store/postgres"
	"github.com/a-barwick/nori/internal/usage"
	"github.com/a-barwick/nori/pkg/nori"
)

const defaultTestPostgresURL = "postgres://nori@127.0.0.1:15432/postgres?sslmode=disable"

func testPostgresAdminURL() string {
	if u := strings.TrimSpace(os.Getenv("NORI_TEST_POSTGRES_URL")); u != "" {
		return u
	}
	return defaultTestPostgresURL
}

func openDisposablePostgres(t *testing.T) *postgres.DisposableDB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminURL := testPostgresAdminURL()
	db, err := postgres.OpenDisposable(ctx, adminURL)
	if err != nil {
		t.Fatalf("postgres.OpenDisposable(%q) failed (must not silently skip): %v", adminURL, err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		if err := db.Close(closeCtx); err != nil {
			t.Errorf("disposable postgres Close(%s) failed: %v", db.DBName, err)
		}
	})
	return db
}

func TestStoreConformance_Memstore(t *testing.T) {
	runStoreConformanceSuite(t, func(t *testing.T) store.Store {
		t.Helper()
		st := memstore.New()
		t.Cleanup(func() { _ = st.Close() })
		return st
	})

	t.Run("DigestAndCloneDeterminism", func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

		s1 := memstore.New()
		s2 := memstore.New()
		var seq1, seq2 int64
		s1.SetIDGenerator(func() string { seq1++; return fmt.Sprintf("tok-%d", seq1) })
		s2.SetIDGenerator(func() string { seq2++; return fmt.Sprintf("tok-%d", seq2) })

		scope := nori.Scope{NamespaceID: "ns_det", AgentID: "agent_det", ActorID: "actor_a", Audience: nori.AudiencePrivate}

		populate := func(st *memstore.Store, keys []string) {
			err := st.WithTx(ctx, scope, func(tx store.Tx) error {
				for _, k := range keys {
					if _, err := tx.PutRecord(ctx, store.Record{
						Kind:          store.KindCoreMemory,
						Key:           k,
						Visibility:    nori.VisibilityAgentShared,
						SourceActorID: "actor_a",
						Payload:       json.RawMessage(`{"k":"` + k + `"}`),
						CreatedAt:     baseTime,
						UpdatedAt:     baseTime,
					}, store.PutRecordOpts{CreateOnly: true}); err != nil {
						return err
					}
				}
				if err := tx.ScheduleWake(ctx, nori.ConversationLane("c1"), baseTime, baseTime, "turn"); err != nil {
					return err
				}
				if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
					ID:          "evt-1",
					Kind:        "turn.settled",
					Payload:     json.RawMessage(`{"ok":true}`),
					AvailableAt: baseTime,
					CreatedAt:   baseTime,
				}); err != nil {
					return err
				}
				if _, err := tx.AppendEvent(ctx, nori.Event{
					ID:             "sse-1",
					ConversationID: "c1",
					Kind:           "turn.completed",
					Payload:        json.RawMessage(`{"done":true}`),
					CreatedAt:      baseTime,
				}); err != nil {
					return err
				}
				return nil
			})
			if err != nil {
				t.Fatalf("populate failed: %v", err)
			}
		}

		// Insert keys in opposite orders; Digest must still be bit-for-bit identical.
		populate(s1, []string{"k_c", "k_a", "k_b"})
		populate(s2, []string{"k_b", "k_c", "k_a"})

		d1 := s1.Digest()
		d2 := s2.Digest()
		if d1 == "" || d1 != d2 {
			t.Fatalf("expected identical deterministic digests, got d1=%q d2=%q", d1, d2)
		}

		cloned := s1.Clone()
		if cloned.Digest() != d1 {
			t.Fatalf("cloned digest mismatch: got %q want %q", cloned.Digest(), d1)
		}

		// Mutating clone must not affect original store.
		if err := cloned.WithTx(ctx, scope, func(tx store.Tx) error {
			_, err := tx.PutRecord(ctx, store.Record{
				Kind:       store.KindCoreMemory,
				Key:        "k_only_clone",
				Visibility: nori.VisibilityAgentShared,
				Payload:    json.RawMessage(`{"clone":true}`),
				CreatedAt:  baseTime,
				UpdatedAt:  baseTime,
			}, store.PutRecordOpts{CreateOnly: true})
			return err
		}); err != nil {
			t.Fatalf("mutate clone failed: %v", err)
		}

		if cloned.Digest() == s1.Digest() {
			t.Fatalf("expected clone digest to diverge after mutation")
		}
		if s1.Digest() != d1 {
			t.Fatalf("original store digest changed after mutating clone")
		}
	})
}

func TestStoreConformance_Postgres(t *testing.T) {
	runStoreConformanceSuite(t, func(t *testing.T) store.Store {
		t.Helper()
		db := openDisposablePostgres(t)
		return db.Store
	})
}

func TestPostgresRLS_UnsetScopeFailsLoudly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db := openDisposablePostgres(t)
	pool := db.Store.AppPool()
	if pool == nil {
		t.Fatalf("AppPool() returned nil")
	}

	// 1. Verify nori_app role is non-superuser and has NOBYPASSRLS.
	var currentUser string
	var rolSuper, rolBypassRLS bool
	if err := pool.QueryRow(ctx, `SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).
		Scan(&currentUser, &rolSuper, &rolBypassRLS); err != nil {
		t.Fatalf("querying current_user role flags failed: %v", err)
	}
	if rolSuper {
		t.Fatalf("nori_app role %q must NOT be superuser", currentUser)
	}
	if rolBypassRLS {
		t.Fatalf("nori_app role %q must NOT have BYPASSRLS", currentUser)
	}

	// 1b. Verify postgres.Open rejects superuser/BYPASSRLS (AdminURL) AND migrator/table-owner (MigratorURL).
	if st, err := postgres.Open(ctx, postgres.Options{AppURL: db.AdminURL}); err == nil {
		_ = st.Close()
		t.Fatalf("postgres.Open(AppURL=AdminURL) succeeded, want error rejecting superuser/BYPASSRLS role")
	}
	if st, err := postgres.Open(ctx, postgres.Options{AppURL: db.MigratorURL}); err == nil {
		_ = st.Close()
		t.Fatalf("postgres.Open(AppURL=MigratorURL) succeeded, want error rejecting nori_migrator/owner role")
	}

	// 2. Seed rows across all tenant tables through a valid scoped transaction so tables are non-empty.
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	seedScope := nori.Scope{
		NamespaceID: "ns_rls_seed",
		AgentID:     "agent_rls_seed",
		ActorID:     "actor_seed",
		Audience:    nori.AudiencePrivate,
	}
	err := db.Store.WithTx(ctx, seedScope, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "seed_rec",
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: "actor_seed",
			Payload:       json.RawMessage(`{"seeded":true}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return fmt.Errorf("seed PutRecord: %w", err)
		}
		if _, err := tx.AcquireLease(ctx, nori.ConversationLane("c1"), "worker-seed", now, 30*time.Second); err != nil {
			return fmt.Errorf("seed AcquireLease: %w", err)
		}
		if err := tx.ScheduleWake(ctx, nori.ConversationLane("c1"), now, now, "seed"); err != nil {
			return fmt.Errorf("seed ScheduleWake: %w", err)
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:          "outbox-seed",
			Kind:        "turn.settled",
			Payload:     json.RawMessage(`{"seed":true}`),
			AvailableAt: now,
			CreatedAt:   now,
		}); err != nil {
			return fmt.Errorf("seed EnqueueOutbox: %w", err)
		}
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             "event-seed",
			ConversationID: "c1",
			Kind:           "turn.started",
			Payload:        json.RawMessage(`{"seed":true}`),
			CreatedAt:      now,
		}); err != nil {
			return fmt.Errorf("seed AppendEvent: %w", err)
		}
		if err := tx.RecordUsage(ctx, nori.UsageRecord{
			ID:            "usage-seed",
			Scope:         nori.ScopeOuter,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			InputTokens:   10,
			OutputTokens:  5,
			CostKnown:     true,
			RequestStatus: "ok",
			CreatedAt:     now,
		}); err != nil {
			return fmt.Errorf("seed RecordUsage: %w", err)
		}
		if _, err := tx.ReserveQuota(ctx, nori.QuotaRequest{
			NamespaceID:    seedScope.NamespaceID,
			AgentID:        seedScope.AgentID,
			WindowBucket:   "2026-06-15",
			ReservationID:  "res-seed",
			EstimatedUSD:   0.05,
			MaxUSD:         1.00,
			EstimatedCalls: 1,
			MaxCalls:       10,
		}, now); err != nil {
			return fmt.Errorf("seed ReserveQuota: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seeding tenant tables failed: %v", err)
	}

	tables := []string{
		"nori_records",
		"nori_wakes",
		"nori_task_leases",
		"nori_outbox",
		"nori_events",
		"nori_usage",
		"nori_quota_buckets",
		"nori_quota_reservations",
	}

	// 3. Direct SQL without setting app.current_namespace or app.current_agent must fail loudly on every table.
	for _, table := range tables {
		t.Run("UnsetNamespaceAndAgent/"+table, func(t *testing.T) {
			var count int64
			err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count)
			if err == nil {
				t.Fatalf("expected RLS failure querying %s without app.current_namespace/app.current_agent, got count=%d", table, count)
			}
		})
	}

	// 4. Direct SQL with ONLY app.current_namespace set (missing app.current_agent) must fail loudly on every table.
	for _, table := range tables {
		t.Run("NamespaceOnlyMissingAgent/"+table, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()

			if _, err := tx.Exec(ctx, `SELECT set_config('app.current_namespace', $1, true)`, seedScope.NamespaceID); err != nil {
				t.Fatalf("set_config namespace: %v", err)
			}

			var count int64
			err = tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count)
			if err == nil {
				t.Fatalf("expected RLS failure querying %s with missing app.current_agent, got count=%d", table, count)
			}
		})
	}

	// 5. Direct SQL with ONLY app.current_agent set (missing app.current_namespace) must also fail loudly.
	for _, table := range tables {
		t.Run("AgentOnlyMissingNamespace/"+table, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()

			if _, err := tx.Exec(ctx, `SELECT set_config('app.current_agent', $1, true)`, seedScope.AgentID); err != nil {
				t.Fatalf("set_config agent: %v", err)
			}

			var count int64
			err = tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count)
			if err == nil {
				t.Fatalf("expected RLS failure querying %s with missing app.current_namespace, got count=%d", table, count)
			}
		})
	}
}

func runStoreConformanceSuite(t *testing.T, newStore func(t *testing.T) store.Store) {
	t.Run("IdentifierValidation", func(t *testing.T) {
		testIdentifierValidation(t, newStore(t))
	})
	t.Run("RecordCRUDAndAtomicity", func(t *testing.T) {
		testRecordCRUDAndAtomicity(t, newStore(t))
	})
	t.Run("FourWayRLSIsolation", func(t *testing.T) {
		testFourWayRLSIsolation(t, newStore(t))
	})
	t.Run("LeasesAndClaimDueWake", func(t *testing.T) {
		testLeasesAndClaimDueWake(t, newStore(t))
	})
	t.Run("DurableOutbox", func(t *testing.T) {
		testDurableOutbox(t, newStore(t))
	})
	t.Run("CrossProcessEventsAndSubscribe", func(t *testing.T) {
		testCrossProcessEventsAndSubscribe(t, newStore(t))
	})
	t.Run("AtomicQuotaGateAndUsage", func(t *testing.T) {
		testAtomicQuotaGateAndUsage(t, newStore(t))
	})
	t.Run("DeleteNamespace", func(t *testing.T) {
		testDeleteNamespace(t, newStore(t))
	})
}

func testIdentifierValidation(t *testing.T, st store.Store) {
	ctx := context.Background()

	badIDs := []string{
		"",
		strings.Repeat("a", nori.MaxIDLength+1),
		"a/b",
		"a:b",
		"bad id",
		"ns?query=1",
	}
	for _, bad := range badIDs {
		if nori.ValidID(bad) {
			t.Errorf("nori.ValidID(%q) = true, want false", bad)
		}
	}

	goodIDs := []string{
		"a",
		strings.Repeat("z", nori.MaxIDLength),
		"acct_123.user-456",
		"chan_01_thread_99",
	}
	for _, good := range goodIDs {
		if !nori.ValidID(good) {
			t.Errorf("nori.ValidID(%q) = false, want true", good)
		}
	}

	// Empty NamespaceID or AgentID -> ErrMissingScope
	if err := st.WithTx(ctx, nori.Scope{NamespaceID: "", AgentID: "agent_1"}, func(tx store.Tx) error { return nil }); !errors.Is(err, nori.ErrMissingScope) {
		t.Fatalf("empty NamespaceID: got err=%v, want ErrMissingScope", err)
	}
	if err := st.WithTx(ctx, nori.Scope{NamespaceID: "ns_1", AgentID: ""}, func(tx store.Tx) error { return nil }); !errors.Is(err, nori.ErrMissingScope) {
		t.Fatalf("empty AgentID: got err=%v, want ErrMissingScope", err)
	}

	// Invalid characters or >128 chars -> ErrInvalidID
	invalidScopes := []nori.Scope{
		{NamespaceID: "a/b", AgentID: "agent_1"},
		{NamespaceID: "a:b", AgentID: "agent_1"},
		{NamespaceID: strings.Repeat("x", 129), AgentID: "agent_1"},
		{NamespaceID: "ns_1", AgentID: "agent/1"},
		{NamespaceID: "ns_1", AgentID: "agent:1"},
		{NamespaceID: "ns_1", AgentID: strings.Repeat("y", 129)},
		{NamespaceID: "ns_1", AgentID: "agent_1", ConversationID: "conv/1"},
		{NamespaceID: "ns_1", AgentID: "agent_1", ActorID: "actor:1"},
		{NamespaceID: "ns_1", AgentID: "agent_1", Audience: nori.Audience("public")},
	}
	for _, sc := range invalidScopes {
		err := st.WithTx(ctx, sc, func(tx store.Tx) error { return nil })
		if !errors.Is(err, nori.ErrInvalidID) {
			t.Errorf("WithTx(%+v): got err=%v, want ErrInvalidID", sc, err)
		}
	}
}

func testRecordCRUDAndAtomicity(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	scope := nori.Scope{NamespaceID: "ns_crud", AgentID: "agent_crud", ActorID: "actor_a", Audience: nori.AudiencePrivate}

	// 1. Insert, read, and copy isolation.
	payload := json.RawMessage(`{"text":"v1"}`)
	var created store.Record
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		created, err = tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "m_key",
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: "actor_a",
			Payload:       payload,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		return err
	}); err != nil {
		t.Fatalf("PutRecord insert failed: %v", err)
	}
	if created.Revision != 1 {
		t.Fatalf("expected initial revision 1, got %d", created.Revision)
	}

	// Mutate caller's payload buffer to verify store does not alias it.
	payload[2] = 'X'

	var got store.Record
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		got, err = tx.GetRecord(ctx, store.KindCoreMemory, "m_key")
		return err
	}); err != nil {
		t.Fatalf("GetRecord failed: %v", err)
	}
	if string(got.Payload) != `{"text":"v1"}` || got.Revision != 1 {
		t.Fatalf("unexpected GetRecord result: payload=%s rev=%d", string(got.Payload), got.Revision)
	}

	// 2. CreateOnly rejects duplicate with ErrConflict.
	err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			Kind:       store.KindCoreMemory,
			Key:        "m_key",
			Visibility: nori.VisibilityAgentShared,
			Payload:    json.RawMessage(`{"text":"dup"}`),
			CreatedAt:  now,
			UpdatedAt:  now,
		}, store.PutRecordOpts{CreateOnly: true})
		return err
	})
	if !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("CreateOnly duplicate: got err=%v, want ErrConflict", err)
	}

	// 3. Optimistic CAS with ExpectedRevision.
	var updated store.Record
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		updated, err = tx.PutRecord(ctx, store.Record{
			Kind:       store.KindCoreMemory,
			Key:        "m_key",
			Visibility: nori.VisibilityAgentShared,
			Payload:    json.RawMessage(`{"text":"v2"}`),
			CreatedAt:  now,
			UpdatedAt:  now.Add(time.Minute),
		}, store.PutRecordOpts{ExpectedRevision: 1})
		return err
	}); err != nil {
		t.Fatalf("CAS update with matching revision failed: %v", err)
	}
	if updated.Revision != 2 {
		t.Fatalf("expected revision 2, got %d", updated.Revision)
	}

	// Stale revision fails with ErrConflict.
	err = st.WithTx(ctx, scope, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			Kind:       store.KindCoreMemory,
			Key:        "m_key",
			Visibility: nori.VisibilityAgentShared,
			Payload:    json.RawMessage(`{"text":"stale"}`),
			CreatedAt:  now,
			UpdatedAt:  now.Add(2 * time.Minute),
		}, store.PutRecordOpts{ExpectedRevision: 1})
		return err
	})
	if !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("stale CAS update: got err=%v, want ErrConflict", err)
	}

	// 4. Deterministic ascending key order, prefix, AfterKey, and Limit.
	for _, k := range []string{"z_key", "a_key", "b_key", "pref_2", "pref_1"} {
		if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
			_, err := tx.PutRecord(ctx, store.Record{
				Kind:       store.KindCoreMemory,
				Key:        k,
				Visibility: nori.VisibilityAgentShared,
				Payload:    json.RawMessage(`{"k":"` + k + `"}`),
				CreatedAt:  now,
				UpdatedAt:  now,
			}, store.PutRecordOpts{CreateOnly: true})
			return err
		}); err != nil {
			t.Fatalf("PutRecord(%s) failed: %v", k, err)
		}
	}

	var listed []store.Record
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		listed, err = tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		return err
	}); err != nil {
		t.Fatalf("ListRecords failed: %v", err)
	}
	wantKeys := []string{"a_key", "b_key", "m_key", "pref_1", "pref_2", "z_key"}
	if len(listed) != len(wantKeys) {
		t.Fatalf("ListRecords len=%d, want %d", len(listed), len(wantKeys))
	}
	for i, wk := range wantKeys {
		if listed[i].Key != wk {
			t.Fatalf("ListRecords[%d].Key=%q, want %q", i, listed[i].Key, wk)
		}
	}

	var prefListed []store.Record
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		prefListed, err = tx.ListRecords(ctx, store.ListRecordsOpts{
			Kind:      store.KindCoreMemory,
			KeyPrefix: "pref_",
			AfterKey:  "pref_1",
			Limit:     5,
		})
		return err
	}); err != nil {
		t.Fatalf("ListRecords filtered failed: %v", err)
	}
	if len(prefListed) != 1 || prefListed[0].Key != "pref_2" {
		t.Fatalf("filtered ListRecords = %+v, want [pref_2]", prefListed)
	}

	// Empty kind or key on GetRecord / DeleteRecord must return ErrInvalidID.
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, "", "m_key"); !errors.Is(err, nori.ErrInvalidID) {
			return fmt.Errorf("GetRecord empty kind: got err=%v, want ErrInvalidID", err)
		}
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, ""); !errors.Is(err, nori.ErrInvalidID) {
			return fmt.Errorf("GetRecord empty key: got err=%v, want ErrInvalidID", err)
		}
		if err := tx.DeleteRecord(ctx, store.KindCoreMemory, "", 0); !errors.Is(err, nori.ErrInvalidID) {
			return fmt.Errorf("DeleteRecord empty key: got err=%v, want ErrInvalidID", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("empty kind/key validation failed: %v", err)
	}

	// 5. DeleteRecord with stale vs matching expectedRevision.
	err = st.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.DeleteRecord(ctx, store.KindCoreMemory, "m_key", 1)
	})
	if !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("DeleteRecord stale rev: got err=%v, want ErrConflict", err)
	}
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		return tx.DeleteRecord(ctx, store.KindCoreMemory, "m_key", 2)
	}); err != nil {
		t.Fatalf("DeleteRecord matching rev failed: %v", err)
	}
	err = st.WithTx(ctx, scope, func(tx store.Tx) error {
		_, err := tx.GetRecord(ctx, store.KindCoreMemory, "m_key")
		return err
	})
	if !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("GetRecord after delete: got err=%v, want ErrNotFound", err)
	}

	// 6. Transaction rollback atomicity on error.
	sentinelErr := errors.New("intentional rollback")
	err = st.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:       store.KindCoreMemory,
			Key:        "rollback_key",
			Visibility: nori.VisibilityAgentShared,
			Payload:    json.RawMessage(`{"rolled":true}`),
			CreatedAt:  now,
			UpdatedAt:  now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		if err := tx.ScheduleWake(ctx, nori.ConversationLane("rb"), now, now, "rb"); err != nil {
			return err
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:          "outbox-rb",
			Kind:        "turn.settled",
			Payload:     json.RawMessage(`{"rb":true}`),
			AvailableAt: now,
			CreatedAt:   now,
		}); err != nil {
			return err
		}
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             "event-rb",
			ConversationID: "rb",
			Kind:           "turn.completed",
			Payload:        json.RawMessage(`{"rb":true}`),
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		return sentinelErr
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("expected sentinel rollback error, got %v", err)
	}

	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "rollback_key"); !errors.Is(err, nori.ErrNotFound) {
			return fmt.Errorf("rolled-back record persisted: err=%v", err)
		}
		wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour))
		if err != nil {
			return err
		}
		if len(wakes) != 0 {
			return fmt.Errorf("rolled-back wake persisted: %+v", wakes)
		}
		outbox, err := tx.ListOutbox(ctx, true)
		if err != nil {
			return err
		}
		if len(outbox) != 0 {
			return fmt.Errorf("rolled-back outbox persisted: %+v", outbox)
		}
		evts, err := tx.ListEventsSince(ctx, "rb", 0, 10)
		if err != nil {
			return err
		}
		if len(evts) != 0 {
			return fmt.Errorf("rolled-back event persisted: %+v", evts)
		}
		return nil
	}); err != nil {
		t.Fatalf("rollback verification failed: %v", err)
	}
}

func testFourWayRLSIsolation(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC)

	nsA_agentA_alice := nori.Scope{NamespaceID: "ns_a", AgentID: "agent_a", ActorID: "actor_alice", Audience: nori.AudiencePrivate}
	nsA_agentA_bob := nori.Scope{NamespaceID: "ns_a", AgentID: "agent_a", ActorID: "actor_bob", Audience: nori.AudiencePrivate}
	nsA_agentA_aliceShared := nori.Scope{NamespaceID: "ns_a", AgentID: "agent_a", ActorID: "actor_alice", Audience: nori.AudienceShared}
	nsA_agentA_noActor := nori.Scope{NamespaceID: "ns_a", AgentID: "agent_a", ActorID: "", Audience: nori.AudiencePrivate}
	nsA_agentA_admin := nori.Scope{NamespaceID: "ns_a", AgentID: "agent_a", ActorID: "actor_admin", Audience: nori.AudiencePrivate, IsAdmin: true}
	nsA_agentB := nori.Scope{NamespaceID: "ns_a", AgentID: "agent_b", ActorID: "actor_alice", Audience: nori.AudiencePrivate}
	nsB_agentA := nori.Scope{NamespaceID: "ns_b", AgentID: "agent_a", ActorID: "actor_alice", Audience: nori.AudiencePrivate}

	// Seed nsB/agentA across ALL resource types.
	var nsBLease nori.Lease
	if err := st.WithTx(ctx, nsB_agentA, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "nsb_secret",
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: "actor_alice",
			Payload:       json.RawMessage(`{"owner":"ns_b"}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		var err error
		nsBLease, err = tx.AcquireLease(ctx, nori.ConversationLane("c_nsb"), "w-b", now, time.Minute)
		if err != nil {
			return err
		}
		if err := tx.ScheduleWake(ctx, nori.ConversationLane("c_nsb"), now, now, "nsb"); err != nil {
			return err
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:          "outbox-nsb",
			Kind:        "turn.settled",
			Payload:     json.RawMessage(`{"ns":"b"}`),
			AvailableAt: now,
			CreatedAt:   now,
		}); err != nil {
			return err
		}
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             "evt-nsb",
			ConversationID: "c_nsb",
			Kind:           "turn.completed",
			Payload:        json.RawMessage(`{"ns":"b"}`),
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		if err := tx.RecordUsage(ctx, nori.UsageRecord{
			ID:            "usage-nsb",
			Scope:         nori.ScopeOuter,
			Provider:      "openai",
			Model:         "gpt-4o",
			BillingSource: nori.BillingPlatform,
			InputTokens:   500,
			OutputTokens:  100,
			CostUSD:       0.25,
			CostKnown:     true,
			RequestStatus: "ok",
			CreatedAt:     now,
		}); err != nil {
			return err
		}
		if _, err := tx.ReserveQuota(ctx, nori.QuotaRequest{
			NamespaceID:    nsB_agentA.NamespaceID,
			AgentID:        nsB_agentA.AgentID,
			WindowBucket:   "2026-06-15",
			ReservationID:  "res-nsb",
			EstimatedUSD:   0.50,
			MaxUSD:         1.00,
			EstimatedCalls: 1,
			MaxCalls:       5,
		}, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed nsB failed: %v", err)
	}

	// Seed nsA/agentB across ALL resource types.
	var agentBLease nori.Lease
	if err := st.WithTx(ctx, nsA_agentB, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "agentb_rec",
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: "actor_alice",
			Payload:       json.RawMessage(`{"owner":"agent_b"}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		var err error
		agentBLease, err = tx.AcquireLease(ctx, nori.ConversationLane("c_agentb"), "w-ab", now, time.Minute)
		if err != nil {
			return err
		}
		if err := tx.ScheduleWake(ctx, nori.ConversationLane("c_agentb"), now, now, "agentb"); err != nil {
			return err
		}
		if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
			ID:          "outbox-agentb",
			Kind:        "turn.settled",
			Payload:     json.RawMessage(`{"agent":"b"}`),
			AvailableAt: now,
			CreatedAt:   now,
		}); err != nil {
			return err
		}
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             "evt-agentb",
			ConversationID: "c_agentb",
			Kind:           "turn.completed",
			Payload:        json.RawMessage(`{"agent":"b"}`),
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		if err := tx.RecordUsage(ctx, nori.UsageRecord{
			ID:            "usage-agentb",
			Scope:         nori.ScopeOuter,
			Provider:      "openai",
			Model:         "gpt-4o",
			BillingSource: nori.BillingPlatform,
			InputTokens:   200,
			OutputTokens:  50,
			CostUSD:       0.10,
			CostKnown:     true,
			RequestStatus: "ok",
			CreatedAt:     now,
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed nsA/agentB failed: %v", err)
	}

	// 1 & 2. Cross-namespace AND Cross-agent isolation check from nsA/agentA.
	if err := st.WithTx(ctx, nsA_agentA_alice, func(tx store.Tx) error {
		// Cannot read nsB or agentB records.
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "nsb_secret"); !errors.Is(err, nori.ErrNotFound) {
			return fmt.Errorf("nsA read nsB record: got err=%v, want ErrNotFound", err)
		}
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "agentb_rec"); !errors.Is(err, nori.ErrNotFound) {
			return fmt.Errorf("agentA read agentB record: got err=%v, want ErrNotFound", err)
		}
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{})
		if err != nil {
			return err
		}
		if len(recs) != 0 {
			return fmt.Errorf("nsA/agentA ListRecords saw foreign records: %+v", recs)
		}

		// Cannot see or mutate nsB or agentB leases.
		leases, err := tx.ListActiveLeases(ctx, now)
		if err != nil {
			return err
		}
		if len(leases) != 0 {
			return fmt.Errorf("nsA/agentA saw foreign leases: %+v", leases)
		}
		if _, err := tx.VerifyLease(ctx, nsBLease.LaneKey, nsBLease.Token, now); !errors.Is(err, nori.ErrLeaseLost) {
			return fmt.Errorf("nsA verified nsB lease: err=%v", err)
		}
		if _, err := tx.VerifyLease(ctx, agentBLease.LaneKey, agentBLease.Token, now); !errors.Is(err, nori.ErrLeaseLost) {
			return fmt.Errorf("agentA verified agentB lease: err=%v", err)
		}

		// Cannot see nsB or agentB wakes.
		wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour))
		if err != nil {
			return err
		}
		if len(wakes) != 0 {
			return fmt.Errorf("nsA/agentA saw foreign wakes: %+v", wakes)
		}

		// Cannot see nsB or agentB outbox.
		outbox, err := tx.ListOutbox(ctx, true)
		if err != nil {
			return err
		}
		if len(outbox) != 0 {
			return fmt.Errorf("nsA/agentA saw foreign outbox: %+v", outbox)
		}

		// Cannot see nsB or agentB events.
		evts, err := tx.ListEventsSince(ctx, "", 0, 50)
		if err != nil {
			return err
		}
		if len(evts) != 0 {
			return fmt.Errorf("nsA/agentA saw foreign events: %+v", evts)
		}

		// Cannot see nsB or agentB usage.
		usageRows, err := tx.ListUsage(ctx, now.Add(-time.Hour), 50)
		if err != nil {
			return err
		}
		if len(usageRows) != 0 {
			return fmt.Errorf("nsA/agentA saw foreign usage rows: %+v", usageRows)
		}
		sum, err := tx.SummarizeUsage(ctx, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if sum.TotalCalls != 0 || sum.PlatformUSD != 0 {
			return fmt.Errorf("nsA/agentA SummarizeUsage leaked foreign usage: %+v", sum)
		}

		// Cannot see nsB quota bucket.
		qb, err := tx.GetQuotaBucket(ctx, "2026-06-15")
		if err != nil && !errors.Is(err, nori.ErrNotFound) {
			return err
		}
		if qb.ReservedUSD != 0 || qb.CallCount != 0 {
			return fmt.Errorf("nsA saw nsB quota bucket: %+v", qb)
		}
		return nil
	}); err != nil {
		t.Fatalf("cross-namespace/cross-agent isolation check failed: %v", err)
	}

	// Verify attempting to mutate/delete foreign records, leases, wakes, or outbox from nsA/agentA does not affect nsB or agentB.
	_ = st.WithTx(ctx, nsA_agentA_alice, func(tx store.Tx) error {
		_ = tx.DeleteRecord(ctx, store.KindCoreMemory, "nsb_secret", 0)
		_ = tx.DeleteRecord(ctx, store.KindCoreMemory, "agentb_rec", 0)
		_ = tx.ReleaseLease(ctx, nsBLease.LaneKey, nsBLease.Token)
		_ = tx.ReleaseLease(ctx, agentBLease.LaneKey, agentBLease.Token)
		_ = tx.ClearWake(ctx, nsBLease.LaneKey)
		_ = tx.ClearWake(ctx, agentBLease.LaneKey)
		_ = tx.MarkOutboxDelivered(ctx, "outbox-nsb", now)
		_ = tx.MarkOutboxDelivered(ctx, "outbox-agentb", now)
		return nil
	})
	if err := st.WithTx(ctx, nsB_agentA, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "nsb_secret"); err != nil {
			return fmt.Errorf("nsB record missing: %w", err)
		}
		if _, err := tx.VerifyLease(ctx, nsBLease.LaneKey, nsBLease.Token, now); err != nil {
			return fmt.Errorf("nsB lease lost: %w", err)
		}
		if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 1 {
			return fmt.Errorf("nsB wake affected: len=%d err=%v", len(wakes), err)
		}
		if ob, err := tx.ListOutbox(ctx, false); err != nil || len(ob) != 1 {
			return fmt.Errorf("nsB outbox affected: len=%d err=%v", len(ob), err)
		}
		return nil
	}); err != nil {
		t.Fatalf("nsB state was unexpectedly affected: %v", err)
	}
	if err := st.WithTx(ctx, nsA_agentB, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "agentb_rec"); err != nil {
			return fmt.Errorf("agentB record missing: %w", err)
		}
		if _, err := tx.VerifyLease(ctx, agentBLease.LaneKey, agentBLease.Token, now); err != nil {
			return fmt.Errorf("agentB lease lost: %w", err)
		}
		if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 1 {
			return fmt.Errorf("agentB wake affected: len=%d err=%v", len(wakes), err)
		}
		if ob, err := tx.ListOutbox(ctx, false); err != nil || len(ob) != 1 {
			return fmt.Errorf("agentB outbox affected: len=%d err=%v", len(ob), err)
		}
		return nil
	}); err != nil {
		t.Fatalf("agentB state was unexpectedly affected: %v", err)
	}

	// 3. Cross-actor & audience visibility inside (nsA, agentA).
	if err := st.WithTx(ctx, nsA_agentA_alice, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "alice_private",
			Visibility:    nori.VisibilityActorPrivate,
			SourceActorID: "actor_alice",
			Payload:       json.RawMessage(`{"fact":"alice secret"}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "team_shared",
			Visibility:    nori.VisibilityAgentShared,
			SourceActorID: "actor_alice",
			Payload:       json.RawMessage(`{"fact":"shared fact"}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("alice PutRecord failed: %v", err)
	}

	// Visible to alice in private audience.
	if err := st.WithTx(ctx, nsA_agentA_alice, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private"); err != nil {
			return fmt.Errorf("alice private get alice_private: %w", err)
		}
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "team_shared"); err != nil {
			return fmt.Errorf("alice private get team_shared: %w", err)
		}
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		if len(recs) != 2 {
			return fmt.Errorf("alice private list len=%d, want 2", len(recs))
		}
		return nil
	}); err != nil {
		t.Fatalf("alice private visibility failed: %v", err)
	}

	// Invisible to bob in private audience, while agent_shared IS visible.
	if err := st.WithTx(ctx, nsA_agentA_bob, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private"); !errors.Is(err, nori.ErrNotFound) {
			return fmt.Errorf("bob read alice_private: err=%v, want ErrNotFound", err)
		}
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "team_shared"); err != nil {
			return fmt.Errorf("bob read team_shared: %w", err)
		}
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		if len(recs) != 1 || recs[0].Key != "team_shared" {
			return fmt.Errorf("bob list saw %+v, want only [team_shared]", recs)
		}
		return nil
	}); err != nil {
		t.Fatalf("bob visibility check failed: %v", err)
	}

	// Invisible to alice herself in shared audience, while agent_shared IS visible.
	if err := st.WithTx(ctx, nsA_agentA_aliceShared, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private"); !errors.Is(err, nori.ErrNotFound) {
			return fmt.Errorf("alice shared read alice_private: err=%v, want ErrNotFound", err)
		}
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "team_shared"); err != nil {
			return fmt.Errorf("alice shared read team_shared: %w", err)
		}
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		if len(recs) != 1 || recs[0].Key != "team_shared" {
			return fmt.Errorf("alice shared list saw %+v, want only [team_shared]", recs)
		}
		return nil
	}); err != nil {
		t.Fatalf("alice shared visibility check failed: %v", err)
	}

	// Invisible when ActorID == "", while agent_shared IS visible.
	if err := st.WithTx(ctx, nsA_agentA_noActor, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private"); !errors.Is(err, nori.ErrNotFound) {
			return fmt.Errorf("empty actor read alice_private: err=%v, want ErrNotFound", err)
		}
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "team_shared"); err != nil {
			return fmt.Errorf("empty actor read team_shared: %w", err)
		}
		recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{Kind: store.KindCoreMemory})
		if err != nil {
			return err
		}
		if len(recs) != 1 || recs[0].Key != "team_shared" {
			return fmt.Errorf("empty actor list saw %+v, want only [team_shared]", recs)
		}
		return nil
	}); err != nil {
		t.Fatalf("empty actor visibility check failed: %v", err)
	}

	// Unauthorized write by bob for alice's actor_private record must be rejected.
	err := st.WithTx(ctx, nsA_agentA_bob, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "forged_alice_private",
			Visibility:    nori.VisibilityActorPrivate,
			SourceActorID: "actor_alice",
			Payload:       json.RawMessage(`{"forged":true}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{CreateOnly: true})
		return err
	})
	if err == nil {
		t.Fatalf("expected bob writing actor_private record owned by actor_alice to be rejected")
	}

	// Unauthorized CAS overwrite by bob on alice's unreadable private record must return ErrConflict.
	err = st.WithTx(ctx, nsA_agentA_bob, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "alice_private",
			Visibility:    nori.VisibilityActorPrivate,
			SourceActorID: "actor_bob",
			Payload:       json.RawMessage(`{"tampered":true}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{ExpectedRevision: 1})
		return err
	})
	if !errors.Is(err, nori.ErrConflict) {
		t.Fatalf("bob CAS overwrite on unreadable alice_private: got err=%v, want ErrConflict", err)
	}

	// Unauthorized overwrite/delete by bob of alice's existing private record must fail/no-op.
	err = st.WithTx(ctx, nsA_agentA_bob, func(tx store.Tx) error {
		_, err := tx.PutRecord(ctx, store.Record{
			Kind:          store.KindCoreMemory,
			Key:           "alice_private",
			Visibility:    nori.VisibilityActorPrivate,
			SourceActorID: "actor_alice",
			Payload:       json.RawMessage(`{"tampered":true}`),
			CreatedAt:     now,
			UpdatedAt:     now,
		}, store.PutRecordOpts{})
		return err
	})
	if err == nil {
		t.Fatalf("expected bob overwriting alice_private to be rejected")
	}
	_ = st.WithTx(ctx, nsA_agentA_bob, func(tx store.Tx) error {
		_ = tx.DeleteRecord(ctx, store.KindCoreMemory, "alice_private", 0)
		return nil
	})
	// Confirm alice's record is still untouched.
	if err := st.WithTx(ctx, nsA_agentA_alice, func(tx store.Tx) error {
		rec, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private")
		if err != nil {
			return err
		}
		if string(rec.Payload) != `{"fact":"alice secret"}` {
			return fmt.Errorf("alice_private tampered: %s", string(rec.Payload))
		}
		return nil
	}); err != nil {
		t.Fatalf("alice_private integrity check failed: %v", err)
	}

	// Admin (IsAdmin: true) CAN read and forget/delete alice's actor_private record.
	if err := st.WithTx(ctx, nsA_agentA_admin, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private"); err != nil {
			return fmt.Errorf("admin get alice_private failed: %w", err)
		}
		return tx.DeleteRecord(ctx, store.KindCoreMemory, "alice_private", 0)
	}); err != nil {
		t.Fatalf("admin cleanup of alice_private failed: %v", err)
	}
	err = st.WithTx(ctx, nsA_agentA_alice, func(tx store.Tx) error {
		_, err := tx.GetRecord(ctx, store.KindCoreMemory, "alice_private")
		return err
	})
	if !errors.Is(err, nori.ErrNotFound) {
		t.Fatalf("expected alice_private deleted by admin, got err=%v", err)
	}
}

func testLeasesAndClaimDueWake(t *testing.T, st store.Store) {
	ctx := context.Background()
	// Use a virtual timestamp far in the future (year 2035) to prove wall-clock now() is NEVER used.
	vNow := time.Date(2035, 1, 15, 8, 0, 0, 0, time.UTC)

	scopeA := nori.Scope{NamespaceID: "ns_lease_a", AgentID: "agent_1"}
	scopeB := nori.Scope{NamespaceID: "ns_lease_b", AgentID: "agent_2"}

	// 1. Concurrent per-conversation leases + independent consolidate lane on same (ns, agent).
	var leaseC1, leaseC2, leaseCons nori.Lease
	if err := st.WithTx(ctx, scopeA, func(tx store.Tx) error {
		var err error
		leaseC1, err = tx.AcquireLease(ctx, nori.ConversationLane("c1"), "w1", vNow, 30*time.Second)
		if err != nil {
			return fmt.Errorf("acquire c1: %w", err)
		}
		leaseC2, err = tx.AcquireLease(ctx, nori.ConversationLane("c2"), "w2", vNow, 30*time.Second)
		if err != nil {
			return fmt.Errorf("acquire c2 concurrently: %w", err)
		}
		leaseCons, err = tx.AcquireLease(ctx, nori.ConsolidateLane(), "w3", vNow, 30*time.Second)
		if err != nil {
			return fmt.Errorf("acquire consolidate concurrently: %w", err)
		}
		// Second acquirer on conv:c1 must get ErrLeaseHeld.
		if _, err := tx.AcquireLease(ctx, nori.ConversationLane("c1"), "w4", vNow.Add(5*time.Second), 30*time.Second); !errors.Is(err, nori.ErrLeaseHeld) {
			return fmt.Errorf("duplicate acquire c1: got err=%v, want ErrLeaseHeld", err)
		}
		active, err := tx.ListActiveLeases(ctx, vNow.Add(5*time.Second))
		if err != nil {
			return err
		}
		if len(active) != 3 {
			return fmt.Errorf("active leases = %d, want 3", len(active))
		}
		return nil
	}); err != nil {
		t.Fatalf("concurrent lease acquisition failed: %v", err)
	}

	// VerifyLease, RenewLease (wrong token -> ErrLeaseLost), ReleaseLease.
	if err := st.WithTx(ctx, scopeA, func(tx store.Tx) error {
		if _, err := tx.VerifyLease(ctx, leaseC1.LaneKey, leaseC1.Token, vNow.Add(10*time.Second)); err != nil {
			return fmt.Errorf("VerifyLease valid: %w", err)
		}
		if _, err := tx.VerifyLease(ctx, leaseC1.LaneKey, "wrong-token", vNow.Add(10*time.Second)); !errors.Is(err, nori.ErrLeaseLost) {
			return fmt.Errorf("VerifyLease wrong token: got err=%v, want ErrLeaseLost", err)
		}
		if _, err := tx.RenewLease(ctx, leaseC1.LaneKey, "wrong-token", vNow.Add(10*time.Second), 30*time.Second); !errors.Is(err, nori.ErrLeaseLost) {
			return fmt.Errorf("RenewLease wrong token: got err=%v, want ErrLeaseLost", err)
		}
		if err := tx.ReleaseLease(ctx, leaseC2.LaneKey, leaseC2.Token); err != nil {
			return fmt.Errorf("ReleaseLease c2: %w", err)
		}
		if err := tx.ReleaseLease(ctx, leaseCons.LaneKey, leaseCons.Token); err != nil {
			return fmt.Errorf("ReleaseLease cons: %w", err)
		}
		if err := tx.ReleaseLease(ctx, leaseC1.LaneKey, leaseC1.Token); err != nil {
			return fmt.Errorf("ReleaseLease c1: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("lease lifecycle checks failed: %v", err)
	}

	// 2. ClaimDueWake across multiple namespaces using injected virtual `now` (far from wall clock).
	dueA := vNow.Add(10 * time.Second)
	dueB := vNow.Add(20 * time.Second)

	if err := st.WithTx(ctx, scopeA, func(tx store.Tx) error {
		return tx.ScheduleWake(ctx, nori.ConversationLane("c_wake_a"), dueA, vNow, "input")
	}); err != nil {
		t.Fatalf("schedule wake A: %v", err)
	}
	if err := st.WithTx(ctx, scopeB, func(tx store.Tx) error {
		return tx.ScheduleWake(ctx, nori.ConversationLane("c_wake_b"), dueB, vNow, "input")
	}); err != nil {
		t.Fatalf("schedule wake B: %v", err)
	}

	// Before either wake is due -> claimed == false.
	if _, ok, err := st.ClaimDueWake(ctx, vNow.Add(5*time.Second), "worker-1", 30*time.Second); err != nil || ok {
		t.Fatalf("ClaimDueWake before dueAt: ok=%v err=%v, want ok=false err=nil", ok, err)
	}

	// At dueA -> claims nsA wake.
	claimA, ok, err := st.ClaimDueWake(ctx, dueA, "worker-1", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimDueWake at dueA: ok=%v err=%v", ok, err)
	}
	if claimA.NamespaceID != scopeA.NamespaceID || claimA.AgentID != scopeA.AgentID || claimA.LaneKey != nori.ConversationLane("c_wake_a") || claimA.LeaseToken == "" {
		t.Fatalf("unexpected claimA: %+v", claimA)
	}

	// Immediately calling ClaimDueWake again at dueA must NOT double-claim nsA!
	if _, ok, err := st.ClaimDueWake(ctx, dueA, "worker-2", 30*time.Second); err != nil || ok {
		t.Fatalf("double-claim check at dueA: ok=%v err=%v, want ok=false", ok, err)
	}

	// At dueB -> claims nsB wake (nsA still leased until dueA+30s).
	claimB, ok, err := st.ClaimDueWake(ctx, dueB, "worker-2", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimDueWake at dueB: ok=%v err=%v", ok, err)
	}
	if claimB.NamespaceID != scopeB.NamespaceID || claimB.AgentID != scopeB.AgentID || claimB.LaneKey != nori.ConversationLane("c_wake_b") || claimB.LeaseToken == "" {
		t.Fatalf("unexpected claimB: %+v", claimB)
	}

	// RenewLease on claimA extends both lease expiration AND wake due_at!
	renewAt := dueA.Add(20 * time.Second)
	if err := st.WithTx(ctx, scopeA, func(tx store.Tx) error {
		renewed, err := tx.RenewLease(ctx, claimA.LaneKey, claimA.LeaseToken, renewAt, 30*time.Second)
		if err != nil {
			return err
		}
		wantExp := renewAt.Add(30 * time.Second)
		if !renewed.ExpiresAt.Equal(wantExp) {
			return fmt.Errorf("renewed ExpiresAt=%v, want %v", renewed.ExpiresAt, wantExp)
		}
		return nil
	}); err != nil {
		t.Fatalf("RenewLease on claimed wake failed: %v", err)
	}

	// At original expiry (dueA+30s), claimA was renewed until dueA+50s so it must NOT be reclaimable yet!
	if _, ok, err := st.ClaimDueWake(ctx, dueA.Add(35*time.Second), "worker-3", 30*time.Second); err != nil || ok {
		t.Fatalf("renewed claimA was reclaimed early: ok=%v err=%v", ok, err)
	}

	// Crash-recovery reclaim: worker-2 died without releasing claimB; once now >= dueB+30s, ClaimDueWake reclaims it!
	reclaimB, ok, err := st.ClaimDueWake(ctx, dueB.Add(30*time.Second), "worker-recovery", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("crash-recovery ClaimDueWake for B failed: ok=%v err=%v", ok, err)
	}
	if reclaimB.NamespaceID != scopeB.NamespaceID || reclaimB.LaneKey != claimB.LaneKey {
		t.Fatalf("unexpected reclaimB: %+v", reclaimB)
	}
	if reclaimB.LeaseToken == "" || reclaimB.LeaseToken == claimB.LeaseToken {
		t.Fatalf("reclaimB must issue a fresh lease token: old=%q new=%q", claimB.LeaseToken, reclaimB.LeaseToken)
	}

	// Clear both wakes and release leases; verify no further claims happen even far in the future.
	if err := st.WithTx(ctx, scopeA, func(tx store.Tx) error {
		if err := tx.ClearWake(ctx, claimA.LaneKey); err != nil {
			return err
		}
		return tx.ReleaseLease(ctx, claimA.LaneKey, claimA.LeaseToken)
	}); err != nil {
		t.Fatalf("clear A failed: %v", err)
	}
	if err := st.WithTx(ctx, scopeB, func(tx store.Tx) error {
		if err := tx.ClearWake(ctx, reclaimB.LaneKey); err != nil {
			return err
		}
		return tx.ReleaseLease(ctx, reclaimB.LaneKey, reclaimB.LeaseToken)
	}); err != nil {
		t.Fatalf("clear B failed: %v", err)
	}

	if _, ok, err := st.ClaimDueWake(ctx, vNow.Add(24*time.Hour), "worker-idle", 30*time.Second); err != nil || ok {
		t.Fatalf("expected no due wakes after ClearWake, got ok=%v err=%v", ok, err)
	}
}

func testDurableOutbox(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
	scope := nori.Scope{NamespaceID: "ns_outbox", AgentID: "agent_outbox"}

	// 1. Atomic commit with record write + idempotency on event_id.
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.PutRecord(ctx, store.Record{
			Kind:       store.KindTurn,
			Key:        "turn_1",
			Visibility: nori.VisibilityAgentShared,
			Payload:    json.RawMessage(`{"status":"completed"}`),
			CreatedAt:  now,
			UpdatedAt:  now,
		}, store.PutRecordOpts{CreateOnly: true}); err != nil {
			return err
		}
		ev := nori.OutboxEvent{
			ID:             "outbox-evt-1",
			ConversationID: "conv_1",
			TurnID:         "turn_1",
			Kind:           "turn.settled",
			Payload:        json.RawMessage(`{"turn":"turn_1"}`),
			AvailableAt:    now,
			CreatedAt:      now,
		}
		if err := tx.EnqueueOutbox(ctx, ev); err != nil {
			return err
		}
		// Duplicate enqueue with same event_id must be idempotent.
		return tx.EnqueueOutbox(ctx, ev)
	}); err != nil {
		t.Fatalf("atomic record + outbox commit failed: %v", err)
	}

	// 2. ClaimOutboxBatch increments Attempts and backs off by retryDelay.
	retryDelay := 30 * time.Second
	var batch []nori.OutboxEvent
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		batch, err = tx.ClaimOutboxBatch(ctx, now, retryDelay, 10)
		return err
	}); err != nil {
		t.Fatalf("ClaimOutboxBatch 1 failed: %v", err)
	}
	if len(batch) != 1 || batch[0].ID != "outbox-evt-1" || batch[0].Attempts != 1 {
		t.Fatalf("unexpected first claim batch: %+v", batch)
	}

	// Immediate re-claim before retryDelay returns empty.
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		b, err := tx.ClaimOutboxBatch(ctx, now.Add(15*time.Second), retryDelay, 10)
		if err != nil {
			return err
		}
		if len(b) != 0 {
			return fmt.Errorf("expected empty batch during retry backoff, got %+v", b)
		}
		return nil
	}); err != nil {
		t.Fatalf("retry backoff check failed: %v", err)
	}

	// Re-claim at now + retryDelay redelivers with Attempts == 2.
	firstDeliveredAt := now.Add(retryDelay + time.Second)
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		b, err := tx.ClaimOutboxBatch(ctx, now.Add(retryDelay), retryDelay, 10)
		if err != nil {
			return err
		}
		if len(b) != 1 || b[0].ID != "outbox-evt-1" || b[0].Attempts != 2 {
			return fmt.Errorf("unexpected second claim batch: %+v", b)
		}
		if err := tx.MarkOutboxDelivered(ctx, "outbox-evt-1", firstDeliveredAt); err != nil {
			return err
		}
		// Repeat MarkOutboxDelivered with a later timestamp must preserve firstDeliveredAt.
		return tx.MarkOutboxDelivered(ctx, "outbox-evt-1", firstDeliveredAt.Add(5*time.Minute))
	}); err != nil {
		t.Fatalf("second claim + mark delivered failed: %v", err)
	}

	// After MarkOutboxDelivered, future ClaimOutboxBatch returns empty and ListOutbox respects includeDelivered.
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		b, err := tx.ClaimOutboxBatch(ctx, now.Add(10*time.Minute), retryDelay, 10)
		if err != nil {
			return err
		}
		if len(b) != 0 {
			return fmt.Errorf("delivered outbox event was redelivered: %+v", b)
		}
		undelivered, err := tx.ListOutbox(ctx, false)
		if err != nil {
			return err
		}
		if len(undelivered) != 0 {
			return fmt.Errorf("ListOutbox(false) returned %+v, want empty", undelivered)
		}
		all, err := tx.ListOutbox(ctx, true)
		if err != nil {
			return err
		}
		if len(all) != 1 || all[0].DeliveredAt == nil {
			return fmt.Errorf("ListOutbox(true) = %+v, want 1 delivered event", all)
		}
		if !all[0].DeliveredAt.Equal(firstDeliveredAt) {
			return fmt.Errorf("MarkOutboxDelivered overwrote DeliveredAt: got %v, want %v", all[0].DeliveredAt, firstDeliveredAt)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-delivery verification failed: %v", err)
	}
}

func testCrossProcessEventsAndSubscribe(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)
	scope := nori.Scope{NamespaceID: "ns_events", AgentID: "agent_events"}

	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()

	ch, err := st.SubscribeEvents(subCtx)
	if err != nil {
		t.Fatalf("SubscribeEvents failed: %v", err)
	}

	// Rolled-back AppendEvent must NOT emit a notification.
	rollbackSentinel := errors.New("rollback event")
	_ = st.WithTx(ctx, scope, func(tx store.Tx) error {
		if _, err := tx.AppendEvent(ctx, nori.Event{
			ID:             "ev-rolled-back",
			ConversationID: "conv_rb",
			Kind:           "turn.delta",
			Payload:        json.RawMessage(`{"text":"never"}`),
			CreatedAt:      now,
		}); err != nil {
			return err
		}
		return rollbackSentinel
	})
	select {
	case n := <-ch:
		if n.ConversationID == "conv_rb" {
			t.Fatalf("received notification for rolled-back event: %+v", n)
		}
	case <-time.After(100 * time.Millisecond):
	}

	// Append events across two conversations + test idempotency on event_id.
	var e1, e1Dup, e2, e3 nori.Event
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		var err error
		e1, err = tx.AppendEvent(ctx, nori.Event{
			ID:             "ev-1",
			ConversationID: "conv_1",
			Kind:           "turn.delta",
			Payload:        json.RawMessage(`{"text":"hi"}`),
			CreatedAt:      now,
		})
		if err != nil {
			return err
		}
		e1Dup, err = tx.AppendEvent(ctx, nori.Event{
			ID:             "ev-1",
			ConversationID: "conv_1",
			Kind:           "turn.delta",
			Payload:        json.RawMessage(`{"text":"hi"}`),
			CreatedAt:      now,
		})
		if err != nil {
			return err
		}
		e2, err = tx.AppendEvent(ctx, nori.Event{
			ID:             "ev-2",
			ConversationID: "conv_2",
			Kind:           "turn.delta",
			Payload:        json.RawMessage(`{"text":"other"}`),
			CreatedAt:      now.Add(time.Second),
		})
		if err != nil {
			return err
		}
		e3, err = tx.AppendEvent(ctx, nori.Event{
			ID:             "ev-3",
			ConversationID: "conv_1",
			Kind:           "turn.completed",
			Payload:        json.RawMessage(`{"done":true}`),
			CreatedAt:      now.Add(2 * time.Second),
		})
		return err
	}); err != nil {
		t.Fatalf("AppendEvent batch failed: %v", err)
	}

	if e1.Seq < 1 || e1Dup.Seq != e1.Seq {
		t.Fatalf("idempotent AppendEvent failed: e1.Seq=%d e1Dup.Seq=%d", e1.Seq, e1Dup.Seq)
	}
	if !(e1.Seq < e2.Seq && e2.Seq < e3.Seq) {
		t.Fatalf("expected strictly monotonic Seq: e1=%d e2=%d e3=%d", e1.Seq, e2.Seq, e3.Seq)
	}

	// Wait for live SubscribeEvents wakeup notifications matching committed events.
	seenSeqs := map[int64]store.EventNotification{}
	deadline := time.After(5 * time.Second)
	for len(seenSeqs) < 3 {
		select {
		case n, ok := <-ch:
			if !ok {
				t.Fatalf("SubscribeEvents channel closed early")
			}
			if n.NamespaceID == scope.NamespaceID && n.AgentID == scope.AgentID {
				seenSeqs[n.Seq] = n
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SubscribeEvents notifications; got %d/3: %+v", len(seenSeqs), seenSeqs)
		}
	}
	if seenSeqs[e1.Seq].ConversationID != "conv_1" || seenSeqs[e2.Seq].ConversationID != "conv_2" || seenSeqs[e3.Seq].ConversationID != "conv_1" {
		t.Fatalf("unexpected EventNotification metadata: %+v", seenSeqs)
	}

	// ListEventsSince filtering by conversationID and afterSeq.
	if err := st.WithTx(ctx, scope, func(tx store.Tx) error {
		c1All, err := tx.ListEventsSince(ctx, "conv_1", 0, 10)
		if err != nil {
			return err
		}
		if len(c1All) != 2 || c1All[0].ID != "ev-1" || c1All[1].ID != "ev-3" {
			return fmt.Errorf("ListEventsSince(conv_1, 0) = %+v, want [ev-1, ev-3]", c1All)
		}

		c1After, err := tx.ListEventsSince(ctx, "conv_1", e1.Seq, 10)
		if err != nil {
			return err
		}
		if len(c1After) != 1 || c1After[0].ID != "ev-3" {
			return fmt.Errorf("ListEventsSince(conv_1, %d) = %+v, want [ev-3]", e1.Seq, c1After)
		}

		allAfter, err := tx.ListEventsSince(ctx, "", e1.Seq, 10)
		if err != nil {
			return err
		}
		if len(allAfter) != 2 || allAfter[0].ID != "ev-2" || allAfter[1].ID != "ev-3" {
			return fmt.Errorf("ListEventsSince('', %d) = %+v, want [ev-2, ev-3]", e1.Seq, allAfter)
		}
		return nil
	}); err != nil {
		t.Fatalf("ListEventsSince failed: %v", err)
	}

	// Cancel subscription context and verify channel closes cleanly.
	subCancel()
	select {
	case _, ok := <-ch:
		for ok {
			_, ok = <-ch
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("SubscribeEvents channel did not close after ctx cancel")
	}
}

func testAtomicQuotaGateAndUsage(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 15, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	qg := usage.NewQuotaGate(st, clock)

	// Verify WindowBucket and EstimateCostUSD helpers.
	if b := usage.WindowBucket(now, 0); b != "2026-06-15" {
		t.Fatalf("WindowBucket(24h) = %q, want 2026-06-15", b)
	}
	if b := usage.WindowBucket(now, time.Hour); b != "2026-06-15T15" {
		t.Fatalf("WindowBucket(1h) = %q, want 2026-06-15T15", b)
	}
	if cost, known := usage.EstimateCostUSD("local", "inkling-2-mini:latest", 1000, 500, 0, 0); !known || cost != 0 {
		t.Fatalf("EstimateCostUSD(local inkling) = (%v, %v), want (0, true)", cost, known)
	}
	if cost, known := usage.EstimateCostUSD("unknown-prov", "unknown-model-xyz", 1000, 500, 0, 0); known || cost != 0 {
		t.Fatalf("EstimateCostUSD(unknown) = (%v, %v), want (0, false)", cost, known)
	}

	// 1. 20 concurrent goroutines racing against tight MaxUSD (0.50) and MaxCalls (5) ceiling.
	const goroutines = 20
	const maxCalls = 5
	const maxUSD = 0.50
	const perCallUSD = 0.10

	bucket := "2026-06-15-race"
	var succeeded atomic.Int64
	var quotaDenied atomic.Int64
	var otherErrs atomic.Int64

	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			// Spread across two agents in the same namespace to verify namespace-wide atomic ceiling.
			agentID := "agent_q1"
			if idx%2 == 1 {
				agentID = "agent_q2"
			}
			_, err := qg.Reserve(ctx, nori.QuotaRequest{
				NamespaceID:    "ns_quota_race",
				AgentID:        agentID,
				WindowBucket:   bucket,
				ReservationID:  fmt.Sprintf("race-res-%d", idx),
				EstimatedUSD:   perCallUSD,
				MaxUSD:         maxUSD,
				EstimatedCalls: 1,
				MaxCalls:       maxCalls,
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, nori.ErrQuotaExceeded):
				quotaDenied.Add(1)
			default:
				otherErrs.Add(1)
				t.Errorf("goroutine %d unexpected error: %v", idx, err)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()

	if otherErrs.Load() != 0 {
		t.Fatalf("had %d unexpected errors during concurrent QuotaGate.Reserve", otherErrs.Load())
	}
	if succeeded.Load() > maxCalls || succeeded.Load() != maxCalls {
		t.Fatalf("concurrent Reserve succeeded=%d, denied=%d; want succeeded=%d denied=%d",
			succeeded.Load(), quotaDenied.Load(), maxCalls, goroutines-maxCalls)
	}
	if quotaDenied.Load() != goroutines-maxCalls {
		t.Fatalf("concurrent Reserve denied=%d, want %d", quotaDenied.Load(), goroutines-maxCalls)
	}

	// Check bucket counters never exceeded ceiling.
	var bucketState store.QuotaBucketState
	if err := st.WithTx(ctx, nori.Scope{NamespaceID: "ns_quota_race", AgentID: "agent_q1"}, func(tx store.Tx) error {
		var err error
		bucketState, err = tx.GetQuotaBucket(ctx, bucket)
		return err
	}); err != nil {
		t.Fatalf("GetQuotaBucket failed: %v", err)
	}
	if bucketState.CallCount > maxCalls {
		t.Fatalf("bucket CallCount=%d exceeded ceiling %d", bucketState.CallCount, maxCalls)
	}
	if bucketState.ReservedUSD > maxUSD+1e-9 {
		t.Fatalf("bucket ReservedUSD=%.6f exceeded ceiling %.6f", bucketState.ReservedUSD, maxUSD)
	}

	// 2. Idempotent ReservationID & Settle releasing unused headroom.
	scopeSettle := nori.Scope{NamespaceID: "ns_quota_settle", AgentID: "agent_s1"}
	settleBucket := "2026-06-15-settle"

	res1, err := qg.Reserve(ctx, nori.QuotaRequest{
		NamespaceID:    scopeSettle.NamespaceID,
		AgentID:        scopeSettle.AgentID,
		WindowBucket:   settleBucket,
		ReservationID:  "idem-res-1",
		EstimatedUSD:   0.80,
		MaxUSD:         1.00,
		EstimatedCalls: 1,
		MaxCalls:       10,
	})
	if err != nil {
		t.Fatalf("Reserve 1 failed: %v", err)
	}
	// Repeating exact same ReservationID must be idempotent and NOT double-reserve!
	res1Dup, err := qg.Reserve(ctx, nori.QuotaRequest{
		NamespaceID:    scopeSettle.NamespaceID,
		AgentID:        scopeSettle.AgentID,
		WindowBucket:   settleBucket,
		ReservationID:  "idem-res-1",
		EstimatedUSD:   0.80,
		MaxUSD:         1.00,
		EstimatedCalls: 1,
		MaxCalls:       10,
	})
	if err != nil {
		t.Fatalf("idempotent Reserve 1 duplicate failed: %v", err)
	}
	if res1Dup.ID != res1.ID {
		t.Fatalf("idempotent reservation ID mismatch: %q vs %q", res1Dup.ID, res1.ID)
	}

	// Before settling, another 0.50 reservation exceeds 1.00 (0.80 + 0.50 = 1.30 > 1.00).
	if _, err := qg.Reserve(ctx, nori.QuotaRequest{
		NamespaceID:    scopeSettle.NamespaceID,
		AgentID:        scopeSettle.AgentID,
		WindowBucket:   settleBucket,
		ReservationID:  "res-2-too-big",
		EstimatedUSD:   0.50,
		MaxUSD:         1.00,
		EstimatedCalls: 1,
		MaxCalls:       10,
	}); !errors.Is(err, nori.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded before Settle, got %v", err)
	}

	// Settle idem-res-1 with ActualUSD = 0.10 -> releases 0.70 headroom!
	settleReq := nori.QuotaSettlement{
		ReservationID: "idem-res-1",
		NamespaceID:   scopeSettle.NamespaceID,
		AgentID:       scopeSettle.AgentID,
		WindowBucket:  settleBucket,
		ActualUSD:     0.10,
		ActualTokens:  500,
		Success:       true,
	}
	if err := qg.Settle(ctx, settleReq); err != nil {
		t.Fatalf("Settle failed: %v", err)
	}
	// Calling Settle a second time must be idempotent (must not double-add ActualUSD or go negative).
	if err := qg.Settle(ctx, settleReq); err != nil {
		t.Fatalf("idempotent Settle failed: %v", err)
	}

	// Now 0.50 reservation succeeds because 0.10 settled + 0.50 reserved = 0.60 <= 1.00!
	if _, err := qg.Reserve(ctx, nori.QuotaRequest{
		NamespaceID:    scopeSettle.NamespaceID,
		AgentID:        scopeSettle.AgentID,
		WindowBucket:   settleBucket,
		ReservationID:  "res-2-fits",
		EstimatedUSD:   0.50,
		MaxUSD:         1.00,
		EstimatedCalls: 1,
		MaxCalls:       10,
	}); err != nil {
		t.Fatalf("Reserve after Settle released headroom failed: %v", err)
	}

	// 3. RecordUsage + Summarize across platform, byok, and local.
	scopeUsage := nori.Scope{NamespaceID: "ns_usage_sum", AgentID: "agent_u1"}
	since := now.Add(-10 * time.Minute)
	records := []nori.UsageRecord{
		{
			ID:            "u-old",
			NamespaceID:   scopeUsage.NamespaceID,
			AgentID:       scopeUsage.AgentID,
			Scope:         nori.ScopeOuter,
			Provider:      "openai",
			Model:         "gpt-4o",
			BillingSource: nori.BillingPlatform,
			InputTokens:   999,
			OutputTokens:  999,
			CostUSD:       9.99,
			CostKnown:     true,
			RequestStatus: "ok",
			CreatedAt:     since.Add(-time.Hour), // excluded by since
		},
		{
			ID:               "u-platform",
			NamespaceID:      scopeUsage.NamespaceID,
			AgentID:          scopeUsage.AgentID,
			Scope:            nori.ScopeOuter,
			Provider:         "anthropic",
			Model:            "claude-sonnet-4",
			BillingSource:    nori.BillingPlatform,
			InputTokens:      100,
			OutputTokens:     50,
			CacheReadTokens:  20,
			CacheWriteTokens: 10,
			CostUSD:          0.12,
			CostKnown:        true,
			RequestStatus:    "ok",
			CreatedAt:        now,
		},
		{
			ID:               "u-byok",
			NamespaceID:      scopeUsage.NamespaceID,
			AgentID:          scopeUsage.AgentID,
			Scope:            nori.ScopeTask,
			Provider:         "openai",
			Model:            "gpt-4o",
			BillingSource:    nori.BillingBYOK,
			InputTokens:      200,
			OutputTokens:     80,
			CacheReadTokens:  40,
			CacheWriteTokens: 5,
			CostUSD:          0.35,
			CostKnown:        true,
			RequestStatus:    "ok",
			CreatedAt:        now.Add(time.Second),
		},
		{
			ID:            "u-local",
			NamespaceID:   scopeUsage.NamespaceID,
			AgentID:       scopeUsage.AgentID,
			Scope:         nori.ScopeEval,
			Provider:      "local",
			Model:         "inkling-2-mini:latest",
			BillingSource: nori.BillingLocal,
			InputTokens:   300,
			OutputTokens:  70,
			CostUSD:       0,
			CostKnown:     true,
			RequestStatus: "ok",
			CreatedAt:     now.Add(2 * time.Second),
		},
	}
	for _, r := range records {
		if err := qg.RecordUsage(ctx, r); err != nil {
			t.Fatalf("RecordUsage(%s) failed: %v", r.ID, err)
		}
	}
	// Duplicate RecordUsage with same ID must be idempotent.
	if err := qg.RecordUsage(ctx, records[1]); err != nil {
		t.Fatalf("idempotent RecordUsage failed: %v", err)
	}

	sum, err := usage.Summarize(ctx, st, scopeUsage, since)
	if err != nil {
		t.Fatalf("usage.Summarize failed: %v", err)
	}
	if sum.TotalCalls != 3 {
		t.Fatalf("TotalCalls=%d, want 3", sum.TotalCalls)
	}
	if sum.TotalInputTokens != 600 || sum.TotalOutputTokens != 200 || sum.TotalCacheReadTokens != 60 || sum.TotalCacheWriteTokens != 15 {
		t.Fatalf("unexpected token totals: %+v", sum)
	}
	if math.Abs(sum.PlatformUSD-0.12) > 1e-6 || math.Abs(sum.BYOKUSD-0.35) > 1e-6 || sum.LocalCalls != 1 {
		t.Fatalf("unexpected billing breakdown: %+v", sum)
	}
}

func testDeleteNamespace(t *testing.T, st store.Store) {
	ctx := context.Background()
	now := time.Date(2026, 6, 15, 16, 0, 0, 0, time.UTC)

	scopeA := nori.Scope{NamespaceID: "ns_del_a", AgentID: "agent_1", ActorID: "actor_a", Audience: nori.AudiencePrivate}
	scopeB := nori.Scope{NamespaceID: "ns_del_b", AgentID: "agent_1", ActorID: "actor_b", Audience: nori.AudiencePrivate}

	seed := func(sc nori.Scope, tag string) {
		if err := st.WithTx(ctx, sc, func(tx store.Tx) error {
			if _, err := tx.PutRecord(ctx, store.Record{
				Kind:          store.KindCoreMemory,
				Key:           "rec_" + tag,
				Visibility:    nori.VisibilityAgentShared,
				SourceActorID: sc.ActorID,
				Payload:       json.RawMessage(`{"tag":"` + tag + `"}`),
				CreatedAt:     now,
				UpdatedAt:     now,
			}, store.PutRecordOpts{CreateOnly: true}); err != nil {
				return err
			}
			if _, err := tx.AcquireLease(ctx, nori.ConversationLane("c_"+tag), "w-"+tag, now, time.Minute); err != nil {
				return err
			}
			if err := tx.ScheduleWake(ctx, nori.ConversationLane("c_"+tag), now, now, "del"); err != nil {
				return err
			}
			if err := tx.EnqueueOutbox(ctx, nori.OutboxEvent{
				ID:          "ob-" + tag,
				Kind:        "turn.settled",
				Payload:     json.RawMessage(`{"tag":"` + tag + `"}`),
				AvailableAt: now,
				CreatedAt:   now,
			}); err != nil {
				return err
			}
			if _, err := tx.AppendEvent(ctx, nori.Event{
				ID:             "ev-" + tag,
				ConversationID: "c_" + tag,
				Kind:           "turn.completed",
				Payload:        json.RawMessage(`{"tag":"` + tag + `"}`),
				CreatedAt:      now,
			}); err != nil {
				return err
			}
			if err := tx.RecordUsage(ctx, nori.UsageRecord{
				ID:            "us-" + tag,
				Scope:         nori.ScopeOuter,
				Provider:      "local",
				Model:         "inkling-2-mini:latest",
				BillingSource: nori.BillingLocal,
				InputTokens:   10,
				OutputTokens:  5,
				CostKnown:     true,
				RequestStatus: "ok",
				CreatedAt:     now,
			}); err != nil {
				return err
			}
			if _, err := tx.ReserveQuota(ctx, nori.QuotaRequest{
				NamespaceID:    sc.NamespaceID,
				AgentID:        sc.AgentID,
				WindowBucket:   "2026-06-15",
				ReservationID:  "qr-" + tag,
				EstimatedUSD:   0.05,
				MaxUSD:         1.00,
				EstimatedCalls: 1,
				MaxCalls:       5,
			}, now); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("seed %s failed: %v", tag, err)
		}
	}

	seed(scopeA, "a")
	seed(scopeB, "b")

	// DeleteNamespace with missing AgentID must fail with ErrMissingScope.
	if err := st.DeleteNamespace(ctx, nori.Scope{NamespaceID: scopeA.NamespaceID, IsAdmin: true}); !errors.Is(err, nori.ErrMissingScope) {
		t.Fatalf("DeleteNamespace missing AgentID: got err=%v, want ErrMissingScope", err)
	}

	// Non-admin DeleteNamespace must be rejected with ErrUnauthorized.
	if err := st.DeleteNamespace(ctx, scopeA); !errors.Is(err, nori.ErrUnauthorized) {
		t.Fatalf("non-admin DeleteNamespace: got err=%v, want ErrUnauthorized", err)
	}

	// Admin DeleteNamespace cascades across all tables for nsA.
	adminA := scopeA
	adminA.IsAdmin = true
	if err := st.DeleteNamespace(ctx, adminA); err != nil {
		t.Fatalf("admin DeleteNamespace failed: %v", err)
	}

	// Verify nsA is completely empty across all tables.
	if err := st.WithTx(ctx, scopeA, func(tx store.Tx) error {
		if recs, err := tx.ListRecords(ctx, store.ListRecordsOpts{}); err != nil || len(recs) != 0 {
			return fmt.Errorf("nsA records remain: len=%d err=%v", len(recs), err)
		}
		if leases, err := tx.ListActiveLeases(ctx, now); err != nil || len(leases) != 0 {
			return fmt.Errorf("nsA leases remain: len=%d err=%v", len(leases), err)
		}
		if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 0 {
			return fmt.Errorf("nsA wakes remain: len=%d err=%v", len(wakes), err)
		}
		if ob, err := tx.ListOutbox(ctx, true); err != nil || len(ob) != 0 {
			return fmt.Errorf("nsA outbox remains: len=%d err=%v", len(ob), err)
		}
		if evs, err := tx.ListEventsSince(ctx, "", 0, 50); err != nil || len(evs) != 0 {
			return fmt.Errorf("nsA events remain: len=%d err=%v", len(evs), err)
		}
		if us, err := tx.ListUsage(ctx, now.Add(-time.Hour), 50); err != nil || len(us) != 0 {
			return fmt.Errorf("nsA usage remains: len=%d err=%v", len(us), err)
		}
		if qb, err := tx.GetQuotaBucket(ctx, "2026-06-15"); err != nil && !errors.Is(err, nori.ErrNotFound) {
			return err
		} else if qb.CallCount != 0 || qb.ReservedUSD != 0 {
			return fmt.Errorf("nsA quota bucket remains: %+v", qb)
		}
		return nil
	}); err != nil {
		t.Fatalf("nsA post-delete verification failed: %v", err)
	}

	// Verify nsB is completely intact.
	if err := st.WithTx(ctx, scopeB, func(tx store.Tx) error {
		if _, err := tx.GetRecord(ctx, store.KindCoreMemory, "rec_b"); err != nil {
			return fmt.Errorf("nsB record missing: %w", err)
		}
		if leases, err := tx.ListActiveLeases(ctx, now); err != nil || len(leases) != 1 {
			return fmt.Errorf("nsB lease missing: len=%d err=%v", len(leases), err)
		}
		if wakes, err := tx.ListDueWakes(ctx, now.Add(time.Hour)); err != nil || len(wakes) != 1 {
			return fmt.Errorf("nsB wake missing: len=%d err=%v", len(wakes), err)
		}
		if ob, err := tx.ListOutbox(ctx, true); err != nil || len(ob) != 1 {
			return fmt.Errorf("nsB outbox missing: len=%d err=%v", len(ob), err)
		}
		if evs, err := tx.ListEventsSince(ctx, "", 0, 50); err != nil || len(evs) != 1 {
			return fmt.Errorf("nsB event missing: len=%d err=%v", len(evs), err)
		}
		if us, err := tx.ListUsage(ctx, now.Add(-time.Hour), 50); err != nil || len(us) != 1 {
			return fmt.Errorf("nsB usage missing: len=%d err=%v", len(us), err)
		}
		if qb, err := tx.GetQuotaBucket(ctx, "2026-06-15"); err != nil || qb.CallCount != 1 {
			return fmt.Errorf("nsB quota bucket missing: %+v err=%v", qb, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("nsB intact verification failed: %v", err)
	}
}
