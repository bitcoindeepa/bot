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
//     balance, tell the user once (unless the pay request errored and the
//     command said it failed rather than on its way), forget the payment.
//   - settled: forget it. If the user was told it was still on its way, or
//     its pay request errored (so the command may have said it failed), tell
//     them it was delivered.
//   - pending for paymentStillPendingAfter after the user was told it was on
//     its way: tell them once that it is still being delivered.
//   - pending, unknown, or lookup error: keep it and ask again later, backing
//     off for a payment that stays pending, so new payments are looked at
//     first and long-stuck ones (stuck HTLCs, hold invoices) cannot crowd
//     them out of a pass.
//   - not found: lnbits never recorded it, so nothing was debited. Forget it
//     once it is old enough that the pay request cannot still be arriving.
//
// A payment whose sender still follows it (a P2P transfer left in flight) gets
// its final outcome through that transfer instead, so the user hears one
// message, from the transfer.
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
	// paymentChecksPerPass caps lookups per pass. The job has its own lnbits
	// rate limit (one lookup per lnbits.ReconcileLookupEvery), so a full pass
	// takes about 80s.
	paymentChecksPerPass = 20
	// paymentRecheckFirst and paymentRecheckMax bound the wait before a
	// payment that is still pending is looked up again: it doubles from the
	// first to the max with each lookup.
	paymentRecheckFirst = time.Minute
	paymentRecheckMax   = 30 * time.Minute
	// paymentStillPendingAfter is when a user who was told their payment is
	// on its way hears that it is still being delivered.
	paymentStillPendingAfter = 10 * time.Minute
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
	// ToldPending is set when the command told the user the payment is on its
	// way, so the job owes them the outcome.
	ToldPending bool `json:"told_pending,omitempty"`
	// P2PTransferID is the P2P transfer that sent the payment, once it went
	// in flight. That transfer tells the user the outcome.
	P2PTransferID string `json:"p2p_transfer_id,omitempty"`
	// Checks counts lookups that left the payment open; NextCheckAt is when
	// it may be looked up again (zero: at once).
	Checks      int       `json:"checks,omitempty"`
	NextCheckAt time.Time `json:"next_check_at,omitempty"`
}

// paymentEvent is something the job tells a user about.
type paymentEvent int

const (
	// paymentEventReturned: lnbits failed the payment; the sats are back.
	paymentEventReturned paymentEvent = iota
	// paymentEventDelivered: a payment the user was told is on its way settled.
	paymentEventDelivered
	// paymentEventStillPending: it is still on its way after a while.
	paymentEventStillPending
)

// claim makes e happen once per payment attempt, even across overlapping
// passes. A retry of the same invoice is a new attempt with its own CreatedAt.
func (r *paymentReconciler) claim(p PaymentWatch, e paymentEvent) (bool, error) {
	return r.db.ClaimOnce(fmt.Sprintf("payment-event:%d:%s:%d", e, p.Key(), p.CreatedAt.UnixNano()), paymentWatchTTL)
}

// markToldPending records that the user was told the payment wallet walletID
// sent for hash is on its way. It reports false when the payment is not
// tracked (the job is off, or the payment already resolved), in which case
// nothing will follow up.
func markToldPending(db *storage.DB, walletID, hash string) bool {
	return updateWatch(db, walletID, hash, func(p *PaymentWatch) { p.ToldPending = true })
}

// markFollowedByP2P records that P2P transfer id sent the payment and will
// tell the user its outcome.
func markFollowedByP2P(db *storage.DB, walletID, hash, id string) bool {
	return updateWatch(db, walletID, hash, func(p *PaymentWatch) { p.P2PTransferID = id })
}

// updateWatch changes the record for walletID and hash with fn, in one
// transaction so concurrent updates (the pass, the command that sent the
// payment) never undo each other. It keeps the record's expiry and reports
// false when the payment is not tracked.
func updateWatch(db *storage.DB, walletID, hash string, fn func(*PaymentWatch)) bool {
	if db == nil {
		return false
	}
	key := paymentWatchKey(walletID, hash)
	updated := false
	err := db.Update(func(tx *buntdb.Tx) error {
		v, err := tx.Get(key)
		if err == buntdb.ErrNotFound {
			return nil
		} else if err != nil {
			return err
		}
		var p PaymentWatch
		if err := json.Unmarshal([]byte(v), &p); err != nil {
			return err
		}
		fn(&p)
		b, err := json.Marshal(&p)
		if err != nil {
			return err
		}
		ttl, err := tx.TTL(key)
		if err != nil || ttl <= 0 {
			ttl = paymentWatchTTL
		}
		if _, _, err := tx.Set(key, string(b), &buntdb.SetOptions{Expires: true, TTL: ttl}); err != nil {
			return err
		}
		updated = true
		return nil
	})
	if err != nil {
		log.Errorf("[payment reconcile] could not update %s: %v", key, err)
	}
	return err == nil && updated
}

