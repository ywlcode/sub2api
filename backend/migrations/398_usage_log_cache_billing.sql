-- Existing rows keep their original reporting and billing basis. No backfill.
ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS cache_billing jsonb;
COMMENT ON COLUMN usage_logs.cache_billing IS
    'Immutable request-time upstream/effective usage, cache policy decision and upstream base cost. NULL means legacy billing.';

-- The primary regional ledger inserts the usage row and its first decision in
-- two statements of one transaction. An assigned decision can never be replaced
-- or cleared. Legacy writers and duplicate deliveries leave historical NULLs alone.
CREATE OR REPLACE FUNCTION reject_usage_log_cache_billing_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'usage log cache billing decision is immutable';
END;
$$;
DROP TRIGGER IF EXISTS usage_log_cache_billing_immutable ON usage_logs;
CREATE TRIGGER usage_log_cache_billing_immutable BEFORE UPDATE OF cache_billing ON usage_logs
    FOR EACH ROW WHEN (OLD.cache_billing IS NOT NULL AND OLD.cache_billing IS DISTINCT FROM NEW.cache_billing)
    EXECUTE FUNCTION reject_usage_log_cache_billing_change();
