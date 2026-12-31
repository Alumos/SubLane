-- Covering and partial indexes for hot-path allocation accounting, requests, and minute usage,
-- plus removal of a redundant index that duplicates the primary key prefix.

CREATE INDEX IF NOT EXISTS allocation_entries_exposure_member
    ON allocation_entries(scheme_id, user_id, mode, started_at, state)
    WHERE state IN ('active', 'pending');

CREATE INDEX IF NOT EXISTS allocation_entries_member_settled_cov
    ON allocation_entries(scheme_id, user_id, mode, started_at, cost, input_tokens, output_tokens)
    WHERE state = 'settled';

CREATE INDEX IF NOT EXISTS allocation_entries_group_settled_cov
    ON allocation_entries(scheme_id, mode, started_at, cost)
    WHERE state = 'settled';

CREATE INDEX IF NOT EXISTS request_records_group_started_id
    ON request_records(group_id, started_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS usage_minutes_user_minute_key
    ON usage_minutes(tenant_id, user_id, minute, key_id);

DROP INDEX IF EXISTS usage_account_hourly_tenant_hour;
