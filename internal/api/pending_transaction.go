package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/buntdb"
)

// PendingTransaction represents a transaction awaiting admin approval
type PendingTransaction struct {
	*storage.Base
	ID               string       `json:"id"`
	FromUser         *lnbits.User `json:"from_user" gorm:"-"`
	ToUser           *lnbits.User `json:"to_user" gorm:"-"`
	FromUsername     string       `json:"from_username"`
	ToUsername       string       `json:"to_username"`
	FromAccountID    string       `json:"from_account_id,omitempty"` // the sender when requested; approval debits this account
	ToAccountID      string       `json:"to_account_id,omitempty"`   // the recipient when requested; approval pays this account
	Amount           int64        `json:"amount"`
	Memo             string       `json:"memo"`
	PaymentType      string       `json:"payment_type,omitempty"` // "" / "internal" for user transfers, "invoice" for bolt11 payments
	Invoice          string       `json:"invoice,omitempty"`      // bolt11 payment request when PaymentType == "invoice"
	PaymentHash      string       `json:"payment_hash,omitempty"` // bolt11 payment hash when PaymentType == "invoice"; for an executed internal send, its invoice's hash
	RequestTimestamp time.Time    `json:"request_timestamp"`
	Status           string       `json:"status"` // "pending", "approved", "rejected", "expired"
	ApprovedBy       string       `json:"approved_by,omitempty"`
	ApprovalTime     *time.Time   `json:"approval_time,omitempty"`
	ExpiryTime       time.Time    `json:"expiry_time"`
	ClientIP         string       `json:"client_ip"`
	OriginalRequest  *SendRequest `json:"original_request" gorm:"-"`
}

const (
	PendingTransactionExpiry = storage.PendingTxExpiry // Pending transactions expire after 24 hours

	// The canonical values live in the storage package so the telegram approval
	// handlers, which cannot import this package, write the same vocabulary.
	StatusPending  = storage.TxStatusPending
	StatusApproved = storage.TxStatusApproved
	StatusRejected = storage.TxStatusRejected
	StatusExpired  = storage.TxStatusExpired
	StatusExecuted = storage.TxStatusExecuted
	StatusFailed   = storage.TxStatusFailed
	StatusInFlight = storage.TxStatusInFlight

	// StatusAwaitingApproval is a SendResponse status only. It distinguishes a
	// 202 that is waiting on an operator from a 202 whose payment is already in
	// flight, which the caller has to handle very differently.
	StatusAwaitingApproval = "awaiting_approval"
)

var notInPendingID = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// pendingID builds an unguessable, unique ID. It only has characters that callers
// accept in one and that are safe in a URL.
func pendingID(from, what string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system has no randomness: nothing safe can continue
	}
	return fmt.Sprintf("pending-%s-%s-%d-%s", notInPendingID.ReplaceAllString(from, ""),
		notInPendingID.ReplaceAllString(what, ""), time.Now().Unix(), hex.EncodeToString(b))
}

// NewPendingTransaction creates a new pending transaction
func NewPendingTransaction(req *SendRequest, fromUser, toUser *lnbits.User, clientIP string) *PendingTransaction {
	fromUsername := ""
	if fromUser != nil {
		fromUsername = fromUser.Telegram.Username
	}

	id := pendingID(fromUsername, fmt.Sprintf("%s-%d", req.To, req.Amount))

	return &PendingTransaction{
		Base:             storage.New(storage.ID(id)),
		ID:               id,
		FromUser:         fromUser,
		ToUser:           toUser,
		FromUsername:     fromUsername,
		ToUsername:       req.To,
		FromAccountID:    telegram.AccountIDOf(fromUser),
		ToAccountID:      telegram.AccountIDOf(toUser),
		Amount:           req.Amount,
		Memo:             req.Memo,
		RequestTimestamp: time.Now(),
		Status:           StatusPending,
		ExpiryTime:       time.Now().Add(PendingTransactionExpiry),
		ClientIP:         clientIP,
		OriginalRequest:  req,
	}
}

// NewPendingInvoiceTransaction creates a new pending transaction for an external bolt11 invoice payment
func NewPendingInvoiceTransaction(fromUsername, invoice, paymentHash string, amount int64, memo string, fromUser *lnbits.User, clientIP string) *PendingTransaction {
	id := pendingID(fromUsername, "invoice-"+paymentHash)

	return &PendingTransaction{
		Base:             storage.New(storage.ID(id)),
		ID:               id,
		FromUser:         fromUser,
		FromUsername:     fromUsername,
		FromAccountID:    telegram.AccountIDOf(fromUser),
		ToUsername:       invoice,
		Amount:           amount,
		Memo:             memo,
		PaymentType:      "invoice",
		Invoice:          invoice,
		PaymentHash:      paymentHash,
		RequestTimestamp: time.Now(),
		Status:           StatusPending,
		ExpiryTime:       time.Now().Add(PendingTransactionExpiry),
		ClientIP:         clientIP,
	}
}

