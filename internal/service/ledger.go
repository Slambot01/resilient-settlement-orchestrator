package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/pkg/tracing"
)

var ledgerTracer = tracing.Tracer("service.ledger")

type LedgerService struct {
	db *pgxpool.Pool
}

func NewLedgerService(db *pgxpool.Pool) *LedgerService {
	return &LedgerService{db: db}
}

// PostLedgerTransaction records a double-entry ledger transaction in its own database transaction.
func (s *LedgerService) PostLedgerTransaction(ctx context.Context, req models.PostTransactionRequest) error {
	ctx, span := ledgerTracer.Start(ctx, "ledger.post_transaction",
		trace.WithAttributes(
			attribute.String("ledger.payment_id", req.PaymentID),
			attribute.String("ledger.transaction_type", req.TransactionType),
			attribute.Int("ledger.entry_count", len(req.Entries)),
		),
	)
	defer span.End()

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("beginning db transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit

	if _, err := postLedgerTx(ctx, tx, req); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing ledger transaction: %w", err)
	}
	return nil
}

// postLedgerTx validates and writes a double-entry transaction inside the caller's tx, so the
// ledger commits or rolls back together with the payment change that caused it.
// Accounts are locked in account-code order: two postings touching the same accounts in
// opposite order would otherwise deadlock. posted is false when the idempotency key was already used.
func postLedgerTx(ctx context.Context, tx pgx.Tx, req models.PostTransactionRequest) (posted bool, err error) {
	if len(req.Entries) < 2 {
		return false, fmt.Errorf("ledger transaction requires at least 2 entries for double-entry bookkeeping")
	}

	var totalDebit, totalCredit int64
	for _, entry := range req.Entries {
		if entry.Debit < 0 || entry.Credit < 0 {
			return false, fmt.Errorf("negative entry amounts are not allowed")
		}
		if entry.Debit > 0 && entry.Credit > 0 {
			return false, fmt.Errorf("an entry cannot have both debit and credit")
		}
		totalDebit += entry.Debit
		totalCredit += entry.Credit
	}
	if totalDebit != totalCredit {
		return false, fmt.Errorf("double-entry validation failed: debits (%d) do not equal credits (%d)", totalDebit, totalCredit)
	}

	now := time.Now().UTC()
	txID := uuid.NewString()

	tag, err := tx.Exec(ctx, `
		INSERT INTO ledger_transactions (id, payment_id, transaction_type, status, idempotency_key, created_at, posted_at)
		VALUES ($1, $2, $3, $4, $5, $6, $6)
		ON CONFLICT (idempotency_key) DO NOTHING
	`, txID, nilIfEmpty(req.PaymentID), req.TransactionType, models.TxStatusPosted, nilIfEmpty(req.IdempotencyKey), now)
	if err != nil {
		return false, fmt.Errorf("inserting ledger transaction: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil // already posted under this key
	}

	entries := slices.Clone(req.Entries)
	slices.SortStableFunc(entries, func(a, b models.EntryLine) int { return strings.Compare(a.AccountCode, b.AccountCode) })

	for _, entry := range entries {
		var accountID string
		var currentBalance int64
		var accType models.AccountType
		err = tx.QueryRow(ctx, `
			SELECT id, current_balance, account_type
			FROM ledger_accounts
			WHERE account_code = $1
			FOR UPDATE
		`, entry.AccountCode).Scan(&accountID, &currentBalance, &accType)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, fmt.Errorf("%w: %s", ErrAccountNotFound, entry.AccountCode)
			}
			return false, fmt.Errorf("locking account %s: %w", entry.AccountCode, err)
		}

		// Assets/Expenses have a normal debit balance, Liabilities/Revenue a normal credit balance.
		newBalance := currentBalance
		switch accType {
		case models.AccountTypeAsset, models.AccountTypeExpense:
			newBalance += entry.Debit - entry.Credit
		case models.AccountTypeLiability, models.AccountTypeRevenue:
			newBalance += entry.Credit - entry.Debit
		}

		_, err = tx.Exec(ctx, `UPDATE ledger_accounts SET current_balance = $1 WHERE id = $2`, newBalance, accountID)
		if err != nil {
			return false, fmt.Errorf("updating account balance %s: %w", entry.AccountCode, err)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO ledger_entries (id, transaction_id, account_id, debit, credit, running_balance, description, reference_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`, uuid.NewString(), txID, accountID, entry.Debit, entry.Credit, newBalance, entry.Description, entry.ReferenceID, now)
		if err != nil {
			return false, fmt.Errorf("inserting ledger entry for %s: %w", entry.AccountCode, err)
		}
	}
	return true, nil
}

// captureLedgerTx books a capture: the PSP owes us the money (asset up) and we owe the merchant (liability up).
func captureLedgerTx(paymentID string, amount int64) models.PostTransactionRequest {
	return models.PostTransactionRequest{
		PaymentID:       paymentID,
		TransactionType: "payment_capture",
		IdempotencyKey:  "capture:" + paymentID,
		Entries: []models.EntryLine{
			{AccountCode: models.AccPSPSettlement, Debit: amount, Description: "Payment captured", ReferenceID: paymentID},
			{AccountCode: models.AccMerchantPayable, Credit: amount, Description: "Payment captured", ReferenceID: paymentID},
		},
	}
}

// refundLedgerTx reverses part of a capture: we owe the merchant less and the PSP owes us less.
// Keyed on the PSP's refund ID, which both the API response and the refund webhook carry.
func refundLedgerTx(paymentID, pspRefundID string, amount int64) models.PostTransactionRequest {
	return models.PostTransactionRequest{
		PaymentID:       paymentID,
		TransactionType: "refund",
		IdempotencyKey:  "refund:" + pspRefundID,
		Entries: []models.EntryLine{
			{AccountCode: models.AccMerchantPayable, Debit: amount, Description: "Payment refunded", ReferenceID: paymentID},
			{AccountCode: models.AccPSPSettlement, Credit: amount, Description: "Payment refunded", ReferenceID: paymentID},
		},
	}
}

// GetAccountBalance retrieves the current balance for an account without locking.
func (s *LedgerService) GetAccountBalance(ctx context.Context, accountCode string) (*models.BalanceResponse, error) {
	var resp models.BalanceResponse
	err := s.db.QueryRow(ctx, `
		SELECT account_code, account_name, account_type, current_balance, currency
		FROM ledger_accounts
		WHERE account_code = $1
	`, accountCode).Scan(&resp.AccountCode, &resp.AccountName, &resp.AccountType, &resp.CurrentBalance, &resp.Currency)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountCode)
		}
		return nil, fmt.Errorf("querying account balance: %w", err)
	}

	return &resp, nil
}

// LedgerEntryRow is a flat row for displaying ledger entries in the dashboard.
type LedgerEntryRow struct {
	ID             string    `json:"id"`
	TransactionID  string    `json:"transaction_id"`
	AccountCode    string    `json:"account_code"`
	AccountName    string    `json:"account_name"`
	Debit          int64     `json:"debit"`
	Credit         int64     `json:"credit"`
	RunningBalance int64     `json:"running_balance"`
	Description    *string   `json:"description,omitempty"`
	TxType         string    `json:"transaction_type"`
	CreatedAt      time.Time `json:"created_at"`
}

// GetRecentEntries returns the most recent ledger entries with account info.
func (s *LedgerService) GetRecentEntries(ctx context.Context, limit, offset int) ([]LedgerEntryRow, error) {
	rows, err := s.db.Query(ctx, `
		SELECT e.id, e.transaction_id, a.account_code, a.account_name,
			e.debit, e.credit, e.running_balance, e.description,
			t.transaction_type, e.created_at
		FROM ledger_entries e
		JOIN ledger_accounts a ON a.id = e.account_id
		JOIN ledger_transactions t ON t.id = e.transaction_id
		ORDER BY e.created_at DESC
		LIMIT $1 OFFSET $2
	`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("querying ledger entries: %w", err)
	}
	defer rows.Close()

	var result []LedgerEntryRow
	for rows.Next() {
		var r LedgerEntryRow
		if err := rows.Scan(&r.ID, &r.TransactionID, &r.AccountCode, &r.AccountName,
			&r.Debit, &r.Credit, &r.RunningBalance, &r.Description,
			&r.TxType, &r.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating ledger entries: %w", err)
	}

	return result, nil
}
