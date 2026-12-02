-- Nori v2 initial Postgres 18 schema, FORCE RLS policies, and narrow SECURITY DEFINER helpers.
-- Runs as nori_migrator (non-superuser, NOBYPASSRLS, database owner).
-- Application queries run as nori_app (non-superuser, non-owner, NOBYPASSRLS).

CREATE TABLE IF NOT EXISTS nori_schema_migrations (
    version    text PRIMARY KEY,
    applied_at timestamptz NOT NULL
);

-- Helper functions enforcing mandatory transaction-local tenant scope.
-- Marked STABLE so Postgres evaluates row-independent gating checks even on empty tables.
CREATE OR REPLACE FUNCTION nori_require_namespace() RETURNS text
LANGUAGE plpgsql
STABLE
SET search_path = pg_catalog, public
AS $$
DECLARE
    v text;
BEGIN
    v := current_setting('app.current_namespace', true);
    IF v IS NULL OR v = '' THEN
        RAISE EXCEPTION 'nori: app.current_namespace is required' USING ERRCODE = '42501';
    END IF;
    RETURN v;
END;
$$;

CREATE OR REPLACE FUNCTION nori_require_agent() RETURNS text
LANGUAGE plpgsql
STABLE
SET search_path = pg_catalog, public
AS $$
DECLARE
    v text;
BEGIN
    v := current_setting('app.current_agent', true);
    IF v IS NULL OR v = '' THEN
        RAISE EXCEPTION 'nori: app.current_agent is required' USING ERRCODE = '42501';
    END IF;
    RETURN v;
END;
$$;

-- 1. Versioned, audience-scoped JSON records.
CREATE TABLE nori_records (
    namespace_id    text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id        text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    kind            text COLLATE "C" NOT NULL CHECK (kind <> '' AND char_length(kind) <= 128),
    record_key      text COLLATE "C" NOT NULL CHECK (record_key <> ''),
    visibility      text NOT NULL DEFAULT 'agent_shared' CHECK (visibility IN ('actor_private', 'agent_shared')),
    source_actor_id text NOT NULL DEFAULT '' CHECK (source_actor_id = '' OR source_actor_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    revision        bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, agent_id, kind, record_key)
);

CREATE INDEX idx_nori_records_ns_agent_key
    ON nori_records (namespace_id, agent_id, record_key);

-- 2. Distributed per-lane leases.
CREATE TABLE nori_task_leases (
    namespace_id text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id     text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    lane_key     text COLLATE "C" NOT NULL CHECK (lane_key ~ '^(conv:|task:)?[a-zA-Z0-9._-]{1,128}$'),
    lease_token  text NOT NULL CHECK (lease_token <> ''),
    worker_id    text NOT NULL CHECK (worker_id <> ''),
    expires_at   timestamptz NOT NULL,
    updated_at   timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, agent_id, lane_key)
);

CREATE INDEX idx_nori_task_leases_ns_agent_expires
    ON nori_task_leases (namespace_id, agent_id, expires_at);

-- 3. Scheduled lane wakes.
CREATE TABLE nori_wakes (
    namespace_id text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id     text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    lane_key     text COLLATE "C" NOT NULL CHECK (lane_key ~ '^(conv:|task:)?[a-zA-Z0-9._-]{1,128}$'),
    due_at       timestamptz NOT NULL,
    reason       text NOT NULL DEFAULT '',
    generation   bigint NOT NULL DEFAULT 1 CHECK (generation >= 1),
    created_at   timestamptz NOT NULL,
    updated_at   timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, agent_id, lane_key)
);

CREATE INDEX idx_nori_wakes_ns_agent_due
    ON nori_wakes (namespace_id, agent_id, due_at);

CREATE INDEX idx_nori_wakes_due_order
    ON nori_wakes (due_at, namespace_id, agent_id, lane_key);

