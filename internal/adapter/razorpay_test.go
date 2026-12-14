package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// fakeRazorpay keeps refunds per payment and serves the two endpoints RefundPayment uses.
type fakeRazorpay struct {
	mu        sync.Mutex
	refunds   []map[string]interface{}
	creates   int
	listFails bool
}

func (f *fakeRazorpay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/payments/pay_1/refunds":
		if f.listFails {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"SERVER_ERROR","description":"down"}}`))
			return
		}
		items := make([]interface{}, len(f.refunds))
		for i, rf := range f.refunds {
			items[i] = rf
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"entity": "collection", "items": items})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.creates++
		rf := map[string]interface{}{
			"id": "rfnd_" + string(rune('0'+f.creates)), "amount": req["amount"], "status": "processed", "notes": req["notes"],
		}
		f.refunds = append(f.refunds, rf)
		_ = json.NewEncoder(w).Encode(rf)
	default:
		http.NotFound(w, r)
	}
}

func newFakeRazorpay(t *testing.T) (*RazorpayAdapter, *fakeRazorpay) {
	t.Helper()
	fake := &fakeRazorpay{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	r := NewRazorpayAdapter("rzp_test_x", "secret", "")
	r.client.BaseURL = srv.URL
	return r, fake
}

func TestRazorpayRefund_RetryWithSameKeyDoesNotRefundTwice(t *testing.T) {
	r, fake := newFakeRazorpay(t)
	// An earlier refund with no notes: Razorpay sends notes as [] there, which must not match.
	fake.refunds = append(fake.refunds, map[string]interface{}{"id": "rfnd_old", "amount": 50.0, "notes": []interface{}{}})
	ctx := context.Background()

	first, err := r.RefundPayment(ctx, "pay_1", 100, "refund:p1:0:100")
	if err != nil {
		t.Fatal(err)
	}
	retry, err := r.RefundPayment(ctx, "pay_1", 100, "refund:p1:0:100")
	if err != nil {
		t.Fatal(err)
	}
	if fake.creates != 1 {
		t.Fatalf("refund created %d times, want 1", fake.creates)
	}
	if retry.PSPRefundID != first.PSPRefundID || retry.Amount != 100 || retry.Status != "processed" {
		t.Fatalf("retry got %+v, want the original refund %+v", retry, first)
	}

	// A genuinely new refund (new key) is still created.
	if _, err := r.RefundPayment(ctx, "pay_1", 100, "refund:p1:100:100"); err != nil {
		t.Fatal(err)
	}
	if fake.creates != 2 {
		t.Fatalf("refund created %d times, want 2", fake.creates)
	}
}

func TestRazorpayRefund_ListFailureDoesNotRefund(t *testing.T) {
	r, fake := newFakeRazorpay(t)
	fake.listFails = true
	if _, err := r.RefundPayment(context.Background(), "pay_1", 100, "refund:p1:0:100"); err == nil {
		t.Fatal("want an error when existing refunds cannot be checked")
	}
	if fake.creates != 0 {
		t.Fatalf("refund created %d times, want 0", fake.creates)
	}
}
