package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/adapter"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
)

// Regression tests: each one fires concurrent requests at the real service and Postgres,
// and asserts money moved at the PSP exactly as often as it should.

func TestCapture_ParallelCapturesChargeOnce(t *testing.T) {
	svc, psp := newPaymentFixture(t)
	id := insertPayment(t, svc.db, models.PaymentStatusAuthorized, 1000)

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.CapturePayment(context.Background(), id)
		}(i)
	}
	wg.Wait()

	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrNotAuthorized) {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || psp.captures.Load() != 1 {
		t.Fatalf("want 1 successful capture and 1 PSP capture, got %d and %d", ok, psp.captures.Load())
	}
}

func TestRefund_ParallelRefundsNeverExceedAmount(t *testing.T) {
	svc, psp := newPaymentFixture(t)
	id := insertPayment(t, svc.db, models.PaymentStatusCaptured, 1000)

	var wg sync.WaitGroup
	errs := make([]error, 10)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.RefundPayment(context.Background(), id, 300)
		}(i)
	}
	wg.Wait()

	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	p, err := svc.GetPayment(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// 3 x 300 fits in 1000; a 4th would over-refund.
	if ok != 3 || psp.refunds.Load() != 3 || p.TotalRefunded != 900 {
		t.Fatalf("want 3 refunds totalling 900, got %d ok, %d PSP calls, total %d", ok, psp.refunds.Load(), p.TotalRefunded)
	}
	if p.Status != models.PaymentStatusPartiallyRefunded {
		t.Fatalf("want partially_refunded, got %s", p.Status)
	}
}

// Before CancelPayment locked the row, a capture and a cancel could both reach the PSP.
func TestCaptureVsCancel_OnlyOneReachesPSP(t *testing.T) {
	svc, psp := newPaymentFixture(t)

	for i := 0; i < 10; i++ {
		id := insertPayment(t, svc.db, models.PaymentStatusAuthorized, 500)
		before := psp.captures.Load() + psp.cancels.Load()

		var wg sync.WaitGroup
		var capErr, cancelErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, capErr = svc.CapturePayment(context.Background(), id) }()
		go func() { defer wg.Done(); _, cancelErr = svc.CancelPayment(context.Background(), id) }()
		wg.Wait()

		if calls := psp.captures.Load() + psp.cancels.Load() - before; calls != 1 {
			t.Fatalf("round %d: want exactly 1 PSP call, got %d (capture err %v, cancel err %v)", i, calls, capErr, cancelErr)
		}
		if (capErr == nil) == (cancelErr == nil) {
			t.Fatalf("round %d: want exactly one success, got capture %v, cancel %v", i, capErr, cancelErr)
		}
	}
}

func TestPSPIdempotencyKeys(t *testing.T) {
	svc, psp := newPaymentFixture(t)
	ctx := context.Background()

	capID := insertPayment(t, svc.db, models.PaymentStatusAuthorized, 1000)
	if _, err := svc.CapturePayment(ctx, capID); err != nil {
		t.Fatal(err)
	}
	refID := insertPayment(t, svc.db, models.PaymentStatusCaptured, 1000)
	for i := 0; i < 2; i++ {
		if _, err := svc.RefundPayment(ctx, refID, 100); err != nil {
			t.Fatal(err)
		}
	}

	want := []string{
		"capture:" + capID,
		fmt.Sprintf("refund:%s:0:100", refID),
		fmt.Sprintf("refund:%s:100:100", refID), // two equal refunds must not share a key
	}
	if fmt.Sprint(psp.keys) != fmt.Sprint(want) {
		t.Fatalf("PSP idempotency keys:\n got %v\nwant %v", psp.keys, want)
	}
}

func TestWebhook_DuplicateDeliveriesProcessedOnce(t *testing.T) {
	db := testDB(t)
	svc := NewWebhookService(db, nil, map[string]adapter.PSPAdapter{"fake": &fakePSP{}})
	payload := []byte(fmt.Sprintf(`{"id":"evt_%s","type":"test.event"}`, uuid.NewString()))

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = svc.IngestWebhookRetry(context.Background(), "fake", "test.event", payload)
		}(i)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("duplicate delivery should be accepted silently, got %v", err)
		}
	}
	var n int
	if err := db.QueryRow(context.Background(),
		`SELECT count(*) FROM webhook_events WHERE raw_payload = $1`, string(payload)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("want 1 stored webhook, got %d", n)
	}
}

// A payment the PSP declined never gets a psp_payment_id; reading it back used to fail on the NULL.
func TestGetPayment_DeclinedPaymentIsReadable(t *testing.T) {
	svc, _ := newPaymentFixture(t)
	id := insertPayment(t, svc.db, models.PaymentStatusFailed, 1000)
	if _, err := svc.db.Exec(context.Background(), `UPDATE payments SET psp_payment_id = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	p, err := svc.GetPayment(context.Background(), id)
	if err != nil || p.Status != models.PaymentStatusFailed {
		t.Fatalf("GetPayment on a declined payment: %v", err)
	}
}
