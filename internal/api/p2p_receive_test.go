package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/gorilla/mux"
)

// A real bolt11 (BOLT 11 test vector): 2500 µBTC, its own hash.
const receiveTestBolt11 = "lnbc2500u1pvjluezpp5qqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqypqdq5xysxxatsyp3k7enxv4jsxqzpuaztrnwngzn3kdzw5hydlzf03qdgm2hdq27cqv3agm2awhz5se903vruatfhq77w3ls4evs3ch9zw97j25emudupq63nyw24cg27h2rspfj9srp"

func receiveTestSetup(t *testing.T) (*P2PService, *lnbits.User) {
	t.Helper()
	saved := internal.Configuration.API.P2P
	internal.Configuration.API.P2P = internal.APIP2PConfiguration{MaxAmount: 100000, RateLimitPerMinute: 1000, MaxMemoLength: 20}
	savedCreate, savedLookup := createReceiveInvoice, lookupReceivePayment
	t.Cleanup(func() {
		internal.Configuration.API.P2P = saved
		createReceiveInvoice, lookupReceivePayment = savedCreate, savedLookup
	})
	p := &P2PService{receiveRate: newRateLimiter(1000, time.Minute), pollRate: newRateLimiter(1000, time.Minute),
		Bot: &telegram.TipBot{Bunt: storage.NewBunt(":memory:")}}
	return p, &lnbits.User{ID: "u1", Wallet: &lnbits.Wallet{ID: "w1", Inkey: "in1"}}
}

func receiveCall(p *P2PService, user *lnbits.User, method, path, body string, vars map[string]string, h func(*P2PService) http.HandlerFunc) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	r = r.WithContext(context.WithValue(r.Context(), p2pCtxKey{}, user))
	if vars != nil {
		r = mux.SetURLVars(r, vars)
	}
	w := httptest.NewRecorder()
	h(p)(w, r)
	return w
}

func create(p *P2PService) http.HandlerFunc { return p.CreateReceiveInvoice }
func status(p *P2PService) http.HandlerFunc { return p.ReceiveInvoiceStatus }

func TestCreateReceiveInvoice(t *testing.T) {
	p, user := receiveTestSetup(t)
	var got lnbits.InvoiceParams
	var gotWallet lnbits.Wallet
	createReceiveInvoice = func(_ *P2PService, w lnbits.Wallet, params lnbits.InvoiceParams) (lnbits.Invoice, error) {
		got, gotWallet = params, w
		return lnbits.Invoice{PaymentHash: strings.Repeat("ab", 32), PaymentRequest: receiveTestBolt11}, nil
	}
	w := receiveCall(p, user, http.MethodPost, "/api/v1/p2p/invoice/create", `{"amount":2100,"memo":" coffee "}`, nil, create)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if got.Out || got.Amount != 2100 || got.Memo != "coffee" || gotWallet.ID != "w1" {
		t.Fatalf("lnbits got %+v for wallet %s", got, gotWallet.ID)
	}
	var resp ReceiveInvoiceResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Invoice != receiveTestBolt11 || resp.Amount != 2100 || resp.PaymentHash != strings.Repeat("ab", 32) || resp.ExpiresAt.IsZero() {
		t.Fatalf("response %+v", resp)
	}
}

func TestCreateReceiveInvoiceRefusals(t *testing.T) {
	p, user := receiveTestSetup(t)
	called := false
	createReceiveInvoice = func(*P2PService, lnbits.Wallet, lnbits.InvoiceParams) (lnbits.Invoice, error) {
		called = true
		return lnbits.Invoice{}, nil
	}
	cases := []struct{ name, body, code string }{
		{"zero", `{"amount":0}`, "invalid_amount"},
		{"negative", `{"amount":-5}`, "invalid_amount"},
		{"over the limit", `{"amount":100001}`, "amount_too_large"},
		{"memo too long", `{"amount":10,"memo":"` + strings.Repeat("x", 21) + `"}`, "memo_too_long"},
		{"unknown field", `{"amount":10,"to":"x"}`, "invalid_json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := receiveCall(p, user, http.MethodPost, "/", c.body, nil, create)
			var e P2PErrorBody
			json.Unmarshal(w.Body.Bytes(), &e)
			if w.Code != http.StatusBadRequest || e.Code != c.code {
				t.Fatalf("got %d %s, want 400 %s", w.Code, e.Code, c.code)
			}
		})
	}
	if called {
		t.Fatal("lnbits was asked for a refused request")
	}

	createReceiveInvoice = func(*P2PService, lnbits.Wallet, lnbits.InvoiceParams) (lnbits.Invoice, error) {
		return lnbits.Invoice{}, errors.New("down")
	}
	if w := receiveCall(p, user, http.MethodPost, "/", `{"amount":10}`, nil, create); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("lnbits down: got %d", w.Code)
	}
}

