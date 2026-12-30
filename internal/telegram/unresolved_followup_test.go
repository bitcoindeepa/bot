package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram/intercept"
	"github.com/eko/gocache/store"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

// recTracker records what the lnbits client tells the payment tracker.
type recTracker struct {
	mu       sync.Mutex
	tracked  []string
	resolved []string
}

func (r *recTracker) Track(_, hash string, _ int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tracked = append(r.tracked, hash)
	return true
}
func (r *recTracker) Sent(_, _ string, _ bool) {}
func (r *recTracker) Resolved(_, hash string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolved = append(r.resolved, hash)
}

// The pay request errors but the lookup finds the payment settled: Send
// reports success, so the watch must go, or the payment job tells the user
// "delivered" a second time.
func TestSendSettledOnLookupDropsWatch(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	// The fake's invoices are not BOLT11, and the tracker only follows
	// invoices it can decode: hand out the spec example and map it back.
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == "POST" && r.URL.Path == "/api/v1/payments" && r.Header.Get("X-Api-Key") != "adm-alice" {
			fake.mu.Lock()
			fake.invoices[reconInvoiceHash] = struct {
				wallet string
				msat   int64
			}{fake.keyOf[r.Header.Get("X-Api-Key")], 100_000}
			fake.mu.Unlock()
			json.NewEncoder(w).Encode(lnbits.Invoice{PaymentHash: reconInvoiceHash, PaymentRequest: reconInvoice})
			return
		}
		if isPayBy(r, "adm-alice") {
			b, _ := io.ReadAll(r.Body)
			b = bytes.Replace(b, []byte(reconInvoice), []byte("lnfake"+reconInvoiceHash), 1)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
			next.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
	})
	rec := &recTracker{}
	bot.Client.SetPaymentTracker(rec)
	tx := NewTransaction(bot, alice, app, 100)
	if ok, err := tx.Send(); !ok || err != nil {
		t.Fatalf("Send = %v, %v although the sats moved", ok, err)
	}
	if len(rec.tracked) != 1 {
		t.Fatalf("tracked %v; the test invoice must be followed", rec.tracked)
	}
	if len(rec.resolved) != 1 || rec.resolved[0] != tx.Invoice.PaymentHash {
		t.Fatalf("resolved %v; want the settled payment %s dropped", rec.resolved, tx.Invoice.PaymentHash)
	}
}

// buyTest drives shopConfirmBuyHandler for alice buying from the app wallet.
type buyTest struct {
	bot    *TipBot
	ctx    intercept.Context
	itemID string
	shopID string
}

func newBuyTest(t *testing.T, bot *TipBot, buyer, seller *lnbits.User) *buyTest {
	t.Helper()
	bot.ShopBunt = bot.Bunt
	seller.Telegram = &tb.User{ID: 222, FirstName: "Seller", Username: "seller"}
	shop := &Shop{Base: storage.New(storage.ID("shop-1")), Owner: seller, Title: "Shop", Items: map[string]ShopItem{}, ItemIds: []string{"item-1"}}
	shop.Items["item-1"] = ShopItem{ID: "item-1", ShopID: "shop-1", Owner: seller, Price: 1000, Title: "Thing",
		TbPhoto: &tb.Photo{File: tb.File{FileID: "photo"}}}
	if err := shop.Set(shop, bot.ShopBunt); err != nil {
		t.Fatal(err)
	}
	sv := ShopView{ID: fmt.Sprintf("shopview-%d", buyer.Telegram.ID), ShopID: shop.ID, ShopOwner: seller}
	bot.Cache.Set(sv.ID, sv, &store.Options{Expiration: time.Hour})
	tg := bot.Telegram.NewContext(tb.Update{Callback: &tb.Callback{ID: "c", Data: "item-1", Sender: buyer.Telegram,
		Message: &tb.Message{ID: 1, Sender: bot.Telegram.Me, Chat: &tb.Chat{ID: buyer.Telegram.ID, Type: tb.ChatPrivate}}}})
	ctx := context.WithValue(context.WithValue(context.Background(), "uid", "uid-buy"), "user", buyer)
	return &buyTest{bot: bot, ctx: intercept.Context{Context: ctx, TeleContext: intercept.TeleContext{Context: tg}}, itemID: "item-1", shopID: shop.ID}
}

func (b *buyTest) tap() string {
	ctx, _ := b.bot.shopConfirmBuyHandler(b.ctx)
	if v, ok := ctx.Value("callback_response").(string); ok {
		return v
	}
	return ""
}

