package telegram

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/dca"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	log "github.com/sirupsen/logrus"
)

// ErrSendUnresolved: the transfer was handed to LNbits, but whether it went
// through could not be found out. It may still complete.
var ErrSendUnresolved = errors.New("the outcome of the transfer is not known yet")

// Transaction.PayState values.
const (
	payStatePaying  = "paying"  // saved before paying: the bot may have stopped right after
	payStateUnknown = "unknown" // paying returned an error and no lookup could tell the outcome
	payStateFailed  = "failed"  // nothing was sent
)

const (
	// payNotFoundGrace: LNbits may pick up a request it received before the
	// connection dropped, so until then a payment it doesn't know yet is
	// unresolved, not failed.
	payNotFoundGrace = 3 * time.Minute
	// sendCheckBudget bounds how long a transfer keeps asking for the outcome
	// of an unclear payment. The API has to answer within its write timeout.
	sendCheckBudget = 15 * time.Second
	sendCheckTries  = 3
)

// sendCheckDelay is the pause between two lookups; a variable for tests.
var sendCheckDelay = time.Second

// payingNow counts, per payment hash, the payments this process is making
// right now (Pay can block for as long as the pay timeout, 24h by default).
// Rows saved as "paying" stay unresolved while their hash is here, so the
// grace rule in ResolveSend only applies to payments nobody is paying any
// more, for example after a restart. The bot runs as one process, so this
// covers every payer.
var payingNow = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

// markPaying records that this process is paying hash, until the returned
// function is called.
func markPaying(hash string) (done func()) {
	if hash == "" {
		return func() {}
	}
	payingNow.Lock()
	payingNow.n[hash]++
	payingNow.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			payingNow.Lock()
			defer payingNow.Unlock()
			if payingNow.n[hash]--; payingNow.n[hash] <= 0 {
				delete(payingNow.n, hash)
			}
		})
	}
}

func isPaying(hash string) bool {
	payingNow.Lock()
	defer payingNow.Unlock()
	return payingNow.n[hash] > 0
}

// checkSendOutcome finds out what happened to a payment whose Pay call returned
// payErr. nil means it settled, an ErrSendUnresolved that nobody knows, and
// any other error that nothing was sent.
func (bot *TipBot) checkSendOutcome(from *lnbits.User, hash string, payErr error) error {
	if lnbits.IsPaymentRejected(payErr) {
		return payErr
	}
	start := time.Now()
	for try := 0; try < sendCheckTries && time.Since(start) < sendCheckBudget; try++ {
		if try > 0 {
			time.Sleep(sendCheckDelay)
		}
		s, found, err := bot.Client.PriorPayment(*from.Wallet, hash)
		switch {
		case err != nil:
			log.Warnf("[Send] Could not look up payment %s: %v", hash, err)
		case found && s.State == lnbits.PaymentStateSettled:
			return nil
		case found && s.State == lnbits.PaymentStateFailed:
			return payErr
		case !found && lnbits.AnsweredByLNbits(payErr):
			return payErr // LNbits finished the request and kept no payment
		}
	}
	return fmt.Errorf("%w: %v", ErrSendUnresolved, payErr)
}

// SendState is what is known about an earlier transfer.
type SendState int

const (
	SendNotSent    SendState = iota // no such transfer, or it failed: safe to send
	SendCompleted                   // the sats moved
	SendUnresolved                  // it may have gone through: don't send again yet
)

// ResolveSend finds out what became of a transfer recorded in row, asking LNbits
// if the row doesn't say, and updates the row. from is the row's sender.
func (bot *TipBot) ResolveSend(from *lnbits.User, row *Transaction) SendState {
	switch {
	case row.Success:
		return SendCompleted
	case row.PayState == payStateFailed || row.Invoice.PaymentHash == "":
		return SendNotSent
	case from == nil || from.Wallet == nil:
		return SendUnresolved
	case isPaying(row.Invoice.PaymentHash):
		// Still being paid here: the payer records the outcome.
		return SendUnresolved
	}
	s, found, err := bot.Client.PriorPayment(*from.Wallet, row.Invoice.PaymentHash)
	switch {
	case err != nil:
		log.Warnf("[Send] Could not look up payment %s: %v", row.Invoice.PaymentHash, err)
		return SendUnresolved
	case found && s.State == lnbits.PaymentStateSettled:
		log.Warnf("[Send] Transfer %d (%s) was recorded as not sent but went through; correcting it", row.ID, row.Invoice.PaymentHash)
		row.Success, row.PayState = true, ""
		bot.recordSendOutcome(row.Invoice.PaymentHash, true)
		go dca.NotifyDeposit(row.ToUser)
		return SendCompleted
	case found && s.State != lnbits.PaymentStateFailed:
		return SendUnresolved
	case !found && row.PayState != "" && time.Since(row.Time) < payNotFoundGrace:
		return SendUnresolved
	}
	row.PayState = payStateFailed
	bot.recordSendOutcome(row.Invoice.PaymentHash, false)
	return SendNotSent
}