func TestReceiveInvoiceRateLimit(t *testing.T) {
	p, user := receiveTestSetup(t)
	p.receiveRate = newRateLimiter(1, time.Minute)
	createReceiveInvoice = func(*P2PService, lnbits.Wallet, lnbits.InvoiceParams) (lnbits.Invoice, error) {
		return lnbits.Invoice{PaymentHash: strings.Repeat("ab", 32), PaymentRequest: receiveTestBolt11}, nil
	}
	receiveCall(p, user, http.MethodPost, "/", `{"amount":10}`, nil, create)
	if w := receiveCall(p, user, http.MethodPost, "/", `{"amount":10}`, nil, create); w.Code != http.StatusTooManyRequests {
		t.Fatalf("second invoice in the minute: got %d", w.Code)
	}
}

func TestReceiveStatus(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	mine := func(mod func(*lnbits.LNbitsPayment)) lnbits.LNbitsPayment {
		p := lnbits.LNbitsPayment{Details: lnbits.Payment{WalletID: "w1", PaymentHash: hash, Amount: 2100000, Bolt11: receiveTestBolt11, Status: "pending"}}
		if mod != nil {
			mod(&p)
		}
		return p
	}
	// The test vector was issued in 2017 with a 60 s expiry.
	beforeExpiry := time.Unix(1496314658, 0)
	cases := []struct {
		name    string
		p       lnbits.LNbitsPayment
		now     time.Time
		want    string
		notMine bool
	}{
		{name: "pending", p: mine(nil), now: beforeExpiry, want: "pending"},
		{name: "paid", p: mine(func(p *lnbits.LNbitsPayment) { p.Paid = true; p.Details.Status = "success" }), now: time.Now(), want: "paid"},
		{name: "pending past expiry", p: mine(nil), now: time.Now(), want: "expired"},
		{name: "failed", p: mine(func(p *lnbits.LNbitsPayment) { p.Details.Status = "failed" }), now: beforeExpiry, want: "expired"},
		{name: "another wallet's", p: mine(func(p *lnbits.LNbitsPayment) { p.Details.WalletID = "w2" }), notMine: true},
		{name: "paid without details (key doesn't own it)", p: lnbits.LNbitsPayment{Paid: true}, notMine: true},
		{name: "outgoing payment", p: mine(func(p *lnbits.LNbitsPayment) { p.Details.Amount = -2100000 }), notMine: true},
		{name: "other hash", p: mine(func(p *lnbits.LNbitsPayment) { p.Details.PaymentHash = strings.Repeat("cd", 32) }), notMine: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := receiveStatus(c.p, "w1", hash, c.now)
			if c.notMine {
				if err == nil {
					t.Fatalf("read as this wallet's invoice: %+v", got)
				}
				return
			}
			if err != nil || got.Status != c.want || got.Amount != 2100 {
				t.Fatalf("got %+v %v, want %s", got, err, c.want)
			}
		})
	}
}