// A purchase whose outcome is not known blocks a second payment. Once it
// settles, tapping Buy again completes the purchase without paying twice.
func TestShopUnresolvedPurchaseIsNotPaidTwice(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	var down atomic.Bool
	var pays atomic.Int32
	var lose atomic.Bool
	lose.Store(true)
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if down.Load() {
			w.WriteHeader(502)
			return
		}
		if isPayBy(r, "adm-alice") {
			pays.Add(1)
			if !lose.Load() {
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(httptest.NewRecorder(), r)
			down.Store(true)
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
	})
	b := newBuyTest(t, bot, alice, app)
	key := shopPurchaseKey(alice.Telegram.ID, b.shopID, b.itemID)

	if got := b.tap(); got != "⏳ This purchase is taking longer than usual." {
		t.Fatalf("first tap: %q", got)
	}
	held, _, _ := bot.Bunt.GetOrSet(key, "probe", time.Minute)
	if !lnbits.ValidPaymentHash(held) {
		t.Fatalf("unresolved purchase not remembered: %q", held)
	}
	if got := b.tap(); got != shopPurchaseWaitMessage || pays.Load() != 1 {
		t.Fatalf("second tap while unknown: %q, paid %d times", got, pays.Load())
	}

	down.Store(false)
	if got := b.tap(); got != "🛍 Your earlier payment went through." || pays.Load() != 1 {
		t.Fatalf("tap after it settled: %q, paid %d times", got, pays.Load())
	}
	if fake.sats("adm-alice") != 49000 {
		t.Fatalf("alice has %d; want one payment of 1000", fake.sats("adm-alice"))
	}
	// The item was handed over: the next tap is a new purchase.
	lose.Store(false)
	if got := b.tap(); got != "🛍 Purchase successful." || pays.Load() != 2 {
		t.Fatalf("new purchase: %q, paid %d times", got, pays.Load())
	}
}

// A tap while another tap of the same buyer is paying for the item waits.
func TestShopTapWhilePayingWaits(t *testing.T) {
	bot, _, alice, app := sendTestBot(t)
	b := newBuyTest(t, bot, alice, app)
	key := shopPurchaseKey(alice.Telegram.ID, b.shopID, b.itemID)
	if _, _, err := bot.Bunt.GetOrSet(key, shopPurchasePaying, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := b.tap(); got != shopPurchaseWaitMessage {
		t.Fatalf("tap while paying: %q", got)
	}
}

// A giver whose tipjar payment is unclear cannot pay into the jar again.
func TestTipjarUnresolvedGiverCannotGiveAgain(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	var down atomic.Bool
	var pays atomic.Int32
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if down.Load() {
			w.WriteHeader(502)
			return
		}
		if isPayBy(r, "adm-alice") {
			pays.Add(1)
			next.ServeHTTP(httptest.NewRecorder(), r)
			down.Store(true)
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
	})
	app.Telegram = &tb.User{ID: 222, FirstName: "Jar", Username: "jar"}
	jar := &InlineTipjar{Base: storage.New(storage.ID("jar-1")), Amount: 3000, PerUserAmount: 1000, To: app}
	jar.Active = true
	if err := jar.Set(jar, bot.Bunt); err != nil {
		t.Fatal(err)
	}
	tg := bot.Telegram.NewContext(tb.Update{Callback: &tb.Callback{ID: "c", Data: "jar-1", Sender: alice.Telegram,
		Message: &tb.Message{ID: 1, Sender: bot.Telegram.Me, Chat: &tb.Chat{ID: 111, Type: tb.ChatPrivate}}}})
	ctx := intercept.Context{Context: context.WithValue(context.WithValue(context.Background(), "uid", "uid-jar"), "user", alice), TeleContext: intercept.TeleContext{Context: tg}}

	bot.acceptInlineTipjarHandler(ctx)
	down.Store(false)
	got, _ := bot.acceptInlineTipjarHandler(ctx)
	if pays.Load() != 1 {
		t.Fatalf("paid %d times into the jar", pays.Load())
	}
	if v, _ := got.Value("callback_response").(string); v != "⏳ Your gift is still going through." {
		t.Fatalf("second tap: %q", v)
	}
	fn, err := jar.Get(jar, bot.Bunt)
	if err != nil {
		t.Fatal(err)
	}
	saved := fn.(*InlineTipjar)
	if len(saved.Unconfirmed) != 1 || saved.GivenAmount != 0 || len(saved.From) != 0 {
		t.Fatalf("jar: unconfirmed %d, given %d, from %d", len(saved.Unconfirmed), saved.GivenAmount, len(saved.From))
	}
}
