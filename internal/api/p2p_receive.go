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
	return p.Bot.Client.InvoiceStatus(w, paymentHash)
}

// The app polls an invoice every few seconds while its QR is shown. Most polls
// are answered from receiveRecord: the webhook marks it paid (it verified the
// payment with lnbits), the bolt11 expiry marks it expired, and lnbits is asked
// at most every receiveRecheckEvery per invoice (in case a webhook was missed),
// from lnbits' own invoice status budget, never again once it is final.
const (
	receiveRecheckEvery = 15 * time.Second
	// receiveRecordKeep is how long a record outlives its invoice's expiry.
	receiveRecordKeep = 24 * time.Hour
	// bolt11DescriptionMaxBytes: a bolt11 description field holds 639 bytes.
	bolt11DescriptionMaxBytes = 639
)

// receiveRecord is what the bot knows about an invoice made on /invoice/create.
type receiveRecord struct {
	PaymentHash string    `json:"payment_hash"`
	WalletID    string    `json:"wallet_id"`
	Amount      int64     `json:"amount"`
	ExpiresAt   time.Time `json:"expires_at"`
	Status      string    `json:"status"` // pending | paid | expired
	CheckedAt   time.Time `json:"checked_at"`
}

func (r *receiveRecord) Key() string { return "p2p-receive:" + r.PaymentHash }

func (r *receiveRecord) response() ReceiveStatusResponse {
	resp := ReceiveStatusResponse{PaymentHash: r.PaymentHash, Status: r.Status, Amount: r.Amount}
	if !r.ExpiresAt.IsZero() {
		e := r.ExpiresAt
		resp.ExpiresAt = &e
	}
	return resp
}

func (p *P2PService) saveReceiveRecord(r *receiveRecord) {
	keep := receiveRecordKeep
	if !r.ExpiresAt.IsZero() {
		keep += time.Until(r.ExpiresAt)
	}
	if keep < time.Hour {
		keep = time.Hour
	}
	if err := p.Bot.Bunt.SetWithTTL(r, keep); err != nil {
		log.Warnf("[api/p2p] could not save invoice %s: %v", r.PaymentHash, err)
	}
}

// webhookKey is a bunt key to check for existence.
type webhookKey string

func (k webhookKey) Key() string { return string(k) }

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
	if (cfg.MaxMemoLength > 0 && utf8.RuneCountInString(req.Memo) > cfg.MaxMemoLength) || len(req.Memo) > bolt11DescriptionMaxBytes {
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
	p.saveReceiveRecord(&receiveRecord{PaymentHash: strings.ToLower(resp.PaymentHash), WalletID: to.Wallet.ID,
		Amount: req.Amount, ExpiresAt: resp.ExpiresAt, Status: "pending", CheckedAt: time.Now()})
	p2pWriteJSON(w, http.StatusOK, resp)
}

// ReceiveInvoiceStatus: GET /api/v1/p2p/invoice/{payment_hash}. Only the
// wallet the invoice was made for can read it: its record names that wallet,
// lnbits is asked with that wallet's own key, and the answer must name it.
// 404 only when the invoice isn't this wallet's (or lnbits says it doesn't
// exist); an lnbits hiccup never looks like a missing invoice.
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
	resp, code := p.receiveStatusFor(to.Wallet, hash, time.Now())
	switch code {
	case http.StatusOK:
		p2pWriteJSON(w, http.StatusOK, resp)
	case http.StatusNotFound:
		p2pFail(w, http.StatusNotFound, "not_found", "Invoice not found.")
	default:
		p2pFail(w, http.StatusServiceUnavailable, "status_unavailable", "Could not check the invoice. Try again.")
	}
}

func (p *P2PService) receiveStatusFor(wallet *lnbits.Wallet, hash string, now time.Time) (ReceiveStatusResponse, int) {
	rec := &receiveRecord{PaymentHash: hash}
	known := p.Bot.Bunt.Get(rec) == nil
	if known {
		if rec.WalletID != wallet.ID {
			return ReceiveStatusResponse{}, http.StatusNotFound
		}
		if rec.Status == "paid" || rec.Status == "expired" {
			return rec.response(), http.StatusOK
		}
		// The webhook verified this hash as a settled incoming payment of the
		// wallet lnbits made the invoice in, which is this record's wallet.
		if ok, _ := p.Bot.Bunt.Exists(webhookKey(internal.WebhookProcessedKey(hash))); ok {
			rec.Status = "paid"
			p.saveReceiveRecord(rec)
			return rec.response(), http.StatusOK
		}
		pastExpiry := !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt)
		if !pastExpiry && now.Sub(rec.CheckedAt) < receiveRecheckEvery {
			return rec.response(), http.StatusOK
		}
	}
	pay, err := lookupReceivePayment(p, *wallet, hash)
	if err != nil {
		switch {
		case lnbits.IsPaymentNotFound(err) && !known:
			return ReceiveStatusResponse{}, http.StatusNotFound
		case known:
			// lnbits busy or down: say what we know. Past its expiry an
			// invoice can no longer be paid, so it is expired either way.
			if !errors.Is(err, lnbits.ErrLookupBudgetSpent) {
				log.Warnf("[api/p2p] could not read invoice %s: %v", hash, err)
			}
			if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
				rec.Status = "expired"
				p.saveReceiveRecord(rec)
			}
			return rec.response(), http.StatusOK
		default:
			if !errors.Is(err, lnbits.ErrLookupBudgetSpent) {
				log.Errorf("[api/p2p] could not read invoice %s: %v", hash, err)
			}
			return ReceiveStatusResponse{}, http.StatusServiceUnavailable
		}
	}
	resp, err := receiveStatus(pay, wallet.ID, hash, now)
	if err != nil {
		return ReceiveStatusResponse{}, http.StatusNotFound
	}
	if !known {
		rec = &receiveRecord{PaymentHash: hash, WalletID: wallet.ID, Amount: resp.Amount}
		if resp.ExpiresAt != nil {
			rec.ExpiresAt = *resp.ExpiresAt
		}
	}
	rec.Status, rec.CheckedAt = resp.Status, now
	p.saveReceiveRecord(rec)
	return resp, http.StatusOK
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
