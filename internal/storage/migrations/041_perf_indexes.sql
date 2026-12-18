-- Hot-path partial and composite indexes to eliminate full-scheme and full-table scans.
CREATE INDEX IF NOT EXISTS allocation_entries_active_scheme
    ON allocation_entries(scheme_id, mode, started_at, request_id)
    WHERE state='active';

CREATE INDEX IF NOT EXISTS allocation_entries_pending_scheme
    ON allocation_entries(scheme_id, started_at DESC, request_id DESC)
    WHERE state='pending';

CREATE INDEX IF NOT EXISTS allocation_entries_group_settled
    ON allocation_entries(scheme_id, mode, started_at)
    WHERE state='settled';

CREATE INDEX IF NOT EXISTS allocation_entries_revision
    ON allocation_entries(revision_id);

CREATE INDEX IF NOT EXISTS request_records_group_time
    ON request_records(group_id, started_at);

CREATE INDEX IF NOT EXISTS audit_events_tenant_created
    ON audit_events(tenant_id, created_at);

CREATE INDEX IF NOT EXISTS account_affinity_derived_expiry
    ON account_affinity(expires_at)
    WHERE derived=1;

CREATE INDEX IF NOT EXISTS account_affinity_group
    ON account_affinity(group_id);
