package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/LightningTipBot/LightningTipBot/internal/tma"
	"github.com/eko/gocache/store"
	gocache "github.com/patrickmn/go-cache"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// POST /api/v1/wallet/telegram: the Telegram user comes from the signed
// login, the app wallet from the body; answers and error codes as documented.
// (The money moves are tested in the telegram package.)
func TestJoinTelegramHTTP(t *testing.T) {
	withP2PConfig(t)
	internal.Configuration.API.P2P.RateLimitPerMinute = 100
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name)), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if sqlDB, err := db.DB(); err == nil {
				sqlDB.Close()
			}
		})
		return db
	}
	users, txs := open("users.db"), open("tx.db")
	if err := users.AutoMigrate(&lnbits.User{}, &lnbits.SavingsPot{}, &lnbits.StandingOrder{}); err != nil {
		t.Fatal(err)
	}
	if err := txs.AutoMigrate(&telegram.Transaction{}); err != nil {
		t.Fatal(err)
	}
	add := func(u *lnbits.User) {
		t.Helper()
		u.AnonID, u.AnonIDSha256, u.UUID, u.Initialized = "1", "0x"+u.Name, "1x"+u.Name, true
		if err := users.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	app1, app2 := "0b6f2a9e-4c1d-4e8a-9f3b-2d7c5e1a8b40", "1c7f3b0f-5d2e-4f9b-8a4c-3e8d6f2b9c51"
	add(&lnbits.User{Name: app1, ID: "lnb-1", AccountID: app1, Wallet: &lnbits.Wallet{ID: "w-1", Adminkey: "a1", Inkey: "i1"}})
	add(&lnbits.User{Name: app2, ID: "lnb-2", AccountID: app2, Wallet: &lnbits.Wallet{ID: "w-2", Adminkey: "a2", Inkey: "i2"}})
	// Telegram user 44 has a wallet with sats in a pot.
	add(&lnbits.User{Name: "44", ID: "lnb-44", AccountID: telegram.TelegramAccountID(44), Telegram: &tb.User{ID: 44},
		Wallet: &lnbits.Wallet{ID: "w-44", Adminkey: "a44", Inkey: "i44"}})
	if err := users.Create(&lnbits.SavingsPot{ID: "p", UserID: "lnb-44", Name: "trip", Balance: 5}).Error; err != nil {
		t.Fatal(err)
	}
	// Telegram user 45 has a wallet, and LNbits is down.
	add(&lnbits.User{Name: "45", ID: "lnb-45", AccountID: telegram.TelegramAccountID(45), Telegram: &tb.User{ID: 45},
		Wallet: &lnbits.Wallet{ID: "w-45", Adminkey: "a45", Inkey: "i45"}})
	lnb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(lnb.Close)
	bunt := storage.NewBunt(":memory:")
	t.Cleanup(func() { bunt.Close() })
	p := NewP2PService(&telegram.TipBot{
		DB:     &telegram.Databases{Users: users, Transactions: txs},
		Bunt:   bunt,
		Cache:  telegram.Cache{GoCacheStore: store.NewGoCache(gocache.New(time.Minute, time.Minute), nil)},
		Client: lnbits.NewClient("k", "", lnb.URL),
	})
	h := p.AuthNewUser(p.JoinTelegram)
	call := func(tgID int64, body string) (int, map[string]interface{}) {
		t.Helper()
		initData := tma.Sign(tma.User{ID: tgID, FirstName: "Eve", Username: "eve"}, "123:REAL", time.Now(), nil)
		rec := httptest.NewRecorder()
		h(rec, p2pRequest(http.MethodPost, "/api/v1/wallet/telegram", body, initData, time.Now(), p2pNonce(), testServiceKey))
		var out map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		return rec.Code, out
	}
	ok := func(tgID int64, account string) {
		t.Helper()
		for i := 0; i < 2; i++ { // and a repeat
			code, out := call(tgID, `{"account_id":"`+account+`"}`)
			if code != http.StatusOK || out["account_id"] != account || out["telegram_id"] != float64(tgID) ||
				out["moved_sats"] != float64(0) || out["retired_account_id"] != nil || len(out) != 4 {
				t.Fatalf("join %d → %s: %d %v", tgID, account, code, out)
			}
		}
	}
	fail := func(tgID int64, body string, wantCode int, want string) {
		t.Helper()
		if code, out := call(tgID, body); code != wantCode || out["code"] != want {
			t.Fatalf("%d %s: got %d %v, want %d %s", tgID, body, code, out, wantCode, want)
		}
	}

	ok(42, app1)
	if u, err := telegram.GetUserByTelegramID(42, *p.Bot); err != nil || telegram.AccountIDOf(u) != app1 {
		t.Fatalf("lookup after join: %v", err)
	}
	fail(43, `{"account_id":"`+app1+`"}`, http.StatusConflict, "account_has_telegram")
	fail(42, `{"account_id":"`+app2+`"}`, http.StatusConflict, "telegram_in_use")
	fail(43, `{"account_id":"`+telegram.TelegramAccountID(43)+`"}`, http.StatusBadRequest, "invalid_account_id")
	fail(43, `{"account_id":""}`, http.StatusBadRequest, "invalid_account_id")
	fail(43, `{"account_id":"5a1d6c3e-0000-4000-8000-000000000000"}`, http.StatusNotFound, "account_not_found")
	fail(43, `{"account_id":"`+app2+`","x":1}`, http.StatusBadRequest, "invalid_json")
	fail(43, ``, http.StatusBadRequest, "invalid_json")
	fail(44, `{"account_id":"`+app2+`"}`, http.StatusConflict, "telegram_wallet_busy")
	fail(45, `{"account_id":"`+app2+`"}`, http.StatusServiceUnavailable, "wallet_unavailable")
	ok(43, app2)

	// The login is required: X-BDB-User is refused.
	r := p2pRequest(http.MethodPost, "/api/v1/wallet/telegram", `{"account_id":"`+app2+`"}`, "", time.Now(), p2pNonce(), testServiceKey)
	r.Header.Set(UserHeader, "43")
	rec := httptest.NewRecorder()
	h(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("X-BDB-User: %d", rec.Code)
	}
}

