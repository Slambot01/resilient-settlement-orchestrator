package adapter

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	razorpay "github.com/razorpay/razorpay-go"
	rzperrors "github.com/razorpay/razorpay-go/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/pkg/tracing"
)

// RazorpayAdapter wraps the Razorpay SDK behind the PSPAdapter interface.
// Razorpay uses an Order → Payment → Capture flow.
type RazorpayAdapter struct {
	client        *razorpay.Client
	webhookSecret string
}

var razorpayTracer = tracing.Tracer("psp.razorpay")

func NewRazorpayAdapter(keyID, keySecret, webhookSecret string) *RazorpayAdapter {
	client := razorpay.NewClient(keyID, keySecret)
	return &RazorpayAdapter{
		client:        client,
		webhookSecret: webhookSecret,
	}
}

func (r *RazorpayAdapter) Name() string { return "razorpay" }

func (r *RazorpayAdapter) CreatePayment(ctx context.Context, req PSPPaymentRequest) (*PSPPaymentResponse, error) {
	ctx, span := razorpayTracer.Start(ctx, "psp.razorpay.create_payment",
		traceAttrs(attribute.Int64("psp.amount", req.Amount), attribute.String("psp.currency", req.Currency)),
	)
	defer span.End()

	// Razorpay requires creating an Order first, then the payment happens client-side.
	data := map[string]interface{}{
		"amount":   req.Amount,
		"currency": req.Currency,
		"receipt":  req.OrderID,
		"notes": map[string]interface{}{
			"order_id":       req.OrderID,
			"customer_email": req.CustomerEmail,
		},
	}

	body, err := r.client.Order.Create(data, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("razorpay create order: %w", err)
	}

	orderID, _ := body["id"].(string)
	status, _ := body["status"].(string)

	span.SetAttributes(attribute.String("psp.payment_id", orderID), attribute.String("psp.status", status))

	return &PSPPaymentResponse{
		PSPPaymentID: orderID,
		Status:       status,
		RawResponse:  body,
	}, nil
}

// Razorpay rejects capturing an already-captured payment, so a retried capture cannot charge twice.
func (r *RazorpayAdapter) CapturePayment(ctx context.Context, pspPaymentID string, amount int64, currency, idempotencyKey string) (*PSPCaptureResponse, error) {
	_, span := razorpayTracer.Start(ctx, "psp.razorpay.capture",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID), attribute.Int64("psp.amount", amount)),
	)
	defer span.End()

	extra := map[string]interface{}{
		"currency": currency, // V-018 fix: use actual payment currency instead of hardcoded INR
	}

	body, err := r.client.Payment.Capture(pspPaymentID, int(amount), extra, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("razorpay capture: %w", err)
	}

	status, _ := body["status"].(string)
	span.SetAttributes(attribute.String("psp.status", status))

	return &PSPCaptureResponse{
		PSPPaymentID: pspPaymentID,
		Status:       status,
	}, nil
}

func (r *RazorpayAdapter) RefundPayment(ctx context.Context, pspPaymentID string, amount int64, idempotencyKey string) (*PSPRefundResponse, error) {
	_, span := razorpayTracer.Start(ctx, "psp.razorpay.refund",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID), attribute.Int64("psp.refund_amount", amount)),
	)
	defer span.End()

	// shortcut: the razorpay-go SDK has no idempotency header, so the key is only stored in notes
	// for reconciliation to match; a refund retried after a failed DB commit can be duplicated.
	// Upgrade by checking existing refunds (Refund.All with this note) before creating one.
	data := map[string]interface{}{
		"payment_id": pspPaymentID,
		"notes":      map[string]interface{}{"idempotency_key": idempotencyKey},
	}
	if amount > 0 {
		data["amount"] = amount
	}

	body, err := r.client.Refund.Create(data, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("razorpay refund: %w", err)
	}

	refundID, _ := body["id"].(string)
	refundAmount, _ := body["amount"].(float64)
	status, _ := body["status"].(string)

	span.SetAttributes(attribute.String("psp.refund_id", refundID), attribute.String("psp.status", status))

	return &PSPRefundResponse{
		PSPRefundID:  refundID,
		PSPPaymentID: pspPaymentID,
		Amount:       int64(refundAmount),
		Status:       status,
	}, nil
}

func (r *RazorpayAdapter) CancelPayment(ctx context.Context, pspPaymentID string) error {
	// Razorpay does not have a direct cancel on orders.
	// Authorized payments that are not captured expire automatically.
	return nil
}

func (r *RazorpayAdapter) GetPaymentStatus(ctx context.Context, pspPaymentID string) (*PSPStatusResponse, error) {
	_, span := razorpayTracer.Start(ctx, "psp.razorpay.get_status",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID)),
	)
	defer span.End()

	body, err := r.client.Payment.Fetch(pspPaymentID, nil, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		// shortcut: Razorpay reports an unknown ID only as a 400 with this text, so we match on it;
		// if they reword it, missing payments fail the run instead of being flagged.
		var bre *rzperrors.BadRequestError
		if errors.As(err, &bre) && strings.Contains(bre.Message, "does not exist") {
			return nil, fmt.Errorf("razorpay get status: %w: %v", ErrPSPPaymentNotFound, err)
		}
		return nil, fmt.Errorf("razorpay get status: %w", err)
	}

	status, _ := body["status"].(string)
	amount, _ := body["amount"].(float64)
	currency, _ := body["currency"].(string)

	return &PSPStatusResponse{
		PSPPaymentID: pspPaymentID,
		Status:       status,
		Amount:       int64(amount),
		Currency:     currency,
	}, nil
}

func (r *RazorpayAdapter) VerifyWebhookSignature(payload []byte, signature string) error {
	mac := hmac.New(sha256.New, []byte(r.webhookSecret))
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return fmt.Errorf("razorpay: invalid webhook signature")
	}
	return nil
}
