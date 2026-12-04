-- Ops-configurable rate settings per fiat currency, edited through
-- PATCH /v2/admin/rates/{fiat}/settings. A currency with no row uses the
-- code defaults (rate.DefaultSpreadPercent, no DB alert recipients).
--   spread_percent: taken off the selected market rate (Quidax sell) before
--     it is quoted on GET /rate/{fiat} or locked by LockRate.
--   alert_emails: who cmd/ratefetcher emails Quidax failure digests to.
CREATE TABLE rate_settings (
    fiat_currency  TEXT PRIMARY KEY,
    spread_percent NUMERIC(7, 4) NOT NULL DEFAULT 1.0
                   CHECK (spread_percent >= 0 AND spread_percent < 100),
    alert_emails   TEXT[] NOT NULL DEFAULT '{}',
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Which spread a lock was priced with, for audit. NULL on locks made before
-- this migration (they all used the old fixed 1%).
ALTER TABLE rate_locks ADD COLUMN spread_percent NUMERIC(7, 4);
