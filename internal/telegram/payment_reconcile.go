package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/thirdparty"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/buntdb"
	"gorm.io/gorm"
)

// Pending payment reconciliation.
//
// lnbits debits a wallet the moment it accepts an outgoing payment and records
// it as pending. If the payment then fails to route, the sats come back only
// when lnbits marks the payment failed, and lnbits does that only when the
// payment is looked up (GET /api/v1/payments/{hash}, which makes it ask its
// funding source) or when its own pending check runs, every 30 minutes by
// default. Until then the user's balance is short with nothing to show for it.
//
// The bot records every outgoing payment before sending it (lnbits.Client
// calls Track) and this job looks the open ones up on a timer.
//
// Safety: lnbits and the node are the only judges of whether money left. The
// job never credits a wallet. It only asks lnbits, and acts on lnbits' answer:
//
//   - failed:  lnbits has already returned the sats. Refresh the cached
//     balance, tell the user once (unless the pay request errored, in which
//     case the command already said it failed), forget the payment.
//   - settled: forget it.
//   - pending, unknown, or lookup error: keep it and ask again next time.
//   - not found: lnbits never recorded it, so nothing was debited. Forget it
//     once it is old enough that the pay request cannot still be arriving.
//
// Running a pass twice is a no-op for anything already resolved: the record
// is gone, and the notice is claimed once per payment.

const (
	paymentWatchPrefix = "payment-watch:"
	// paymentWatchTTL matches the window lnbits' own pending check covers.
	paymentWatchTTL = 15 * 24 * time.Hour
	// paymentForgetMissingAfter is when a payment lnbits has no record of is
	// dropped. lnbits writes the pending row before it calls the node, so by
	// then the pay request was rejected and nothing was debited.
	paymentForgetMissingAfter = 10 * time.Minute
	// paymentChecksPerPass caps lookups per pass. Each one also counts toward
	// the lnbits rate limit shared with live settlement checks.
	paymentChecksPerPass = 30
	// paymentStuckWarnAfter is when a still-pending payment is logged as stuck.
	paymentStuckWarnAfter = 24 * time.Hour
	// paymentUnsentCheckAfter is when a payment whose pay request never
	// returned (the bot restarted, or lnbits is slow to answer) is checked
	// anyway. lnbits normally answers a pay request within seconds, pending or
	// not, so this only covers a crash or a hung request.
	paymentUnsentCheckAfter = 10 * time.Minute
	// paymentCallerMargin is added to the longest time a caller waits for a
	// payment to settle, so the caller reports the outcome, not this job.
	paymentCallerMargin = 15 * time.Second
)

// PaymentWatch is one outgoing payment being followed.
type PaymentWatch struct {
	WalletID    string    `json:"wallet_id"`
	PaymentHash string    `json:"payment_hash"`
	AmountMsat  int64     `json:"amount_msat"`
	CreatedAt   time.Time `json:"created_at"`
	// SentAt is when the pay request returned. Zero while it is running.
	SentAt time.Time `json:"sent_at,omitempty"`
	// PayErrored is set when the pay request returned an error. The command
	// that sent it has then told the user the payment failed.
	PayErrored bool `json:"pay_errored,omitempty"`
}

// ready reports whether the payment is old enough to check: the caller that
// started it has stopped waiting on it.
func (p PaymentWatch) ready(now time.Time, minAge time.Duration) bool {
	if p.SentAt.IsZero() {
		return now.Sub(p.CreatedAt) >= paymentUnsentCheckAfter
	}
	return now.Sub(p.SentAt) >= minAge
}

func paymentWatchKey(walletID, hash string) string {
	return paymentWatchPrefix + walletID + ":" + hash
}

// Key implements storage.Storable.
func (p *PaymentWatch) Key() string { return paymentWatchKey(p.WalletID, p.PaymentHash) }

// paymentReconciler follows tracked payments. Its lnbits, user and Telegram
// access are plain functions so tests can stub them.
type paymentReconciler struct {
	db *storage.DB
	// check looks a payment up in lnbits and makes lnbits re-check it with
	// the node. found is false only on a 404.
	check func(w lnbits.Wallet, hash string) (s lnbits.PaymentSettlement, found bool, err error)
	// user returns the bot user that owns walletID, or nil if there is none.
	user func(walletID string) (*lnbits.User, error)
	// returned runs once per payment attempt that lnbits failed: refresh the
	// balance and tell the user.
	returned func(u *lnbits.User, p PaymentWatch)
	// minAge leaves a payment to the caller still waiting on it: a payment is
	// checked only this long after its pay request returned.
	minAge time.Duration
	now    func() time.Time
}