-- 4. Durable transactional outbox for TurnObserver callbacks.
CREATE TABLE nori_outbox (
    namespace_id    text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id        text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    event_id        text COLLATE "C" NOT NULL CHECK (event_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    conversation_id text NOT NULL DEFAULT '' CHECK (conversation_id = '' OR conversation_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    turn_id         text NOT NULL DEFAULT '' CHECK (turn_id = '' OR turn_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    kind            text NOT NULL CHECK (kind <> '' AND char_length(kind) <= 128),
    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    attempts        integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    available_at    timestamptz NOT NULL,
    delivered_at    timestamptz,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, agent_id, event_id)
);

CREATE INDEX idx_nori_outbox_ns_agent_pending
    ON nori_outbox (namespace_id, agent_id, available_at, created_at, event_id)
    WHERE delivered_at IS NULL;

-- 5. Ordered cross-process event stream for SSE Last-Event-ID replay.
CREATE TABLE nori_events (
    seq             bigserial NOT NULL,
    namespace_id    text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id        text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    event_id        text COLLATE "C" NOT NULL CHECK (event_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    conversation_id text NOT NULL DEFAULT '' CHECK (conversation_id = '' OR conversation_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    task_id         text NOT NULL DEFAULT '' CHECK (task_id = '' OR task_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    turn_id         text NOT NULL DEFAULT '' CHECK (turn_id = '' OR turn_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    kind            text NOT NULL CHECK (kind <> '' AND char_length(kind) <= 128),
    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, agent_id, seq),
    UNIQUE (namespace_id, agent_id, event_id)
);

CREATE INDEX idx_nori_events_ns_agent_conv_seq
    ON nori_events (namespace_id, agent_id, conversation_id, seq);

-- 6. Token and cost accounting ledger.
CREATE TABLE nori_usage (
    namespace_id       text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id           text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    usage_id           text COLLATE "C" NOT NULL CHECK (usage_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    actor_id           text NOT NULL DEFAULT '' CHECK (actor_id = '' OR actor_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    conversation_id    text NOT NULL DEFAULT '' CHECK (conversation_id = '' OR conversation_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    turn_id            text NOT NULL DEFAULT '' CHECK (turn_id = '' OR turn_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    task_id            text NOT NULL DEFAULT '' CHECK (task_id = '' OR task_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    scope              text NOT NULL DEFAULT '',
    provider           text NOT NULL DEFAULT '',
    model              text NOT NULL DEFAULT '',
    billing_source     text NOT NULL DEFAULT '' CHECK (billing_source IN ('', 'platform', 'byok', 'local')),
    input_tokens       bigint NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens      bigint NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cache_read_tokens  bigint NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    estimated_usd      double precision NOT NULL DEFAULT 0,
    cost_usd           double precision NOT NULL DEFAULT 0,
    cost_known         boolean NOT NULL DEFAULT false,
    request_status     text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, agent_id, usage_id)
);

CREATE INDEX idx_nori_usage_ns_agent_created
    ON nori_usage (namespace_id, agent_id, created_at DESC, usage_id DESC);

-- 7. Atomic namespace-wide quota buckets.
CREATE TABLE nori_quota_buckets (
    namespace_id    text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    window_bucket   text COLLATE "C" NOT NULL CHECK (window_bucket <> '' AND char_length(window_bucket) <= 128),
    reserved_usd    double precision NOT NULL DEFAULT 0 CHECK (reserved_usd >= 0),
    settled_usd     double precision NOT NULL DEFAULT 0 CHECK (settled_usd >= 0),
    reserved_tokens bigint NOT NULL DEFAULT 0 CHECK (reserved_tokens >= 0),
    settled_tokens  bigint NOT NULL DEFAULT 0 CHECK (settled_tokens >= 0),
    call_count      bigint NOT NULL DEFAULT 0 CHECK (call_count >= 0),
    updated_at      timestamptz NOT NULL,
    PRIMARY KEY (namespace_id, window_bucket)
);

-- 8. Pre-call idempotent quota reservations.
CREATE TABLE nori_quota_reservations (
    namespace_id    text COLLATE "C" NOT NULL CHECK (namespace_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    window_bucket   text COLLATE "C" NOT NULL CHECK (window_bucket <> '' AND char_length(window_bucket) <= 128),
    reservation_id  text COLLATE "C" NOT NULL CHECK (reservation_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    agent_id        text COLLATE "C" NOT NULL CHECK (agent_id ~ '^[a-zA-Z0-9._-]{1,128}$'),
    reserved_usd    double precision NOT NULL DEFAULT 0 CHECK (reserved_usd >= 0),
    reserved_tokens bigint NOT NULL DEFAULT 0 CHECK (reserved_tokens >= 0),
    reserved_calls  bigint NOT NULL DEFAULT 0 CHECK (reserved_calls >= 0),
    settled         boolean NOT NULL DEFAULT false,
    actual_usd      double precision NOT NULL DEFAULT 0 CHECK (actual_usd >= 0),
    actual_tokens   bigint NOT NULL DEFAULT 0 CHECK (actual_tokens >= 0),
    created_at      timestamptz NOT NULL,
    settled_at      timestamptz,
    PRIMARY KEY (namespace_id, window_bucket, reservation_id),
    UNIQUE (namespace_id, reservation_id)
);

-- Enable and FORCE Row Level Security on all 8 tenant tables.
ALTER TABLE nori_records            ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_records            FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_task_leases        ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_task_leases        FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_wakes              ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_wakes              FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_outbox             ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_outbox             FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_events             ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_events             FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_usage              ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_usage              FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_quota_buckets      ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_quota_buckets      FORCE  ROW LEVEL SECURITY;

ALTER TABLE nori_quota_reservations ENABLE ROW LEVEL SECURITY;
ALTER TABLE nori_quota_reservations FORCE  ROW LEVEL SECURITY;

-- RLS policies.
-- Every policy uses CASE WHEN current_user = 'nori_migrator' THEN true ELSE (...) END so Postgres:
--   1. Strictly short-circuits without evaluating nori_require_namespace()/nori_require_agent() inside
--      audited SECURITY DEFINER functions (nori_claim_due_wake, nori_delete_namespace).
--   2. Hoists the row-independent gating check as a One-Time Filter for nori_app so queries on empty
--      tables or non-matching rows still fail loudly when app.current_namespace or app.current_agent is unset.

CREATE POLICY nori_records_isolation ON nori_records
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE (
                     namespace_id = nori_require_namespace()
                     AND agent_id = nori_require_agent()
                     AND (
                         visibility = 'agent_shared'
                         OR (
                             visibility = 'actor_private'
                             AND (
                                 (
                                     COALESCE(current_setting('app.current_actor', true), '') <> ''
                                     AND source_actor_id = current_setting('app.current_actor', true)
                                     AND COALESCE(NULLIF(current_setting('app.current_audience', true), ''), 'private') <> 'shared'
                                 )
                                 OR current_setting('app.current_is_admin', true) = 'true'
                             )
                         )
                     )
                 )
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE (
                     namespace_id = nori_require_namespace()
                     AND agent_id = nori_require_agent()
                     AND (
                         visibility = 'agent_shared'
                         OR (
                             visibility = 'actor_private'
                             AND (
                                 (
                                     COALESCE(current_setting('app.current_actor', true), '') <> ''
                                     AND source_actor_id = current_setting('app.current_actor', true)
                                     AND COALESCE(NULLIF(current_setting('app.current_audience', true), ''), 'private') <> 'shared'
                                 )
                                 OR current_setting('app.current_is_admin', true) = 'true'
                             )
                         )
                     )
                 )
        END
    );

CREATE POLICY nori_task_leases_isolation ON nori_task_leases
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    );

CREATE POLICY nori_wakes_isolation ON nori_wakes
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    );

CREATE POLICY nori_outbox_isolation ON nori_outbox
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    );

CREATE POLICY nori_events_isolation ON nori_events
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    );

CREATE POLICY nori_usage_isolation ON nori_usage
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace() AND agent_id = nori_require_agent()
        END
    );

CREATE POLICY nori_quota_buckets_isolation ON nori_quota_buckets
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace()
        END
    );

CREATE POLICY nori_quota_reservations_isolation ON nori_quota_reservations
    USING (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace()
        END
    )
    WITH CHECK (
        CASE WHEN current_user = 'nori_migrator' THEN true
             ELSE nori_require_namespace() <> '' AND nori_require_agent() <> ''
        END
        AND CASE WHEN current_user = 'nori_migrator' THEN true
                 ELSE namespace_id = nori_require_namespace()
        END
    );

-- Narrow SECURITY DEFINER wake claimer across namespaces without BYPASSRLS.
-- Uses ONLY p_now (never SQL now() or clock_timestamp()) and returns zero payload columns.
CREATE OR REPLACE FUNCTION nori_claim_due_wake(
    p_now timestamptz,
    p_worker_id text,
    p_lease_ttl interval DEFAULT interval '30 seconds'
)
RETURNS TABLE (
    namespace_id text,
    agent_id     text,
    lane_key     text,
    lease_token  text
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_ttl            interval;
    v_expires_at     timestamptz;
    v_wake           record;
    v_token          text;
    v_acquired_token text;
BEGIN
    IF p_now IS NULL THEN
        RAISE EXCEPTION 'nori: p_now is required' USING ERRCODE = '22004';
    END IF;
    IF p_worker_id IS NULL OR p_worker_id = '' THEN
        RAISE EXCEPTION 'nori: p_worker_id is required' USING ERRCODE = '22004';
    END IF;

    v_ttl := COALESCE(p_lease_ttl, interval '30 seconds');
    IF v_ttl <= interval '0 seconds' THEN
        v_ttl := interval '30 seconds';
    END IF;
    v_expires_at := p_now + v_ttl;

    FOR v_wake IN
        SELECT w.namespace_id, w.agent_id, w.lane_key
          FROM nori_wakes w
         WHERE w.due_at <= p_now
           AND NOT EXISTS (
               SELECT 1
                 FROM nori_task_leases l
                WHERE l.namespace_id = w.namespace_id
                  AND l.agent_id     = w.agent_id
                  AND l.lane_key     = w.lane_key
                  AND l.expires_at   > p_now
           )
         ORDER BY w.due_at ASC, w.namespace_id ASC, w.agent_id ASC, w.lane_key ASC
         FOR UPDATE OF w SKIP LOCKED
    LOOP
        v_token := gen_random_uuid()::text;
        v_acquired_token := NULL;

        INSERT INTO nori_task_leases (
            namespace_id, agent_id, lane_key, lease_token, worker_id, expires_at, updated_at
        ) VALUES (
            v_wake.namespace_id, v_wake.agent_id, v_wake.lane_key, v_token, p_worker_id, v_expires_at, p_now
        )
        ON CONFLICT ON CONSTRAINT nori_task_leases_pkey DO UPDATE
            SET lease_token = EXCLUDED.lease_token,
                worker_id   = EXCLUDED.worker_id,
                expires_at  = EXCLUDED.expires_at,
                updated_at  = EXCLUDED.updated_at
          WHERE nori_task_leases.expires_at <= p_now
        RETURNING nori_task_leases.lease_token INTO v_acquired_token;

        IF v_acquired_token IS NOT NULL THEN
            UPDATE nori_wakes
               SET due_at     = v_expires_at,
                   updated_at = p_now
             WHERE nori_wakes.namespace_id = v_wake.namespace_id
               AND nori_wakes.agent_id     = v_wake.agent_id
               AND nori_wakes.lane_key     = v_wake.lane_key;

            namespace_id := v_wake.namespace_id;
            agent_id     := v_wake.agent_id;
            lane_key     := v_wake.lane_key;
            lease_token  := v_acquired_token;
            RETURN NEXT;
            RETURN;
        END IF;
    END LOOP;

    RETURN;
END;
$$;

-- Narrow SECURITY DEFINER cascading namespace deletion gated by admin privilege and scope match.
CREATE OR REPLACE FUNCTION nori_delete_namespace(p_namespace_id text)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_ns text;
BEGIN
    IF COALESCE(current_setting('app.current_is_admin', true), '') <> 'true' THEN
        RAISE EXCEPTION 'nori: admin privileges required to delete namespace' USING ERRCODE = '42501';
    END IF;
    v_ns := nori_require_namespace();
    PERFORM nori_require_agent();
    IF p_namespace_id IS NULL OR p_namespace_id <> v_ns THEN
        RAISE EXCEPTION 'nori: namespace mismatch for deletion' USING ERRCODE = '42501';
    END IF;

    DELETE FROM nori_records            WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_task_leases        WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_wakes              WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_outbox             WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_events             WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_usage              WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_quota_reservations WHERE namespace_id = p_namespace_id;
    DELETE FROM nori_quota_buckets      WHERE namespace_id = p_namespace_id;
END;
$$;

-- Minimal permissions for nori_app; revoke defaults from PUBLIC.
REVOKE ALL ON TABLE
    nori_schema_migrations,
    nori_records,
    nori_task_leases,
    nori_wakes,
    nori_outbox,
    nori_events,
    nori_usage,
    nori_quota_buckets,
    nori_quota_reservations
FROM PUBLIC;

REVOKE ALL ON SEQUENCE nori_events_seq_seq FROM PUBLIC;

REVOKE ALL ON FUNCTION
    nori_require_namespace(),
    nori_require_agent(),
    nori_claim_due_wake(timestamptz, text, interval),
    nori_delete_namespace(text)
FROM PUBLIC;

GRANT USAGE ON SCHEMA public TO nori_app;

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE
    nori_records,
    nori_task_leases,
    nori_wakes,
    nori_outbox,
    nori_events,
    nori_usage,
    nori_quota_buckets,
    nori_quota_reservations
TO nori_app;

GRANT USAGE, SELECT ON SEQUENCE nori_events_seq_seq TO nori_app;

GRANT EXECUTE ON FUNCTION
    nori_require_namespace(),
    nori_require_agent(),
    nori_claim_due_wake(timestamptz, text, interval),
    nori_delete_namespace(text)
TO nori_app;
