package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/adapter"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/pkg/retry"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/pkg/tracing"
	appPubSub "github.com/Slambot01/resilient-settlement-orchestrator/internal/pubsub"
)

var paymentTracer = tracing.Tracer("service.payment")

type PaymentService struct {
	db     *pgxpool.Pool
	router *PaymentRouter
	ledger *LedgerService
	pubsub *appPubSub.Client // nil when Pub/Sub is disabled
}

func NewPaymentService(db *pgxpool.Pool, router *PaymentRouter, ledger *LedgerService, pubsubClient *appPubSub.Client) *PaymentService {
	return &PaymentService{
		db:     db,
		router: router,
		ledger: ledger,
		pubsub: pubsubClient,
	}
}

// CreatePayment handles the initial payment creation flow.
func (s *PaymentService) CreatePayment(ctx context.Context, req models.CreatePaymentRequest) (*models.PaymentResponse, error) {
	ctx, span := paymentTracer.Start(ctx, "payment.create")
	defer span.End()

	paymentID := uuid.NewString()
	now := time.Now().UTC()

	span.SetAttributes(
		attribute.String("payment.id", paymentID),
		attribute.Int64("payment.amount", req.Amount),
		attribute.String("payment.currency", req.Currency),
		attribute.String("payment.merchant_id", req.MerchantID),
	)

	// 1. Route the payment
	decision, pspAdapter, err := s.router.Route(ctx, req)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("routing payment: %w", err)
	}

	span.SetAttributes(
		attribute.String("payment.psp", string(decision.SelectedPSP)),
		attribute.String("payment.routing_rule", decision.RuleName),
		attribute.String("payment.routing_reason", decision.Reason),
	)

	// 2. Insert initial payment record (Created) within a tx
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO payments (id, merchant_id, order_id, amount, currency, status, psp, customer_email, customer_name, customer_phone, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)
	`, paymentID, req.MerchantID, req.OrderID, req.Amount, req.Currency, models.PaymentStatusCreated, decision.SelectedPSP, req.CustomerEmail, req.CustomerName, req.CustomerPhone, req.Metadata, now)

	if err != nil {
		tx.Rollback(ctx)
		return nil, fmt.Errorf("inserting payment: %w", err)
	}

	// Insert initial state transition
	transitionID := uuid.NewString()
	_, err = tx.Exec(ctx, `
		INSERT INTO payment_state_transitions (id, payment_id, from_status, to_status, reason, triggered_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, transitionID, paymentID, "", models.PaymentStatusCreated, "Payment initialized", "system", now)

	if err != nil {
		tx.Rollback(ctx)
		return nil, fmt.Errorf("inserting transition: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit tx: %w", err)
	}

	// 3. Call the PSP Adapter with retry
	pspReq := adapter.PSPPaymentRequest{
		Amount:        req.Amount,
		Currency:      req.Currency,
		Description:   "Order " + req.OrderID,
		OrderID:       req.OrderID,
		CustomerEmail: req.CustomerEmail,
	}

	var pspRes *adapter.PSPPaymentResponse
	var pspErr error

	retryCfg := retry.DefaultConfig()
	pspErr = retry.Do(ctx, retryCfg, "psp_create_payment", func(ctx context.Context) error {
		res, err := pspAdapter.CreatePayment(ctx, pspReq)
		if err != nil {
			return err
		}
		pspRes = res
		return nil
	})

	// Record final outcome on the circuit breaker (after all retries)
	if pspErr != nil {
		s.router.RecordFailure(decision.SelectedPSP)
	} else {
		s.router.RecordSuccess(decision.SelectedPSP)
	}

	// 4. Update status based on PSP response
	finalStatus := models.PaymentStatusAuthorized
	var pspPaymentID string
	var reason string

	if pspErr != nil {
		finalStatus = models.PaymentStatusFailed
		reason = pspErr.Error()
	} else {
		pspPaymentID = pspRes.PSPPaymentID
		reason = "PSP authorization successful"
	}

	err = s.updatePaymentState(ctx, paymentID, models.PaymentStatusCreated, finalStatus, pspPaymentID, reason, "system")
	if err != nil {
		return nil, fmt.Errorf("updating final state: %w", err)
	}

	if pspErr != nil {
		span.RecordError(pspErr)
		span.SetStatus(codes.Error, pspErr.Error())
		return nil, fmt.Errorf("psp failed: %w", pspErr)
	}

	return s.GetPayment(ctx, paymentID)
}

