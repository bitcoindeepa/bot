package telegram

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/runtime/mutex"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/utils"
	decodepay "github.com/fiatjaf/ln-decodepay"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/buntdb"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/gorm"
)

// Joining Telegram to an app wallet. A member who signed up in the app has an
// app wallet (CreateAppWallet), with no Telegram user. When they later open
// the Mini App, the DCA backend asks the bot to attach their Telegram account
// to that wallet, so the bot chat and its messages use it.
//
// If the Telegram user has no wallet, the app wallet just gets their Telegram
// ID. If they have one (their "Telegram wallet", keyed by the Telegram ID), it
// is emptied into the app wallet with internal transfers and then retired:
// it is kept for the record, read-only, and no lookup by Telegram finds it
// again. Retiring it and attaching Telegram to the app wallet are one
// database transaction, the last step.
//
// Money safety:
//   - Nothing is moved while the Telegram wallet has anything pending (see
//     joinBusy). Its savings pots count as pending: sats in a pot are kept
//     for the user's plan, so the user has to withdraw them first.
//   - Each transfer is a P2PTransfer with an ID fixed by the Telegram ID and
//     its round, recorded in the join record before it starts. It runs once
//     (p2pClaim), and the recipient's invoice hash is saved before paying.
//     A retry after a crash first asks LNbits what happened to every earlier
//     transfer, and only then reads the balance again. So no transfer runs
//     twice, and a retry only moves what is still there.
//   - Every transfer is from the Telegram wallet to the app wallet, so the
//     most a mistake could do is leave sats in the Telegram wallet: the
//     wallet is only retired once LNbits says its balance is 0.
//   - A retired wallet can't send or receive (SendTransaction), nothing
//     finds it by Telegram ID, username, account ID or Lightning address,
//     and no save can bring it back (lnbits.User.BeforeSave).

// JoinMemo is the memo of the transfers that empty the Telegram wallet. Both
// wallets' histories show it.
const JoinMemo = "Joined your Telegram wallet"

const (
	// joinMaxRounds caps the transfers per request. Each one moves the whole
	// balance, so more than one is needed only if sats arrive meanwhile.
	joinMaxRounds = 3
	// joinPaymentsScan is how many of the Telegram wallet's latest LNbits
	// payments are checked for one still pending.
	joinPaymentsScan = 100
)

// WalletJoin is the outcome of JoinTelegramWallet.
type WalletJoin struct {
	Wallet *lnbits.User // the app wallet, with Telegram attached
	// MovedSats is what the join moved from the Telegram wallet, over all
	// attempts. 0 if there was nothing to move, or Telegram was already
	// attached when this call came.
	MovedSats int64
	// RetiredAccountID is the account ID of the Telegram wallet that was
	// retired, or "".
	RetiredAccountID string
}

// walletJoin is the record of a join that has started moving money. It is
// keyed by Telegram ID: a Telegram user can be joined into one app wallet
// only.
type walletJoin struct {
	*storage.Base
	TelegramID    int64            `json:"telegram_id"`
	FromName      string           `json:"from_name"` // the Telegram wallet's database key
	FromAccountID string           `json:"from_account_id"`
	ToAccountID   string           `json:"to_account_id"`
	Transfers     []string         `json:"transfers"` // the join's transfer IDs, in order
	Completed     map[string]int64 `json:"completed"` // completed transfers and their amounts
	Done          bool             `json:"done"`
}

func walletJoinKey(telegramID int64) string { return fmt.Sprintf("wallet-join:%d", telegramID) }

// joinTransferID is the ID of the n-th transfer of rec's join. Fixed, so a
// retry finds it.
func joinTransferID(rec *walletJoin, n int) string {
	return fmt.Sprintf("p2p-join-%d-%s-%d", rec.TelegramID, rec.ToAccountID[:8], n)
}

