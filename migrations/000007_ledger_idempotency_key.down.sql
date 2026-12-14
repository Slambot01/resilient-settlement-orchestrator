DROP INDEX IF EXISTS idx_lt_idempotency_key;
ALTER TABLE ledger_transactions DROP COLUMN IF EXISTS idempotency_key;
