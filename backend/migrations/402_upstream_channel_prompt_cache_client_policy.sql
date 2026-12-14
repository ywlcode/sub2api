-- Keep both lists when switching modes. Fence pre-policy confirmations for
-- channels where the new default changes billing, once on first install.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_attribute
        WHERE attrelid = 'upstream_channels'::regclass
          AND attname = 'prompt_cache_client_policy' AND NOT attisdropped
    ) THEN
        ALTER TABLE upstream_channels
            ADD COLUMN prompt_cache_client_policy JSONB NOT NULL
            DEFAULT '{"mode":"blacklist","blacklist":["ZCode","claude","Go-http-client","python-httpx"],"whitelist":["codex"]}'::jsonb
            CHECK ((
                jsonb_typeof(prompt_cache_client_policy) = 'object'
                AND prompt_cache_client_policy->>'mode' IN ('all', 'blacklist', 'whitelist')
                AND jsonb_typeof(prompt_cache_client_policy->'blacklist') = 'array'
                AND jsonb_typeof(prompt_cache_client_policy->'whitelist') = 'array'
            ) IS TRUE);
        UPDATE upstream_channels SET revision = revision + 1, updated_at = CURRENT_TIMESTAMP
        WHERE prompt_cache_billing_mode = 'max_cache';
    END IF;
END
$$;

COMMENT ON COLUMN upstream_channels.prompt_cache_client_policy IS
    'Client eligibility for max_cache billing. Excluded clients use upstream cache reads. Independent of shadow observation.';
