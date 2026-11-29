-- Durable, resumable admin usage reports. Jobs retain their immutable query
-- scope for 24 hours. Shards are registered lazily by the worker.
CREATE TABLE admin_usage_report_jobs (
    id BIGSERIAL PRIMARY KEY,
    owner_id BIGINT NOT NULL,
    request_key TEXT NOT NULL CHECK (length(request_key) BETWEEN 1 AND 200),
    spec JSONB NOT NULL,
    partition_fingerprint TEXT NOT NULL,
    start_at TIMESTAMPTZ NOT NULL,
    end_at TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'ready', 'failed')),
    completed INTEGER NOT NULL DEFAULT 0 CHECK (completed >= 0),
    total INTEGER NOT NULL CHECK (total > 0),
    next_shard_index INTEGER NOT NULL DEFAULT 0 CHECK (next_shard_index >= 0),
    result JSONB,
    error_message TEXT,
    aggregate_attempts SMALLINT NOT NULL DEFAULT 0 CHECK (aggregate_attempts >= 0),
    aggregate_next_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    aggregate_token UUID,
    aggregate_lease_until TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    expires_at TIMESTAMPTZ NOT NULL,
    CHECK (start_at < end_at),
    CHECK (completed <= total),
    CHECK (next_shard_index <= total),
    CHECK ((status = 'ready') = (result IS NOT NULL))
);

CREATE INDEX admin_usage_report_jobs_owner_key
    ON admin_usage_report_jobs (owner_id, request_key, created_at DESC);
CREATE INDEX admin_usage_report_jobs_queue
    ON admin_usage_report_jobs (created_at, id)
    WHERE status IN ('pending', 'running');
CREATE INDEX admin_usage_report_jobs_expiry
    ON admin_usage_report_jobs (expires_at);

CREATE TABLE admin_usage_report_job_shards (
    id BIGSERIAL PRIMARY KEY,
    job_id BIGINT NOT NULL REFERENCES admin_usage_report_jobs(id) ON DELETE CASCADE,
    shard_index INTEGER NOT NULL CHECK (shard_index >= 0),
    bucket_start TIMESTAMPTZ NOT NULL,
    range_start TIMESTAMPTZ NOT NULL,
    range_end TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'ready', 'failed')),
    attempts SMALLINT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    lease_token UUID,
    lease_until TIMESTAMPTZ,
    result JSONB,
    error_message TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (job_id, shard_index),
    CHECK (range_start < range_end),
    CHECK (range_end - range_start <= INTERVAL '1 hour'),
    CHECK (bucket_start = date_trunc('hour', range_start, 'UTC')),
    CHECK (bucket_start = date_trunc('hour', range_end - INTERVAL '1 microsecond', 'UTC')),
    CHECK ((status = 'ready') = (result IS NOT NULL)),
    CHECK ((status = 'running') = (lease_token IS NOT NULL AND lease_until IS NOT NULL))
);

CREATE INDEX admin_usage_report_job_shards_claim
    ON admin_usage_report_job_shards (status, next_attempt_at, lease_until, job_id, shard_index);
CREATE INDEX admin_usage_report_job_shards_invalidate
    ON admin_usage_report_job_shards (bucket_start, range_start, range_end)
    WHERE status IN ('running', 'ready');

-- Brief ACCESS SHARE fences serialize fingerprint validation with partition
-- DDL while remaining compatible with ordinary usage-log writes. Only the root
-- and partitioned ancestors are locked, not leaf partitions.
CREATE OR REPLACE FUNCTION usage_report_lock_partition_tree() RETURNS VOID
LANGUAGE plpgsql AS $$
DECLARE
    root_id OID := to_regclass('usage_logs')::oid;
    relation_id OID;