// recordSendOutcome stores the final outcome of the transfer that paid hash.
func (bot *TipBot) recordSendOutcome(hash string, settled bool) {
	if hash == "" || bot.DB == nil || bot.DB.Transactions == nil {
		return
	}
	set := map[string]interface{}{"pay_state": payStateFailed}
	if settled {
		set = map[string]interface{}{"pay_state": "", "success": true}
	}
	err := bot.DB.Transactions.Model(&Transaction{}).
		Where("invoice_payment_hash = ? AND success = ?", hash, false).Updates(set).Error
	if err != nil {
		log.Errorf("[Send] Could not record the outcome of %s: %v", hash, err)
	}
}

// AdminApprovedSend returns from's transfer that an operator approved for
// pending transaction id through the admin API, or nil. Approvals made before their
// hash was recorded up front can only be found by the "TX ID: <id>" in their
// memo.
func (bot *TipBot) AdminApprovedSend(from *lnbits.User, id string) (*Transaction, error) {
	if id == "" || from == nil {
		return nil, nil
	}
	tag := "%TX ID: " + escapeLike(id)
	// Rows from before account IDs only have the sender's Telegram ID.
	sender := bot.DB.Transactions.Where("from_account = ?", AccountIDOf(from))
	if tg := TelegramIDOf(from); tg > 0 {
		sender = sender.Or("from_id = ?", tg)
	}
	var rows []Transaction
	err := bot.DB.Transactions.
		Where("type = ?", "api_send_admin_approved").
		Where(sender).
		Where("(memo LIKE ? ESCAPE '\\' OR memo LIKE ? ESCAPE '\\')", tag, tag+" Memo: %").
		Order("id DESC").Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// SendByHash returns the recorded transfer that paid hash, or nil.
func (bot *TipBot) SendByHash(hash string) (*Transaction, error) {
	var rows []Transaction
	err := bot.DB.Transactions.Where("invoice_payment_hash = ?", hash).Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// apiSendTypes are the transaction types of /api/v1/send. Only these count for
// its memo check: anyone can put any memo on a P2P send.
var apiSendTypes = []string{"api_send", "api_send_approved", "api_send_admin_approved"}

// FindAPISend reports whether from already sent, or may have sent, an API
// transfer with this memo. hash is that transfer's payment hash ("" on rows
// that have none).
func (bot *TipBot) FindAPISend(from *lnbits.User, memo string) (state SendState, hash string, err error) {
	// Rows from before account IDs only have the sender's Telegram ID.
	sender := bot.DB.Transactions.Where("from_account = ?", AccountIDOf(from))
	if id := TelegramIDOf(from); id > 0 {
		sender = sender.Or("from_id = ?", id)
	}
	var rows []Transaction
	err = bot.DB.Transactions.
		Where("type IN ?", apiSendTypes).
		Where("memo LIKE ? ESCAPE '\\'", "%Memo: "+escapeLike(memo)).
		Where(sender).
		Order("id DESC").Find(&rows).Error
	if err != nil {
		return SendUnresolved, "", err
	}
	var open []*Transaction
	for i := range rows {
		if !hasAPIMemo(&rows[i], memo) {
			continue
		}
		if rows[i].Success {
			return SendCompleted, rows[i].Invoice.PaymentHash, nil
		}
		open = append(open, &rows[i])
	}
	for _, row := range open {
		if s := bot.ResolveSend(from, row); s != SendNotSent {
			return s, row.Invoice.PaymentHash, nil
		}
	}
	return SendNotSent, "", nil
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLike(s string) string { return likeEscaper.Replace(s) }

// APISendMemo is the stored memo of an API transfer. approved marks one that an
// operator approved. Keep hasAPIMemo in step with it.
func APISendMemo(fromUser, toUser, memo string, approved bool) string {
	m := fmt.Sprintf("💸 API Send from %s to %s", fromUser, toUser)
	if approved {
		m += " (Approved)"
	}
	m += "."
	if memo != "" {
		m += " Memo: " + memo
	}
	return m
}

// hasAPIMemo reports whether row was sent with exactly this memo. The database
// search finds every row that ends with it (in any letter case), which also
// matches a longer memo containing "Memo: ". A row in a format this version
// doesn't write counts as a match: refusing a send is safer than paying twice.
func hasAPIMemo(row *Transaction, memo string) bool {
	for _, approved := range []bool{false, true} {
		prefix := APISendMemo(row.FromUser, row.ToUser, "", approved) + " Memo: "
		if strings.HasPrefix(row.Memo, prefix) {
			return row.Memo == prefix+memo
		}
	}
	return strings.HasSuffix(row.Memo, "Memo: "+memo)
}

// unresolvedSendNotice is what a Telegram command tells the sender when Send
// returned ErrSendUnresolved: the sats may have moved, so never "failed". The
// payment job is asked to tell them the outcome (markToldPending); when it
// can't (it is off, or the payment already resolved), they are asked to check
// their balance before sending again.
func (bot *TipBot) unresolvedSendNotice(t *Transaction) string {
	amount := "Your payment"
	if t.Amount > 0 {
		amount = "Your payment of " + formatPaymentSats(t.Amount)
	}
	if markToldPending(bot.Bunt, t.FromWallet, t.Invoice.PaymentHash) {
		return fmt.Sprintf("⏳ %s is taking longer than usual. Don't send it again: we'll tell you here when it's delivered, or if the sats come back to your balance.", amount)
	}
	return fmt.Sprintf("⏳ %s could not be confirmed yet and may still go through. Check /balance before you send it again.", amount)
}