func (j *walletJoin) moved() int64 {
	var n int64
	for _, v := range j.Completed {
		n += v
	}
	return n
}

func (j *walletJoin) owns(transferID string) bool {
	for _, id := range j.Transfers {
		if id == transferID {
			return true
		}
	}
	return false
}

func (bot *TipBot) walletJoinGet(telegramID int64) (*walletJoin, error) {
	j := &walletJoin{Base: storage.New(storage.ID(walletJoinKey(telegramID)))}
	if err := bot.Bunt.Get(j); err != nil {
		if stderrors.Is(err, buntdb.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if j.Completed == nil {
		j.Completed = map[string]int64{}
	}
	return j, nil
}

// walletJoinSave stores j. It has no expiry while the join is open; a
// finished one is kept as long as its transfers.
func (bot *TipBot) walletJoinSave(j *walletJoin) error {
	j.UpdatedAt = time.Now()
	if j.Done {
		return bot.Bunt.SetWithTTL(j, p2pRecordTTL)
	}
	return bot.Bunt.Set(j)
}

// joinBeforeRetire lets tests stop a join after the money moved and before
// the Telegram wallet is retired, as a crash would.
var joinBeforeRetire = func() error { return nil }

// JoinTelegramWallet attaches Telegram user tg to the app wallet accountID,
// moving and retiring tg's Telegram wallet if they have one. tg comes from a
// verified Telegram credential. Safe to retry: a retry after a partial run
// finishes it.
func (bot *TipBot) JoinTelegramWallet(tg *tb.User, accountID string) (*WalletJoin, error) {
	if tg == nil || tg.ID <= 0 || tg.IsBot {
		return nil, p2pErr("sender_not_allowed", "This account can't have a wallet.")
	}
	id, ok := ParseAccountID(accountID)
	if !ok || id != accountID || isTelegramAccountID(id) {
		return nil, p2pErr("invalid_account_id", "account_id must be the lower-case account ID of a wallet made in the app.")
	}
	unavailable := p2pErr("wallet_unavailable", "Could not link your Telegram account. Try again.")

	// The locks of the Telegram user (bot chat handlers, P2PInit) and of the
	// account (CreateAppWallet), always in this order.
	tgKey := strconv.FormatInt(tg.ID, 10)
	mutex.Lock(tgKey)
	defer mutex.Unlock(tgKey)
	mutex.Lock(id)
	defer mutex.Unlock(id)

	app, err := bot.joinAppWallet(id)
	if err != nil {
		return nil, err
	}
	if app.Banned || strings.HasPrefix(app.Wallet.Adminkey, "banned_") {
		return nil, p2pErr("sender_not_allowed", "This account can't use its wallet.")
	}
	switch attached := TelegramIDOf(app); {
	case attached == tg.ID:
		return &WalletJoin{Wallet: app}, nil // a repeat
	case attached != 0:
		return nil, p2pErr("account_has_telegram", "This wallet is already linked to another Telegram account.")
	}

	// The wallets that have this Telegram ID now. Retired ones have none.
	var rows []lnbits.User
	if err := bot.DB.Users.Where("telegram_id = ?", tg.ID).Find(&rows).Error; err != nil {
		log.Errorf("[join] Could not look up the wallet of %d: %v", tg.ID, err)
		return nil, unavailable
	}
	var old *lnbits.User
	for i := range rows {
		if !isTelegramAccountID(AccountIDOf(&rows[i])) {
			return nil, p2pErr("telegram_in_use", "This Telegram account is already linked to another wallet.")
		}
		if old != nil {
			log.Errorf("[join] Telegram user %d has more than one wallet (%s, %s); refusing", tg.ID, old.Name, rows[i].Name)
			return nil, unavailable
		}
		old = &rows[i]
	}
	rec, err := bot.walletJoinGet(tg.ID)
	if err != nil {
		log.Errorf("[join] Could not read the join record of %d: %v", tg.ID, err)
		return nil, unavailable
	}
	if rec != nil && !rec.Done && rec.ToAccountID != id {
		// Money of this Telegram wallet may already be in that other wallet:
		// only the join that started can finish.
		return nil, p2pErr("telegram_in_use", "This Telegram account is being linked to another wallet.")
	}

	join := &WalletJoin{}
	if old == nil {
		if err := bot.joinAttach(nil, app, tg); err != nil {
			return nil, err
		}
	} else {
		if old.Banned || (old.Wallet != nil && strings.HasPrefix(old.Wallet.Adminkey, "banned_")) {
			return nil, p2pErr("sender_not_allowed", "This Telegram account can't use its wallet.")
		}
		if rec == nil || rec.Done || rec.FromName != old.Name {
			rec = &walletJoin{Base: storage.New(storage.ID(walletJoinKey(tg.ID))), TelegramID: tg.ID,
				FromName: old.Name, FromAccountID: AccountIDOf(old), ToAccountID: id, Completed: map[string]int64{}}
			if err := bot.walletJoinSave(rec); err != nil {
				log.Errorf("[join] Could not save the join record of %d: %v", tg.ID, err)
				return nil, unavailable
			}
		}
		if HasWallet(old) {
			if err := bot.joinMove(old, app, rec); err != nil {
				return nil, err
			}
		}
		if err := joinBeforeRetire(); err != nil {
			return nil, err
		}
		if err := bot.joinAttach(old, app, tg); err != nil {
			return nil, err
		}
		rec.Done = true
		if err := bot.walletJoinSave(rec); err != nil {
			log.Errorf("[join] Could not close the join record of %d: %v", tg.ID, err)
		}
		join.MovedSats, join.RetiredAccountID = rec.moved(), AccountIDOf(old)
	}

	if join.Wallet, err = GetUserByAccountID(id, *bot); err != nil {
		log.Errorf("[join] Could not reload wallet %s: %v", id, err)
		return nil, unavailable
	}
	log.Infof("[🔗 join] Telegram user %d joined wallet %s (moved %d sat, retired %q)", tg.ID, id, join.MovedSats, join.RetiredAccountID)
	msg := "🔗 Your Telegram account is now linked to your Bitcoin Deepa wallet."
	if join.MovedSats > 0 {
		msg += fmt.Sprintf(" %s from your old Telegram wallet moved into it.", utils.FormatSats(join.MovedSats))
	}
	if bot.Telegram != nil {
		bot.trySendMessage(tg, msg)
	}
	return join, nil
}

// joinAppWallet loads the app wallet with account ID id.
func (bot *TipBot) joinAppWallet(id string) (*lnbits.User, error) {
	var users []lnbits.User
	if err := bot.DB.Users.Where("account_id = ? AND retired_at IS NULL", id).Limit(2).Find(&users).Error; err != nil {
		log.Errorf("[join] Could not look up account %s: %v", id, err)
		return nil, p2pErr("wallet_unavailable", "Could not link your Telegram account. Try again.")
	}
	if len(users) != 1 || !HasWallet(&users[0]) {
		return nil, p2pErr("account_not_found", "No wallet has this account ID.")
	}
	return &users[0], nil
}

// joinMove empties old into app. Earlier transfers of this join are settled
// first, so a retry never pays twice.
func (bot *TipBot) joinMove(old, app *lnbits.User, rec *walletJoin) error {
	unavailable := p2pErr("wallet_unavailable", "Could not move your Telegram wallet's balance. Try again.")
	for _, tid := range rec.Transfers {
		t, err := bot.P2PGet(tid)
		if stderrors.Is(err, buntdb.ErrNotFound) {
			continue // recorded, then stopped before it was saved: never ran
		}
		if err != nil {
			return unavailable
		}
		if !p2pFinal(t.Status) && !bot.joinSettle(old, t) {
			log.Warnf("[join] Transfer %s of %d is still unsettled", t.ID, rec.TelegramID)
			return unavailable
		}
		if t.Status == P2PCompleted {
			rec.Completed[t.ID] = t.Amount
		}
	}
	if err := bot.walletJoinSave(rec); err != nil {
		return unavailable
	}

	busy, err := bot.joinBusy(old, rec)
	if err != nil {
		log.Errorf("[join] Could not check the wallet of %d for pending payments: %v", rec.TelegramID, err)
		return unavailable
	}
	if busy != "" {
		log.Infof("[join] Telegram wallet of %d is busy: %s", rec.TelegramID, busy)
		return p2pErr("telegram_wallet_busy", "Your Telegram wallet %s. Try again when that's done.", busy)
	}

	for round := 0; ; round++ {
		balance, err := bot.GetUserBalance(old)
		if err != nil {
			return unavailable
		}
		if balance <= 0 {
			return nil
		}
		if round == joinMaxRounds {
			return p2pErr("telegram_wallet_busy", "Your Telegram wallet keeps receiving payments. Try again in a moment.")
		}
		t := &P2PTransfer{
			Base: storage.New(storage.ID(joinTransferID(rec, len(rec.Transfers)+1))), Kind: P2PKindInternal, Status: P2PProcessing,
			FromTelegramID: TelegramIDOf(old), FromAccountID: AccountIDOf(old), FromUserKey: UserKey(old),
			ToAccountID: AccountIDOf(app), ToUserKey: UserKey(app),
			Amount: balance, Memo: JoinMemo, IdempotencyKey: walletJoinKey(rec.TelegramID),
		}
		// Recorded before it exists, so a retry always knows to look for it.
		rec.Transfers = append(rec.Transfers, t.ID)
		if err := bot.walletJoinSave(rec); err != nil {
			return unavailable
		}
		if err := bot.p2pSave(t); err != nil || !bot.p2pClaim(t) {
			return unavailable
		}
		if !bot.joinSend(old, app, t) {
			return unavailable
		}
		if t.Status != P2PCompleted {
			log.Warnf("[join] Transfer %s of %d failed: %s", t.ID, rec.TelegramID, t.Error)
			return unavailable
		}
		rec.Completed[t.ID] = t.Amount
		if err := bot.walletJoinSave(rec); err != nil {
			return unavailable
		}
	}
}

// joinSend runs join transfer t (claimed by the caller) and reports whether
// it ended.
func (bot *TipBot) joinSend(old, app *lnbits.User, t *P2PTransfer) bool {
	reservation, _, err := bot.ReserveBalance(old, t.Amount)
	if err != nil || reservation == nil {
		// Unreadable, or the balance changed since it was read.
		bot.p2pEnd(t, P2PFailed, "Could not reserve the balance. Nothing was sent.", nil)
		return true
	}
	defer reservation.Release()
	tx := NewTransaction(bot, old, app, t.Amount, TransactionType("wallet_join"))
	tx.Memo = JoinMemo
	tx.OnInvoice = func(inv lnbits.Invoice) {
		t.InternalPaymentHash = inv.PaymentHash
		bot.p2pSave(t)
	}
	ok, err := tx.Send()
	if ok && err == nil {
		bot.p2pEnd(t, P2PCompleted, "", nil)
		return true
	}
	if tx.Invoice.PaymentHash == "" {
		bot.p2pEnd(t, P2PFailed, "The transfer failed. Nothing was sent.", nil)
		return true
	}
	// Pay was attempted and may have gone through: ask LNbits.
	t.InternalPaymentHash = tx.Invoice.PaymentHash
	return bot.joinSettle(old, t)
}

// joinSettle looks an unfinished join transfer up in LNbits and ends it if
// the outcome is known. It reports whether t has ended.
func (bot *TipBot) joinSettle(from *lnbits.User, t *P2PTransfer) bool {
	if t.InternalPaymentHash == "" {
		// Cut off before the recipient's invoice existed: nothing was paid.
		bot.p2pEnd(t, P2PFailed, "The transfer was interrupted. Nothing was sent.", nil)
		return true
	}
	s, found, err := bot.Client.PriorPayment(*from.Wallet, t.InternalPaymentHash)
	switch {
	case err != nil:
		return false
	case !found:
		// LNbits keeps a row for every payment it starts.
		bot.p2pEnd(t, P2PFailed, "The transfer failed. Nothing was sent.", nil)
	case s.State == lnbits.PaymentStateSettled:
		bot.p2pEnd(t, P2PCompleted, "", func(t *P2PTransfer) { t.Fee, t.Preimage = s.Fee, s.Preimage })
	case s.State == lnbits.PaymentStateFailed:
		bot.p2pEnd(t, P2PFailed, "The transfer failed. Nothing was sent.", nil)
	default:
		return false
	}
	return true
}

// joinAttach retires old (if any) and gives app the Telegram user tg, in one
// transaction. Columns are written directly: no hook, so the retired row is
// not refused, and nothing else of either row changes.
func (bot *TipBot) joinAttach(old, app *lnbits.User, tg *tb.User) error {
	race := p2pErr("wallet_unavailable", "Could not link your Telegram account. Try again.")
	now := time.Now()
	err := bot.DB.Users.Transaction(func(tx *gorm.DB) error {
		if old != nil {
			res := tx.Model(&lnbits.User{}).Where("name = ? AND telegram_id = ? AND retired_at IS NULL", old.Name, tg.ID).
				UpdateColumns(map[string]interface{}{
					"retired_at": now, "retired_into": AccountIDOf(app), "retired_telegram_id": tg.ID,
					"telegram_id": 0, "telegram_username": "", "updated_at": now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return race
			}
		}
		var n int64
		if err := tx.Model(&lnbits.User{}).Where("telegram_id = ?", tg.ID).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return race // a wallet for tg was made meanwhile
		}
		res := tx.Model(&lnbits.User{}).Where("name = ? AND (telegram_id IS NULL OR telegram_id = 0) AND retired_at IS NULL", app.Name).
			UpdateColumns(map[string]interface{}{
				"telegram_id": tg.ID, "telegram_username": tg.Username, "telegram_first_name": tg.FirstName,
				"telegram_last_name": tg.LastName, "telegram_language_code": tg.LanguageCode, "telegram_is_bot": false,
				"updated_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return race
		}
		return nil
	})
	forgetCachedUser(tg.ID, *bot)
	if err != nil {
		var pe *P2PError
		if !stderrors.As(err, &pe) {
			log.Errorf("[join] Could not attach %d to %s: %v", tg.ID, AccountIDOf(app), err)
		}
		return race
	}
	return nil
}

// joinBusy reports what old still has pending, or "" if nothing. The join's
// own transfers don't count.
func (bot *TipBot) joinBusy(old *lnbits.User, rec *walletJoin) (string, error) {
	if ReservedBalance(old) > 0 {
		return "is sending a payment", nil
	}
	pots, err := bot.GetUserTotalPotBalance(old)
	if err != nil {
		return "", err
	}
	if pots > 0 {
		return "has sats in savings pots: withdraw them first", nil
	}
	var orders int64
	if err := bot.DB.Users.Model(&lnbits.StandingOrder{}).Where("user_id = ? AND active = ?", old.ID, true).Count(&orders).Error; err != nil {
		return "", err
	}
	if orders > 0 {
		return "has active standing orders: delete them first", nil
	}
	if why := bot.joinBusyRecords(old, rec); why != "" {
		return why, nil
	}
	return bot.joinBusyLNbits(old, rec)
}

// joinBusyRecords looks through the bot's own records of payments in
// progress: P2P transfers, collect requests, payments waiting for approval.
func (bot *TipBot) joinBusyRecords(old *lnbits.User, rec *walletJoin) string {
	acct, key, now := AccountIDOf(old), UserKey(old), time.Now()
	mine := func(account, userKey string) bool {
		return (account != "" && account == acct) || (userKey != "" && userKey == key)
	}
	var transfers, collects []string
	approval, pending := false, false
	bot.Bunt.View(func(tx *buntdb.Tx) error {
		tx.AscendKeys("p2p-*", func(k, v string) bool {
			if strings.Contains(k, ":") || rec.owns(k) {
				return true // counters, locks and claims; the join's own transfers
			}
			var t P2PTransfer
			if json.Unmarshal([]byte(v), &t) == nil && !p2pFinal(t.Status) &&
				(mine(t.FromAccountID, t.FromKey()) || mine(t.ToAccount(), t.ToKey())) {
				transfers = append(transfers, k)
			}
			return true
		})
		tx.AscendKeys("col-*", func(k, v string) bool {
			var c CollectRequest
			if json.Unmarshal([]byte(v), &c) == nil && mine(c.PayerAccount(), c.PayerKey()) {
				collects = append(collects, k)
			}
			return true
		})
		tx.AscendKeys("api-*", func(k, v string) bool {
			var a APIApprovalData
			if json.Unmarshal([]byte(v), &a) == nil && a.Base != nil && a.Active && now.Before(a.expiresAt()) &&
				((a.FromUser != nil && (a.FromUser.Name == old.Name || AccountIDOf(a.FromUser) == acct)) || a.ToAccountID == acct) {
				approval = true
				return false
			}
			return true
		})
		tx.AscendKeys("pending-*", func(k, v string) bool {
			var p struct {
				FromAccountID string    `json:"from_account_id"`
				ToAccountID   string    `json:"to_account_id"`
				Status        string    `json:"status"`
				ExpiryTime    time.Time `json:"expiry_time"`
			}
			if json.Unmarshal([]byte(v), &p) != nil || (p.FromAccountID != acct && p.ToAccountID != acct) {
				return true
			}
			switch p.Status {
			case storage.TxStatusPending:
				pending = now.Before(p.ExpiryTime)
			case storage.TxStatusApproved, storage.TxStatusInFlight:
				pending = true
			}
			return !pending
		})
		return nil
	})
	if approval || pending {
		return "has a payment waiting for approval"
	}
	for _, id := range transfers {
		t, err := bot.P2PGet(id)
		if err != nil {
			continue
		}
		bot.P2PRefresh(t) // ends one cut off by a restart
		if !p2pFinal(t.Status) {
			return "has a payment in progress"
		}
	}
	for _, id := range collects {
		if c, err := bot.CollectGet(id); err == nil && c.Status == CollectPending {
			return "has a charge being paid"
		}
	}
	return ""
}

// joinBusyLNbits checks old's latest LNbits payments for one still pending:
// an outgoing payment in flight, or an invoice that can still be paid.
func (bot *TipBot) joinBusyLNbits(old *lnbits.User, rec *walletJoin) (string, error) {
	own := map[string]bool{}
	for _, id := range rec.Transfers {
		if t, err := bot.P2PGet(id); err == nil && t.InternalPaymentHash != "" {
			own[t.InternalPaymentHash] = true
		}
	}
	payments, err := bot.Client.PaymentsWithOptions(*old.Wallet, joinPaymentsScan, 0)
	if err != nil {
		return "", err
	}
	for _, p := range payments {
		pendingNow := p.Pending || strings.EqualFold(p.Status, "pending")
		if !pendingNow || own[p.PaymentHash] {
			continue
		}
		if p.Amount < 0 {
			return "has a payment in flight", nil
		}
		inv, err := decodepay.Decodepay(p.Bolt11)
		if err != nil || !lnbits.InvoiceExpired(inv) {
			return "has an unpaid invoice that can still be paid", nil
		}
	}
	return "", nil
}