BEGIN
    IF root_id IS NULL THEN
        RETURN;
    END IF;

    -- Take the root fence before reading pg_inherits so an ordinary DROP of
    -- an attached partition cannot change the tree between enumeration and
    -- locking. ACCESS SHARE is compatible with INSERT/UPDATE/DELETE.
    EXECUTE format('LOCK TABLE ONLY %s IN ACCESS SHARE MODE', root_id::regclass);

    FOR relation_id IN
        WITH RECURSIVE descendants(relid, depth) AS (
            SELECT i.inhrelid
                 , 1
            FROM pg_inherits i
            WHERE i.inhparent = root_id
            UNION ALL
            SELECT i.inhrelid, d.depth + 1
            FROM pg_inherits i JOIN descendants d ON i.inhparent = d.relid
        )
        SELECT c.oid
        FROM pg_class c
        JOIN descendants d ON d.relid = c.oid
        WHERE c.relkind = 'p'
        ORDER BY d.depth, c.oid
    LOOP
        EXECUTE format('LOCK TABLE ONLY %s IN ACCESS SHARE MODE', relation_id::regclass);
    END LOOP;
END;
$$;

-- Reuse the statement transition tables already installed by migration 399.
-- The loop preserves the existing sorted per-hour shared fence. The transition
-- relation is scanned once, and affected job pieces are reset in one set-based
-- update after the per-hour cache invalidations have been registered.
CREATE OR REPLACE FUNCTION usage_report_invalidate() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    changed_sql TEXT;
    changed_hour RECORD;
    changed_ranges JSONB := '[]'::jsonb;
