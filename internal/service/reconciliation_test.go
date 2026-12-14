package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/adapter"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
)

// statusPSP answers GetPaymentStatus from a table keyed by PSP payment ID.
type statusPSP struct {
	fakePSP
	answers map[string]*adapter.PSPStatusResponse
	err     error // returned for IDs not in answers
}

func (s *statusPSP) GetPaymentStatus(ctx context.Context, pspPaymentID string) (*adapter.PSPStatusResponse, error) {
	if a, ok := s.answers[pspPaymentID]; ok {
		return a, nil
	}
	return nil, s.err
}

// reconPayment inserts a payment for a PSP name unique to the test, so other tests' payments
// created today are not part of the run. Returns the payment ID and its PSP payment ID.
func reconPayment(t *testing.T, psp string, status models.PaymentStatus, amount int64) (string, string) {
	t.Helper()
	db := testDB(t)
	id := insertPayment(t, db, status, amount)
	if _, err := db.Exec(context.Background(), `UPDATE payments SET psp = $1 WHERE id = $2`, psp, id); err != nil {
		t.Fatal(err)
	}
	return id, "fake_" + id[:8]
}

func TestReconciliation_FlagsOnlyRealDiscrepancies(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	psp := "recon_" + uuid.NewString()[:8]
	answers := map[string]*adapter.PSPStatusResponse{}
	answer := func(pspID, status string, amount int64) {
		answers[pspID] = &adapter.PSPStatusResponse{PSPPaymentID: pspID, Status: status, Amount: amount}
	}

	_, p := reconPayment(t, psp, models.PaymentStatusCaptured, 1000)
	answer(p, "captured", 1000)
	_, p = reconPayment(t, psp, models.PaymentStatusPartiallyRefunded, 1000)
	answer(p, "captured", 1000) // PSPs keep partially refunded payments in their captured state
	_, p = reconPayment(t, psp, models.PaymentStatusRefunded, 1000)
	answer(p, "refunded", 1000)
	amountID, p := reconPayment(t, psp, models.PaymentStatusCaptured, 1000)
	answer(p, "captured", 900)
	statusID, p := reconPayment(t, psp, models.PaymentStatusAuthorized, 1000)
	answer(p, "captured", 1000)
	missingID, _ := reconPayment(t, psp, models.PaymentStatusCaptured, 1000)

	svc := NewReconciliationService(db, map[string]adapter.PSPAdapter{
		psp: &statusPSP{answers: answers, err: adapter.ErrPSPPaymentNotFound},
	})
	rec, err := svc.RunBatchReconciliation(ctx, psp, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if rec.TotalPayments != 6 || rec.MatchedCount != 3 || rec.DiscrepancyCount != 3 || rec.Status != models.ReconStatusCompleted {
		t.Fatalf("got total=%d matched=%d discrepancies=%d status=%s, want 6, 3, 3, completed",
			rec.TotalPayments, rec.MatchedCount, rec.DiscrepancyCount, rec.Status)
	}

	found, err := svc.GetDiscrepancies(ctx, rec.ID)
	if err != nil {
		t.Fatal(err) // the missing_in_psp row has a NULL psp_status, which used to fail the scan
	}
	got := map[string]models.DiscrepancyType{}
	for _, d := range found {
		got[d.PaymentID] = d.DiscrepancyType
	}
	want := map[string]models.DiscrepancyType{
		amountID:  models.DiscrepancyAmountMismatch,
		statusID:  models.DiscrepancyStatusMismatch,
		missingID: models.DiscrepancyMissingInPSP,
	}
	for id, typ := range want {
		if got[id] != typ {
			t.Errorf("payment %s: got %q, want %q", id, got[id], typ)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d discrepancies, want %d: %v", len(got), len(want), got)
	}
}

func TestReconciliation_PSPOutageFailsTheRunInsteadOfFlaggingPayments(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	psp := "recon_" + uuid.NewString()[:8]
	reconPayment(t, psp, models.PaymentStatusCaptured, 1000)

	svc := NewReconciliationService(db, map[string]adapter.PSPAdapter{
		psp: &statusPSP{err: errors.New("connection refused")},
	})
	if _, err := svc.RunBatchReconciliation(ctx, psp, time.Now().UTC()); err == nil {
		t.Fatal("want an error when the PSP is unreachable")
	}

	var status string
	var discrepancies int
	err := db.QueryRow(ctx, `
		SELECT r.status, (SELECT count(*) FROM reconciliation_discrepancies d WHERE d.reconciliation_record_id = r.id)
		FROM reconciliation_records r WHERE r.psp = $1`, psp).Scan(&status, &discrepancies)
	if err != nil {
		t.Fatal(err)
	}
	if status != string(models.ReconStatusFailed) || discrepancies != 0 {
		t.Fatalf("got status=%s discrepancies=%d, want failed, 0", status, discrepancies)
	}
}