// InvoiceApprovalLock links a bolt11 payment hash to the approval request it
// created. PendingTransactions live in Bunt, a key-value store with no
// secondary indexes, so this record is what makes "does this invoice already
// have an approval waiting?" answerable.
//
// It complements, rather than replaces, the short-lived MemoCache lock taken in
// sendToInvoice: that one serialises concurrent in-flight requests but expires
// after 5 minutes, whereas an approval stays actionable for
// PendingTransactionExpiry (24h). Without this record a caller could re-submit
// the same invoice minutes later and queue up a second approval for it.
type InvoiceApprovalLock struct {
	*storage.Base
	PaymentHash string `json:"payment_hash"`
	PendingTxID string `json:"pending_tx_id"`
}

// invoiceApprovalLockKey is the Bunt key holding the outstanding approval for a
// bolt11 payment hash.
func invoiceApprovalLockKey(paymentHash string) string {
	return fmt.Sprintf("invoice-approval-%s", paymentHash)
}

// FindPendingInvoiceApproval returns the still-approvable request for this
// payment hash, or nil when the invoice is free to be submitted. Resolved
// (approved/rejected/executed) and expired requests do not block a retry.
//
// A storage error other than "not found" is returned rather than read as "no
// approval": failing open would let the same invoice get a second approval.
func FindPendingInvoiceApproval(bot *telegram.TipBot, paymentHash string) (*PendingTransaction, error) {
	if paymentHash == "" {
		return nil, nil
	}
	lock := &InvoiceApprovalLock{Base: storage.New(storage.ID(invoiceApprovalLockKey(paymentHash)))}
	sn, err := lock.Get(lock, bot.Bunt)
	if errors.Is(err, buntdb.ErrNotFound) {
		// No record for this hash: nothing outstanding.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read invoice approval lock: %w", err)
	}
	existing, ok := sn.(*InvoiceApprovalLock)
	if !ok || existing.PendingTxID == "" {
		return nil, nil
	}
	pt, err := LoadPendingTransaction(existing.PendingTxID, bot)
	if errors.Is(err, buntdb.ErrNotFound) {
		log.Warnf("[api/send] Invoice approval lock %s points at missing transaction %s", paymentHash, existing.PendingTxID)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load pending transaction %s: %w", existing.PendingTxID, err)
	}
	if !pt.CanBeApproved() {
		return nil, nil
	}
	return pt, nil
}

// memoApprovalTTL outlives the approval window and any payment that is still
// unresolved after it.
const memoApprovalTTL = 30 * 24 * time.Hour

// memoApprovalKey is the Bunt key naming the approval a wallet's memo is waiting
// for. Like InvoiceApprovalLock, it lasts as long as the approval, where the
// MemoCache lock only covers one request.
func memoApprovalKey(from *lnbits.User, memo string) string {
	sum := sha256.Sum256([]byte(memo))
	return fmt.Sprintf("memo-approval-%s-%x", telegram.AccountIDOf(from), sum)
}

// RecordPendingMemoApproval records that from's transfer with this memo waits for
// the approval pendingTxID.
func RecordPendingMemoApproval(bot *telegram.TipBot, from *lnbits.User, memo, pendingTxID string) error {
	if memo == "" {
		return nil
	}
	return bot.Bunt.Update(func(tx *buntdb.Tx) error {
		_, _, err := tx.Set(memoApprovalKey(from, memo), pendingTxID, &buntdb.SetOptions{Expires: true, TTL: memoApprovalTTL})
		return err
	})
}