// Track implements lnbits.PaymentTracker.
func (r *paymentReconciler) Track(walletID, hash string, amountMsat int64) {
	p := &PaymentWatch{WalletID: walletID, PaymentHash: hash, AmountMsat: amountMsat, CreatedAt: r.now().UTC()}
	if err := r.db.SetWithTTL(p, paymentWatchTTL); err != nil {
		log.Errorf("[payment reconcile] could not track %s: %v", hash, err)
	}
}

// Sent implements lnbits.PaymentTracker.
func (r *paymentReconciler) Sent(walletID, hash string, errored bool) {
	p := &PaymentWatch{WalletID: walletID, PaymentHash: hash}
	if err := r.db.Get(p); err != nil {
		return // already resolved, or never tracked
	}
	p.SentAt = r.now().UTC()
	p.PayErrored = errored
	if err := r.db.SetWithTTL(p, paymentWatchTTL); err != nil {
		log.Errorf("[payment reconcile] could not mark %s sent: %v", hash, err)
	}
}

// Resolved implements lnbits.PaymentTracker.
func (r *paymentReconciler) Resolved(walletID, hash string) {
	if err := r.db.DeleteKey(paymentWatchKey(walletID, hash)); err != nil {
		log.Errorf("[payment reconcile] could not forget %s: %v", hash, err)
	}
}

