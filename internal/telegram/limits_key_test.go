package telegram

import (
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

// A wallet's limits key is set when it is first saved and never recomputed:
// attaching Telegram to an app wallet must not reset its daily usage.
func TestLimitsKeyStableWhenTelegramAttached(t *testing.T) {
	bot := p2pTestBot(t)
	db := bot.DB.Users
	id := "0b6f2a9e-4c1d-4e8a-9f3b-2d7c5e1a8b40"
	app := &lnbits.User{Name: id, ID: "lnb-app", AccountID: id, Initialized: true, Wallet: &lnbits.Wallet{ID: "w-app", Adminkey: "adm"}}
	if err := db.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	if app.LimitsKey != id || UserKey(app) != id {
		t.Fatalf("new app wallet: limits_key %q, UserKey %q", app.LimitsKey, UserKey(app))
	}
	day := p2pDailyKey(UserKey(app), time.Now())
	if ok, _, err := bot.Bunt.AddWithinLimit(day, 500000, 500000, time.Hour); !ok || err != nil {
		t.Fatalf("spend the day: %v %v", ok, err)
	}

	// Telegram attached later, through a normal save.
	app.Telegram = &tb.User{ID: 4242, FirstName: "Late", Username: "late"}
	if err := db.Save(app).Error; err != nil {
		t.Fatal(err)
	}
	reloaded, err := GetUserByAccountID(id, *bot)
	if err != nil {
		t.Fatal(err)
	}
	if !HasTelegram(reloaded) || UserKey(reloaded) != id {
		t.Fatalf("after Telegram attached: has=%v UserKey %q, want %q", HasTelegram(reloaded), UserKey(reloaded), id)
	}
	if used, _ := bot.P2PDailyUsed(reloaded); used != 500000 {
		t.Fatalf("daily_used %d after Telegram attached, want 500000", used)
	}
}

// Telegram wallets keep today's key (the decimal Telegram ID), so existing
// counters and idempotency records still match.
func TestLimitsKeyBackfill(t *testing.T) {
	bot := p2pTestBot(t) // user 111
	db := bot.DB.Users
	app := &lnbits.User{Name: "app", ID: "lnb-2", AccountID: "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f", Wallet: &lnbits.Wallet{ID: "w2"}}
	if err := db.Create(app).Error; err != nil {
		t.Fatal(err)
	}
	// Rows from before the column.
	if err := db.Exec("UPDATE users SET limits_key = ''").Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := migrateAccountIDs(db); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	var keys []struct{ Name, LimitsKey string }
	db.Model(&lnbits.User{}).Select("name, limits_key").Order("name").Scan(&keys)
	want := map[string]string{"111": "111", "app": app.AccountID}
	for _, k := range keys {
		if want[k.Name] != k.LimitsKey {
			t.Errorf("%s: limits_key %q, want %q", k.Name, k.LimitsKey, want[k.Name])
		}
	}
}

// Transfers and collects keep the key they were made with.
func TestStoredRecordKeys(t *testing.T) {
	tr := &P2PTransfer{FromTelegramID: 4242, FromAccountID: "acc", FromUserKey: "acc", ToTelegramID: 7, ToUserKey: "7"}
	if tr.FromKey() != "acc" || tr.ToKey() != "7" {
		t.Fatalf("stored keys: %q %q", tr.FromKey(), tr.ToKey())
	}
	old := &P2PTransfer{FromTelegramID: 4242, FromAccountID: "acc"}
	if old.FromKey() != "4242" {
		t.Fatalf("record without a stored key: %q", old.FromKey())
	}
	c := &CollectRequest{PayerTelegramID: 4242, PayerAccountID: "acc", PayerUserKey: "acc"}
	if c.PayerKey() != "acc" {
		t.Fatalf("collect payer key %q", c.PayerKey())
	}
}
