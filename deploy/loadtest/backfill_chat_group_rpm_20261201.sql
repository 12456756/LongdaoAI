\set ON_ERROR_STOP on
\if :{?apply}
\else
    \set apply off
\endif

BEGIN;
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '20s';
SET LOCAL idle_in_transaction_session_timeout = '30s';

DO $$
BEGIN
    IF current_database() <> 'longdao_loadtest' THEN
        RAISE EXCEPTION 'This backfill is restricted to longdao_loadtest';
    END IF;
END
$$;

CREATE TEMP TABLE rpm_backfill_targets (id varchar(64) PRIMARY KEY) ON COMMIT DROP;

-- Lock the same execution rows used by upstream dispatch and fee finalization.
INSERT INTO rpm_backfill_targets
SELECT x.id
FROM sep_executions x
JOIN sep_enterprises e ON e.id = x.enterprise_pk
WHERE x.kind = 'chat' AND x.billing_origin = 'sep'
  AND x.request_path = '/v1/chat/completions'
  AND x.created_at >= '2026-12-01 05:46:48+00'::timestamptz
  AND x.created_at < '2026-12-01 05:48:56+00'::timestamptz
  AND (
      SELECT count(*) FROM ops_error_logs o
      WHERE o.client_request_id = x.client_request_id
        AND o.api_key_id = x.api_key_id AND o.user_id = e.user_id AND o.group_id = x.group_id
        AND o.request_path = x.request_path
        AND o.created_at BETWEEN x.created_at AND x.created_at + interval '10 seconds'
        AND o.status_code = 429 AND o.error_message = 'group requests-per-minute limit exceeded'
        AND o.upstream_status_code IS NULL AND o.account_id IS NULL
  ) = 1
ORDER BY x.id
FOR UPDATE OF x;

DO $$
BEGIN
    IF (SELECT count(*) FROM rpm_backfill_targets) <> 250 THEN
        RAISE EXCEPTION 'Expected exactly 250 matching rejection records';
    END IF;
END
$$;

WITH updated AS (
    UPDATE sep_executions x
    SET execution_status = 'failed',
        fee_status = 'final',
        billing_error = '',
        gross_usd = 0,
        gross_cny = 0,
        bill_id = 'bill_' || replace(gen_random_uuid()::text, '-', '')
            || left(replace(gen_random_uuid()::text, '-', ''), 16),
        bill_version = 1,
        fee_evidence_hash = encode(sha256(convert_to('sep-chat-group-rpm-backfill-20261201:' || x.id, 'UTF8')), 'hex'),
        usage = '{"input_tokens":0,"output_tokens":0,"cache_creation_tokens":0,"cache_read_tokens":0,"image_count":0}',
        finalized_at = now(),
        updated_at = now(),
        resource_version = x.resource_version + 1
    FROM rpm_backfill_targets t
    WHERE x.id = t.id AND x.execution_status = 'unknown' AND x.fee_status = 'reconciling'
      AND x.dispatched_at IS NULL AND x.account_id IS NULL AND x.provider_request_id IS NULL AND x.task_id IS NULL
      AND x.usage IS NULL AND x.pending_usage IS NULL
      AND x.gross_usd IS NULL AND x.gross_cny IS NULL AND x.bill_id IS NULL AND x.fee_evidence_hash IS NULL
      AND NOT EXISTS (SELECT 1 FROM usage_logs u WHERE u.api_key_id = x.api_key_id AND u.request_id = x.id)
      AND NOT EXISTS (
          SELECT 1 FROM usage_billing_dedup d
          WHERE d.api_key_id = x.api_key_id AND d.request_id IN (x.id, 'sep-account:' || x.id)
      )
      AND NOT EXISTS (
          SELECT 1 FROM usage_billing_dedup_archive d
          WHERE d.api_key_id = x.api_key_id AND d.request_id IN (x.id, 'sep-account:' || x.id)
      )
      AND NOT EXISTS (SELECT 1 FROM sep_settlements s WHERE s.execution_pk = x.id)
      AND NOT EXISTS (SELECT 1 FROM sep_pending_settlements s WHERE s.execution_pk = x.id)
      AND NOT EXISTS (
          SELECT 1 FROM sep_ledger l WHERE l.enterprise_pk = x.enterprise_pk AND l.execution_id = x.execution_id
      )
    RETURNING x.id
)
SELECT count(*) AS new_zero_bills FROM updated;

DO $$
BEGIN
    IF (SELECT count(DISTINCT x.bill_id)
        FROM sep_executions x JOIN rpm_backfill_targets t ON t.id = x.id
        WHERE x.execution_status = 'failed' AND x.fee_status = 'final'
          AND x.gross_cny = 0 AND x.gross_usd = 0 AND x.bill_version = 1 AND x.finalized_at IS NOT NULL
          AND x.fee_evidence_hash = encode(
              sha256(convert_to('sep-chat-group-rpm-backfill-20261201:' || x.id, 'UTF8')), 'hex'
          )) <> 250 THEN
        RAISE EXCEPTION 'Backfill conditions changed; the transaction will not be committed';
    END IF;
END
$$;

SELECT count(*) AS verified_zero_bills, sum(x.gross_cny) AS amount_cny
FROM sep_executions x JOIN rpm_backfill_targets t ON t.id = x.id;

\if :apply
    COMMIT;
\else
    ROLLBACK;
\endif
