package service

import (
	"testing"

	"github.com/Slambot01/resilient-settlement-orchestrator/internal/models"
)

func TestValidateTransition(t *testing.T) {
	cases := []struct {
		from, to models.PaymentStatus
		ok       bool
	}{
		{models.PaymentStatusCreated, models.PaymentStatusAuthorized, true},
		{models.PaymentStatusAuthorized, models.PaymentStatusCaptured, true},
		{models.PaymentStatusAuthorized, models.PaymentStatusCancelled, true},
		{models.PaymentStatusCaptured, models.PaymentStatusPartiallyRefunded, true},
		{models.PaymentStatusPartiallyRefunded, models.PaymentStatusRefunded, true},
		// money can't be refunded before it is captured
		{models.PaymentStatusAuthorized, models.PaymentStatusRefunded, false},
		// a captured payment can't be cancelled, only refunded
		{models.PaymentStatusCaptured, models.PaymentStatusCancelled, false},
		// terminal states never move
		{models.PaymentStatusRefunded, models.PaymentStatusCaptured, false},
		{models.PaymentStatusFailed, models.PaymentStatusAuthorized, false},
		{models.PaymentStatusCancelled, models.PaymentStatusCaptured, false},
	}
	for _, c := range cases {
		if got := CanTransition(c.from, c.to); got != c.ok {
			t.Errorf("%s -> %s: got %v, want %v", c.from, c.to, got, c.ok)
		}
	}
}
