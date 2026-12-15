package admin

import (
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/gorilla/mux"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestBanAndUnban(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "users.db")), &gorm.Config{})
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
	if err := db.Create(&lnbits.User{Name: "222", ID: "l", Initialized: true, AnonID: "1", AnonIDSha256: "0x1", UUID: "1x1",
		Telegram: &tb.User{ID: 222, Username: "bob"}, Wallet: &lnbits.Wallet{ID: "w", Adminkey: "abc", Inkey: "in"}}).Error; err != nil {
		t.Fatal(err)
	}
	s := New(&telegram.TipBot{DB: &telegram.Databases{Users: db}})
	load := func() *lnbits.User {
		u := &lnbits.User{}
		if err := db.First(u, "name = ?", "222").Error; err != nil {
			t.Fatal(err)
		}
		return u
	}
	req := func(q string) int {
		rec := httptest.NewRecorder()
		r := mux.SetURLVars(httptest.NewRequest("GET", "/"+q, nil), map[string]string{"id": "222"})
		if q == "unban" {
			s.UnbanUser(rec, r)
		} else {
			s.BanUser(rec, r)
		}
		return rec.Code
	}
	if code := req("ban?reason=spam"); code != 200 {
		t.Fatalf("ban: %d", code)
	}
	if u := load(); !u.Banned || u.Wallet.Adminkey != "banned_spam_abc" || u.Telegram.Username != "bob" || !u.Initialized {
		t.Fatalf("after ban: %+v %+v", u, u.Wallet)
	}
	if code := req("ban"); code != 400 {
		t.Fatalf("second ban: %d", code)
	}
	if code := req("unban"); code != 200 {
		t.Fatalf("unban: %d", code)
	}
	if u := load(); u.Banned || u.Wallet.Adminkey != "abc" {
		t.Fatalf("after unban: banned=%v %s", u.Banned, u.Wallet.Adminkey)
	}
}