// open lists tracked payments, oldest first.
func (r *paymentReconciler) open() []PaymentWatch {
	var out []PaymentWatch
	r.db.View(func(tx *buntdb.Tx) error {
		return tx.AscendKeys(paymentWatchPrefix+"*", func(key, value string) bool {
			var p PaymentWatch
			if json.Unmarshal([]byte(value), &p) == nil && p.WalletID != "" && lnbits.ValidPaymentHash(p.PaymentHash) {
				out = append(out, p)
			}
			return true
		})
	})
	// AscendKeys walks in key order; check the oldest payments first.
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// reconcileResult counts what one pass did, for logs and tests.
type reconcileResult struct {
	Checked, Returned, Settled, Pending, Forgotten int
}

// pass checks the open payments once.
func (r *paymentReconciler) pass(ctx context.Context) reconcileResult {
	var res reconcileResult
	now := r.now()
	for _, p := range r.open() {
		if ctx.Err() != nil || res.Checked >= paymentChecksPerPass {
			break
		}
		if !p.ready(now, r.minAge) {
			continue
		}
		age := now.Sub(p.CreatedAt)
		u, err := r.user(p.WalletID)
		if err != nil {
			res.Pending++ // the user table is unavailable; try next pass
			continue
		}
		if u == nil || u.Wallet == nil || u.Wallet.ID != p.WalletID {
			// The wallet is not a bot user's (any more). Nothing to refresh
			// or notify; lnbits' own check still resolves the payment.
			r.Resolved(p.WalletID, p.PaymentHash)
			res.Forgotten++
			continue
		}
		res.Checked++
		s, found, err := r.check(*u.Wallet, p.PaymentHash)
		switch {
		case err != nil:
			res.Pending++
		case !found:
			if age >= paymentForgetMissingAfter {
				r.Resolved(p.WalletID, p.PaymentHash)
				res.Forgotten++
			} else {
				res.Pending++
			}
		case s.State == lnbits.PaymentStateSettled:
			r.Resolved(p.WalletID, p.PaymentHash)
			res.Settled++
			if p.PayErrored {
				log.Warnf("[payment reconcile] payment %s of wallet %s settled although its pay request errored", p.PaymentHash, p.WalletID)
			}
		case s.State == lnbits.PaymentStateFailed:
			// lnbits marked it failed, which is what returned the sats.
			// Act once per attempt, even across overlapping passes; a retry
			// of the same invoice is a new attempt with its own CreatedAt.
			claim := fmt.Sprintf("payment-returned:%s:%d", p.Key(), p.CreatedAt.UnixNano())
			claimed, err := r.db.ClaimOnce(claim, paymentWatchTTL)
			if err != nil {
				res.Pending++ // try again next pass rather than lose the notice
				continue
			}
			r.Resolved(p.WalletID, p.PaymentHash)
			res.Returned++
			if claimed {
				log.Infof("[payment reconcile] lnbits failed payment %s of wallet %s; %d msat back in the balance", p.PaymentHash, p.WalletID, p.AmountMsat)
				r.returned(u, p)
			}
		default:
			res.Pending++
			if age >= paymentStuckWarnAfter {
				if ok, _ := r.db.ClaimOnce("payment-stuck:"+p.Key(), paymentWatchTTL); ok {
					log.Warnf("[payment reconcile] payment %s of wallet %s still %s after %s", p.PaymentHash, p.WalletID, s.State, age.Round(time.Minute))
				}
			}
		}
	}
	return res
}

// run checks once now, then every interval until ctx is done.
func (r *paymentReconciler) run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if res := r.pass(ctx); res != (reconcileResult{}) {
			log.Infof("[payment reconcile] checked %d: %d returned, %d settled, %d pending, %d forgotten",
				res.Checked, res.Returned, res.Settled, res.Pending, res.Forgotten)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// newPaymentReconciler wires the reconciler to the bot's lnbits client, user
// table and Telegram.
func (bot *TipBot) newPaymentReconciler(minAge time.Duration) *paymentReconciler {
	return &paymentReconciler{
		db:    bot.Bunt,
		check: bot.Client.CheckOutgoingPayment,
		user: func(walletID string) (*lnbits.User, error) {
			u := &lnbits.User{}
			err := bot.DB.Users.Where("wallet_id = ?", walletID).First(u).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			return u, nil
		},
		returned: bot.paymentReturned,
		minAge:   minAge,
		now:      time.Now,
	}
}

// paymentReturned refreshes the user's cached balance and, unless the command
// that sent the payment already reported it failed, tells them the sats are
// back.
func (bot *TipBot) paymentReturned(u *lnbits.User, p PaymentWatch) {
	if _, err := bot.GetUserBalance(u); err != nil {
		log.Warnf("[payment reconcile] could not refresh balance of wallet %s: %v", p.WalletID, err)
	}
	msg := paymentReturnedMessage(p)
	if msg == "" || u.Telegram == nil || u.Telegram.ID == 0 {
		return
	}
	bot.trySendMessage(u.Telegram, msg)
}

// formatReturnedSats formats the amount in the returned-sats message. A variable so
// tests need not fetch a live price.
var formatReturnedSats = thirdparty.FormatSatsWithLKR

// paymentReturnedMessage is what to tell the user about a failed payment, or
// "" when the command that sent it already said it failed.
func paymentReturnedMessage(p PaymentWatch) string {
	if p.PayErrored {
		return ""
	}
	amount := "Your payment"
	if sats := p.AmountMsat / 1000; sats > 0 {
		amount = "Your payment of " + formatReturnedSats(sats)
	}
	return fmt.Sprintf("↩️ %s didn't go through. The sats are back in your balance.", amount)
}

// StartPaymentReconcile applies the pay timeout, installs the payment tracker
// on the lnbits client and starts the background job, if enabled. Call it
// once, before the API server or Telegram handlers can start a payment.
func (bot *TipBot) StartPaymentReconcile(ctx context.Context) {
	bot.Client.SetPayTimeout(internal.PayTimeout())
	if !internal.PaymentReconcileEnabled() {
		log.Infof("[payment reconcile] disabled in configuration")
		return
	}
	interval := internal.PaymentReconcileInterval()
	r := bot.newPaymentReconciler(reconcileMinAge(interval, internal.APISendSettlementTimeout()))
	bot.Client.SetPaymentTracker(r)
	log.Infof("[payment reconcile] following pending outgoing payments every %s (after %s)", interval, r.minAge)
	go r.run(ctx, interval)
}

// reconcileMinAge is how long after a pay request returns the job may check
// the payment: one interval, and at least as long as any caller waits for the
// payment to settle, so the caller's own outcome message comes first.
func reconcileMinAge(interval, apiSendWait time.Duration) time.Duration {
	wait := p2pSettleWait
	if apiSendWait > wait {
		wait = apiSendWait
	}
	wait += paymentCallerMargin
	if interval > wait {
		return interval
	}
	return wait
}

// compile-time check
var _ lnbits.PaymentTracker = (*paymentReconciler)(nil)
