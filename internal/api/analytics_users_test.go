package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/gorilla/mux"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

const testAppAccount = "0b5c3a9e-1111-4222-8333-444455556666"

// usersService has alice (111, two pots), bob (222, banned), an app wallet
// and carol (333, no wallet), and an LNbits that only answers alice's invoice
// key on its wallet info call.
func usersService(t *testing.T) (Service, *int32) {
	t.Helper()
	db := statsDBs(t)
	if err := db.Users.AutoMigrate(&lnbits.SavingsPot{}); err != nil {
		t.Fatal(err)
	}
	at := func(d int) time.Time { return time.Date(2026, 11, d, 8, 0, 0, 0, time.UTC) }
	for _, u := range []*lnbits.User{
		{Name: "alice", ID: "lnb-a", Telegram: &tb.User{ID: 111, Username: "alice", FirstName: "Alice", LanguageCode: "si"}, AccountID: telegram.TelegramAccountID(111),
			Wallet: &lnbits.Wallet{ID: "w-a", Adminkey: "SECRET-ADMIN-A", Inkey: "inkey-a"}, CreatedAt: at(1)},
		{Name: "bob", ID: "lnb-b", Telegram: &tb.User{ID: 222, Username: "bob_100%"}, Wallet: &lnbits.Wallet{ID: "w-b", Adminkey: "SECRET-ADMIN-B", Inkey: "inkey-b"}, CreatedAt: at(2), Banned: true},
		{Name: "app", ID: "lnb-c", Telegram: &tb.User{}, AccountID: testAppAccount, Wallet: &lnbits.Wallet{ID: "w-c", Adminkey: "SECRET-ADMIN-C", Inkey: "inkey-c"}, CreatedAt: at(3)},
		{Name: "carol", ID: "lnb-d", Telegram: &tb.User{ID: 333, FirstName: "Carol Alison"}, CreatedAt: at(4)},
	} {
		if err := db.Users.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []lnbits.SavingsPot{{ID: "p1", UserID: "lnb-a", Name: "rent", Balance: 300}, {ID: "p2", UserID: "lnb-a", Name: "trip", Balance: 200}} {
		if err := db.Users.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tx := range []telegram.Transaction{
		{Time: at(5), FromId: 111, ToId: 222, Type: "send", Amount: 100, Success: true},
		{Time: at(6), FromId: 222, ToId: 111, Type: "tip", Amount: 40, Success: true},
		{Time: at(7), FromId: 111, ToId: 222, Type: "send", Amount: 9999, Success: false},
		{Time: at(8), FromAccount: testAppAccount, ToId: 111, Type: "send", Amount: 5, Success: true},
	} {
		if err := db.Transactions.Create(&tx).Error; err != nil {
			t.Fatal(err)
		}
	}

	var calls int32
	lnb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/wallet" && r.Header.Get("X-Api-Key") == "inkey-b" {
			http.Error(w, `{"detail":"Invalid key"}`, http.StatusUnauthorized) // an LNbits outage for bob
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/wallet" || r.Header.Get("X-Api-Key") != "inkey-a" {
			t.Errorf("unexpected LNbits call %s %s key %q", r.Method, r.URL.Path, r.Header.Get("X-Api-Key"))
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"w-a","name":"alice","balance":1234000}`))
	}))
	t.Cleanup(lnb.Close)
	return Service{Bot: &telegram.TipBot{DB: db, Client: lnbits.NewClient("", "", lnb.URL)}}, &calls
}

func getJSON(t *testing.T, h http.HandlerFunc, target string, vars map[string]string, out interface{}) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if vars != nil {
		req = mux.SetURLVars(req, vars)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	body := rec.Body.String()
	for _, secret := range []string{"SECRET", "inkey", "lnb-", "w-a"} {
		if strings.Contains(body, secret) {
			t.Errorf("%s: response contains %q: %s", target, secret, body)
		}
	}
	if out != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v: %s", target, err, body)
		}
	}
	return rec.Code, body
}

func TestAnalyticsUserList(t *testing.T) {
	s, calls := usersService(t)
	list := func(query string) UserListResponse {
		t.Helper()
		var resp UserListResponse
		if code, body := getJSON(t, s.ListAnalyticsUsers, "/api/v1/analytics/users?"+query, nil, &resp); code != http.StatusOK {
			t.Fatalf("%q: %d %s", query, code, body)
		}
		return resp
	}
	names := func(r UserListResponse) string {
		var out []string
		for _, u := range r.Users {
			out = append(out, u.Username+"/"+u.FirstName)
		}
		return strings.Join(out, ",")
	}

	all := list("")
	if all.Total != 4 || len(all.Users) != 4 || all.Users[0].FirstName != "Carol Alison" {
		t.Fatalf("all: %+v", all)
	}
	app := all.Users[1]
	if !app.AppWallet || app.AccountID != testAppAccount || app.TelegramID != 0 || !app.HasWallet {
		t.Errorf("app wallet: %+v", app)
	}
	if all.Users[0].HasWallet {
		t.Errorf("carol has no wallet: %+v", all.Users[0])
	}

	if got := names(list("search=%40ali")); got != "/Carol Alison,alice/Alice" {
		t.Errorf("@ali: %s", got)
	}
	if r := list("search=111"); r.Total != 1 || r.Users[0].Language != "si" {
		t.Errorf("by Telegram ID: %+v", r)
	}
	if r := list("search=" + strings.ToUpper(testAppAccount)); r.Total != 1 || !r.Users[0].AppWallet {
		t.Errorf("by account ID: %+v", r)
	}
	if got := names(list("search=" + url.QueryEscape("100%"))); got != "bob_100%/" {
		t.Errorf("%% is literal: %s", got)
	}
	if r := list("search=" + url.QueryEscape("%")); r.Total != 1 {
		t.Errorf("lone %% matched %d", r.Total)
	}
	if r := list("banned=true"); r.Total != 1 || !r.Users[0].Banned {
		t.Errorf("banned: %+v", r)
	}
	if r := list("limit=2&offset=1"); r.Total != 4 || len(r.Users) != 2 || r.Limit != 2 || r.Offset != 1 {
		t.Errorf("paging: %+v", r)
	}
	if r := list("limit=100000"); r.Limit != maxUsersLimit {
		t.Errorf("limit cap: %d", r.Limit)
	}
	if code, _ := getJSON(t, s.ListAnalyticsUsers, "/api/v1/analytics/users?banned=maybe", nil, nil); code == http.StatusOK {
		t.Errorf("banned=maybe: %d", code)
	}
	if atomic.LoadInt32(calls) != 0 {
		t.Errorf("listing called LNbits %d times", *calls)
	}
}

func TestAnalyticsUserDetail(t *testing.T) {
	s, calls := usersService(t)
	detail := func(ref, query string) (int, UserDetailResponse) {
		t.Helper()
		var resp UserDetailResponse
		code, _ := getJSON(t, s.GetAnalyticsUser, "/api/v1/analytics/users/"+url.PathEscape(ref)+query, map[string]string{"ref": ref}, &resp)
		return code, resp
	}

	code, alice := detail("111", "")
	if code != http.StatusOK || alice.User.Username != "alice" || alice.User.AccountID != telegram.TelegramAccountID(111) {
		t.Fatalf("alice: %d %+v", code, alice)
	}
	if alice.Balance == nil || *alice.Balance != (UserBalanceSummary{WalletSats: 1234, PotSats: 500, Pots: 2}) {
		t.Errorf("alice balance: %+v", alice.Balance)
	}
	want := UserTransferSummary{SentCount: 1, SentSats: 100, ReceivedCount: 2, ReceivedSats: 45,
		FirstActivity: "2026-11-05T08:00:00Z", LatestActivity: "2026-11-08T08:00:00Z"}
	if alice.Transfers != want {
		t.Errorf("alice transfers: %+v", alice.Transfers)
	}

	// By account ID; with_balance=false makes no LNbits call
	before := atomic.LoadInt32(calls)
	code, app := detail(testAppAccount, "?with_balance=false")
	if code != http.StatusOK || !app.User.AppWallet || app.Balance != nil ||
		app.Transfers != (UserTransferSummary{SentCount: 1, SentSats: 5, FirstActivity: "2026-11-08T08:00:00Z", LatestActivity: "2026-11-08T08:00:00Z"}) {
		t.Errorf("app: %d %+v", code, app)
	}
	if atomic.LoadInt32(calls) != before {
		t.Error("with_balance=false called LNbits")
	}

	// LNbits refusing bob's key is reported, not fatal
	code, bob := detail("222", "")
	if code != http.StatusOK || bob.Balance == nil || bob.Balance.Error == "" || bob.Balance.WalletSats != 0 || !bob.User.Banned {
		t.Errorf("bob: %d %+v %+v", code, bob.User, bob.Balance)
	}
	code, carol := detail("333", "")
	if code != http.StatusOK || carol.Balance != nil || carol.User.HasWallet {
		t.Errorf("carol: %d %+v", code, carol)
	}

	if code, _ := detail("999", ""); code != http.StatusNotFound {
		t.Errorf("unknown user: %d", code)
	}
	for _, bad := range []string{"alice", "-5", "0", "1 OR 1=1"} {
		if code, _ := detail(bad, ""); code == http.StatusOK || code == http.StatusInternalServerError {
			t.Errorf("ref %q: %d", bad, code)
		}
	}

	// The user rows are untouched: no cached balance written back
	var bal []int64
	s.Bot.DB.Users.Model(&lnbits.User{}).Where("telegram_id = ?", 111).Pluck("wallet_balance", &bal)
	if len(bal) != 1 || bal[0] != 0 {
		t.Errorf("wallet_balance written: %v", bal)
	}
}
