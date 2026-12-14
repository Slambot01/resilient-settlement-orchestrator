package adapter

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/pkg/tracing"
)

// MockConfig controls simulated PSP behavior.
type MockConfig struct {
	SuccessRate   float64       // 0.0–1.0, probability of success
	LatencyMin    time.Duration // minimum simulated delay
	LatencyMax    time.Duration // maximum simulated delay
	WebhookSecret string
}

func DefaultMockConfig() MockConfig {
	return MockConfig{
		SuccessRate:   0.95,
		LatencyMin:    50 * time.Millisecond,
		LatencyMax:    200 * time.Millisecond,
		WebhookSecret: "mock_webhook_secret_key",
	}
}

var mockTracer = tracing.Tracer("psp.mock")

type MockPSP struct {
	cfg MockConfig
	mu  sync.Mutex
	rng *rand.Rand
	// results replays the outcome of a repeated idempotency key, as a real PSP would.
	results map[string]interface{}
}

func NewMockPSP(cfg MockConfig) *MockPSP {
	return &MockPSP{
		cfg: cfg,
		rng: rand.New( //nolint:gosec // simulated latency and failures, not security
			rand.NewPCG(uint64(time.Now().UnixNano()), uint64(time.Now().UnixNano()>>32))),
		results: make(map[string]interface{}),
	}
}

func (m *MockPSP) Name() string { return "mock" }

func (m *MockPSP) CreatePayment(ctx context.Context, req PSPPaymentRequest) (*PSPPaymentResponse, error) {
	ctx, span := mockTracer.Start(ctx, "psp.mock.create_payment",
		traceAttrs(attribute.Int64("psp.amount", req.Amount), attribute.String("psp.currency", req.Currency)),
	)
	defer span.End()

	m.simulateLatency()

	if !m.shouldSucceed() {
		err := fmt.Errorf("mock psp: simulated payment failure for order %s", req.OrderID)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	pspID := "mock_pay_" + uuid.NewString()[:8]
	span.SetAttributes(attribute.String("psp.payment_id", pspID))

	return &PSPPaymentResponse{
		PSPPaymentID: pspID,
		Status:       "authorized",
		RawResponse: map[string]interface{}{
			"mock":   true,
			"amount": req.Amount,
		},
	}, nil
}

func (m *MockPSP) CapturePayment(ctx context.Context, pspPaymentID string, amount int64, currency, idempotencyKey string) (*PSPCaptureResponse, error) {
	_, span := mockTracer.Start(ctx, "psp.mock.capture",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID), attribute.Int64("psp.amount", amount)),
	)
	defer span.End()

	if prev, ok := m.replay(idempotencyKey); ok {
		return prev.(*PSPCaptureResponse), nil
	}

	m.simulateLatency()

	if !m.shouldSucceed() {
		err := fmt.Errorf("mock psp: simulated capture failure for %s", pspPaymentID)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	res := &PSPCaptureResponse{
		PSPPaymentID: pspPaymentID,
		Status:       "captured",
	}
	m.remember(idempotencyKey, res)
	return res, nil
}

func (m *MockPSP) RefundPayment(ctx context.Context, pspPaymentID string, amount int64, idempotencyKey string) (*PSPRefundResponse, error) {
	_, span := mockTracer.Start(ctx, "psp.mock.refund",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID), attribute.Int64("psp.refund_amount", amount)),
	)
	defer span.End()

	if prev, ok := m.replay(idempotencyKey); ok {
		return prev.(*PSPRefundResponse), nil
	}

	m.simulateLatency()

	if !m.shouldSucceed() {
		err := fmt.Errorf("mock psp: simulated refund failure for %s", pspPaymentID)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	res := &PSPRefundResponse{
		PSPRefundID:  "mock_ref_" + uuid.NewString()[:8],
		PSPPaymentID: pspPaymentID,
		Amount:       amount,
		Status:       "refunded",
	}
	m.remember(idempotencyKey, res)
	return res, nil
}

func (m *MockPSP) CancelPayment(ctx context.Context, pspPaymentID string) error {
	_, span := mockTracer.Start(ctx, "psp.mock.cancel",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID)),
	)
	defer span.End()

	m.simulateLatency()

	if !m.shouldSucceed() {
		err := fmt.Errorf("mock psp: simulated cancel failure for %s", pspPaymentID)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

func (m *MockPSP) GetPaymentStatus(ctx context.Context, pspPaymentID string) (*PSPStatusResponse, error) {
	_, span := mockTracer.Start(ctx, "psp.mock.get_status",
		traceAttrs(attribute.String("psp.payment_id", pspPaymentID)),
	)
	defer span.End()

	m.simulateLatency()

	return &PSPStatusResponse{
		PSPPaymentID: pspPaymentID,
		Status:       "captured",
		Amount:       0, // not tracked in mock
		Currency:     "INR",
	}, nil
}

func (m *MockPSP) VerifyWebhookSignature(payload []byte, signature string) error {
	mac := hmac.New(sha256.New, []byte(m.cfg.WebhookSecret))
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return fmt.Errorf("mock psp: invalid webhook signature")
	}
	return nil
}

func (m *MockPSP) replay(key string) (interface{}, bool) {
	if key == "" {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.results[key]
	return res, ok
}

func (m *MockPSP) remember(key string, res interface{}) {
	if key == "" {
		return
	}
	m.mu.Lock()
	m.results[key] = res
	m.mu.Unlock()
}

func (m *MockPSP) simulateLatency() {
	spread := m.cfg.LatencyMax - m.cfg.LatencyMin
	if spread <= 0 {
		return
	}
	m.mu.Lock()
	delay := m.cfg.LatencyMin + time.Duration(m.rng.Int64N(int64(spread)))
	m.mu.Unlock()
	time.Sleep(delay)
}

func (m *MockPSP) shouldSucceed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rng.Float64() < m.cfg.SuccessRate
}
