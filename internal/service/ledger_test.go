package service

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/adapter"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
)

// ledgerFor returns how many ledger transactions of each type a payment has, and the net amount
// booked on PSP_SETTLEMENT for it (captures minus refunds).
func ledgerFor(t *testing.T, db *pgxpool.Pool, paymentID string) (captures, refunds int, settlementNet int64) {
	t.Helper()
	ctx := context.Background()
	err := db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE transaction_type = 'payment_capture'),
		       count(*) FILTER (WHERE transaction_type = 'refund')
		FROM ledger_transactions WHERE payment_id = $1`, paymentID).Scan(&captures, &refunds)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRow(ctx, `
		SELECT COALESCE(SUM(e.debit - e.credit), 0)
		FROM ledger_entries e
		JOIN ledger_transactions lt ON lt.id = e.transaction_id
		JOIN ledger_accounts a ON a.id = e.account_id
		WHERE lt.payment_id = $1 AND a.account_code = $2`, paymentID, models.AccPSPSettlement).Scan(&settlementNet)
	if err != nil {
		t.Fatal(err)
	}
	return captures, refunds, settlementNet
}

func TestLedger_APIAndWebhookBookEachEventOnce(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	psp := &fakePSP{}
	router := NewPaymentRouter()
	router.RegisterAdapter("mock", psp) // the webhook parser knows the mock payload shape
	payments := NewPaymentService(db, router, nil, nil)
	webhooks := NewWebhookService(db, nil, map[string]adapter.PSPAdapter{"mock": psp})

	id := insertPayment(t, db, models.PaymentStatusAuthorized, 1000)
	if _, err := db.Exec(ctx, `UPDATE payments SET psp = 'mock' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	var pspPaymentID string
	if err := db.QueryRow(ctx, `SELECT psp_payment_id FROM payments WHERE id = $1`, id).Scan(&pspPaymentID); err != nil {
		t.Fatal(err)
	}
	webhook := func(event, body string) {
		t.Helper()
		if err := webhooks.IngestWebhookRetry(ctx, "mock", event, []byte(body)); err != nil {
			t.Fatalf("%s webhook: %v", event, err)
		}
	}

	// API capture, then the PSP's capture webhook for the same payment.
	if _, err := payments.CapturePayment(ctx, id); err != nil {
		t.Fatal(err)
	}
	webhook("payment.captured", fmt.Sprintf(`{"payment_id":%q}`, pspPaymentID))

	// API refund, then the PSP's webhook confirming that same refund.
	if _, err := payments.RefundPayment(ctx, id, 300); err != nil {
		t.Fatal(err)
	}
	var refundKey string
	if err := db.QueryRow(ctx, `SELECT idempotency_key FROM ledger_transactions WHERE payment_id = $1 AND transaction_type = 'refund'`, id).Scan(&refundKey); err != nil {
		t.Fatal(err)
	}
	webhook("refund.processed", fmt.Sprintf(`{"payment_id":%q,"refund_id":%q,"amount":300}`, pspPaymentID, refundKey[len("refund:"):]))

	if c, r, net := ledgerFor(t, db, id); c != 1 || r != 1 || net != 700 {
		t.Fatalf("after confirmations: captures=%d refunds=%d settlement=%d, want 1, 1, 700", c, r, net)
	}

	// A refund made in the PSP dashboard reaches us only as a webhook: it must be booked.
	webhook("refund.processed", fmt.Sprintf(`{"payment_id":%q,"refund_id":"rfnd_dashboard_%s","amount":200}`, pspPaymentID, uuid.NewString()[:8]))

	if c, r, net := ledgerFor(t, db, id); c != 1 || r != 2 || net != 500 {
		t.Fatalf("after dashboard refund: captures=%d refunds=%d settlement=%d, want 1, 2, 500", c, r, net)
	}
	got, err := payments.GetPayment(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != models.PaymentStatusPartiallyRefunded || got.TotalRefunded != 500 {
		t.Fatalf("payment: status=%s refunded=%d, want partially_refunded, 500", got.Status, got.TotalRefunded)
	}
}

func TestLedger_ParallelRefundsBookOnlyWhatWasRefunded(t *testing.T) {
	ctx := context.Background()
	svc, _ := newPaymentFixture(t)
	id := insertPayment(t, svc.db, models.PaymentStatusAuthorized, 1000)
	if _, err := svc.CapturePayment(ctx, id); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.RefundPayment(ctx, id, 300) // 3 succeed, the rest exceed the remaining amount
		}()
	}
	wg.Wait()

	if c, r, net := ledgerFor(t, svc.db, id); c != 1 || r != 3 || net != 100 {
		t.Fatalf("captures=%d refunds=%d settlement=%d, want 1, 3, 100", c, r, net)
	}
}

// Postings that list the same two accounts in opposite order used to lock them in that order,
// which Postgres resolves by killing one transaction with a deadlock error.
func TestLedger_OppositeOrderPostingsDoNotDeadlock(t *testing.T) {
	ledger := NewLedgerService(testDB(t))
	a, b := models.AccMerchantReceivable, models.AccCustomerDeposit

	var wg sync.WaitGroup
	errs := make([]error, 40)
	for i := range errs {
		first, second := a, b
		if i%2 == 1 {
			first, second = b, a
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = ledger.PostLedgerTransaction(context.Background(), models.PostTransactionRequest{
				TransactionType: "test",
				Entries: []models.EntryLine{
					{AccountCode: first, Debit: 1},
					{AccountCode: second, Credit: 1},
				},
			})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("posting failed: %v", err)
		}
	}
}

func TestLedger_RejectsInvalidTransactions(t *testing.T) {
	ledger := NewLedgerService(testDB(t))
	recv, dep := models.AccMerchantReceivable, models.AccCustomerDeposit
	cases := map[string][]models.EntryLine{
		"single entry":    {{AccountCode: recv, Debit: 10}},
		"unbalanced":      {{AccountCode: recv, Debit: 10}, {AccountCode: dep, Credit: 9}},
		"negative":        {{AccountCode: recv, Debit: -10}, {AccountCode: dep, Credit: -10}},
		"both sides":      {{AccountCode: recv, Debit: 10, Credit: 10}, {AccountCode: dep, Credit: 0}},
		"unknown account": {{AccountCode: "NOPE", Debit: 10}, {AccountCode: dep, Credit: 10}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			err := ledger.PostLedgerTransaction(context.Background(), models.PostTransactionRequest{TransactionType: "test", Entries: entries})
			if err == nil {
				t.Fatal("want an error")
			}
		})
	}
}
