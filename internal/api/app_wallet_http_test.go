package api

import (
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
	"github.com/eko/gocache/store"
	gocache "github.com/patrickmn/go-cache"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// /api/v1/userbalance and /api/v1/usertransactions answer for a wallet
// without Telegram, named by account ID: its own balance and its own rows,
// with telegram_id 0.
func TestUserBalanceAndHistoryForAppWallet(t *testing.T) {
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
	app := &lnbits.User{Name: account, ID: "lnb-app", AccountID: account, Initialized: true,
		AnonID: "9", AnonIDSha256: "0xapp", UUID: "1xapp",
		Wallet: &lnbits.Wallet{ID: "w-app", Adminkey: "adm-app", Inkey: "in-app"}}
	if err := users.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	// One transfer to the app wallet, one between two Telegram users.
	now := time.Now()
	for _, tx := range []*telegram.Transaction{
		{Time: now, FromId: 111, FromAccount: telegram.TelegramAccountID(111), ToAccount: account, ToUser: "app:0b6f2a9e", Amount: 3000, Success: true},
		{Time: now, FromId: 111, ToId: 222, FromAccount: telegram.TelegramAccountID(111), ToAccount: telegram.TelegramAccountID(222), Amount: 7, Success: true},
	} {
		if err := txs.Create(tx).Error; err != nil {
			t.Fatal(err)
		}
	}
	lnb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/wallet"):
			w.Write([]byte(`{"id":"w-app","name":"app","balance":3000000}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/payments"):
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
	call := func(h http.HandlerFunc, body string) map[string]interface{} {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		var out map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		return out
	}

	bal := call(s.UserBalance, `{"account_id":"`+account+`"}`)
	if bal["success"] != true || bal["telegram_id"] != float64(0) || bal["account_id"] != account || bal["balance"] != float64(3000) {
		t.Fatalf("balance: %v", bal)
	}
	hist := call(s.UserTransactions, `{"account_id":"`+account+`"}`)
	rows, _ := hist["transactions"].([]interface{})
	if hist["success"] != true || hist["telegram_id"] != float64(0) || hist["account_id"] != account || len(rows) != 1 {
		t.Fatalf("history: %v", hist)
	}
}
