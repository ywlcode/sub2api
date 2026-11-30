-- Retire optional automation without deleting financial or monitor history.
-- Only the monitor's independent pause is released; manual schedulable flags,
-- cooldowns, AI Ops pauses, credited balances and receivables remain intact.
WITH retired AS (
    UPDATE account_performance_monitors
    SET config = jsonb_set(config, '{enabled}', 'false'::jsonb),
        paused = false,
        revision = revision + 1,
        updated_at = NOW()
    WHERE paused OR config->>'enabled' = 'true'
    RETURNING account_id
)
INSERT INTO scheduler_outbox (event_type, account_id)
SELECT 'account_changed', account_id FROM retired;

UPDATE auto_credit_config
SET enabled = false,
    notify_email = false,
    version = version + 1
WHERE enabled OR notify_email;
