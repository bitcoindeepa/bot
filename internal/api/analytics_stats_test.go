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
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func statsDBs(t *testing.T) *telegram.Databases {
	t.Helper()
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
	if err := users.AutoMigrate(&lnbits.User{}); err != nil {
		t.Fatal(err)
	}
	if err := txs.AutoMigrate(&telegram.Transaction{}); err != nil {
		t.Fatal(err)
	}
	return &telegram.Databases{Users: users, Transactions: txs}
}

func TestAnalyticsStats(t *testing.T) {
	db := statsDBs(t)
	day := func(d, h int) time.Time { return time.Date(2026, 11, d, h, 0, 0, 0, time.UTC).In(time.Local) }
	appAcct := "0b5c3a9e-1111-4222-8333-444455556666"
	for _, u := range []*lnbits.User{
		{Name: "alice", ID: "lnb-a", Telegram: &tb.User{ID: 111, Username: "alice"}, Wallet: &lnbits.Wallet{ID: "w-a", Adminkey: "SECRET-ADMIN-A", Inkey: "SECRET-IN-A"}, CreatedAt: day(1, 10)},
		{Name: "bob", ID: "lnb-b", Telegram: &tb.User{ID: 222, Username: "bob"}, Wallet: &lnbits.Wallet{ID: "w-b", Adminkey: "SECRET-ADMIN-B"}, CreatedAt: day(2, 23), Banned: true},
		{Name: "app", ID: "lnb-c", Telegram: &tb.User{}, AccountID: appAcct, Wallet: &lnbits.Wallet{ID: "w-c", Adminkey: "SECRET-ADMIN-C"}, CreatedAt: day(2, 1)},
		{Name: "carol", ID: "lnb-d", Telegram: &tb.User{ID: 333}, CreatedAt: day(20, 1)}, // no wallet yet, outside range
	} {
		if err := db.Users.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tx := range []telegram.Transaction{
		{Time: day(1, 12), FromId: 111, ToId: 222, Type: "send", Amount: 100, Success: true},
		{Time: day(1, 13), FromId: 111, ToId: 222, Type: "send", Amount: 50, Success: false},
		{Time: day(2, 9), FromId: 222, ToAccount: appAcct, Type: "tip", Amount: 30, Success: true},
		{Time: day(3, 9), FromAccount: appAcct, ToId: 111, Type: "send", Amount: 7, Success: true},
		{Time: day(5, 0), FromId: 111, ToId: 222, Type: "send", Amount: 999, Success: true}, // after the range
	} {
		if err := db.Transactions.Create(&tx).Error; err != nil {
			t.Fatal(err)
		}
	}

	start, end, msg := statsRange("2026-11-01", "2026-11-04", time.Now())
	if msg != "" {
		t.Fatal(msg)
	}
	got, err := computeStats(db, start, end)
	if err != nil {
		t.Fatal(err)
	}

	if got.Users != (UserStats{Total: 4, WithWallet: 3, Telegram: 3, AppWallets: 1, Banned: 1, NewInRange: 3}) {
		t.Errorf("users: %+v", got.Users)
	}
	tr := got.Transfers
	if tr.Count != 4 || tr.Successful != 3 || tr.Failed != 1 || tr.VolumeSats != 137 || tr.ActiveUsers != 3 || tr.Senders != 3 {
		t.Errorf("transfers: %+v", tr)
	}
	if len(tr.ByType) != 2 || tr.ByType[0] != (TypeStats{Type: "send", Count: 3, Successful: 2, VolumeSats: 107}) ||
		tr.ByType[1] != (TypeStats{Type: "tip", Count: 1, Successful: 1, VolumeSats: 30}) {
		t.Errorf("by type: %+v", tr.ByType)
	}
	if got.Range.Days != 4 || len(got.Daily) != 4 {
		t.Fatalf("range %+v, %d days", got.Range, len(got.Daily))
	}
	wantDaily := []DailyStats{
		{Date: "2026-11-01", NewUsers: 1, Transfers: 2, VolumeSats: 100, ActiveUsers: 2},
		{Date: "2026-11-02", NewUsers: 2, Transfers: 1, VolumeSats: 30, ActiveUsers: 2},
		{Date: "2026-11-03", Transfers: 1, VolumeSats: 7, ActiveUsers: 2},
		{Date: "2026-11-04"},
	}
	for i, d := range wantDaily {
		if got.Daily[i] != d {
			t.Errorf("day %d: %+v, want %+v", i, got.Daily[i], d)
		}
	}

	// Through the handler: aggregates only, no wallet keys or user names
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/stats?start_date=2026-11-01&end_date=2026-11-04", nil)
	Service{Bot: &telegram.TipBot{DB: db}}.GetAnalyticsStats(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, secret := range []string{"SECRET", "alice", "bob", "w-a", "lnb-"} {
		if strings.Contains(body, secret) {
			t.Errorf("response contains %q: %s", secret, body)
		}
	}
	var decoded StatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || decoded.Transfers.VolumeSats != 137 {
		t.Errorf("decoded %+v, %v", decoded.Transfers, err)
	}
}

func TestStatsRange(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	start, end, msg := statsRange("", "", now)
	if msg != "" || !end.Equal(now) || !start.Equal(now.Add(-30*24*time.Hour)) {
		t.Errorf("default: %v %v %q", start, end, msg)
	}
	start, end, _ = statsRange("2026-11-01", "2026-11-30", now)
	if !start.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) || !end.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("bare dates: %v %v", start, end)
	}
	for _, c := range [][2]string{{"2026-11-05", "2026-11-01"}, {"2024-01-01", "2026-01-01"}, {"yesterday", ""}, {"", "soon"}} {
		if _, _, msg := statsRange(c[0], c[1], now); msg == "" {
			t.Errorf("%v accepted", c)
		}
	}
}
