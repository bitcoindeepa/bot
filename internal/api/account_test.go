package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// accountService is a P2PService over a real sqlite user table with two
// eligible users, 111 (alice) and 222 (bob), both with account IDs.
func accountService(t *testing.T) *P2PService {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "users.db")), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	if err := db.AutoMigrate(&lnbits.User{}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []*tb.User{{ID: 111, FirstName: "Alice", Username: "alice"}, {ID: 222, FirstName: "Bob", Username: "bob"}} {
		row := &lnbits.User{Name: u.Username, ID: "lnb-" + u.Username, Initialized: true, Telegram: u,
			AccountID: telegram.TelegramAccountID(u.ID), Wallet: &lnbits.Wallet{ID: "w-" + u.Username, Adminkey: "adm"}}
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	bunt := storage.NewBunt(":memory:")
	t.Cleanup(func() { bunt.Close() })
	tg, err := tb.NewBot(tb.Settings{Token: "1:x", Offline: true}) // for the bot's name in error messages
	if err != nil {
		t.Fatal(err)
	}
	return &P2PService{
		Bot:           &telegram.TipBot{DB: &telegram.Databases{Users: db}, Bunt: bunt, Telegram: tg},
		payRate:       newRateLimiter(100, time.Minute),
		readRate:      newRateLimiter(100, time.Minute),
		pollRate:      newRateLimiter(100, time.Minute),
		newWallets:    newRateLimiter(100, time.Minute),
		newAppWallets: newRateLimiter(100, time.Minute),
		creating:      newKeyedLock(),
	}
}

// X-BDB-User can name the user by account ID; the bot finds their Telegram ID.
func TestP2PServiceUserByAccountID(t *testing.T) {
	withP2PConfig(t)
	p := accountService(t)
	// call runs a /me call through Auth and returns the sender it found.
	call := func(user string) (*lnbits.User, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		var sender *lnbits.User
		p.Auth(func(w http.ResponseWriter, r *http.Request) { sender = p2pSender(r) })(rec, p2pRequestV2(http.MethodGet, "/api/v1/p2p/me", "", user, testServiceKey))
		return sender, rec
	}
	if u, rec := call(telegram.TelegramAccountID(111)); u == nil || u.Telegram.ID != 111 {
		t.Fatalf("account ID: %d %s", rec.Code, errCode(rec))
	}
	if u, rec := call("111"); u == nil || u.Telegram.ID != 111 {
		t.Fatalf("Telegram ID: %d %s", rec.Code, errCode(rec))
	}
	if u, rec := call(telegram.TelegramAccountID(999)); u != nil || rec.Code != http.StatusForbidden || errCode(rec) != "sender_not_found" {
		t.Fatalf("unknown account ID: %d %s", rec.Code, errCode(rec))
	}
	// Only the exact form we look up, as CollectAuthMiddleware requires.
	for _, bad := range []string{"not-a-user", strings.ToUpper(telegram.TelegramAccountID(111)), "0111", " 111"} {
		if u, rec := call(bad); u != nil || rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad X-BDB-User %q: %d", bad, rec.Code)
		}
	}
}

func TestP2PSendToAccountIDChecks(t *testing.T) {
	withP2PConfig(t)
	p := accountService(t)
	sender, err := p.Bot.P2PSender(111)
	if err != nil {
		t.Fatal(err)
	}
	send := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/p2p/send", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), p2pCtxKey{}, sender))
		rec := httptest.NewRecorder()
		p.Send(rec, r)
		return rec
	}
	bob := telegram.TelegramAccountID(222)
	if rec := send(`{"to_telegram_id":222,"to_account_id":"` + bob + `","amount":10,"idempotency_key":"k-123456789"}`); rec.Code != http.StatusBadRequest || errCode(rec) != "invalid_recipient" {
		t.Fatalf("both recipients: %d %s", rec.Code, errCode(rec))
	}
	for _, notAccount := range []string{"bob", "@bob", "222"} {
		if rec := send(`{"to_account_id":"` + notAccount + `","amount":10,"idempotency_key":"k-123456789"}`); rec.Code != http.StatusBadRequest || errCode(rec) != "invalid_recipient" {
			t.Fatalf("to_account_id %q: %d %s", notAccount, rec.Code, errCode(rec))
		}
	}
	if rec := send(`{"to_account_id":"` + telegram.TelegramAccountID(999) + `","amount":10,"idempotency_key":"k-123456789"}`); rec.Code != http.StatusNotFound || errCode(rec) != "recipient_not_found" {
		t.Fatalf("unknown account: %d %s", rec.Code, errCode(rec))
	}
}

