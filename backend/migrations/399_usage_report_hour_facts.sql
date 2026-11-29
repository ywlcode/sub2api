-- Install the empty reporting schema only. Building history inside the migration
-- would hold the DDL lock on usage_logs for the duration of the entire backfill.
SET LOCAL lock_timeout = '3s';

CREATE TABLE usage_report_hours (
    bucket_start timestamptz PRIMARY KEY,
    ready boolean NOT NULL DEFAULT false,
    build_token uuid,
    build_started_at timestamptz,
    CHECK (NOT ready OR build_token IS NULL),
    CHECK (isfinite(bucket_start) AND bucket_start = date_trunc('hour',bucket_start,'UTC'))
);
CREATE TABLE usage_report_policy (
    id boolean PRIMARY KEY CHECK (id),
    discard_before timestamptz NOT NULL DEFAULT '-infinity',
    source_fingerprint text NOT NULL
);
-- OID and relfilenode changes detect partition drops/replacements that do not
-- fire row or statement triggers. For a non-partitioned usage_logs relation,
-- the child list is empty and the root relation remains part of the fingerprint.
CREATE OR REPLACE FUNCTION usage_report_partition_fingerprint() RETURNS TEXT
LANGUAGE sql STABLE AS $$
    WITH RECURSIVE root AS (
        SELECT to_regclass('usage_logs')::oid AS relid
    ), descendants(relid) AS (
        SELECT i.inhrelid
        FROM pg_inherits i JOIN root r ON i.inhparent = r.relid
        UNION
        SELECT i.inhrelid
        FROM pg_inherits i JOIN descendants d ON i.inhparent = d.relid
    )
    SELECT md5(
        COALESCE(r.relid::text, 'missing') || ':' ||
        COALESCE(root_class.relkind::text, '') || ':' ||
        COALESCE(root_class.relfilenode::text, '') || '|' ||
        COALESCE(root_class.relnamespace::text, '') || ':' ||
        COALESCE(root_class.relname, '') || '|' ||
        COALESCE((
            SELECT string_agg(
                c.oid::text || ':' || c.relfilenode::text || ':' || c.relkind::text || ':' ||
                c.relnamespace::text || ':' || c.relname || ':' ||
                -- The catalog representation is independent of each replica's
                -- session TimeZone/DateStyle, unlike printed timestamp bounds.
                COALESCE(c.relpartbound::text, ''),
                ',' ORDER BY c.oid
            )
            FROM (SELECT DISTINCT relid FROM descendants) d
            JOIN pg_class c ON c.oid = d.relid
        ), '')
    )
    FROM root r
    LEFT JOIN pg_class root_class ON root_class.oid = r.relid
$$;

INSERT INTO usage_report_policy(id, source_fingerprint)
VALUES (true, usage_report_partition_fingerprint());

-- The planner evaluates this uncorrelated catalog check once per SQL statement,
-- not once per hour or per source row. If a DBA detached/replaced a partition,
-- even a brand-new report must read raw until the mismatched facts are rebuilt.
CREATE VIEW usage_report_verified_hours AS
SELECT h.* FROM usage_report_hours h
WHERE (SELECT p.source_fingerprint = usage_report_partition_fingerprint()
       FROM usage_report_policy p WHERE p.id);

-- In normal operation the check is read-only. Mark *all* facts and in-flight
-- builds dirty only if the source tree changed outside managed partition DDL.
CREATE FUNCTION usage_report_reconcile_tree() RETURNS void
LANGUAGE plpgsql AS $$
DECLARE previous text;
        observed text;
        target regclass;
BEGIN
    SELECT source_fingerprint INTO previous FROM usage_report_policy WHERE id;
    observed := usage_report_partition_fingerprint();
    IF previous = observed THEN RETURN; END IF;

    -- Serialize a rare topology repair with regular partition maintenance.
    -- SHARE UPDATE EXCLUSIVE permits ordinary inserts, updates and deletes.
    LOCK TABLE usage_logs IN SHARE UPDATE EXCLUSIVE MODE;
    SELECT source_fingerprint INTO previous FROM usage_report_policy WHERE id FOR UPDATE;
    observed := usage_report_partition_fingerprint();
    IF previous = observed THEN RETURN; END IF;
    PERFORM usage_report_watch_table('usage_logs'::regclass);
    FOR target IN SELECT relid FROM pg_partition_tree('usage_logs'::regclass)
                  WHERE relid <> 'usage_logs'::regclass ORDER BY level,relid LOOP
        PERFORM usage_report_watch_table(target);
    END LOOP;
    UPDATE usage_report_hours SET ready=false, build_started_at=NULL, build_token=NULL
      WHERE ready OR build_token IS NOT NULL;
    UPDATE usage_report_policy SET source_fingerprint=observed WHERE id;
END;
$$;