BEGIN
    IF TG_OP = 'TRUNCATE' THEN
        UPDATE usage_report_hours
        SET ready = false, build_token = NULL, build_started_at = NULL
        WHERE ready OR build_token IS NOT NULL;

        WITH affected AS MATERIALIZED (
            SELECT s.id, s.job_id, s.shard_index, s.status
            FROM admin_usage_report_job_shards s
            JOIN admin_usage_report_jobs j ON j.id = s.job_id
            WHERE s.status IN ('running', 'ready')
              AND j.expires_at > clock_timestamp()
            FOR UPDATE OF s
        ), reset AS (
            UPDATE admin_usage_report_job_shards s
            SET status = 'pending', attempts = 0, result = NULL, error_message = NULL,
                lease_token = NULL, lease_until = NULL,
                next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
            FROM affected a
            WHERE s.id = a.id
            RETURNING s.job_id
        ), affected_jobs AS (
            SELECT a.job_id,
                   COUNT(*) FILTER (WHERE a.status = 'ready') AS completed_removed
            FROM affected a
            GROUP BY a.job_id
        )
        UPDATE admin_usage_report_jobs j
        SET completed = GREATEST(0, j.completed - a.completed_removed::integer),
            status = CASE WHEN j.status = 'failed' THEN 'failed' ELSE 'pending' END,
            result = NULL,
            error_message = CASE WHEN j.status = 'failed' THEN j.error_message ELSE NULL END,
            aggregate_attempts = 0, aggregate_next_at = clock_timestamp(),
            aggregate_token = NULL, aggregate_lease_until = NULL,
            updated_at = clock_timestamp()
        FROM affected_jobs a
        WHERE j.id = a.job_id;
        RETURN NULL;
    END IF;

    IF TG_OP = 'INSERT' THEN
        changed_sql := 'SELECT date_trunc(''hour'', created_at, ''UTC'') AS bucket_start,
                               MIN(created_at) AS min_at, MAX(created_at) AS max_at
                        FROM new_usage WHERE isfinite(created_at)
                        GROUP BY 1 ORDER BY 1';
    ELSIF TG_OP = 'DELETE' THEN
        changed_sql := 'SELECT date_trunc(''hour'', created_at, ''UTC'') AS bucket_start,
                               MIN(created_at) AS min_at, MAX(created_at) AS max_at
                        FROM old_usage WHERE isfinite(created_at)
                        GROUP BY 1 ORDER BY 1';
    ELSE
        changed_sql := 'SELECT date_trunc(''hour'', created_at, ''UTC'') AS bucket_start,
                               MIN(created_at) AS min_at, MAX(created_at) AS max_at
                        FROM (
                            SELECT created_at FROM old_usage WHERE isfinite(created_at)
                            UNION ALL
                            SELECT created_at FROM new_usage WHERE isfinite(created_at)
                        ) changed
                        GROUP BY 1 ORDER BY 1';
    END IF;

    FOR changed_hour IN EXECUTE changed_sql LOOP
        PERFORM usage_report_invalidate_hour(changed_hour.bucket_start);
        -- Most traffic arrives after every report's fixed cutoff. Probe the
        -- affected hour using the partial shard index before scheduling work.
        -- The shared hour fence above is held until commit: a pending or new
        -- shard cannot start a source read between this check and our commit.
        IF EXISTS (
            SELECT 1 FROM admin_usage_report_job_shards s
            WHERE s.bucket_start = changed_hour.bucket_start
              AND s.status IN ('running', 'ready')
              AND s.range_start <= changed_hour.max_at AND s.range_end > changed_hour.min_at
        ) THEN
            changed_ranges := changed_ranges || jsonb_build_array(jsonb_build_object(
                'bucket_start', changed_hour.bucket_start,
                'min_at', changed_hour.min_at,
                'max_at', changed_hour.max_at
            ));
        END IF;
    END LOOP;

    IF jsonb_array_length(changed_ranges) = 0 THEN
        RETURN NULL;
    END IF;

    WITH changed AS MATERIALIZED (
        SELECT *
        FROM jsonb_to_recordset(changed_ranges)
            AS c(bucket_start TIMESTAMPTZ, min_at TIMESTAMPTZ, max_at TIMESTAMPTZ)
    ), affected AS MATERIALIZED (
        SELECT part.* FROM changed c CROSS JOIN LATERAL (
            SELECT s.id, s.job_id, s.shard_index, s.status
            FROM admin_usage_report_job_shards s
            JOIN admin_usage_report_jobs j ON j.id = s.job_id
            WHERE s.bucket_start = c.bucket_start AND s.status IN ('running', 'ready')
              AND s.range_start <= c.max_at AND s.range_end > c.min_at
              AND j.end_at > c.min_at AND j.expires_at > clock_timestamp()
            ORDER BY s.job_id, s.id
            FOR UPDATE OF s
            OFFSET 0
        ) part
    ), reset AS (
        UPDATE admin_usage_report_job_shards s
        SET status = 'pending', attempts = 0, result = NULL, error_message = NULL,
            lease_token = NULL, lease_until = NULL,
            next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
        -- The generic join plan may scan every shard to update a few keys.
        -- These rows are already locked. Look up their primary keys directly.
        WHERE s.id = ANY (ARRAY(SELECT a.id FROM affected a))
        RETURNING s.job_id
    ), affected_jobs AS (
        SELECT a.job_id,
               COUNT(*) FILTER (WHERE a.status = 'ready') AS completed_removed
        FROM affected a
        GROUP BY a.job_id
    )
    UPDATE admin_usage_report_jobs j
    SET completed = GREATEST(0, j.completed - a.completed_removed::integer),
        status = CASE WHEN j.status = 'failed' THEN 'failed' ELSE 'pending' END,
        result = NULL,
        error_message = CASE WHEN j.status = 'failed' THEN j.error_message ELSE NULL END,
        aggregate_attempts = 0, aggregate_next_at = clock_timestamp(),
        aggregate_token = NULL, aggregate_lease_until = NULL,
        updated_at = clock_timestamp()
    FROM affected_jobs a
    WHERE j.id = a.job_id;
    RETURN NULL;
END;
$$;

-- Partition cleanup code must call this in the same transaction immediately
-- before dropping or detaching data that can overlap a report. The half-open
-- interval matches the report shard ranges. It also covers the online variant
-- of DETACH PARTITION, whose parent lock is compatible with the
-- catalog fence above. The following DROP then remains atomic with job
-- invalidation, so stale completed shards cannot be published or read.
CREATE OR REPLACE FUNCTION usage_report_invalidate_job_range(lo TIMESTAMPTZ, hi TIMESTAMPTZ) RETURNS VOID
LANGUAGE plpgsql AS $$
DECLARE
    changed_hour RECORD;
