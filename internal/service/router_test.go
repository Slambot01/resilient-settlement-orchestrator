package service

import (
	"context"
	"testing"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
)

func newTestRouter(names ...models.PSPName) *PaymentRouter {
	r := NewPaymentRouter()
	for _, n := range names {
		r.RegisterAdapter(n, &fakePSP{})
	}
	return r
}

// trip opens a PSP's circuit breaker.
func trip(r *PaymentRouter, psp models.PSPName) {
	for range 10 {
		r.RecordFailure(psp)
	}
}

func route(t *testing.T, r *PaymentRouter, req models.CreatePaymentRequest) *models.RoutingDecision {
	t.Helper()
	d, _, err := r.Route(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRoute_RuleThenFallbackWhenBreakerOpen(t *testing.T) {
	r := newTestRouter("stripe", "razorpay", "mock")
	min := int64(10_000)
	r.LoadRules([]models.RoutingRule{
		{Name: "big_inr", Conditions: models.RoutingConditions{Currency: "INR", MinAmount: &min}, PrimaryPSP: "razorpay", FallbackPSP: "stripe"},
		{Name: "rest", PrimaryPSP: "mock"},
	})

	if d := route(t, r, models.CreatePaymentRequest{Amount: 50_000, Currency: "INR"}); d.SelectedPSP != "razorpay" || d.RuleName != "big_inr" {
		t.Fatalf("got %s via %s, want razorpay via big_inr", d.SelectedPSP, d.RuleName)
	}
	if d := route(t, r, models.CreatePaymentRequest{Amount: 500, Currency: "INR"}); d.SelectedPSP != "mock" {
		t.Fatalf("small payment: got %s, want mock", d.SelectedPSP)
	}

	trip(r, "razorpay")
	if d := route(t, r, models.CreatePaymentRequest{Amount: 50_000, Currency: "INR"}); d.SelectedPSP != "stripe" || d.Reason != "circuit_breaker_fallback" {
		t.Fatalf("got %s (%s), want stripe via circuit_breaker_fallback", d.SelectedPSP, d.Reason)
	}
}

func TestRoute_MerchantPreference(t *testing.T) {
	r := newTestRouter("stripe", "razorpay")
	r.LoadRules([]models.RoutingRule{{Name: "all", PrimaryPSP: "razorpay"}})
	req := models.CreatePaymentRequest{Amount: 100, Currency: "INR", RoutingPreferences: &models.RoutingPreferences{PreferredPSP: "stripe"}}

	if d := route(t, r, req); d.SelectedPSP != "stripe" {
		t.Fatalf("got %s, want preferred stripe", d.SelectedPSP)
	}
	trip(r, "stripe")
	if d := route(t, r, req); d.SelectedPSP != "razorpay" {
		t.Fatalf("preferred PSP down: got %s, want rule's razorpay", d.SelectedPSP)
	}
}

func TestRoute_LastResortIsDeterministic(t *testing.T) {
	r := newTestRouter("zeta", "alpha", "mid") // no rules
	for range 20 {
		if d := route(t, r, models.CreatePaymentRequest{Amount: 100}); d.SelectedPSP != "alpha" {
			t.Fatalf("got %s, want alpha every time", d.SelectedPSP)
		}
	}
	trip(r, "alpha")
	if d := route(t, r, models.CreatePaymentRequest{Amount: 100}); d.SelectedPSP != "mid" {
		t.Fatalf("got %s, want mid", d.SelectedPSP)
	}

	trip(r, "mid")
	trip(r, "zeta")
	if _, _, err := r.Route(context.Background(), models.CreatePaymentRequest{Amount: 100}); err == nil {
		t.Fatal("want an error when every breaker is open")
	}
}
