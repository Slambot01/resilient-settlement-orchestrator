package adapter

// Live check against Razorpay TEST mode. Skipped unless keys are set, so CI never calls Razorpay.
//
//	export RAZORPAY_TEST_KEY_ID=rzp_test_...  RAZORPAY_TEST_KEY_SECRET=...
//	go test ./internal/adapter -run RazorpayLive -v
//
// Optional, to also check status and refund on a real payment: in the Razorpay dashboard (test
// mode) create a Payment Link for ₹10 or more, pay it with a test card, and export its pay_ ID:
//
//	export RAZORPAY_TEST_PAYMENT_ID=pay_...

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func razorpayLive(t *testing.T) *RazorpayAdapter {
	t.Helper()
	id, secret := os.Getenv("RAZORPAY_TEST_KEY_ID"), os.Getenv("RAZORPAY_TEST_KEY_SECRET")
	if id == "" || secret == "" {
		t.Skip("RAZORPAY_TEST_KEY_ID/RAZORPAY_TEST_KEY_SECRET not set; skipping live Razorpay check")
	}
	if !strings.HasPrefix(id, "rzp_test_") {
		t.Fatal("refusing to run with a live-mode key: use an rzp_test_ key")
	}
	return NewRazorpayAdapter(id, secret, "")
}

func TestRazorpayLive_CreateOrder(t *testing.T) {
	r := razorpayLive(t)
	res, err := r.CreatePayment(context.Background(), PSPPaymentRequest{
		Amount: 50000, Currency: "INR", OrderID: "live_check_" + time.Now().Format("150405"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.PSPPaymentID, "order_") || res.Status != "created" {
		t.Fatalf("got id=%q status=%q, want an order_ id in status created", res.PSPPaymentID, res.Status)
	}
	t.Logf("created %s", res.PSPPaymentID)
}

// Confirms the error text our ErrPSPPaymentNotFound mapping depends on (see GetPaymentStatus).
func TestRazorpayLive_UnknownPaymentIsNotFound(t *testing.T) {
	r := razorpayLive(t)
	_, err := r.GetPaymentStatus(context.Background(), "pay_DoesNotExist01")
	if !errors.Is(err, ErrPSPPaymentNotFound) {
		t.Fatalf("want ErrPSPPaymentNotFound, got %v", err)
	}
}

func TestRazorpayLive_StatusAndRefund(t *testing.T) {
	r := razorpayLive(t)
	payID := os.Getenv("RAZORPAY_TEST_PAYMENT_ID")
	if payID == "" {
		t.Skip("RAZORPAY_TEST_PAYMENT_ID not set; skipping status and refund check")
	}
	ctx := context.Background()

	st, err := r.GetPaymentStatus(ctx, payID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "captured" && st.Status != "refunded" {
		t.Fatalf("status %q: pay the Payment Link first (it auto-captures)", st.Status)
	}
	if st.Amount <= 0 || st.Currency != "INR" {
		t.Fatalf("got amount=%d currency=%q", st.Amount, st.Currency)
	}

	ref, err := r.RefundPayment(ctx, payID, 100, "live_check:"+time.Now().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err) // fails once the payment is fully refunded: use a fresh payment
	}
	if !strings.HasPrefix(ref.PSPRefundID, "rfnd_") || ref.Amount != 100 {
		t.Fatalf("got refund id=%q amount=%d, want an rfnd_ id for 100", ref.PSPRefundID, ref.Amount)
	}
	t.Logf("status %s, refunded 100 paise as %s", st.Status, ref.PSPRefundID)
}
