package lnbits

import (
	"time"

	decodepay "github.com/fiatjaf/ln-decodepay"
)

// PaymentTracker is told about every outgoing payment the bot starts, so a
// background job can follow payments that no caller is waiting on any more.
//
// lnbits debits a wallet as soon as it accepts a payment and gives the sats
// back only once it marks the payment failed, which it does when something
// asks it to look the payment up (GET /api/v1/payments/{hash}) or when its own
// pending check runs. A payment nobody looks up can sit pending, with the
// sats gone from the balance, until then.
type PaymentTracker interface {
	// Track records an outgoing payment before it is sent. It reports false
	// when an earlier attempt with the same hash is still tracked: that record
	// is kept as it is, and this attempt is not followed (lnbits refuses to
	// pay a hash it is already paying, so it cannot be the live one).
	Track(walletID, paymentHash string, amountMsat int64) bool
	// Sent says the pay request returned. errored is true when it returned an
	// error, which callers report to the user as a failed payment even though
	// lnbits may still be paying it. A caller may still be waiting for the
	// payment to settle.
	Sent(walletID, paymentHash string, errored bool)
	// Resolved says the payment's final outcome is known and the user was
	// told, or needs no telling, so the tracker can forget it.
	Resolved(walletID, paymentHash string)
}

// SetPaymentTracker installs t. Call it once at startup, before any payment.
func (c *Client) SetPaymentTracker(t PaymentTracker) {
	c.tracker = t
}

// trackOutgoing records an outgoing payment of bolt11 from w and returns a
// function to call once the pay request returns, with its error and whether
// lnbits answered that the payment already settled. The hash comes from the
// invoice itself, so the payment is tracked even if the pay call never
// returns.
func (c *Client) trackOutgoing(w Wallet, params PaymentParams) (sent func(err error, settled bool)) {
	sent = func(error, bool) {}
	if c == nil || c.tracker == nil || !params.Out || params.Bolt11 == "" || w.ID == "" {
		return
	}
	inv, err := decodepay.Decodepay(params.Bolt11)
	if err != nil || !ValidPaymentHash(inv.PaymentHash) {
		return
	}
	t := c.tracker
	if !t.Track(w.ID, inv.PaymentHash, inv.MSatoshi) {
		// An earlier attempt is still followed. This one's answer (lnbits
		// refusing the duplicate) must not change that record.
		return
	}
	return func(err error, settled bool) {
		if err == nil && settled {
			// Settled inside the pay call (an internal payment): nothing to
			// follow, and nobody was told it is on its way.
			t.Resolved(w.ID, inv.PaymentHash)
			return
		}
		t.Sent(w.ID, inv.PaymentHash, err != nil)
	}
}

// OutcomeReported says the caller told the user a payment's final outcome,
// so the PaymentTracker need not. Call it only after telling the user: a
// lookup that just answers an API client must not, or a user who was told
// the payment is on its way never hears how it ended. Non-final states are
// ignored.
func (c *Client) OutcomeReported(w Wallet, paymentHash string, s PaymentSettlement) {
	if c == nil || c.tracker == nil || w.ID == "" {
		return
	}
	if s.State == PaymentStateSettled || s.State == PaymentStateFailed {
		c.tracker.Resolved(w.ID, paymentHash)
	}
}

// SetPayTimeout sets how long a pay request waits for lnbits to answer. Giving
// up the wait does not stop the payment: lnbits keeps it until the node
// settles or fails it, and the PaymentTracker keeps following it. Call it once
// at startup, before any payment.
func (c *Client) SetPayTimeout(d time.Duration) {
	if d <= 0 {
		return
	}
	c.payHTTP = newHTTP(c.health, d)
}
