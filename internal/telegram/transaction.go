package telegram

import (
	"errors"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/LightningTipBot/LightningTipBot/internal/dca"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

type Transaction struct {
	ID           uint           `gorm:"primarykey"`
	Time         time.Time      `json:"time"`
	Bot          *TipBot        `gorm:"-"`
	From         *lnbits.User   `json:"from" gorm:"-"`
	To           *lnbits.User   `json:"to" gorm:"-"`
	FromId       int64          `json:"from_id" ` // Telegram ID; 0 for a wallet without Telegram
	ToId         int64          `json:"to_id" `
	FromAccount  string         `json:"from_account" gorm:"index"` // account ID
	ToAccount    string         `json:"to_account" gorm:"index"`
	FromUser     string         `json:"from_user"`
	ToUser       string         `json:"to_user"`
	Type         string         `json:"type"`
	Amount       int64          `json:"amount"`
	ChatID       int64          `json:"chat_id"`
	ChatName     string         `json:"chat_name"`
	Memo         string         `json:"memo"`
	Success      bool           `json:"success"`
	FromWallet   string         `json:"from_wallet"`
	ToWallet     string         `json:"to_wallet"`
	FromLNbitsID string         `json:"from_lnbits"`
	ToLNbitsID   string         `json:"to_lnbits"`
	Invoice      lnbits.Invoice `gorm:"embedded;embeddedPrefix:invoice_"`
	// PayState says what is known about a row that is not a success, see
	// ResolveSend. Empty on successful rows and on rows from before it existed.
	PayState string `json:"-"`
	// OnInvoice, if set, runs after the recipient's invoice is created and
	// before it is paid, so a caller can record the payment hash first. If it
	// returns an error, nothing is paid.
	OnInvoice func(lnbits.Invoice) error `json:"-" gorm:"-"`
}

type TransactionOption func(t *Transaction)

func TransactionChat(chat *tb.Chat) TransactionOption {
	return func(t *Transaction) {
		t.ChatID = chat.ID
		t.ChatName = chat.Title
	}
}

func TransactionType(transactionType string) TransactionOption {
	return func(t *Transaction) {
		t.Type = transactionType
	}
}

func NewTransaction(bot *TipBot, from *lnbits.User, to *lnbits.User, amount int64, opts ...TransactionOption) *Transaction {
	t := &Transaction{
		Bot:         bot,
		From:        from,
		To:          to,
		FromUser:    UserLabel(from),
		ToUser:      UserLabel(to),
		FromId:      TelegramIDOf(from),
		ToId:        TelegramIDOf(to),
		FromAccount: AccountIDOf(from),
		ToAccount:   AccountIDOf(to),
		Amount:      amount,
		Memo:        "Powered by @BitcoinDeepaBot",
		Time:        time.Now(),
		Success:     false,
	}
	for _, opt := range opts {
		opt(t)
	}
	return t

}

func (t *Transaction) Send() (success bool, err error) {
	success, err = t.SendTransaction(t.Bot, t.From, t.To, t.Amount, t.Memo)
	switch {
	case success:
		t.Success, t.PayState = true, ""
		go dca.NotifyDeposit(t.ToUser)
	case errors.Is(err, ErrSendUnresolved):
		t.PayState = payStateUnknown
	default:
		t.PayState = payStateFailed
	}

	// save transaction to db. The sats already moved (or not), so a failure
	// here must not change the answer. The row saved before paying is still
	// there, and ResolveSend brings it up to date when somebody asks.
	if tx := t.Bot.DB.Transactions.Save(t); tx.Error != nil {
		log.Errorf("Error: Could not log transaction %s: %v", t.Invoice.PaymentHash, tx.Error)
	}
	return success, err
}

// SendTransaction moves the sats. It returns true once they moved. An error that
// is ErrSendUnresolved means nobody knows yet: never tell the user nothing was
// sent, and don't send again before ResolveSend has an answer. After any other
// error nothing was sent.
func (t *Transaction) SendTransaction(bot *TipBot, from *lnbits.User, to *lnbits.User, amount int64, memo string) (bool, error) {
	fromUserStr := UserLabel(from)
	toUserStr := UserLabel(to)

	t.FromWallet = from.Wallet.ID
	t.FromLNbitsID = from.ID

	// check if fromUser has available balance (wallet balance - pot balance)
	balance, err := bot.GetUserAvailableBalance(from)
	if err != nil {
		errmsg := fmt.Sprintf("could not get available balance of user %s", fromUserStr)
		log.Errorln(errmsg)
		return false, err
	}
	// check if fromUser has sufficient available balance
	if balance < amount {
		errmsg := fmt.Sprintf("available balance too low.")
		log.Warnf("Available balance of user %s too low", fromUserStr)
		return false, fmt.Errorf("%s", errmsg)
	}

	t.ToWallet = to.ID
	t.ToLNbitsID = to.ID

	// generate invoice
	invoice, err := to.Wallet.Invoice(
		lnbits.InvoiceParams{
			Amount: int64(amount),
			Out:    false,
			Memo:   memo},
		bot.Client)
	if err != nil {
		errmsg := fmt.Sprintf("[Send] Error: Could not create invoice for user %s", toUserStr)
		log.Errorln(errmsg)
		return false, err
	}
	t.Invoice = invoice
	if t.OnInvoice != nil {
		if err := t.OnInvoice(invoice); err != nil {
			log.Errorf("[Send] Could not record the transfer's hash %s, not paying: %v", invoice.PaymentHash, err)
			return false, errors.New("could not record the transaction")
		}
	}
	// Record the attempt before paying, so a crash or a lost answer leaves a
	// row with the payment hash to look up. Without it a retry could pay twice.
	t.PayState = payStatePaying
	if tx := bot.DB.Transactions.Save(t); tx.Error != nil {
		log.Errorf("[Send] Could not record the transfer from %s to %s, not paying: %v", fromUserStr, toUserStr, tx.Error)
		return false, errors.New("could not record the transaction")
	}
	// While this process pays, the row stays "paying" whatever LNbits says,
	// so ResolveSend never calls it failed under a payment still in progress.
	unmark := markPaying(invoice.PaymentHash)
	defer unmark()
	// pay invoice
	_, err = from.Wallet.Pay(lnbits.PaymentParams{Out: true, Bolt11: invoice.PaymentRequest}, bot.Client)
	if err != nil {
		log.Warnf("[Send] Payment returned an error (%s to %s of %d sat): %s", fromUserStr, toUserStr, amount, err.Error())
		if err = bot.checkSendOutcome(from, invoice.PaymentHash, err); err != nil {
			return false, err
		}
		// It settled after all, and Send's caller tells the user it was sent.
		// Drop the watch, or the payment job sends a second "delivered".
		bot.Client.OutcomeReported(*from.Wallet, invoice.PaymentHash, lnbits.PaymentSettlement{State: lnbits.PaymentStateSettled})
	}

	// The sats moved. These reads only refresh the stored balances, so their
	// failure must not turn the transfer into a failed one.
	if _, err := bot.GetUserBalance(from); err != nil {
		log.Warnf("could not get balance of user %s: %v", fromUserStr, err)
	}
	if _, err := bot.GetUserBalance(to); err != nil {
		log.Warnf("could not get balance of user %s: %v", toUserStr, err)
	}
	return true, nil
}