// ready reports whether the payment is old enough to check: the caller that
// started it has stopped waiting on it.
func (p PaymentWatch) ready(now time.Time, minAge time.Duration) bool {
	if p.SentAt.IsZero() {
		return now.Sub(p.CreatedAt) >= paymentUnsentCheckAfter
	}
	return now.Sub(p.SentAt) >= minAge
}

// due reports whether the payment should be looked up in this pass.
func (p PaymentWatch) due(now time.Time, minAge time.Duration) bool {
	return p.ready(now, minAge) && !now.Before(p.NextCheckAt)
}

// recheckAfter is how long to wait before looking a payment up again after
// its checks-th lookup left it open.
func recheckAfter(checks int) time.Duration {
	d := paymentRecheckFirst
	for i := 1; i < checks && d < paymentRecheckMax; i++ {
		d *= 2
	}
	if d > paymentRecheckMax {
		d = paymentRecheckMax
	}
	return d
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
	check func(ctx context.Context, w lnbits.Wallet, hash string) (s lnbits.PaymentSettlement, found bool, err error)
	// user returns the bot user that owns walletID, or nil if there is none.
	user func(walletID string) (*lnbits.User, error)
	// tell runs once per payment attempt and event: refresh the balance and
	// tell the user.
	tell func(u *lnbits.User, p PaymentWatch, e paymentEvent)
	// handOff gives a final outcome to the sender that still follows the
	// payment (a P2P transfer), which tells the user itself. It reports
	// whether one took it. Nil: none ever does.
	handOff func(u *lnbits.User, p PaymentWatch, s lnbits.PaymentSettlement) bool
	// minAge leaves a payment to the caller still waiting on it: a payment is
	// checked only this long after its pay request returned.
	minAge time.Duration
	now    func() time.Time
}

// Track implements lnbits.PaymentTracker. An open record for the same wallet
// and hash is kept as it is: it belongs to an earlier attempt the user may
// have been promised a follow-up on, and lnbits refuses to pay a hash it is
// still paying, so the new attempt is not the live one.
func (r *paymentReconciler) Track(walletID, hash string, amountMsat int64) bool {
	p := &PaymentWatch{WalletID: walletID, PaymentHash: hash, AmountMsat: amountMsat, CreatedAt: r.now().UTC()}
	b, err := json.Marshal(p)
	if err != nil {
		return false
	}
	_, created, err := r.db.GetOrSet(p.Key(), string(b), paymentWatchTTL)
	if err != nil {
		log.Errorf("[payment reconcile] could not track %s: %v", hash, err)
		return false
	}
	if !created {
		log.Infof("[payment reconcile] payment %s of wallet %s is already followed; keeping the earlier attempt's record", hash, walletID)
	}
	return created
}

// Sent implements lnbits.PaymentTracker.
func (r *paymentReconciler) Sent(walletID, hash string, errored bool) {
	now := r.now().UTC()
	updateWatch(r.db, walletID, hash, func(p *PaymentWatch) {
		p.SentAt = now
		p.PayErrored = errored
	})
}

// Resolved implements lnbits.PaymentTracker.
func (r *paymentReconciler) Resolved(walletID, hash string) {
	if err := r.db.DeleteKey(paymentWatchKey(walletID, hash)); err != nil {
		log.Errorf("[payment reconcile] could not forget %s: %v", hash, err)
	}
}

// open lists tracked payments in the order to check them: fewest lookups
// first, so new payments are looked at before ones that stayed pending
// through many passes, then oldest first.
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
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Checks != out[j].Checks {
			return out[i].Checks < out[j].Checks
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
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
		if !p.due(now, r.minAge) {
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
		s, found, err := r.check(ctx, *u.Wallet, p.PaymentHash)
		if err != nil && ctx.Err() != nil {
			break // shutting down: no lookup happened
		}
		res.Checked++
		final := err == nil && found && (s.State == lnbits.PaymentStateSettled || s.State == lnbits.PaymentStateFailed)
		if !final && !(err == nil && !found && age >= paymentForgetMissingAfter) {
			r.recheckLater(p)
		}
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
		case final && r.handOff != nil && r.handOff(u, p, s):
			// The P2P transfer that sent it told the user.
			r.Resolved(p.WalletID, p.PaymentHash)
			if s.State == lnbits.PaymentStateSettled {
				res.Settled++
			} else {
				res.Returned++
			}
		case s.State == lnbits.PaymentStateSettled:
			claimed := false
			if p.ToldPending || p.PayErrored {
				if claimed, err = r.claim(p, paymentEventDelivered); err != nil {
					res.Pending++ // try again next pass rather than lose the notice
					continue
				}
			}
			r.Resolved(p.WalletID, p.PaymentHash)
			res.Settled++
			if p.PayErrored {
				log.Warnf("[payment reconcile] payment %s of wallet %s settled although its pay request errored; telling the user", p.PaymentHash, p.WalletID)
			}
			if claimed {
				r.tell(u, p, paymentEventDelivered)
			}
		case s.State == lnbits.PaymentStateFailed:
			// lnbits marked it failed, which is what returned the sats.
			claimed, err := r.claim(p, paymentEventReturned)
			if err != nil {
				res.Pending++ // try again next pass rather than lose the notice
				continue
			}
			r.Resolved(p.WalletID, p.PaymentHash)
			res.Returned++
			if claimed {
				log.Infof("[payment reconcile] lnbits failed payment %s of wallet %s; %d msat back in the balance", p.PaymentHash, p.WalletID, p.AmountMsat)
				r.tell(u, p, paymentEventReturned)
			}
		default:
			res.Pending++
			if p.ToldPending && age >= paymentStillPendingAfter {
				if ok, _ := r.claim(p, paymentEventStillPending); ok {
					r.tell(u, p, paymentEventStillPending)
				}
			}
			if age >= paymentStuckWarnAfter {
				if ok, _ := r.db.ClaimOnce("payment-stuck:"+p.Key(), paymentWatchTTL); ok {
					log.Warnf("[payment reconcile] payment %s of wallet %s still %s after %s", p.PaymentHash, p.WalletID, s.State, age.Round(time.Minute))
				}
			}
		}
	}
	return res
}

