package service

import (
	"context"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/adapter"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/config"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/database"
	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
)

var (
	testPoolOnce sync.Once
	testPool     *pgxpool.Pool
	testPoolErr  error
)

// testDB returns a pool on the test database (DB_* env vars, as set in CI) with migrations applied.
// Tests are skipped when DB_HOST is unset so `go test ./...` still works without Postgres.
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if os.Getenv("DB_HOST") == "" {
		t.Skip("DB_HOST not set; skipping database test")
	}
	testPoolOnce.Do(func() {
		port, _ := strconv.Atoi(envOr("DB_PORT", "5432"))
		cfg := config.DatabaseConfig{
			Host:     os.Getenv("DB_HOST"),
			Port:     port,
			User:     envOr("DB_USER", "postgres"),
			Password: os.Getenv("DB_PASSWORD"),
			DBName:   envOr("DB_NAME", "payment_orchestrator_test"),
			SSLMode:  envOr("DB_SSL_MODE", "disable"),
		}
		if testPoolErr = database.RunMigrations(cfg, "../../migrations"); testPoolErr != nil {
			return
		}
		testPool, testPoolErr = pgxpool.New(context.Background(), cfg.DSN())
	})
	if testPoolErr != nil {
		t.Fatalf("test database: %v", testPoolErr)
	}
	return testPool
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// fakePSP counts every call that would move money, so tests can assert the PSP was hit exactly once.
type fakePSP struct {
	captures, refunds, cancels atomic.Int32
	mu                         sync.Mutex
	keys                       []string
}

func (f *fakePSP) Name() string { return "fake" }

func (f *fakePSP) CreatePayment(ctx context.Context, req adapter.PSPPaymentRequest) (*adapter.PSPPaymentResponse, error) {
	return &adapter.PSPPaymentResponse{PSPPaymentID: "fake_" + uuid.NewString()[:8], Status: "authorized"}, nil
}

func (f *fakePSP) CapturePayment(ctx context.Context, pspPaymentID string, amount int64, currency, key string) (*adapter.PSPCaptureResponse, error) {
	f.captures.Add(1)
	f.record(key)
	time.Sleep(20 * time.Millisecond) // widen the race window
	return &adapter.PSPCaptureResponse{PSPPaymentID: pspPaymentID, Status: "captured"}, nil
}

func (f *fakePSP) RefundPayment(ctx context.Context, pspPaymentID string, amount int64, key string) (*adapter.PSPRefundResponse, error) {
	f.refunds.Add(1)
	f.record(key)
	time.Sleep(20 * time.Millisecond)
	return &adapter.PSPRefundResponse{PSPRefundID: "ref_" + uuid.NewString()[:8], PSPPaymentID: pspPaymentID, Amount: amount, Status: "refunded"}, nil
}

func (f *fakePSP) CancelPayment(ctx context.Context, pspPaymentID string) error {
	f.cancels.Add(1)
	time.Sleep(20 * time.Millisecond)
	return nil
}

func (f *fakePSP) GetPaymentStatus(ctx context.Context, pspPaymentID string) (*adapter.PSPStatusResponse, error) {
	return &adapter.PSPStatusResponse{PSPPaymentID: pspPaymentID, Status: "captured"}, nil
}

func (f *fakePSP) VerifyWebhookSignature(payload []byte, signature string) error { return nil }

func (f *fakePSP) record(key string) {
	f.mu.Lock()
	f.keys = append(f.keys, key)
	f.mu.Unlock()
}

// newPaymentFixture returns a PaymentService wired to a fresh fakePSP.
func newPaymentFixture(t *testing.T) (*PaymentService, *fakePSP) {
	db := testDB(t)
	psp := &fakePSP{}
	router := NewPaymentRouter()
	router.RegisterAdapter("fake", psp)
	return NewPaymentService(db, router, nil, nil), psp
}

// insertPayment inserts a payment directly in the given status and returns its ID.
func insertPayment(t *testing.T, db *pgxpool.Pool, status models.PaymentStatus, amount int64) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.Exec(context.Background(), `
		INSERT INTO payments (id, merchant_id, order_id, amount, currency, status, psp, psp_payment_id)
		VALUES ($1, 'merchant_test', $2, $3, 'INR', $4, 'fake', $5)
	`, id, "order_"+id[:8], amount, status, "fake_"+id[:8])
	if err != nil {
		t.Fatalf("insert payment: %v", err)
	}
	return id
}