// GetPayment fetches a payment and its transition history.
func (s *PaymentService) GetPayment(ctx context.Context, id string) (*models.PaymentResponse, error) {
	var p models.Payment
	err := s.db.QueryRow(ctx, `
		SELECT id, merchant_id, order_id, amount, currency, status, COALESCE(psp, ''), COALESCE(psp_payment_id, ''),
		       COALESCE(customer_email, ''), total_refunded, created_at, updated_at
		FROM payments WHERE id = $1 -- nullable columns: a PSP-declined payment has no psp_payment_id
	`, id).Scan(&p.ID, &p.MerchantID, &p.OrderID, &p.Amount, &p.Currency, &p.Status, &p.PSP, &p.PSPPaymentID, &p.CustomerEmail, &p.TotalRefunded, &p.CreatedAt, &p.UpdatedAt)

	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, ErrPaymentNotFound
		}
		return nil, err
	}

	rows, err := s.db.Query(ctx, `
		SELECT id, payment_id, from_status, to_status, reason, triggered_by, created_at
		FROM payment_state_transitions WHERE payment_id = $1 ORDER BY created_at ASC
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var transitions []models.StateTransition
	for rows.Next() {
		var t models.StateTransition
		err := rows.Scan(&t.ID, &t.PaymentID, &t.FromStatus, &t.ToStatus, &t.Reason, &t.TriggeredBy, &t.CreatedAt)
		if err != nil {
			return nil, err
		}
		transitions = append(transitions, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating state transitions: %w", err)
	}

	return &models.PaymentResponse{
		Payment:          p,
		StateTransitions: transitions,
	}, nil
}

// updatePaymentState is an internal helper to update status and record the transition atomically.
func (s *PaymentService) updatePaymentState(ctx context.Context, paymentID string, from, to models.PaymentStatus, pspPaymentID, reason, trigger string) error {
	if err := ValidateTransition(from, to); err != nil {
		return err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	now := time.Now().UTC()

	// Update Payment (optimistic lock: WHERE status = $5)
	tag, err := tx.Exec(ctx, `
		UPDATE payments 
		SET status = $1, psp_payment_id = COALESCE(NULLIF($2, ''), psp_payment_id), updated_at = $3 
		WHERE id = $4 AND status = $5
	`, to, pspPaymentID, now, paymentID, from)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("optimistic lock failed: payment %s is no longer in status %s", paymentID, from)
	}

	// Insert transition
	transitionID := uuid.NewString()
	_, err = tx.Exec(ctx, `
		INSERT INTO payment_state_transitions (id, payment_id, from_status, to_status, reason, triggered_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, transitionID, paymentID, from, to, reason, trigger, now)
	if err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// Publish payment state change event (fire-and-forget, doesn't block payment flow)
	if s.pubsub != nil {
		s.pubsub.PublishPaymentEvent(ctx, paymentID, string(from), string(to), trigger)
	}

	return nil
}