func TestReceiveInvoiceStatusHandler(t *testing.T) {
	p, user := receiveTestSetup(t)
	hash := strings.Repeat("ab", 32)
	var askedWallet lnbits.Wallet
	lookupReceivePayment = func(_ *P2PService, w lnbits.Wallet, h string) (lnbits.LNbitsPayment, error) {
		askedWallet = w
		return lnbits.LNbitsPayment{Paid: true, Details: lnbits.Payment{WalletID: w.ID, PaymentHash: h, Amount: 5000, Status: "success"}}, nil
	}
	w := receiveCall(p, user, http.MethodGet, "/", "", map[string]string{"payment_hash": strings.ToUpper(hash)}, status)
	var resp ReceiveStatusResponse
	json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusOK || resp.Status != "paid" || resp.Amount != 5 || askedWallet.Inkey != "in1" {
		t.Fatalf("got %d %+v (asked with %q)", w.Code, resp, askedWallet.Inkey)
	}

	other := strings.Repeat("cd", 32)
	lookupReceivePayment = func(*P2PService, lnbits.Wallet, string) (lnbits.LNbitsPayment, error) {
		return lnbits.LNbitsPayment{Paid: true}, nil // lnbits' answer when the key doesn't own it
	}
	if w := receiveCall(p, user, http.MethodGet, "/", "", map[string]string{"payment_hash": other}, status); w.Code != http.StatusNotFound {
		t.Fatalf("someone else's invoice: got %d", w.Code)
	}
	if w := receiveCall(p, user, http.MethodGet, "/", "", map[string]string{"payment_hash": "nothex"}, status); w.Code != http.StatusNotFound {
		t.Fatalf("malformed hash: got %d", w.Code)
	}
}

// An invoice the bot didn't make (no record): only lnbits' own "Payment does
// not exist" is a 404; a hiccup is 503, never "not found".
func TestReceiveStatusUnknownInvoiceErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"lnbits: payment does not exist", lnbits.Error{StatusCode: 404, Detail: "Payment does not exist."}, http.StatusNotFound},
		{"railway: application not found", lnbits.Error{StatusCode: 404, Message: "Application not found"}, http.StatusServiceUnavailable},
		{"429 rate limited", lnbits.Error{StatusCode: 429, Detail: "Too many requests"}, http.StatusServiceUnavailable},
		{"401", lnbits.Error{StatusCode: 401, Detail: "Invalid key"}, http.StatusServiceUnavailable},
		{"connection refused", errors.New("connection refused"), http.StatusServiceUnavailable},
		{"budget spent", lnbits.ErrLookupBudgetSpent, http.StatusServiceUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, user := receiveTestSetup(t)
			lookupReceivePayment = func(*P2PService, lnbits.Wallet, string) (lnbits.LNbitsPayment, error) {
				return lnbits.LNbitsPayment{}, c.err
			}
			if w := receiveCall(p, user, http.MethodGet, "/", "", map[string]string{"payment_hash": strings.Repeat("ab", 32)}, status); w.Code != c.want {
				t.Fatalf("got %d, want %d: %s", w.Code, c.want, w.Body)
			}
		})
	}
}

