ALTER TABLE sep_executions
    ADD COLUMN video_poll_after TIMESTAMPTZ,
    ADD COLUMN video_poll_lease_until TIMESTAMPTZ;

CREATE INDEX sep_executions_stale_billing_idx
    ON sep_executions (updated_at, id)
    WHERE fee_status='pending' AND execution_status IN ('received','running','unknown');