// CapturePayment captures an authorized payment.
// Uses SELECT FOR UPDATE to prevent concurrent capture race conditions (V-019 fix).
func (s *PaymentService) CapturePayment(ctx context.Context, id string) (*models.PaymentResponse, error) {
	ctx, span := paymentTracer.Start(ctx, "payment.capture")
	span.SetAttributes(attribute.String("payment.id", id))
	defer span.End()

	// Start transaction — need row lock before PSP call
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Lock the payment row to prevent concurrent captures
	var p models.Payment
	err = tx.QueryRow(ctx, `
		SELECT id, merchant_id, order_id, amount, currency, status, psp, psp_payment_id
		FROM payments WHERE id = $1 FOR UPDATE
	`, id).Scan(&p.ID, &p.MerchantID, &p.OrderID, &p.Amount, &p.Currency, &p.Status, &p.PSP, &p.PSPPaymentID)
	if err != nil {
		return nil, ErrPaymentNotFound
	}

	if p.Status != models.PaymentStatusAuthorized {
		return nil, ErrNotAuthorized
	}

	// Call PSP under row lock — prevents double-capture at PSP level.
	// shortcut: the row lock (and a pool connection) is held for the PSP round trip, so a slow PSP
	// slows every operation on this payment; upgrade to a committed "capturing" state plus async
	// finalization if PSP latency starts exhausting the pool.
	adp, err := s.router.GetAdapter(models.PSPName(p.PSP))
	if err != nil {
		return nil, err
	}

	// One capture per payment, so the key is just the payment ID: a client retry after a failed
	// commit replays the PSP's original result instead of capturing again.
	_, err = adp.CapturePayment(ctx, p.PSPPaymentID, p.Amount, p.Currency, "capture:"+id)
	if err != nil {
		return nil, fmt.Errorf("psp capture failed: %w", err)
	}

	now := time.Now().UTC()

	// Update status atomically
	_, err = tx.Exec(ctx, `
		UPDATE payments SET status = $1, updated_at = $2 WHERE id = $3
	`, models.PaymentStatusCaptured, now, id)
	if err != nil {
		return nil, fmt.Errorf("updating capture state: %w", err)
	}

	// Record state transition
	transitionID := uuid.NewString()
	_, err = tx.Exec(ctx, `
		INSERT INTO payment_state_transitions (id, payment_id, from_status, to_status, reason, triggered_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, transitionID, id, models.PaymentStatusAuthorized, models.PaymentStatusCaptured,
		"Payment captured via API", "api", now)
	if err != nil {
		return nil, fmt.Errorf("recording capture transition: %w", err)
	}

	// Same key as the capture webhook, so whichever path wins books the money exactly once.
	if _, err := postLedgerTx(ctx, tx, captureLedgerTx(id, p.Amount)); err != nil {
		return nil, fmt.Errorf("posting capture ledger: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit capture tx: %w", err)
	}

	// Publish event (fire-and-forget, after commit)
	if s.pubsub != nil {
		s.pubsub.PublishPaymentEvent(ctx, id, string(models.PaymentStatusAuthorized), string(models.PaymentStatusCaptured), "api")
	}

	return s.GetPayment(ctx, id)
}

// RefundPayment refunds a captured payment with over-refund protection.
// Uses SELECT FOR UPDATE to prevent concurrent refund race conditions (V-002 fix).
func (s *PaymentService) RefundPayment(ctx context.Context, id string, amount int64) (*models.PaymentResponse, error) {
	ctx, span := paymentTracer.Start(ctx, "payment.refund")
	span.SetAttributes(
		attribute.String("payment.id", id),
		attribute.Int64("payment.refund_amount", amount),
	)
	defer span.End()

	// Start transaction early — we need row-level locking before any PSP call
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Lock the payment row to prevent concurrent refunds
	var p models.Payment
	err = tx.QueryRow(ctx, `
		SELECT id, merchant_id, order_id, amount, currency, status, psp, psp_payment_id, total_refunded
		FROM payments WHERE id = $1 FOR UPDATE
	`, id).Scan(&p.ID, &p.MerchantID, &p.OrderID, &p.Amount, &p.Currency, &p.Status, &p.PSP, &p.PSPPaymentID, &p.TotalRefunded)
	if err != nil {
		return nil, ErrPaymentNotFound
	}

	// Only captured or partially refunded payments can be refunded
	if p.Status != models.PaymentStatusCaptured && p.Status != models.PaymentStatusPartiallyRefunded {
		return nil, fmt.Errorf("payment must be captured or partially refunded to refund, current status: %s", p.Status)
	}

	// Over-refund protection: cumulative refunded + this request must not exceed original amount
	remaining := p.Amount - p.TotalRefunded
	if amount > remaining {
		return nil, fmt.Errorf("refund amount %d exceeds remaining refundable amount %d (original: %d, already refunded: %d)",
			amount, remaining, p.Amount, p.TotalRefunded)
	}

	// Call PSP (still under row lock — prevents concurrent PSP calls for same payment)
	adp, err := s.router.GetAdapter(models.PSPName(p.PSP))
	if err != nil {
		return nil, err
	}

	// Keyed on the refunded total seen under the lock: a retry after a failed commit sees the same
	// total and reuses the key, while the next genuine refund sees a new total and gets a new key.
	refundKey := fmt.Sprintf("refund:%s:%d:%d", id, p.TotalRefunded, amount)
	refund, err := adp.RefundPayment(ctx, p.PSPPaymentID, amount, refundKey)
	if err != nil {
		return nil, fmt.Errorf("psp refund failed: %w", err)
	}
	// shortcut: a PSP that returns no refund ID gets our own key, which its refund webhook cannot
	// match, so that webhook would book the refund again; all current adapters return an ID.
	ledgerRef := refund.PSPRefundID
	if ledgerRef == "" {
		ledgerRef = refundKey
	}

	// Determine new status
	newTotalRefunded := p.TotalRefunded + amount
	newStatus := models.PaymentStatusPartiallyRefunded
	if newTotalRefunded >= p.Amount {
		newStatus = models.PaymentStatusRefunded
	}

	now := time.Now().UTC()

	// Update payment status + total_refunded atomically
	_, err = tx.Exec(ctx, `
		UPDATE payments SET status = $1, total_refunded = $2, updated_at = $3 WHERE id = $4
	`, newStatus, newTotalRefunded, now, id)
	if err != nil {
		return nil, fmt.Errorf("updating refund state: %w", err)
	}

	// Record state transition
	transitionID := uuid.NewString()
	_, err = tx.Exec(ctx, `
		INSERT INTO payment_state_transitions (id, payment_id, from_status, to_status, reason, triggered_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, transitionID, id, p.Status, newStatus,
		fmt.Sprintf("Refund of %d processed (total refunded: %d/%d)", amount, newTotalRefunded, p.Amount),
		"api", now)
	if err != nil {
		return nil, fmt.Errorf("recording refund transition: %w", err)
	}

	if _, err := postLedgerTx(ctx, tx, refundLedgerTx(id, ledgerRef, amount)); err != nil {
		return nil, fmt.Errorf("posting refund ledger: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit refund tx: %w", err)
	}

	// Publish event (fire-and-forget, after commit)
	if s.pubsub != nil {
		s.pubsub.PublishPaymentEvent(ctx, id, string(p.Status), string(newStatus), "api")
	}

	return s.GetPayment(ctx, id)
}

// CancelPayment cancels an authorized payment.
// Locks the row like capture and refund, so a concurrent capture and cancel cannot both reach the PSP.
func (s *PaymentService) CancelPayment(ctx context.Context, id string) (*models.PaymentResponse, error) {
	ctx, span := paymentTracer.Start(ctx, "payment.cancel")
	span.SetAttributes(attribute.String("payment.id", id))
	defer span.End()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after Commit

	var p models.Payment
	err = tx.QueryRow(ctx, `
		SELECT id, status, psp, psp_payment_id
		FROM payments WHERE id = $1 FOR UPDATE
	`, id).Scan(&p.ID, &p.Status, &p.PSP, &p.PSPPaymentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPaymentNotFound
		}
		return nil, fmt.Errorf("locking payment: %w", err)
	}

	if p.Status != models.PaymentStatusAuthorized {
		return nil, ErrNotAuthorized
	}

	adp, err := s.router.GetAdapter(models.PSPName(p.PSP))
	if err != nil {
		return nil, err
	}

	if err := adp.CancelPayment(ctx, p.PSPPaymentID); err != nil {
		return nil, fmt.Errorf("psp cancel failed: %w", err)
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE payments SET status = $1, updated_at = $2 WHERE id = $3
	`, models.PaymentStatusCancelled, now, id); err != nil {
		return nil, fmt.Errorf("updating cancel state: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO payment_state_transitions (id, payment_id, from_status, to_status, reason, triggered_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, uuid.NewString(), id, models.PaymentStatusAuthorized, models.PaymentStatusCancelled,
		"Payment cancelled via API", "api", now); err != nil {
		return nil, fmt.Errorf("recording cancel transition: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit cancel tx: %w", err)
	}

	if s.pubsub != nil {
		s.pubsub.PublishPaymentEvent(ctx, id, string(models.PaymentStatusAuthorized), string(models.PaymentStatusCancelled), "api")
	}

	return s.GetPayment(ctx, id)
}
