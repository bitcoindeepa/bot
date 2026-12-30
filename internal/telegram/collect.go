package telegram

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/utils"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/buntdb"
)

// A collect request charges a user (the payer) sats for a whitelisted API
// wallet (the collector). There is no approval step: the wallet's signed
// call creates the request and pays it at once. Paying creates a P2P
// transfer from the payer to the collector, so payment, settlement checks
// and refunds all reuse the P2P code.
//
// Every request ends with one decision: charged ("approved") or expired (if
// the bot stopped before paying and nobody retried in time). The decision is
// taken with GetOrSet on one key, so only the first one counts, and the
// stored value is the truth if the record was not updated (for example after
// a crash).

// Collect request states.
const (
	CollectPending  = "pending"
	CollectApproved = "approved" // a transfer exists; see its status
	CollectExpired  = "expired"
)

const (
	CollectExpiry = 15 * time.Minute
	// collectPerHour caps charges per collector and payer.
	collectPerHour = 10
)

// CollectRequest is one request to collect sats from a payer.
type CollectRequest struct {
	*storage.Base
	Status          string    `json:"status"`
	WalletID        string    `json:"wallet_id"`
	ToTelegramID    int64     `json:"to_telegram_id"` // the collector's bot user
	ToAccountID     string    `json:"to_account_id,omitempty"`
	ToUsername      string    `json:"to_username,omitempty"`
	ToName          string    `json:"to_name,omitempty"`
	PayerTelegramID int64     `json:"payer_telegram_id"` // 0 for a wallet without Telegram
	PayerAccountID  string    `json:"payer_account_id,omitempty"`
	PayerUserKey    string    `json:"payer_user_key,omitempty"` // UserKey of the payer when created
	ToUserKey       string    `json:"to_user_key,omitempty"`    // UserKey of the collector when created
	PayerUsername   string    `json:"payer_username,omitempty"`
	Amount          int64     `json:"amount"`
	Memo            string    `json:"memo,omitempty"`
	ExternalID      string    `json:"external_id"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// PayerKey is the payer's UserKey.
func (c *CollectRequest) PayerKey() string {
	if c.PayerUserKey != "" {
		return c.PayerUserKey
	}
	return refKey(c.PayerTelegramID, c.PayerAccountID)
}

// PayerAccount is the payer's account ID: stored, or worked out from the
// Telegram ID for requests made before account IDs.
func (c *CollectRequest) PayerAccount() string {
	if c.PayerAccountID != "" || c.PayerTelegramID <= 0 {
		return c.PayerAccountID
	}
	return TelegramAccountID(c.PayerTelegramID)
}

// TransferID is the ID of the transfer an approval creates. It is fixed, so
// a request can never pay twice.
func (c *CollectRequest) TransferID() string { return "p2p-" + c.ID }

func newCollectID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("col-%d", time.Now().UnixNano())
	}
	return "col-" + hex.EncodeToString(b)
}

func collectDecideKey(id string) string { return "collect-decide:" + id }

// CollectCreate creates a request from walletID's user to collect amount
// sats from payer. CollectCharge pays it. A repeat of
// the same externalID returns the original request; the same externalID with
// different parameters is refused.
func (bot *TipBot) CollectCreate(walletID string, collector, payer *lnbits.User, amount, maxAmount int64, memo, externalID string, maxMemo int) (*CollectRequest, bool, error) {
	switch {
	case amount < 1:
		return nil, false, p2pErr("invalid_amount", "Amount must be at least 1 sat.")
	case amount > maxAmount:
		return nil, false, p2pErr("amount_too_large", "The most you can collect at once is %s.", utils.FormatSats(maxAmount))
	case utf8.RuneCountInString(memo) > maxMemo:
		return nil, false, p2pErr("memo_too_long", "Memo can be at most %d characters.", maxMemo)
	case len(externalID) < 8 || len(externalID) > 128:
		return nil, false, p2pErr("invalid_external_id", "external_id must be 8-128 characters (use a UUID).")
	}
	if why := p2pEligible(collector); why != "" {
		return nil, false, p2pErr("collector_not_allowed", "The collecting wallet %s.", why)
	}
	if UserKey(payer) == UserKey(collector) {
		return nil, false, p2pErr("self_collect", "A wallet can't collect from itself.")
	}
	c := &CollectRequest{
		Base: storage.New(storage.ID(newCollectID())), Status: CollectPending, WalletID: walletID,
		ToTelegramID: TelegramIDOf(collector), ToAccountID: AccountIDOf(collector), ToUsername: TelegramUsernameOf(collector), ToName: DisplayName(collector.Telegram),
		PayerTelegramID: TelegramIDOf(payer), PayerAccountID: AccountIDOf(payer), PayerUsername: TelegramUsernameOf(payer),
		PayerUserKey: UserKey(payer), ToUserKey: UserKey(collector),
		Amount: amount, Memo: memo, ExternalID: externalID, ExpiresAt: time.Now().Add(CollectExpiry),
	}
	id, created, err := bot.Bunt.GetOrSet(fmt.Sprintf("collect-ext:%s:%s", walletID, externalID), c.ID, p2pIdempotencyTTL)
	if err != nil {
		return nil, false, err
	}
	if !created {
		prev, err := bot.CollectGet(id)
		if err != nil {
			return nil, false, p2pErr("in_progress", "This request is still being created. Retry in a moment.")
		}
		if prev.PayerKey() != c.PayerKey() || prev.Amount != c.Amount || prev.Memo != c.Memo {
			return nil, false, p2pErr("idempotency_conflict", "This external_id was already used for a different request.")
		}
		return prev, false, nil
	}
	extKey := fmt.Sprintf("collect-ext:%s:%s", walletID, externalID)
	hour := fmt.Sprintf("collect-rate:%s:%s:%s", walletID, UserKey(payer), time.Now().UTC().Format("2006010215"))
	if ok, _, err := bot.Bunt.AddWithinLimit(hour, 1, collectPerHour, 2*time.Hour); err != nil || !ok {
		bot.Bunt.DeleteIfValue(extKey, c.ID)
		return nil, false, p2pErr("rate_limited", "Too many requests to this user. Try again later.")
	}
	if err := bot.collectSave(c); err != nil {
		bot.Bunt.DeleteIfValue(extKey, c.ID)
		return nil, false, err
	}
	log.Infof("[collect] %s asks %s for %d sat (%s)", walletID, UserKey(payer), amount, c.ID)
	return c, true, nil
}

func (bot *TipBot) collectSave(c *CollectRequest) error {
	c.UpdatedAt = time.Now()
	return bot.Bunt.SetWithTTL(c, p2pRecordTTL)
}

// CollectGet loads a request by ID and brings its status up to date.
func (bot *TipBot) CollectGet(id string) (*CollectRequest, error) {
	if !strings.HasPrefix(id, "col-") || len(id) > 60 {
		return nil, fmt.Errorf("not found")
	}
	c := &CollectRequest{Base: storage.New(storage.ID(id))}
	if err := bot.Bunt.Get(c); err != nil {
		return nil, err
	}
	// The decision key is the truth: the record can lag behind it, or be
	// overwritten by a save that started before the decision.
	if d := bot.collectDecision(c.ID); d != "" {
		c.Status = d
	} else if time.Now().After(c.ExpiresAt) {
		bot.collectDecide(c, CollectExpired)
	}
	return c, nil
}

// collectDecision returns the decision taken for a request, or "".
func (bot *TipBot) collectDecision(id string) string {
	var d string
	bot.Bunt.View(func(tx *buntdb.Tx) error {
		d, _ = tx.Get(collectDecideKey(id))
		return nil
	})
	return d
}

// collectDecide records decision for c unless another decision came first.
// It returns true if decision won. Either way c ends up with the real status.
func (bot *TipBot) collectDecide(c *CollectRequest, decision string) bool {
	stored, created, err := bot.Bunt.GetOrSet(collectDecideKey(c.ID), decision, p2pRecordTTL)
	if err != nil {
		log.Errorf("[collect] Could not decide %s: %v", c.ID, err)
		return false
	}
	if c.Status != stored {
		c.Status = stored
		bot.collectSave(c)
	}
	return created
}

// CollectTransfer returns the transfer an approved request created.
func (bot *TipBot) CollectTransfer(c *CollectRequest) (*P2PTransfer, error) {
	return bot.P2PGet(c.TransferID())
}

// collectApprove takes the approve decision and creates the transfer. created
// is true only for the one caller whose transfer was stored; only that caller
// runs it. A repeat gets the existing transfer. If the bot stopped after the
// decision but before the transfer was stored, nothing was paid: a repeat
// within the request's window creates it, a later one ends it as failed.
func (bot *TipBot) collectApprove(c *CollectRequest, payer *lnbits.User) (t *P2PTransfer, created bool, err error) {
	if UserKey(payer) != c.PayerKey() {
		return nil, false, p2pErr("not_found", "Request not found.")
	}
	if c.Status == CollectPending && time.Now().After(c.ExpiresAt) {
		bot.collectDecide(c, CollectExpired) // a late approve can still lose to an earlier decision
	}
	if c.Status != CollectPending && c.Status != CollectApproved {
		return nil, false, p2pErr("request_closed", "This request is %s.", c.Status)
	}
	tooLate := false
	if !bot.collectDecide(c, CollectApproved) {
		if c.Status != CollectApproved {
			return nil, false, p2pErr("request_closed", "This request is %s.", c.Status)
		}
		t, err := bot.CollectTransfer(c)
		if err == nil {
			return t, false, nil
		}
		if !errors.Is(err, buntdb.ErrNotFound) {
			return nil, false, p2pErr("in_progress", "This request is being paid. Check again in a moment.")
		}
		tooLate = time.Now().After(c.ExpiresAt)
	}
	t = &P2PTransfer{
		Base: storage.New(storage.ID(c.TransferID())), Kind: P2PKindInternal, Status: P2PProcessing,
		FromTelegramID: TelegramIDOf(payer), FromAccountID: AccountIDOf(payer), FromUserKey: UserKey(payer), ToUserKey: c.ToUserKey, ToTelegramID: c.ToTelegramID, ToAccountID: c.ToAccountID, ToUsername: c.ToUsername, ToName: c.ToName,
		Amount: c.Amount, Memo: c.Memo, IdempotencyKey: "collect:" + c.ID, CollectID: c.ID,
	}
	// Stored only if no other call stored it first, so nobody can overwrite a
	// transfer that is already running.
	created, err = bot.Bunt.SetWithTTLUnless(t, t.Key(), p2pRecordTTL)
	if err != nil {
		log.Errorf("[collect] Could not store transfer %s: %v", t.ID, err)
		return nil, false, p2pErr("in_progress", "This request could not be started. Try again in a moment.")
	}
	if !created {
		if t, err = bot.CollectTransfer(c); err != nil {
			return nil, false, p2pErr("in_progress", "This request is being paid. Check again in a moment.")
		}
		return t, false, nil
	}
	if tooLate {
		bot.p2pEnd(t, P2PFailed, "The payment was interrupted. Nothing was sent.", nil)
	}
	return t, true, nil
}

// CollectCharge pays a request from its payer, with no approval step. A
// repeat returns the same transfer, and a request that was created but not
// paid (the bot stopped) is paid by the retry.
func (bot *TipBot) CollectCharge(id string, payer *lnbits.User) (*P2PTransfer, error) {
	c, err := bot.CollectGet(id)
	if err != nil || c.PayerKey() != UserKey(payer) {
		return nil, p2pErr("not_found", "Request not found.")
	}
	t, created, err := bot.collectApprove(c, payer)
	if err != nil || !created || p2pFinal(t.Status) {
		return t, err
	}
	return t, bot.p2pBegin(payer, t)
}