// FindPendingMemoApproval returns the request for this memo that can still be
// approved or is being paid, or nil if the memo is free.
func FindPendingMemoApproval(bot *telegram.TipBot, from *lnbits.User, memo string) (*PendingTransaction, error) {
	if memo == "" {
		return nil, nil
	}
	var id string
	err := bot.Bunt.View(func(tx *buntdb.Tx) (err error) {
		id, err = tx.Get(memoApprovalKey(from, memo))
		return err
	})
	if errors.Is(err, buntdb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pt, err := LoadPendingTransaction(id, bot)
	if errors.Is(err, buntdb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch currentApprovalStatus(bot, pt) {
	case StatusPending, StatusApproved, StatusInFlight:
		return pt, nil
	}
	return nil, nil
}

// approvalStuckAfter: an approved transfer normally ends within seconds. After
// this long the bot was stopped while paying, and the payment has to be looked up.
const approvalStuckAfter = 3 * time.Minute

// currentApprovalStatus is pt's status, brought up to date. A waiting request past
// its window is expired. An approved internal transfer whose end was not recorded
// is looked up, so it doesn't stay approved or in flight forever.
//
// StatusInFlight never becomes expired: the payment was started, so "expired"
// would tell the caller that sats which may have moved were never sent.
func currentApprovalStatus(bot *telegram.TipBot, pt *PendingTransaction) string {
	if pt.Status == StatusPending && pt.IsExpired() {
		return StatusExpired
	}
	if pt.PaymentType == "invoice" {
		return pt.Status
	}
	if pt.Status == StatusApproved || pt.Status == StatusInFlight {
		stuck := pt.ApprovalTime != nil && time.Since(*pt.ApprovalTime) > approvalStuckAfter
		outcome := ""
		var row *telegram.Transaction
		var err error
		if pt.PaymentHash != "" {
			row, err = bot.SendByHash(pt.PaymentHash)
		} else if stuck {
			// Both approve paths store the hash before paying and don't pay
			// if they can't. Admin approvals from before that are found by
			// the TX ID in their memo.
			if row, err = bot.AdminApprovedSend(pt.FromUser, pt.ID); err == nil && row != nil {
				pt.PaymentHash = row.Invoice.PaymentHash
			}
		}
		if err != nil {
			log.Warnf("[api/send] Could not load the transfer of %s: %v", pt.ID, err)
		} else if row == nil {
			if stuck {
				// No hash: it stopped before there was an invoice to pay. A
				// hash but no row: the row is saved before paying.
				outcome = StatusFailed
			}
		} else {
			switch bot.ResolveSend(pt.FromUser, row) {
			case telegram.SendCompleted:
				outcome = StatusExecuted
			case telegram.SendNotSent:
				if stuck {
					outcome = StatusFailed
				}
			}
		}
		if outcome != "" {
			log.Warnf("[api/send] Approved transaction %s was %s; it is %s", pt.ID, pt.Status, outcome)
			pt.Status = outcome
			if err := pt.SaveToDB(bot); err != nil {
				log.Errorf("[api/send] Could not save the status of %s: %v", pt.ID, err)
			}
		}
	}
	// Nothing was sent and nobody can approve it any more. Callers that follow
	// internal transfers know "expired" as that end state, not "failed".
	if pt.Status == StatusFailed && pt.IsExpired() {
		return StatusExpired
	}
	return pt.Status
}

// abandonPendingTransaction marks a pending transaction failed when its
// approval request could not be set up, so it cannot be approved later and,
// for invoices, no longer blocks a resubmission.
func abandonPendingTransaction(bot *telegram.TipBot, pt *PendingTransaction) {
	pt.Status = StatusFailed
	if err := pt.SaveToDB(bot); err != nil {
		log.Errorf("[api/send] Could not mark pending transaction %s failed: %v", pt.ID, err)
	}
}

// RecordPendingInvoiceApproval records that paymentHash now has an approval
// request outstanding, so duplicates are rejected for the approval window.
func RecordPendingInvoiceApproval(bot *telegram.TipBot, paymentHash, pendingTxID string) error {
	if paymentHash == "" {
		return nil
	}
	lock := &InvoiceApprovalLock{
		Base:        storage.New(storage.ID(invoiceApprovalLockKey(paymentHash))),
		PaymentHash: paymentHash,
		PendingTxID: pendingTxID,
	}
	return lock.Set(lock, bot.Bunt)
}

// IsExpired checks if the pending transaction has expired
func (pt *PendingTransaction) IsExpired() bool {
	return time.Now().After(pt.ExpiryTime)
}

// CanBeApproved checks if the transaction can still be approved
func (pt *PendingTransaction) CanBeApproved() bool {
	return pt.Status == StatusPending && !pt.IsExpired()
}

// Approve marks the transaction as approved
func (pt *PendingTransaction) Approve(approvedBy string) error {
	if !pt.CanBeApproved() {
		return fmt.Errorf("transaction cannot be approved: status=%s, expired=%v", pt.Status, pt.IsExpired())
	}

	now := time.Now()
	pt.Status = StatusApproved
	pt.ApprovedBy = approvedBy
	pt.ApprovalTime = &now

	return nil
}

// Reject marks the transaction as rejected
func (pt *PendingTransaction) Reject(rejectedBy string) error {
	if pt.Status != StatusPending {
		return fmt.Errorf("transaction cannot be rejected: status=%s", pt.Status)
	}

	now := time.Now()
	pt.Status = StatusRejected
	pt.ApprovedBy = rejectedBy // Store who rejected it
	pt.ApprovalTime = &now

	return nil
}

// Execute marks the transaction as executed (actually processed)
func (pt *PendingTransaction) Execute() error {
	if pt.Status != StatusApproved && pt.Status != StatusInFlight {
		return fmt.Errorf("transaction cannot be executed: status=%s", pt.Status)
	}

	pt.Status = StatusExecuted
	return nil
}

// SaveToDB saves the pending transaction to the database
func (pt *PendingTransaction) SaveToDB(bot *telegram.TipBot) error {
	return pt.Set(pt, bot.Bunt)
}

// LoadFromDB loads a pending transaction from the database
func LoadPendingTransaction(id string, bot *telegram.TipBot) (*PendingTransaction, error) {
	pt := &PendingTransaction{Base: storage.New(storage.ID(id))}
	sn, err := pt.Get(pt, bot.Bunt)
	if err != nil {
		return nil, err
	}

	pendingTx := sn.(*PendingTransaction)

	// Load user objects from usernames
	fromUser, err := telegram.ApprovalSender(pendingTx.FromAccountID, pendingTx.FromUsername, *bot)
	if err != nil {
		log.Warnf("[ADMIN APPROVAL] Could not load from user @%s: %v", pendingTx.FromUsername, err)
		// Continue with nil user - this will be handled in the calling functions
	} else {
		pendingTx.FromUser = fromUser
	}

	// Invoice payments have no internal recipient user, so skip the lookup.
	if pendingTx.PaymentType != "invoice" {
		toUser, err := telegram.ApprovalRecipient(pendingTx.ToAccountID, pendingTx.ToUsername, *bot)
		if err != nil {
			log.Warnf("[ADMIN APPROVAL] Could not load to user @%s: %v", pendingTx.ToUsername, err)
			// Continue with nil user - this will be handled in the calling functions
		} else {
			pendingTx.ToUser = toUser
		}
	}

	return pendingTx, nil
}

// RegisterUpdatePendingTxHook sets the storage-level hook so the telegram
// package can update PendingTransaction status without an import cycle.
func RegisterUpdatePendingTxHook(bot *telegram.TipBot) {
	storage.SetPendingTxPaymentHashFn = func(id, paymentHash string) error {
		if paymentHash == "" {
			return errors.New("no payment hash to record")
		}
		pt := &PendingTransaction{Base: storage.New(storage.ID(id))}
		sn, err := pt.Get(pt, bot.Bunt)
		if err != nil {
			log.Warnf("[pending tx hook] could not load %s: %v", id, err)
			return err
		}
		ptx := sn.(*PendingTransaction)
		ptx.PaymentHash = paymentHash
		if err := ptx.Set(ptx, bot.Bunt); err != nil {
			log.Errorf("[pending tx hook] could not save payment hash for %s: %v", id, err)
			return err
		}
		return nil
	}
	storage.UpdatePendingTxStatusFn = func(id, status, actor string) {
		pt := &PendingTransaction{Base: storage.New(storage.ID(id))}
		sn, err := pt.Get(pt, bot.Bunt)
		if err != nil {
			log.Warnf("[pending tx hook] could not load %s: %v", id, err)
			return
		}
		ptx := sn.(*PendingTransaction)
		now := time.Now()
		ptx.Status = status
		ptx.ApprovedBy = actor
		ptx.ApprovalTime = &now
		if err := ptx.Set(ptx, bot.Bunt); err != nil {
			log.Errorf("[pending tx hook] could not save status for %s: %v", id, err)
		}
		log.Infof("[pending tx hook] updated %s → status=%s actor=%s", id, status, actor)
	}
}

// CleanupExpiredTransactions removes expired pending transactions
func CleanupExpiredTransactions(bot *telegram.TipBot) error {
	// This would need to be implemented to iterate through all pending transactions
	// and mark expired ones as expired. For now, we'll just log the intent.
	log.Debug("[ADMIN APPROVAL] Cleanup expired transactions called")

	// Implementation would involve:
	// 1. Query all pending transactions from database
	// 2. Check which ones are expired
	// 3. Update their status to "expired"
	// 4. Optionally notify the original requester

	return nil
}
