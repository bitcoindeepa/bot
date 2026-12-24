package api

import (
	"testing"

	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
)

// The approval flow records the payment hash, then the executed status, as two
// separate writes (api_approval.go). Both must survive: the status write loads
// the record again rather than overwriting it with an older copy.
func TestPendingTxHooksKeepHashAndStatus(t *testing.T) {
	bot := &telegram.TipBot{Bunt: storage.NewBunt(":memory:")}
	prevHash, prevStatus := storage.SetPendingTxPaymentHashFn, storage.UpdatePendingTxStatusFn
	t.Cleanup(func() {
		storage.SetPendingTxPaymentHashFn, storage.UpdatePendingTxStatusFn = prevHash, prevStatus
	})
	RegisterUpdatePendingTxHook(bot)

	const id = "pending-tx-hook-test"
	pt := &PendingTransaction{Base: storage.New(storage.ID(id)), Status: storage.TxStatusPending}
	if err := pt.Set(pt, bot.Bunt); err != nil {
		t.Fatal(err)
	}

	storage.SetPendingTxPaymentHashFn(id, "hash123")
	storage.SetPendingTxPaymentHashFn(id, "") // an empty hash changes nothing
	storage.UpdatePendingTxStatusFn(id, storage.TxStatusExecuted, "admin")

	// Read BuntDB directly: Base.Get would return the cached pointer both hooks
	// changed, which says nothing about what was persisted.
	ptx := &PendingTransaction{Base: storage.New(storage.ID(id))}
	if err := bot.Bunt.Get(ptx); err != nil {
		t.Fatal(err)
	}
	if ptx.PaymentHash != "hash123" || ptx.Status != storage.TxStatusExecuted || ptx.ApprovedBy != "admin" {
		t.Fatalf("got hash=%q status=%q by=%q", ptx.PaymentHash, ptx.Status, ptx.ApprovedBy)
	}
}
