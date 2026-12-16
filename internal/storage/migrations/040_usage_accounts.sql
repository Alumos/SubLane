-- Per-account hourly usage rollup so usage statistics can break down requests, tokens, and
-- estimated USD cost by upstream account over the full 90-day retention window.
CREATE TABLE IF NOT EXISTS usage_account_hourly (
 tenant_id INTEGER NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
 hour INTEGER NOT NULL,
 user_id INTEGER NOT NULL,
 key_id INTEGER NOT NULL DEFAULT 0 CHECK(key_id>=0),
 group_id INTEGER NOT NULL,
 account_id TEXT NOT NULL,
 provider TEXT NOT NULL,
 model TEXT NOT NULL CHECK(length(model)<=180),
 requests INTEGER NOT NULL DEFAULT 0 CHECK(requests>=0),
 completed INTEGER NOT NULL DEFAULT 0 CHECK(completed>=0),
 incomplete INTEGER NOT NULL DEFAULT 0 CHECK(incomplete>=0),
 errors INTEGER NOT NULL DEFAULT 0 CHECK(errors>=0),
 canceled INTEGER NOT NULL DEFAULT 0 CHECK(canceled>=0),
 rejected INTEGER NOT NULL DEFAULT 0 CHECK(rejected>=0),
 duration_ms INTEGER NOT NULL DEFAULT 0 CHECK(duration_ms>=0),
 input_tokens INTEGER NOT NULL DEFAULT 0 CHECK(input_tokens>=0),
 output_tokens INTEGER NOT NULL DEFAULT 0 CHECK(output_tokens>=0),
 cached_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_tokens>=0),
 input_reported INTEGER NOT NULL DEFAULT 0 CHECK(input_reported>=0),
 output_reported INTEGER NOT NULL DEFAULT 0 CHECK(output_reported>=0),
 cached_reported INTEGER NOT NULL DEFAULT 0 CHECK(cached_reported>=0),
 PRIMARY KEY(tenant_id,hour,user_id,key_id,group_id,account_id,provider,model)
);

CREATE INDEX IF NOT EXISTS usage_account_hourly_tenant_hour ON usage_account_hourly(tenant_id,hour);
CREATE INDEX IF NOT EXISTS usage_account_hourly_user ON usage_account_hourly(tenant_id,user_id,hour);
CREATE INDEX IF NOT EXISTS usage_account_hourly_retention ON usage_account_hourly(hour);

-- Backfill recent retained request records so per-account usage is immediately populated on upgrade.
INSERT OR IGNORE INTO usage_account_hourly(
 tenant_id,hour,user_id,key_id,group_id,account_id,provider,model,
 requests,completed,incomplete,errors,canceled,rejected,duration_ms,
 input_tokens,output_tokens,cached_tokens,input_reported,output_reported,cached_reported
)
SELECT
 g.tenant_id,
 r.started_at - (r.started_at % 3600) AS hour,
 r.user_id,
 r.key_id,
 r.group_id,
 r.account_id,
 r.provider,
 CASE
  WHEN r.provider != '' AND r.model != '' AND instr(r.model, r.provider || '/') != 1 THEN r.provider || '/' || r.model
  ELSE r.model
 END AS model,
 COUNT(*),
 SUM(CASE WHEN r.outcome = 'success' THEN 1 ELSE 0 END),
 SUM(CASE WHEN r.outcome = 'incomplete' THEN 1 ELSE 0 END),
 SUM(CASE WHEN r.outcome = 'error' THEN 1 ELSE 0 END),
 SUM(CASE WHEN r.outcome = 'canceled' THEN 1 ELSE 0 END),
 SUM(CASE WHEN r.outcome = 'rejected' THEN 1 ELSE 0 END),
 SUM(r.duration_ms),
 SUM(COALESCE(r.input_tokens, 0)),
 SUM(COALESCE(r.output_tokens, 0)),
 SUM(COALESCE(r.cached_tokens, 0)),
 SUM(CASE WHEN r.input_tokens IS NOT NULL THEN 1 ELSE 0 END),
 SUM(CASE WHEN r.output_tokens IS NOT NULL THEN 1 ELSE 0 END),
 SUM(CASE WHEN r.cached_tokens IS NOT NULL THEN 1 ELSE 0 END)
FROM request_records r
JOIN account_groups g ON g.id = r.group_id
WHERE r.user_id > 0 AND r.account_id != ''
GROUP BY g.tenant_id, hour, r.user_id, r.key_id, r.group_id, r.account_id, r.provider, model;