// After a join, the app wallet's history is its own rows, found by account
// ID: the join transfer shows as incoming, and the retired Telegram wallet's
// old rows (same Telegram ID) don't show.
func TestHistoryAfterJoin(t *testing.T) {
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name)), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if sqlDB, err := db.DB(); err == nil {
				sqlDB.Close()
			}
		})
		return db
	}
	users, txs := open("users.db"), open("tx.db")
	if err := users.AutoMigrate(&lnbits.User{}, &lnbits.SavingsPot{}); err != nil {
		t.Fatal(err)
	}
	if err := txs.AutoMigrate(&telegram.Transaction{}); err != nil {
		t.Fatal(err)
	}
	account := "0b6f2a9e-4c1d-4e8a-9f3b-2d7c5e1a8b40"
	old := telegram.TelegramAccountID(50)
	if err := users.Create(&lnbits.User{Name: account, ID: "lnb-app", AccountID: account, Initialized: true,
		AnonID: "9", AnonIDSha256: "0xapp", UUID: "1xapp", Telegram: &tb.User{ID: 50, Username: "eve"},
		Wallet: &lnbits.Wallet{ID: "w-app", Adminkey: "adm-app", Inkey: "in-app"}}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, tx := range []*telegram.Transaction{
		{Time: now.Add(-time.Hour), FromId: 7, ToId: 50, Amount: 1, Success: true},                                                               // legacy row of the old wallet
		{Time: now.Add(-time.Minute), FromId: 50, ToId: 7, FromAccount: old, ToAccount: telegram.TelegramAccountID(7), Amount: 2, Success: true}, // old wallet
		{Time: now, FromId: 50, FromAccount: old, ToAccount: account, Type: "wallet_join", Memo: telegram.JoinMemo, Amount: 3, Success: true},
	} {
		if err := txs.Create(tx).Error; err != nil {
			t.Fatal(err)
		}
	}
	lnb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/wallet":
			w.Write([]byte(`{"id":"w-app","balance":3000}`))
		case "/api/v1/payments":
			w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(lnb.Close)
	bunt := storage.NewBunt(":memory:")
	t.Cleanup(func() { bunt.Close() })
	s := Service{Bot: &telegram.TipBot{
		DB:     &telegram.Databases{Users: users, Transactions: txs},
		Bunt:   bunt,
		Cache:  telegram.Cache{GoCacheStore: store.NewGoCache(gocache.New(time.Minute, time.Minute), nil)},
		Client: lnbits.NewClient("k", "", lnb.URL),
	}}
	rec := httptest.NewRecorder()
	s.UserTransactions(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"telegram_id":50}`)))
	var out struct {
		Success      bool                  `json:"success"`
		Transactions []UserTransactionData `json:"transactions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(rec.Body.String())
	}
	if !out.Success || len(out.Transactions) != 1 || out.Transactions[0].Direction != "incoming" || out.Transactions[0].Memo != telegram.JoinMemo {
		t.Fatalf("history: %+v", out)
	}
}
