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
	// Track records an outgoing payment before it is sent.
	Track(walletID, paymentHash string, amountMsat int64)
	// Sent says the pay request returned. errored is true when it returned an
	// error, which callers report to the user as a failed payment even though
	// lnbits may still be paying it. A caller may still be waiting for the
	// payment to settle.
	Sent(walletID, paymentHash string, errored bool)
	// Resolved says a caller saw the payment settle or fail and told the
	// user itself, so the tracker can forget it.
	Resolved(walletID, paymentHash string)
}

// SetPaymentTracker installs t. Call it once at startup, before any payment.
func (c *Client) SetPaymentTracker(t PaymentTracker) {
	c.tracker = t
}

// trackOutgoing records an outgoing payment of bolt11 from w and returns a
// function to call with the pay request's error once it returns. The hash comes from the
// invoice itself, so the payment is tracked even if the pay call never
// returns.
func (c *Client) trackOutgoing(w Wallet, params PaymentParams) (sent func(error)) {
	sent = func(error) {}
	if c == nil || c.tracker == nil || !params.Out || params.Bolt11 == "" || w.ID == "" {
		return
	}
	inv, err := decodepay.Decodepay(params.Bolt11)
	if err != nil || !ValidPaymentHash(inv.PaymentHash) {
		return
	}
	t := c.tracker
	t.Track(w.ID, inv.PaymentHash, inv.MSatoshi)
	return func(err error) { t.Sent(w.ID, inv.PaymentHash, err != nil) }
}

// resolved tells the tracker a caller saw paymentHash reach a final state.
func (c Client) resolved(w Wallet, paymentHash string, s PaymentSettlement) {
	if c.tracker == nil || w.ID == "" {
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
