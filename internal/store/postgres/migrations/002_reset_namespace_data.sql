-- Narrow SECURITY DEFINER namespace data reset gated by admin privilege and scope match.
-- Wipes records, leases, wakes, outbox entries, and events for p_namespace_id while
-- strictly preserving nori_usage, nori_quota_buckets, and nori_quota_reservations so
-- resetting data cannot bypass spend or rate limits.
CREATE OR REPLACE FUNCTION nori_reset_namespace_data(p_namespace_id text)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_ns text;
BEGIN
    IF COALESCE(pg_catalog.current_setting('app.current_is_admin', true), '') <> 'true' THEN
        RAISE EXCEPTION 'nori: admin privileges required to reset namespace data' USING ERRCODE = '42501';
    END IF;
    v_ns := public.nori_require_namespace();
    PERFORM public.nori_require_agent();
    IF p_namespace_id IS NULL OR p_namespace_id <> v_ns THEN
        RAISE EXCEPTION 'nori: namespace mismatch for data reset' USING ERRCODE = '42501';
    END IF;

    PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('nori_reset:' || p_namespace_id));

    DELETE FROM public.nori_records     WHERE namespace_id = p_namespace_id;
    DELETE FROM public.nori_task_leases WHERE namespace_id = p_namespace_id;
    DELETE FROM public.nori_wakes       WHERE namespace_id = p_namespace_id;
    DELETE FROM public.nori_outbox      WHERE namespace_id = p_namespace_id;
    DELETE FROM public.nori_events      WHERE namespace_id = p_namespace_id;
END;
$$;

REVOKE ALL ON FUNCTION nori_reset_namespace_data(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION nori_reset_namespace_data(text) TO nori_app;
