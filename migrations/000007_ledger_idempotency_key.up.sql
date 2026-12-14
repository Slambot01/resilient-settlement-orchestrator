-- One ledger transaction per business event (capture, each refund), however many code paths post it.
ALTER TABLE ledger_transactions ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(255);
CREATE UNIQUE INDEX IF NOT EXISTS idx_lt_idempotency_key ON ledger_transactions(idempotency_key);
