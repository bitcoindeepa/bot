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
		Bot:      &telegram.TipBot{DB: &telegram.Databases{Users: db}, Bunt: bunt, Telegram: tg},
		payRate:  newRateLimiter(100, time.Minute),
		readRate: newRateLimiter(100, time.Minute),
		pollRate: newRateLimiter(100, time.Minute),
	}
}

// X-BDB-User can name the user by account ID; the bot finds their Telegram ID.
func TestP2PServiceUserByAccountID(t *testing.T) {
	withP2PConfig(t)
	p := accountService(t)
	call := func(user string) (int64, *httptest.ResponseRecorder) {
		rec := httptest.NewRecorder()
		u, ok := p.p2pVerifyCaller(rec, p2pRequestV2(http.MethodGet, "/api/v1/p2p/me", "", user, testServiceKey), false)
		if !ok {
			return 0, rec
		}
		return u.ID, rec
	}
	if id, rec := call(telegram.TelegramAccountID(111)); id != 111 {
		t.Fatalf("account ID: %d %s", rec.Code, errCode(rec))
	}
	if id, rec := call(telegram.TelegramAccountID(999)); id != 0 || rec.Code != http.StatusForbidden || errCode(rec) != "sender_not_found" {
		t.Fatalf("unknown account ID: %d %d %s", id, rec.Code, errCode(rec))
	}
	// Only the exact form we look up, as CollectAuthMiddleware requires.
	for _, bad := range []string{"not-a-user", strings.ToUpper(telegram.TelegramAccountID(111)), "0111", " 111"} {
		if id, rec := call(bad); id != 0 || rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad X-BDB-User %q: %d %d", bad, id, rec.Code)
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

func TestTelegramIDForAccount(t *testing.T) {
	s := Service{Bot: accountService(t).Bot}
	if id, msg := s.telegramIDForAccount(0, telegram.TelegramAccountID(222)); id != 222 || msg != "" {
		t.Fatalf("lookup: %d %q", id, msg)
	}
	if _, msg := s.telegramIDForAccount(222, telegram.TelegramAccountID(222)); msg == "" {
		t.Fatal("both telegram_id and account_id accepted")
	}
	for _, bad := range []string{telegram.TelegramAccountID(999), "nope"} {
		if _, msg := s.telegramIDForAccount(0, bad); msg == "" {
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