BEGIN
    IF lo IS NULL OR hi IS NULL THEN
        RAISE EXCEPTION 'invalid usage report invalidation range' USING ERRCODE = '22023';
    END IF;
    IF lo >= hi THEN
        RETURN;
    END IF;

    -- Keep the cache's existing per-hour shared fence and sorted acquisition
    -- order for every registered active shard in the dropped range.
    FOR changed_hour IN
        SELECT DISTINCT s.bucket_start
        FROM admin_usage_report_job_shards s
        JOIN admin_usage_report_jobs j ON j.id = s.job_id
        WHERE s.status IN ('running', 'ready')
          AND j.expires_at > clock_timestamp()
          AND s.range_start < hi
          AND s.range_end > lo
        ORDER BY s.bucket_start
    LOOP
        PERFORM usage_report_invalidate_hour(changed_hour.bucket_start);
    END LOOP;

    WITH affected AS MATERIALIZED (
        SELECT s.id, s.job_id, s.shard_index, s.status
        FROM admin_usage_report_job_shards s
        JOIN admin_usage_report_jobs j ON j.id = s.job_id
        WHERE s.status IN ('running', 'ready')
          AND j.expires_at > clock_timestamp()
          AND s.range_start < hi
          AND s.range_end > lo
        FOR UPDATE OF s
    ), reset AS (
        UPDATE admin_usage_report_job_shards s
        SET status = 'pending', attempts = 0, result = NULL, error_message = NULL,
            lease_token = NULL, lease_until = NULL,
            next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
        FROM affected a
        WHERE s.id = a.id
        RETURNING s.job_id
    ), affected_jobs AS (
        SELECT a.job_id,
               COUNT(*) FILTER (WHERE a.status = 'ready') AS completed_removed
        FROM affected a
        GROUP BY a.job_id
    )
    UPDATE admin_usage_report_jobs j
    SET completed = GREATEST(0, j.completed - a.completed_removed::integer),
        status = CASE WHEN j.status = 'failed' THEN 'failed' ELSE 'pending' END,
        result = NULL,
        error_message = CASE WHEN j.status = 'failed' THEN j.error_message ELSE NULL END,
        aggregate_attempts = 0, aggregate_next_at = clock_timestamp(),
        aggregate_token = NULL, aggregate_lease_until = NULL,
        updated_at = clock_timestamp()
    FROM affected_jobs a
    WHERE j.id = a.job_id;
END;
$$;

-- Retention watermarks change which facts are covered. They do not prove that
-- raw detail is gone, so invalidate overlapping slices for a raw rebuild.
CREATE OR REPLACE FUNCTION usage_report_invalidate_retention_change() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    old_floor TIMESTAMPTZ;
    new_floor TIMESTAMPTZ;
BEGIN
    IF TG_TABLE_NAME = 'usage_report_policy' THEN
        old_floor := OLD.discard_before;
        new_floor := NEW.discard_before;
    ELSE
        old_floor := OLD.expired_before;
        new_floor := NEW.expired_before;
    END IF;

    IF new_floor <= old_floor THEN
        RETURN NULL;
    END IF;

    PERFORM usage_report_invalidate_job_range(old_floor, new_floor);
    RETURN NULL;
END;
$$;

CREATE TRIGGER usage_report_invalidate_discard_floor
AFTER UPDATE OF discard_before ON usage_report_policy
FOR EACH ROW EXECUTE FUNCTION usage_report_invalidate_retention_change();
CREATE TRIGGER usage_report_invalidate_expired_floor
AFTER UPDATE OF expired_before ON usage_group_rollup_state
FOR EACH ROW EXECUTE FUNCTION usage_report_invalidate_retention_change();
