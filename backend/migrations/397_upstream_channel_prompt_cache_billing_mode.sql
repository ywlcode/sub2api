-- Existing channels keep upstream billing regardless of their observation setting.
ALTER TABLE upstream_channels
    ADD COLUMN IF NOT EXISTS prompt_cache_billing_mode TEXT NOT NULL DEFAULT 'upstream'
        CHECK (prompt_cache_billing_mode IN ('upstream', 'max_cache'));

COMMENT ON TABLE upstream_channels IS 'Explicit current analytics ownership, prompt-cache observation and customer cache billing policy for bound accounts. Routing and model-pricing channels are independent.';
COMMENT ON COLUMN upstream_channels.prompt_cache_billing_mode IS 'Customer billing for eligible OpenAI text usage. upstream uses reported cache reads. max_cache uses the larger of reported and reliably predicted cache reads, falling back to upstream when unavailable. Independent of observation logging.';
