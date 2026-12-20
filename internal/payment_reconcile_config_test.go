package internal

import (
	"testing"
	"time"
)

func TestPaymentReconcileDefaults(t *testing.T) {
	var c PaymentReconcileConfiguration
	setPaymentReconcileDefaults(&c)
	if c.Enabled == nil || !*c.Enabled || c.IntervalSeconds != 90 || c.PayTimeoutSeconds != 86400 {
		t.Fatalf("defaults = %+v", c)
	}

	off := false
	c = PaymentReconcileConfiguration{Enabled: &off, IntervalSeconds: 5, PayTimeoutSeconds: 1}
	setPaymentReconcileDefaults(&c)
	if *c.Enabled || c.IntervalSeconds != minReconcileInterval || c.PayTimeoutSeconds != minPayTimeoutSeconds {
		t.Fatalf("clamped = %+v", c)
	}

	saved := Configuration.Lnbits.PaymentReconcile
	defer func() { Configuration.Lnbits.PaymentReconcile = saved }()
	Configuration.Lnbits.PaymentReconcile = PaymentReconcileConfiguration{IntervalSeconds: 120, PayTimeoutSeconds: 300}
	if !PaymentReconcileEnabled() || PaymentReconcileInterval() != 2*time.Minute || PayTimeout() != 5*time.Minute {
		t.Fatalf("accessors: %v %s %s", PaymentReconcileEnabled(), PaymentReconcileInterval(), PayTimeout())
	}
}