-- Two disjoint projections: a small site-wide cube, and a detailed cube for
-- queries scoped by user, key or upstream account. Store observed combinations
-- only; neither projection contains request IDs, emails or payloads.
CREATE TABLE usage_report_facts (
    bucket_start timestamptz NOT NULL,
    detailed boolean NOT NULL,
    user_id bigint, api_key_id bigint, account_id bigint, group_id bigint,
    platform text, model text, requested_model text, upstream_model text,
    inbound_endpoint text, upstream_endpoint text,
    request_type smallint, stream boolean, openai_ws_mode boolean,
    billing_type smallint, billing_mode text, image_count integer NOT NULL,
    upstream_model_mismatch boolean, native_compaction_v2 boolean, paid boolean NOT NULL,
    requests bigint NOT NULL, input_tokens bigint NOT NULL, output_tokens bigint NOT NULL,
    cache_creation_tokens bigint NOT NULL, cache_read_tokens bigint NOT NULL,
    total_cost numeric NOT NULL, actual_cost numeric NOT NULL, account_cost numeric,
    duration_sum bigint, duration_count bigint NOT NULL,
    up_input_tokens bigint, up_ordinary_tokens bigint, up_output_tokens bigint,
    up_creation_tokens bigint, up_read_tokens bigint, up_total_tokens bigint
);
CREATE INDEX usage_report_facts_hour ON usage_report_facts(bucket_start, detailed);
CREATE INDEX usage_report_facts_user ON usage_report_facts(user_id, bucket_start) WHERE detailed;
CREATE INDEX usage_report_facts_key ON usage_report_facts(api_key_id, bucket_start) WHERE detailed;
CREATE INDEX usage_report_facts_account ON usage_report_facts(account_id, bucket_start) WHERE detailed;

-- Writers share this advisory lock only with the short registration transaction,
-- NEVER the aggregation scan. A source change cancels an in-progress publication;
-- subsequent changes to a dirty hour do not repeatedly update the marker. Sorted
-- distinct hours make moving records between hours/bulk statements deterministic.
CREATE FUNCTION usage_report_invalidate_hour(h timestamptz) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(19077013, hashint8((extract(epoch FROM h)/3600)::bigint));
    UPDATE usage_report_hours SET ready=false, build_token=NULL, build_started_at=NULL
    WHERE bucket_start=h AND (ready OR build_token IS NOT NULL);
END;
$$;
CREATE FUNCTION usage_report_invalidate() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE h timestamptz;
BEGIN
    IF TG_OP='TRUNCATE' THEN
        UPDATE usage_report_hours SET ready=false, build_token=NULL, build_started_at=NULL WHERE ready OR build_token IS NOT NULL;
    ELSIF TG_OP='INSERT' THEN
        FOR h IN SELECT DISTINCT date_trunc('hour',created_at,'UTC') FROM new_usage WHERE isfinite(created_at) ORDER BY 1 LOOP
            PERFORM usage_report_invalidate_hour(h);
        END LOOP;
    ELSIF TG_OP='DELETE' THEN
        FOR h IN SELECT DISTINCT date_trunc('hour',created_at,'UTC') FROM old_usage WHERE isfinite(created_at) ORDER BY 1 LOOP
            PERFORM usage_report_invalidate_hour(h);
        END LOOP;
    ELSE
        FOR h IN SELECT date_trunc('hour',created_at,'UTC') FROM old_usage WHERE isfinite(created_at)
                 UNION SELECT date_trunc('hour',created_at,'UTC') FROM new_usage WHERE isfinite(created_at) ORDER BY 1 LOOP
            PERFORM usage_report_invalidate_hour(h);
        END LOOP;
    END IF;
    RETURN NULL;
END;
$$;
-- A statement aimed directly at a leaf (including a foreign-key cascade)
-- does not invoke the parent's statement trigger. A statement aimed at the
-- parent invokes only the parent's trigger, so the common insert still runs once.
CREATE FUNCTION usage_report_watch_table(target regclass) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid=target AND tgname='usage_report_invalidate_i') THEN
        RETURN;
    END IF;
    EXECUTE format('CREATE TRIGGER usage_report_invalidate_i AFTER INSERT ON %s REFERENCING NEW TABLE AS new_usage FOR EACH STATEMENT EXECUTE FUNCTION usage_report_invalidate()', target);
    EXECUTE format('CREATE TRIGGER usage_report_invalidate_u AFTER UPDATE ON %s REFERENCING OLD TABLE AS old_usage NEW TABLE AS new_usage FOR EACH STATEMENT EXECUTE FUNCTION usage_report_invalidate()', target);
    EXECUTE format('CREATE TRIGGER usage_report_invalidate_d AFTER DELETE ON %s REFERENCING OLD TABLE AS old_usage FOR EACH STATEMENT EXECUTE FUNCTION usage_report_invalidate()', target);
    EXECUTE format('CREATE TRIGGER usage_report_invalidate_t AFTER TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION usage_report_invalidate()', target);
END;
$$;
SELECT usage_report_watch_table('usage_logs'::regclass);
SELECT usage_report_watch_table(relid) FROM pg_partition_tree('usage_logs'::regclass)
WHERE relid <> 'usage_logs'::regclass ORDER BY level, relid;
