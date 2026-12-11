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
	// OnInvoice, if set, runs after the recipient's invoice is created and
	// before it is paid, so a caller can record the payment hash first.
	OnInvoice func(lnbits.Invoice) `json:"-" gorm:"-"`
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
	if success {
		t.Success = success
		go dca.NotifyDeposit(t.ToUser)
	}

	// save transaction to db
	tx := t.Bot.DB.Transactions.Save(t)
	if tx.Error != nil {
		errMsg := fmt.Sprintf("Error: Could not log transaction: %s", err.Error())
		log.Errorln(errMsg)
	}
	return success, err
}

func (t *Transaction) SendTransaction(bot *TipBot, from *lnbits.User, to *lnbits.User, amount int64, memo string) (bool, error) {
	fromUserStr := UserLabel(from)
	toUserStr := UserLabel(to)

	t.FromWallet = from.Wallet.ID
	t.FromLNbitsID = from.ID

	// Many callers pay with a copy of a user stored earlier (inline receives,
	// tip jars, faucets), so check the database: a wallet that was joined
	// into an app wallet since then must neither send nor receive.
	if retired, err := bot.anyRetired(from, to); err != nil || retired {
		if err == nil {
			err = errRetiredWallet
		}
		log.Warnf("[Send] Refused %s to %s of %d sat: %v", fromUserStr, toUserStr, amount, err)
		return false, err
	}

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
		t.OnInvoice(invoice)
	}
	// pay invoice
	_, err = from.Wallet.Pay(lnbits.PaymentParams{Out: true, Bolt11: invoice.PaymentRequest}, bot.Client)
	if err != nil {
		errmsg := fmt.Sprintf("[Send] Payment failed (%s to %s of %d sat): %s", fromUserStr, toUserStr, amount, err.Error())
		log.Warn(errmsg)
		return false, err
	}

	// check if fromUser has balance
	_, err = bot.GetUserBalance(from)
	if err != nil {
		errmsg := fmt.Sprintf("could not get balance of user %s", fromUserStr)
		log.Errorln(errmsg)
		return false, err
	}
	_, err = bot.GetUserBalance(to)
	if err != nil {
		errmsg := fmt.Sprintf("could not get balance of user %s", fromUserStr)
		log.Errorln(errmsg)
		return false, err
	}

	return true, err
}

// errRetiredWallet: a transfer from or to a retired wallet.
var errRetiredWallet = errors.New("this wallet was joined into another wallet")

// anyRetired reports whether any of users is a retired wallet, as the
// database has it now.
func (bot *TipBot) anyRetired(users ...*lnbits.User) (bool, error) {
	names := make([]string, 0, len(users))
	for _, u := range users {
		if u.Retired() {
			return true, nil
		}
		if u != nil && u.Name != "" {
			names = append(names, u.Name)
		}
	}
	if len(names) == 0 {
		return false, nil
	}
	var n int64
	err := bot.DB.Users.Model(&lnbits.User{}).Where("name IN ? AND retired_at IS NOT NULL", names).Count(&n).Error
	return n > 0, err
}