// recheckLater counts a lookup that left p open and schedules the next one.
func (r *paymentReconciler) recheckLater(p PaymentWatch) {
	next := r.now().UTC()
	updateWatch(r.db, p.WalletID, p.PaymentHash, func(w *PaymentWatch) {
		w.Checks++
		w.NextCheckAt = next.Add(recheckAfter(w.Checks))
	})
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
		tell:    bot.tellPaymentEvent,
		handOff: bot.p2pTakeOutcome,
		minAge:  minAge,
		now:     time.Now,
	}
}

// p2pTakeOutcome gives a payment's final outcome to the P2P transfer that
// sent it, if one did and still follows it, so the user hears it once, from
// the transfer. It reports whether the payment was a P2P transfer's.
func (bot *TipBot) p2pTakeOutcome(u *lnbits.User, p PaymentWatch, s lnbits.PaymentSettlement) bool {
	id := p.P2PTransferID
	if id == "" {
		// An invoice transfer holds its invoice's lock until it ends.
		bot.Bunt.View(func(tx *buntdb.Tx) error {
			id, _ = tx.Get(p2pInvoiceLock(p.PaymentHash))
			return nil
		})
	}
	if id == "" || u.Telegram == nil {
		return false
	}
	t, err := bot.P2PGet(id)
	if err != nil || t.FromTelegramID != u.Telegram.ID || t.settlementHash() != p.PaymentHash {
		return false
	}
	if !p2pFinal(t.Status) {
		bot.p2pApplySettlement(u, t, s)
	}
	if s.State == lnbits.PaymentStateFailed {
		if _, err := bot.GetUserBalance(u); err != nil {
			log.Warnf("[payment reconcile] could not refresh balance of wallet %s: %v", p.WalletID, err)
		}
	}
	return true
}

// tellPaymentEvent refreshes the user's cached balance when the payment
// resolved, and sends them the message for e, if any.
func (bot *TipBot) tellPaymentEvent(u *lnbits.User, p PaymentWatch, e paymentEvent) {
	if e != paymentEventStillPending {
		if _, err := bot.GetUserBalance(u); err != nil {
			log.Warnf("[payment reconcile] could not refresh balance of wallet %s: %v", p.WalletID, err)
		}
	}
	msg := paymentEventMessage(p, e)
	if msg == "" || u.Telegram == nil || u.Telegram.ID == 0 {
		return
	}
	bot.trySendMessage(u.Telegram, msg)
}

// formatPaymentSats formats amounts in payment messages. A variable so tests
// need not fetch a live price.
var formatPaymentSats = thirdparty.FormatSatsWithLKR

// paymentAmount is "Your payment of <amount>", or "Your payment" for an
// invoice without an amount.
func paymentAmount(amountMsat int64) string {
	if sats := amountMsat / 1000; sats > 0 {
		return "Your payment of " + formatPaymentSats(sats)
	}
	return "Your payment"
}

// paymentEventMessage is what to tell the user about e, or "" for nothing: a
// failure the command already reported needs no second message.
func paymentEventMessage(p PaymentWatch, e paymentEvent) string {
	switch e {
	case paymentEventReturned:
		if p.PayErrored && !p.ToldPending {
			return ""
		}
		return fmt.Sprintf("↩️ %s didn't go through. The sats are back in your balance.", paymentAmount(p.AmountMsat))
	case paymentEventDelivered:
		return fmt.Sprintf("✅ %s was delivered.", paymentAmount(p.AmountMsat))
	case paymentEventStillPending:
		return fmt.Sprintf("⏳ %s is still being delivered. Your sats are safe: they will either arrive or come back to your balance.", paymentAmount(p.AmountMsat))
	}
	return ""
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