// An invoice made here: polls are answered from its record, lnbits is asked at
// most every receiveRecheckEvery, the webhook marks it paid, final answers are
// never looked up again, and an lnbits hiccup still answers "pending".
func TestReceiveStatusFromRecord(t *testing.T) {
	p, user := receiveTestSetup(t)
	hash := strings.Repeat("ab", 32)
	createReceiveInvoice = func(*P2PService, lnbits.Wallet, lnbits.InvoiceParams) (lnbits.Invoice, error) {
		return lnbits.Invoice{PaymentHash: hash, PaymentRequest: receiveTestBolt11}, nil
	}
	if w := receiveCall(p, user, http.MethodPost, "/", `{"amount":2100}`, nil, create); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	lookups := 0
	var lookupErr error
	lookupReceivePayment = func(_ *P2PService, w lnbits.Wallet, h string) (lnbits.LNbitsPayment, error) {
		lookups++
		if lookupErr != nil {
			return lnbits.LNbitsPayment{}, lookupErr
		}
		return lnbits.LNbitsPayment{Details: lnbits.Payment{WalletID: w.ID, PaymentHash: h, Amount: 2100000, Status: "pending"}}, nil
	}
	// The test vector expired in 2017: give the record a future expiry.
	rec := &receiveRecord{PaymentHash: hash}
	if err := p.Bot.Bunt.Get(rec); err != nil || rec.WalletID != "w1" || rec.Amount != 2100 {
		t.Fatalf("record %+v err %v", rec, err)
	}
	now := time.Now()
	rec.ExpiresAt = now.Add(time.Hour)
	p.saveReceiveRecord(rec)

	for i := 0; i < 5; i++ {
		resp, code := p.receiveStatusFor(user.Wallet, hash, now)
		if code != http.StatusOK || resp.Status != "pending" || resp.Amount != 2100 {
			t.Fatalf("poll %d: %d %+v", i, code, resp)
		}
	}
	if lookups != 0 {
		t.Fatalf("polls right after create asked lnbits %d times", lookups)
	}

	// Recheck due, lnbits rate limited / Railway 404 / budget spent: still pending, not 404/503.
	later := now.Add(receiveRecheckEvery + time.Second)
	for _, e := range []error{lnbits.Error{StatusCode: 429}, lnbits.Error{StatusCode: 404, Message: "Application not found"}, lnbits.ErrLookupBudgetSpent} {
		lookupErr = e
		if resp, code := p.receiveStatusFor(user.Wallet, hash, later); code != http.StatusOK || resp.Status != "pending" {
			t.Fatalf("lnbits %v: %d %+v", e, code, resp)
		}
	}
	lookupErr = nil
	if _, code := p.receiveStatusFor(user.Wallet, hash, later); code != http.StatusOK || lookups != 4 {
		t.Fatalf("recheck: code %d lookups %d", code, lookups)
	}
	// Checked just now: next poll needs no lookup.
	p.receiveStatusFor(user.Wallet, hash, later.Add(time.Second))
	if lookups != 4 {
		t.Fatalf("poll right after a recheck asked lnbits (%d)", lookups)
	}

	// Another wallet: 404 without asking lnbits.
	if _, code := p.receiveStatusFor(&lnbits.Wallet{ID: "w2", Inkey: "in2"}, hash, later); code != http.StatusNotFound || lookups != 4 {
		t.Fatalf("other wallet: %d (lookups %d)", code, lookups)
	}

	// The webhook verified it: paid, no lookup, and final from then on.
	p.Bot.Bunt.ClaimOnce(internal.WebhookProcessedKey(hash), time.Hour)
	for i := 0; i < 3; i++ {
		if resp, code := p.receiveStatusFor(user.Wallet, hash, later.Add(time.Hour*2)); code != http.StatusOK || resp.Status != "paid" {
			t.Fatalf("after webhook: %d %+v", code, resp)
		}
	}
	if lookups != 4 {
		t.Fatalf("paid invoice was looked up (%d)", lookups)
	}
}

func TestReceiveStatusExpiresWithoutLNbits(t *testing.T) {
	p, user := receiveTestSetup(t)
	hash := strings.Repeat("ef", 32)
	now := time.Now()
	p.saveReceiveRecord(&receiveRecord{PaymentHash: hash, WalletID: "w1", Amount: 10, ExpiresAt: now.Add(-time.Minute), Status: "pending", CheckedAt: now.Add(-time.Hour)})
	lookups := 0
	lookupReceivePayment = func(*P2PService, lnbits.Wallet, string) (lnbits.LNbitsPayment, error) {
		lookups++
		return lnbits.LNbitsPayment{}, lnbits.ErrLookupBudgetSpent
	}
	for i := 0; i < 3; i++ {
		if resp, code := p.receiveStatusFor(user.Wallet, hash, now); code != http.StatusOK || resp.Status != "expired" {
			t.Fatalf("poll %d: %d %+v", i, code, resp)
		}
	}
	if lookups != 1 {
		t.Fatalf("expired invoice looked up %d times", lookups)
	}
}

func TestCreateReceiveInvoiceMemoBytes(t *testing.T) {
	p, user := receiveTestSetup(t)
	internal.Configuration.API.P2P.MaxMemoLength = 280
	called := false
	createReceiveInvoice = func(*P2PService, lnbits.Wallet, lnbits.InvoiceParams) (lnbits.Invoice, error) {
		called = true
		return lnbits.Invoice{PaymentHash: strings.Repeat("ab", 32), PaymentRequest: receiveTestBolt11}, nil
	}
	sinhala := strings.Repeat("අ", 250) // 250 letters, 750 bytes: over bolt11's 639
	w := receiveCall(p, user, http.MethodPost, "/", `{"amount":10,"memo":"`+sinhala+`"}`, nil, create)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "memo_too_long") || called {
		t.Fatalf("long Sinhala memo: %d %s (lnbits called %v)", w.Code, w.Body, called)
	}
	if w := receiveCall(p, user, http.MethodPost, "/", `{"amount":10,"memo":"`+strings.Repeat("අ", 200)+`"}`, nil, create); w.Code != http.StatusOK {
		t.Fatalf("600-byte Sinhala memo: %d %s", w.Code, w.Body)
	}
}
