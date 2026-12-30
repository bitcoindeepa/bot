package api

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	decodepay "github.com/fiatjaf/ln-decodepay"
	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
)

// Receiving into a wallet from the app: the DCA backend asks for an invoice
// for the wallet X-BDB-User names, the payer pays it, and lnbits calls the
// bot's webhook like for any other invoice (it verifies the payment, counts
// it once and tells a Telegram member). These two routes only make the
// invoice and say whether it was paid; neither moves sats out of a wallet.

// ReceiveInvoiceResponse is the answer to POST /api/v1/p2p/invoice/create.
type ReceiveInvoiceResponse struct {
	PaymentHash string    `json:"payment_hash"`
	Invoice     string    `json:"invoice"`
	Amount      int64     `json:"amount"`
	Memo        string    `json:"memo"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// ReceiveStatusResponse is the answer to GET /api/v1/p2p/invoice/{payment_hash}.
type ReceiveStatusResponse struct {
	PaymentHash string     `json:"payment_hash"`
	Status      string     `json:"status"` // pending | paid | expired
	Amount      int64      `json:"amount"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// createReceiveInvoice and lookupReceivePayment call lnbits; tests replace them.
var createReceiveInvoice = func(p *P2PService, w lnbits.Wallet, params lnbits.InvoiceParams) (lnbits.Invoice, error) {
	return w.Invoice(params, p.Bot.Client)
}

var lookupReceivePayment = func(p *P2PService, w lnbits.Wallet, paymentHash string) (lnbits.LNbitsPayment, error) {
	return p.Bot.Client.Payment(w, paymentHash)
}

// CreateReceiveInvoice: POST /api/v1/p2p/invoice/create {"amount", "memo"}
func (p *P2PService) CreateReceiveInvoice(w http.ResponseWriter, r *http.Request) {
	to := p2pSender(r)
	if p.limited(w, p.receiveRate, to) {
		return
	}
	var req struct {
		Amount int64  `json:"amount"`
		Memo   string `json:"memo"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	cfg := internal.Configuration.API.P2P
	if req.Amount <= 0 {
		p2pFail(w, http.StatusBadRequest, "invalid_amount", "Enter an amount above 0 sats.")
		return
	}
	if cfg.MaxAmount > 0 && req.Amount > cfg.MaxAmount {
		p2pFail(w, http.StatusBadRequest, "amount_too_large", "That is more than one invoice can ask for.")
		return
	}
	req.Memo = strings.TrimSpace(req.Memo)
	if cfg.MaxMemoLength > 0 && utf8.RuneCountInString(req.Memo) > cfg.MaxMemoLength {
		p2pFail(w, http.StatusBadRequest, "memo_too_long", "The note is too long.")
		return
	}
	if to == nil || to.Wallet == nil {
		p2pFail(w, http.StatusForbidden, "sender_not_found", "No wallet for this user.")
		return
	}
	inv, err := createReceiveInvoice(p, *to.Wallet, lnbits.InvoiceParams{
		Out:     false,
		Amount:  req.Amount,
		Memo:    req.Memo,
		Webhook: internal.GetWebhookURL(),
	})
	if err != nil {
		log.Errorf("[api/p2p] could not create an invoice for %s: %v", to.ID, err)
		p2pFail(w, http.StatusServiceUnavailable, "invoice_unavailable", "Could not create an invoice. Try again.")
		return
	}
	resp := ReceiveInvoiceResponse{PaymentHash: inv.PaymentHash, Invoice: inv.PaymentRequest, Amount: req.Amount, Memo: req.Memo}
	if dec, err := decodepay.Decodepay(inv.PaymentRequest); err == nil {
		resp.ExpiresAt = lnbits.InvoiceExpiresAt(dec)
	}
	if !lnbits.ValidPaymentHash(resp.PaymentHash) || resp.Invoice == "" {
		log.Errorf("[api/p2p] lnbits returned an invoice without a hash or request for %s", to.ID)
		p2pFail(w, http.StatusServiceUnavailable, "invoice_unavailable", "Could not create an invoice. Try again.")
		return
	}
	p2pWriteJSON(w, http.StatusOK, resp)
}

// ReceiveInvoiceStatus: GET /api/v1/p2p/invoice/{payment_hash}. Only the
// wallet the invoice was made for can read it: lnbits is asked with that
// wallet's own key, and the answer must name that wallet.
func (p *P2PService) ReceiveInvoiceStatus(w http.ResponseWriter, r *http.Request) {
	to := p2pSender(r)
	if p.limited(w, p.pollRate, to) {
		return
	}
	hash := strings.ToLower(mux.Vars(r)["payment_hash"])
	if !lnbits.ValidPaymentHash(hash) || to == nil || to.Wallet == nil {
		p2pFail(w, http.StatusNotFound, "not_found", "Invoice not found.")
		return
	}
	pay, err := lookupReceivePayment(p, *to.Wallet, hash)
	if err != nil {
		if lnbits.IsPaymentRejected(err) {
			p2pFail(w, http.StatusNotFound, "not_found", "Invoice not found.")
			return
		}
		log.Errorf("[api/p2p] could not read invoice %s: %v", hash, err)
		p2pFail(w, http.StatusServiceUnavailable, "status_unavailable", "Could not check the invoice. Try again.")
		return
	}
	resp, err := receiveStatus(pay, to.Wallet.ID, hash, time.Now())
	if err != nil {
		p2pFail(w, http.StatusNotFound, "not_found", "Invoice not found.")
		return
	}
	p2pWriteJSON(w, http.StatusOK, resp)
}

var errNotThisWalletsInvoice = errors.New("not an incoming invoice of this wallet")

// receiveStatus reads an lnbits payment as an invoice of walletID. Paid only
// when lnbits says it settled; pending past its expiry (or failed) is expired.
func receiveStatus(p lnbits.LNbitsPayment, walletID, hash string, now time.Time) (ReceiveStatusResponse, error) {
	d := p.Details
	// lnbits answers {"paid": true} without details when the key doesn't own
	// the payment, and outgoing payments have a negative amount.
	if walletID == "" || d.WalletID != walletID || !strings.EqualFold(d.PaymentHash, hash) || d.Amount <= 0 {
		return ReceiveStatusResponse{}, errNotThisWalletsInvoice
	}
	resp := ReceiveStatusResponse{PaymentHash: hash, Amount: d.Amount / 1000, Status: "pending"}
	var expiresAt time.Time
	if dec, err := decodepay.Decodepay(d.Bolt11); err == nil {
		expiresAt = lnbits.InvoiceExpiresAt(dec)
		resp.ExpiresAt = &expiresAt
	}
	switch lnbits.ClassifyPayment(p) {
	case lnbits.PaymentStateSettled:
		resp.Status = "paid"
	case lnbits.PaymentStateFailed:
		resp.Status = "expired"
	default:
		if !expiresAt.IsZero() && now.After(expiresAt) {
			resp.Status = "expired"
		}
	}
	return resp, nil
}
