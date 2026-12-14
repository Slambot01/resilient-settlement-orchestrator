package adapter

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ErrPSPPaymentNotFound means the PSP answered and has no such payment, as opposed to the PSP
// being unreachable. Reconciliation only flags the first as a discrepancy.
var ErrPSPPaymentNotFound = errors.New("payment not found at psp")

// PSPPaymentRequest is the normalized input to any PSP.
type PSPPaymentRequest struct {
	Amount        int64
	Currency      string
	Description   string
	OrderID       string
	CustomerEmail string
	Metadata      map[string]string
}

// PSPPaymentResponse is the normalized output from any PSP.
type PSPPaymentResponse struct {
	PSPPaymentID string
	Status       string // raw PSP status string
	RawResponse  map[string]interface{}
}

type PSPCaptureResponse struct {
	PSPPaymentID string
	Status       string
}

type PSPRefundResponse struct {
	PSPRefundID  string
	PSPPaymentID string
	Amount       int64
	Status       string
}

type PSPStatusResponse struct {
	PSPPaymentID string
	Status       string
	Amount       int64
	Currency     string
}

// PSPAdapter is the contract every payment provider must satisfy.
type PSPAdapter interface {
	Name() string

	CreatePayment(ctx context.Context, req PSPPaymentRequest) (*PSPPaymentResponse, error)
	// idempotencyKey must be stable across retries of the same operation, so a retry after
	// a lost response or a failed DB commit cannot move money twice at the PSP.
	CapturePayment(ctx context.Context, pspPaymentID string, amount int64, currency, idempotencyKey string) (*PSPCaptureResponse, error)
	RefundPayment(ctx context.Context, pspPaymentID string, amount int64, idempotencyKey string) (*PSPRefundResponse, error)
	CancelPayment(ctx context.Context, pspPaymentID string) error
	GetPaymentStatus(ctx context.Context, pspPaymentID string) (*PSPStatusResponse, error)

	VerifyWebhookSignature(payload []byte, signature string) error
}

// traceAttrs is a convenience function that wraps attributes into a SpanStartOption.
func traceAttrs(attrs ...attribute.KeyValue) trace.SpanStartOption {
	return trace.WithAttributes(attrs...)
}