func TestP2PResolveByAccountID(t *testing.T) {
	withP2PConfig(t)
	p := accountService(t)
	sender, _ := p.Bot.P2PSender(111)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/p2p/resolve", strings.NewReader(`{"to":"`+telegram.TelegramAccountID(222)+`"}`))
	r = r.WithContext(context.WithValue(r.Context(), p2pCtxKey{}, sender))
	rec := httptest.NewRecorder()
	p.Resolve(rec, r)
	var got RecipientResponse
	json.NewDecoder(rec.Body).Decode(&got)
	if rec.Code != http.StatusOK || got.TelegramID != 222 || got.AccountID != telegram.TelegramAccountID(222) || got.Username != "bob" {
		t.Fatalf("resolve: %d %+v", rec.Code, got)
	}
}

func TestLookupUser(t *testing.T) {
	s := Service{Bot: accountService(t).Bot}
	for _, c := range []struct {
		tg      int64
		account string
	}{{222, ""}, {0, telegram.TelegramAccountID(222)}} {
		if u, msg := s.lookupUser(c.tg, c.account); msg != "" || u.Telegram.ID != 222 {
			t.Fatalf("lookup %d %q: %q", c.tg, c.account, msg)
		}
	}
	if _, msg := s.lookupUser(222, telegram.TelegramAccountID(222)); msg == "" {
		t.Fatal("both telegram_id and account_id accepted")
	}
	for _, bad := range []string{telegram.TelegramAccountID(999), "nope"} {
		if _, msg := s.lookupUser(0, bad); msg == "" {
			t.Fatalf("account %q found", bad)
		}
	}
}

// Transfers show the recipient's account ID, worked out from the Telegram ID.
func TestTransferResponseAccountID(t *testing.T) {
	resp := toTransferResponse(&telegram.P2PTransfer{Base: storage.New(storage.ID("p2p-1")), Kind: telegram.P2PKindInternal, ToTelegramID: 222})
	if resp.To == nil || resp.To.AccountID != telegram.TelegramAccountID(222) {
		t.Fatalf("to: %+v", resp.To)
	}
}

// The create-wallet call only takes an account ID: a Telegram wallet is made
// by /init.
func TestCreateWalletNeedsAccountID(t *testing.T) {
	withP2PConfig(t)
	p := accountService(t)
	rec := httptest.NewRecorder()
	p.CreateWallet(rec, p2pRequestV2(http.MethodPost, "/api/v1/wallet", "", "111", testServiceKey))
	if rec.Code != http.StatusBadRequest || errCode(rec) != "invalid_account_id" {
		t.Fatalf("Telegram ID: %d %s", rec.Code, errCode(rec))
	}
	// An upper-case header is refused like on every endpoint, not created in
	// lower case; a v5 ID belongs to a Telegram wallet.
	for _, c := range []struct {
		user string
		code int
	}{
		{strings.ToUpper("0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"), http.StatusUnauthorized},
		{telegram.TelegramAccountID(333), http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		p.CreateWallet(rec, p2pRequestV2(http.MethodPost, "/api/v1/wallet", "", c.user, testServiceKey))
		if rec.Code != c.code {
			t.Fatalf("%s: %d %s", c.user, rec.Code, errCode(rec))
		}
	}
	var n int64
	p.Bot.DB.Users.Model(&lnbits.User{}).Count(&n)
	if n != 2 {
		t.Fatalf("%d users, want the 2 we started with", n)
	}
}

// Balance and history find a wallet without Telegram by its account ID.
func TestLookupAppWallet(t *testing.T) {
	s := Service{Bot: accountService(t).Bot}
	id := "0b6f2a9e-4c1d-4e8a-9f3b-2d7c5e1a8b40"
	app := &lnbits.User{Name: id, ID: "lnb-app", AccountID: id, Initialized: true, Wallet: &lnbits.Wallet{ID: "w-app", Adminkey: "adm"}}
	if err := s.Bot.DB.Users.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	u, msg := s.lookupUser(0, id)
	if msg != "" || telegram.HasTelegram(u) || telegram.AccountIDOf(u) != id || telegram.UserKey(u) != id {
		t.Fatalf("lookup: %q %+v", msg, u)
	}
}
