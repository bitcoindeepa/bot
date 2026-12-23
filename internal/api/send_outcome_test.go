package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	irate "github.com/LightningTipBot/LightningTipBot/internal/rate"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/LightningTipBot/LightningTipBot/internal/utils"
	"github.com/eko/gocache/store"
	"github.com/gorilla/mux"
	gocache "github.com/patrickmn/go-cache"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// payLNbits is LNbits (and Telegram) for tests of the send API. Wallet "x" has
// the keys adm-x and in-x.
type payLNbits struct {
	sync.Mutex
	sats     map[string]int64
	invoices map[string]struct {
		to   string
		sats int64
	}
	paid map[string]string // payment hash → paying wallet
	pays int

	noBalances   bool   // wallet reads fail once something was paid
	loseAnswer   bool   // Pay moves the sats but answers 502
	down         bool   // everything fails
	refuse       string // Pay answers 520 with this detail and moves nothing
	downAfterPay bool
}

func (f *payLNbits) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	k := r.Header.Get("X-Api-Key")
	wallet := k[strings.Index(k, "-")+1:]
	isLN := k != ""
	switch {
	case isLN && f.down, r.URL.Path == "/api/v1/wallet" && f.noBalances && f.pays > 0:
		w.WriteHeader(502)
	case r.URL.Path == "/api/v1/wallet":
		json.NewEncoder(w).Encode(map[string]int64{"balance": f.sats[wallet] * 1000})
	case r.URL.Path == "/api/v1/payments" && r.Method == "POST":
		var b struct {
			Out    bool
			Amount int64
			Bolt11 string
		}
		json.NewDecoder(r.Body).Decode(&b)
		if !b.Out {
			x := make([]byte, 32)
			rand.Read(x)
			h := hex.EncodeToString(x)
			inv := f.invoices[h]
			inv.to, inv.sats = wallet, b.Amount
			f.invoices[h] = inv
			json.NewEncoder(w).Encode(lnbits.Invoice{PaymentHash: h, PaymentRequest: "lnfake" + h})
			return
		}
		if f.refuse != "" {
			w.WriteHeader(520)
			json.NewEncoder(w).Encode(map[string]string{"detail": f.refuse, "status": "failed"})
			return
		}
		h := strings.TrimPrefix(b.Bolt11, "lnfake")
		inv := f.invoices[h]
		f.sats[wallet] -= inv.sats
		f.sats[inv.to] += inv.sats
		f.paid[h] = wallet
		f.pays++
		f.down = f.downAfterPay
		if f.loseAnswer {
			w.WriteHeader(502)
			return
		}
		json.NewEncoder(w).Encode(lnbits.Invoice{PaymentHash: h})
	case strings.HasPrefix(r.URL.Path, "/api/v1/payments/"):
		if f.paid[strings.TrimPrefix(r.URL.Path, "/api/v1/payments/")] != wallet {
			w.WriteHeader(404)
			w.Write([]byte(`{"detail":"Payment does not exist."}`))
			return
		}
		w.Write([]byte(`{"paid":true,"preimage":"6f1a2b"}`))
	case strings.HasPrefix(r.URL.Path, "/api/v1/payments"):
		w.Write([]byte(`[]`))
	default:
		w.Write([]byte(`{"ok":true,"result":{"message_id":1,"chat":{"id":1}}}`))
	}
}

func (f *payLNbits) set(fn func()) { f.Lock(); defer f.Unlock(); fn() }

func (f *payLNbits) got(wallet string) int64 { f.Lock(); defer f.Unlock(); return f.sats[wallet] }

const (
	sendAppAccount = "0b6f2a9e-4c1d-4e8a-9f3b-2d7c5e1a8b40"
	payoutMemo     = "DCA purchase (Ref: 320099)"
)

// sendService has the API wallets "dca" (@dcauser, 111111) and "other" (@bobuser,
// 222222), and an app wallet. bob and app start with 0 sats.
func sendService(t *testing.T) (Service, *payLNbits) {
	t.Helper()
	saved := internal.Configuration.API
	t.Cleanup(func() { internal.Configuration.API = saved })
	internal.Configuration.API.Send = internal.APISendConfiguration{MaxAmount: 100000, MinAmount: 1, AdminApprovalThreshold: 100000, MaxMemoLength: 280,
		WhitelistedWallets: map[string]internal.WhitelistedWallet{"dca": {Username: "dcauser"}, "other": {Username: "bobuser"}}}
	internal.Configuration.API.P2P = internal.APIP2PConfiguration{MaxAmount: 100000, DailyLimit: 500000, RateLimitPerMinute: 1000, MaxMemoLength: 280}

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
	f := &payLNbits{sats: map[string]int64{"dca": 1000000}, paid: map[string]string{}, invoices: map[string]struct {
		to   string
		sats int64
	}{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	add := func(name string, id int64, account string) {
		u := &lnbits.User{Name: name, ID: "lnb-" + name, AccountID: account, Initialized: true, AnonID: name, AnonIDSha256: name, UUID: name,
			Wallet: &lnbits.Wallet{ID: "w-" + name, Adminkey: "adm-" + name, Inkey: "in-" + name}}
		if id > 0 {
			u.Telegram = &tb.User{ID: id, Username: name + "user"}
		}
		if err := users.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	add("dca", 111111, telegram.TelegramAccountID(111111))
	add("bob", 222222, telegram.TelegramAccountID(222222))
	add("app", 0, sendAppAccount)
	irate.Start()
	tg, err := tb.NewBot(tb.Settings{URL: srv.URL, Token: "1:x", Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	tg.Me = &tb.User{ID: 1, Username: "testbot"}
	bunt := storage.NewBunt(":memory:")
	t.Cleanup(func() { bunt.Close() })
	bot := &telegram.TipBot{DB: &telegram.Databases{Users: users, Transactions: txs}, Bunt: bunt, Telegram: tg,
		Cache:  telegram.Cache{GoCacheStore: store.NewGoCache(gocache.New(time.Minute, time.Minute), nil)},
		Client: lnbits.NewClient("k", "", srv.URL)}
	return Service{Bot: bot, MemoCache: utils.NewCache(time.Minute)}, f
}

// post sends amount sats from wallet to bob and returns the HTTP status and answer.
func (s Service) post(t *testing.T, wallet, to string, amount int64, memo string) (int, SendResponse) {
	t.Helper()
	body, _ := json.Marshal(SendRequest{To: to, Amount: amount, Memo: memo})
	rec := httptest.NewRecorder()
	s.Send(rec, authenticated(httptest.NewRequest("POST", "/api/v1/send", strings.NewReader(string(body))), wallet))
	var resp SendResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("answer %q: %v", rec.Body.String(), err)
	}
	if resp.Message == "" {
		resp.Message = resp.Error // a refusal only has "error"
	}
	return rec.Code, resp
}

// The backend retries with the same memo after anything but a success.
func TestSendNeverPaysAMemoTwice(t *testing.T) {
	const completed = "already completed"
	t.Run("balance can't be read afterwards", func(t *testing.T) {
		s, f := sendService(t)
		f.noBalances = true
		if code, r := s.post(t, "dca", "222222", 5000, payoutMemo); code != 200 || !r.Success || r.PaymentHash == "" {
			t.Fatalf("%d %+v, want 200", code, r)
		}
		if code, r := s.post(t, "dca", "222222", 5000, payoutMemo); code != 400 || !strings.Contains(r.Message, completed) {
			t.Fatalf("retry: %d %+v", code, r)
		}
		if f.got("bob") != 5000 {
			t.Fatalf("bob got %d", f.got("bob"))
		}
	})
	t.Run("answer lost and LNbits down", func(t *testing.T) {
		s, f := sendService(t)
		f.loseAnswer, f.downAfterPay = true, true
		code, r := s.post(t, "dca", "222222", 5000, payoutMemo)
		if code != 202 || r.Success || r.Status != "pending" || r.PaymentHash == "" {
			t.Fatalf("%d %+v, want 202 pending with the hash", code, r)
		}
		f.set(func() { f.down, f.downAfterPay, f.loseAnswer = false, false, false })
		if code, r := s.post(t, "dca", "222222", 5000, payoutMemo); code != 400 || !strings.Contains(r.Message, completed) {
			t.Fatalf("retry: %d %+v", code, r)
		}
		if f.got("bob") != 5000 {
			t.Fatalf("bob got %d", f.got("bob"))
		}
		var row telegram.Transaction
		if s.Bot.DB.Transactions.First(&row); !row.Success {
			t.Error("the history row was not corrected")
		}
	})
	t.Run("recorded as failed by an older version", func(t *testing.T) {
		s, f := sendService(t)
		hash := strings.Repeat("ab", 32)
		f.paid[hash] = "dca"
		old := telegram.Transaction{Time: time.Now().Add(-time.Hour), FromId: 111111, ToId: 222222, Type: "api_send", Amount: 5000,
			FromUser: "@dcauser", ToUser: "@bobuser", Memo: "💸 API Send from @dcauser to @bobuser. Memo: " + payoutMemo, Invoice: lnbits.Invoice{PaymentHash: hash}}
		if err := s.Bot.DB.Transactions.Create(&old).Error; err != nil {
			t.Fatal(err)
		}
		if code, r := s.post(t, "dca", "222222", 5000, payoutMemo); code != 400 || !strings.Contains(r.Message, completed) || f.got("bob") != 0 {
			t.Fatalf("%d %+v, bob got %d", code, r, f.got("bob"))
		}
	})
}

// Payouts from before the upgrade are recognised, in every form they were stored,
// on a table that didn't have the new column.
func TestSendRecognisesOldPayouts(t *testing.T) {
	for name, row := range map[string]telegram.Transaction{
		"direct":             {Type: "api_send", Memo: "💸 API Send from @dcauser to @bobuser. Memo: " + payoutMemo},
		"approved":           {Type: "api_send_approved", Memo: "💸 API Send from @dcauser to @bobuser (Approved). Memo: " + payoutMemo},
		"admin":              {Type: "api_send_admin_approved", Memo: "💸 Admin-approved API Send from @dcauser to @bobuser. TX ID: pending-1 Memo: " + payoutMemo},
		"user renamed since": {Type: "api_send", Memo: "💸 API Send from @dcauser to @bobsoldname. Memo: " + payoutMemo},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := sendService(t)
			db := s.Bot.DB.Transactions
			if db.Migrator().HasColumn(&telegram.Transaction{}, "pay_state") {
				if err := db.Migrator().DropColumn(&telegram.Transaction{}, "pay_state"); err != nil {
					t.Fatal(err)
				}
			}
			row.Time, row.FromId, row.ToId, row.Amount, row.Success = time.Now().Add(-time.Hour), 111111, 222222, 5000, true
			row.FromUser, row.ToUser = "@dcauser", "@bobuser"
			if err := db.Table("transactions").Omit("PayState").Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			db.Exec("UPDATE transactions SET from_account = NULL") // rows older than account IDs
			if err := db.AutoMigrate(&telegram.Transaction{}); err != nil {
				t.Fatal(err)
			}
			if code, r := s.post(t, "dca", "222222", 5000, payoutMemo); code != 400 || !strings.Contains(r.Message, "already completed") || f.got("bob") != 0 {
				t.Fatalf("%d %+v, bob got %d", code, r, f.got("bob"))
			}
		})
	}
}

// Only this wallet's own API sends with exactly this memo count.
func TestSendMemoCantBeBlockedByOthers(t *testing.T) {
	s, f := sendService(t)
	f.sats["app"], f.sats["bob"] = 1000, 1000
	app, err := s.Bot.P2PSenderRef(sendAppAccount)
	if err != nil {
		t.Fatal(err)
	}
	if tr, _, err := s.Bot.P2PStartSend(app, "222222", 1, payoutMemo, "idem-key-1"); err != nil || tr.Status != telegram.P2PCompleted {
		t.Fatalf("p2p send: %+v %v", tr, err)
	}
	if code, r := s.post(t, "other", sendAppAccount, 10, payoutMemo); code != 200 {
		t.Fatalf("other wallet: %d %+v", code, r)
	}
	for _, memo := range []string{"order Memo: " + payoutMemo, strings.ToLower(payoutMemo), strings.Replace(payoutMemo, "3", "4", 1)} {
		if code, r := s.post(t, "dca", "222222", 10, memo); code != 200 {
			t.Fatalf("memo %q: %d %+v", memo, code, r)
		}
	}
	if code, r := s.post(t, "dca", "222222", 5000, payoutMemo); code != 200 {
		t.Fatalf("payout blocked: %d %+v", code, r)
	}
	// "_" is not a wildcard.
	if code, r := s.post(t, "dca", "222222", 10, strings.Replace(payoutMemo, "3", "_", 1)); code != 200 {
		t.Fatalf("wildcard memo: %d %+v", code, r)
	}
}

// A refused payment is a plain failure, without internal details, and can be
// retried at once.
func TestSendRefusedPayment(t *testing.T) {
	s, f := sendService(t)
	f.refuse = "dial tcp 10.0.0.5:5000: connection refused"
	code, r := s.post(t, "dca", "222222", 5000, payoutMemo)
	if code != 400 || strings.Contains(r.Message, "10.0.0.5") || r.Message == "" {
		t.Fatalf("%d %+v", code, r)
	}
	f.refuse = "Insufficient balance."
	if code, r = s.post(t, "dca", "222222", 5000, payoutMemo); code != 400 || !regexp.MustCompile(`(?i)insufficient|balance too low`).MatchString(r.Message) {
		t.Fatalf("low balance is not recognisable: %d %+v", code, r)
	}
	f.refuse = ""
	if code, r = s.post(t, "dca", "222222", 5000, payoutMemo); code != 200 || f.got("bob") != 5000 {
		t.Fatalf("retry: %d %+v", code, r)
	}
}

func setBanned(t *testing.T, s Service, name string) {
	t.Helper()
	if err := s.Bot.DB.Users.Model(&lnbits.User{}).Where("name = ?", name).
		UpdateColumns(map[string]interface{}{"banned": true, "wallet_adminkey": "banned_adm-" + name}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestSendBannedUsers(t *testing.T) {
	s, f := sendService(t)
	setBanned(t, s, "bob")
	if code, r := s.post(t, "dca", "222222", 5000, "m1"); code != 400 || f.got("bob") != 0 {
		t.Fatalf("to a banned user: %d %+v", code, r)
	}
	if code, r := s.post(t, "other", sendAppAccount, 5000, "m2"); code != 400 || !strings.Contains(r.Message, "cannot send") {
		t.Fatalf("from a banned user: %d %+v", code, r)
	}
}

func TestSendAmbiguousUsername(t *testing.T) {
	s, f := sendService(t)
	s.Bot.DB.Users.Model(&lnbits.User{}).Where("name = ?", "app").UpdateColumns(map[string]interface{}{"telegram_id": 333333, "telegram_username": "BobUser"})
	if code, r := s.post(t, "dca", "@bobuser", 5000, "m1"); code != 400 || f.pays != 0 {
		t.Fatalf("%d %+v", code, r)
	}
}

func (s Service) status(wallet, id string) (int, string) {
	rec := httptest.NewRecorder()
	s.SendStatus(rec, authenticated(mux.SetURLVars(httptest.NewRequest("GET", "/", nil), map[string]string{"transaction_id": id}), wallet))
	var b struct {
		Status string `json:"status"`
	}
	json.Unmarshal(rec.Body.Bytes(), &b)
	return rec.Code, b.Status
}

var approvalIDInMessage = regexp.MustCompile(`Transaction ID: ([A-Za-z0-9_-]+)$`)

// One memo gets one approval, however often it is asked for, and only the wallet
// that asked can read it.
func TestSendApprovalOncePerMemo(t *testing.T) {
	s, _ := sendService(t)
	internal.Configuration.API.Send.AdminApprovalThreshold = 1000
	ask := func(wallet, to string, amount int64, memo string) (int, string) {
		code, r := s.post(t, wallet, to, amount, memo)
		m := approvalIDInMessage.FindStringSubmatch(r.Message)
		if m == nil {
			return code, ""
		}
		return code, m[1]
	}
	code, id := ask("dca", "222222", 5000, payoutMemo)
	if code != 202 || id == "" {
		t.Fatalf("first: %d %q", code, id)
	}
	if code, again := ask("dca", "@bobuser", 5000, payoutMemo); code != 202 || again != id {
		t.Fatalf("repeat: %d %q, want 202 with %q", code, again, id)
	}
	if code, again := ask("dca", "222222", 500, payoutMemo); code == 200 || again == id {
		t.Fatalf("other amount: %d %q", code, again)
	}
	if _, other := ask("dca", "@bobuser", 5000, "another"); other == id || other == "" {
		t.Fatalf("different memo: %q", other)
	}
	if code, st := s.status("dca", id); code != 200 || st != StatusPending {
		t.Fatalf("own status: %d %s", code, st)
	}
	if code, _ := s.status("other", id); code != 404 {
		t.Fatalf("another wallet reading the approval: %d, want 404", code)
	}
	if code, _ := s.status("dca", "pending-nobody"); code != 404 {
		t.Fatalf("unknown ID: %d, want 404", code)
	}
	// A rejected request frees the memo.
	pt, err := LoadPendingTransaction(id, s.Bot)
	if err != nil {
		t.Fatal(err)
	}
	pt.Status = StatusRejected
	pt.SaveToDB(s.Bot)
	if code, next := ask("dca", "222222", 5000, payoutMemo); code != 202 || next == id || next == "" {
		t.Fatalf("after a rejection: %d %q", code, next)
	}
}

// The bot stopped while an approved transfer was being paid.
func TestSendStatusResolvesInterruptedApproval(t *testing.T) {
	s, f := sendService(t)
	dca, _ := telegram.GetUserByTelegramID(111111, *s.Bot)
	bob, _ := telegram.GetUserByTelegramID(222222, *s.Bot)
	longAgo := time.Now().Add(-time.Hour)
	hash := func(n int) string { return fmt.Sprintf("%064x", n) }
	add := func(n int, paid bool) string {
		pt := NewPendingTransaction(&SendRequest{To: "222222", Amount: int64(1000 + n)}, dca, bob, "")
		pt.Status, pt.PaymentHash, pt.ApprovalTime = StatusInFlight, hash(n), &longAgo
		pt.SaveToDB(s.Bot)
		tx := telegram.NewTransaction(s.Bot, dca, bob, 5000, telegram.TransactionType("api_send_approved"))
		tx.Time, tx.Invoice.PaymentHash = longAgo, hash(n)
		if err := s.Bot.DB.Transactions.Create(tx).Error; err != nil {
			t.Fatal(err)
		}
		if paid {
			f.paid[hash(n)] = "dca"
		}
		return pt.ID
	}
	if _, st := s.status("dca", add(1, true)); st != StatusExecuted {
		t.Errorf("paid: %s, want executed", st)
	}
	if _, st := s.status("dca", add(2, false)); st != StatusFailed {
		t.Errorf("not paid: %s, want failed", st)
	}
}

// endless is a request body of max bytes that counts what is read.
type endless struct{ n, max int64 }

func (c *endless) Read(p []byte) (int, error) {
	if c.n >= c.max {
		return 0, io.EOF
	}
	c.n += int64(len(p))
	return len(p), nil
}

// Nothing reads a body before the caller is checked, and no route reads an
// endless one.
func TestRequestBodyIsBounded(t *testing.T) {
	srv := NewServer("x")
	srv.AppendRoute("/none", func(w http.ResponseWriter, r *http.Request) {}, "POST")
	srv.AppendRoute("/all", func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) }, "POST")
	for path, max := range map[string]int64{"/none": 0, "/all": 2 << 20} {
		c := &endless{max: 64 << 20}
		srv.httpServer.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", path, c))
		if c.n > max {
			t.Errorf("%s: read %d bytes, want at most %d", path, c.n, max)
		}
	}
	if srv.httpServer.ReadHeaderTimeout == 0 {
		t.Error("no ReadHeaderTimeout")
	}
}

// Requests that can't create a wallet don't use up the budget for new ones.
func TestInitBudgetOnlyForNewWallets(t *testing.T) {
	s, _ := sendService(t)
	setBanned(t, s, "bob")
	p := NewP2PService(s.Bot)
	p.newWallets = newRateLimiter(1, time.Minute)
	p.newAppWallets = newRateLimiter(1, time.Minute)
	call := func(tg *tb.User, body string) int {
		r := httptest.NewRequest("POST", "/api/v1/init", strings.NewReader(body))
		rec := httptest.NewRecorder()
		p.Init(rec, r.WithContext(context.WithValue(r.Context(), p2pTelegramCtxKey{}, tg)))
		return rec.Code
	}
	for i := 0; i < 3; i++ {
		if code := call(&tb.User{ID: 999001}, `{"referral_code":"!!"}`); code != 400 {
			t.Fatalf("invalid referral: %d, want 400", code)
		}
		if code := call(&tb.User{ID: 222222}, `{}`); code != 403 {
			t.Fatalf("banned user: %d, want 403", code)
		}
	}
	if !p.newWallets.allow("all", time.Now()) {
		t.Fatal("the budget for new wallets is used up")
	}
}

func TestKindInBalanceAndMe(t *testing.T) {
	s, _ := sendService(t)
	p := NewP2PService(s.Bot)
	for body, want := range map[string]string{`{"telegram_id":222222}`: "telegram", `{"account_id":"` + sendAppAccount + `"}`: "web"} {
		rec := httptest.NewRecorder()
		s.UserBalance(rec, httptest.NewRequest("POST", "/", strings.NewReader(body)))
		var r map[string]interface{}
		json.Unmarshal(rec.Body.Bytes(), &r)
		if r["kind"] != want || r["success"] != true {
			t.Errorf("userbalance %s: kind %v, want %s", body, r["kind"], want)
		}
		u, err := telegram.GetUserByRef(fmt.Sprint(r["account_id"]), *s.Bot)
		if err != nil {
			t.Fatal(err)
		}
		if me, err := p.meBody(u); err != nil || me["kind"] != want {
			t.Errorf("me: kind %v (%v), want %s", me["kind"], err, want)
		}
	}
}

func TestAnalyticsUserFilters(t *testing.T) {
	s, _ := sendService(t)
	for _, tx := range []telegram.Transaction{
		{Time: time.Now(), FromId: 222222, ToId: 111111, FromUser: "@bobuser", ToUser: "@dcauser", Amount: 5, Success: true},
		{Time: time.Now(), FromId: 0, ToId: 111111, FromAccount: sendAppAccount, FromUser: "app:0b6f2a9e", ToUser: "@dcauser", Amount: 7, Success: true},
	} {
		if err := s.Bot.DB.Transactions.Create(&tx).Error; err != nil {
			t.Fatal(err)
		}
	}
	get := func(q string) (int, int) {
		rec := httptest.NewRecorder()
		s.GetTransactionAnalytics(rec, httptest.NewRequest("GET", "/?include_external=false&"+q, nil))
		var r TransactionAnalyticsResponse
		json.Unmarshal(rec.Body.Bytes(), &r)
		return rec.Code, len(r.InternalTxs)
	}
	for _, q := range []string{"username=bobuser", "username=@BobUser", "user_id=222222"} {
		if code, n := get(q); code != 200 || n != 1 {
			t.Errorf("%s: %d with %d rows, want 1", q, code, n)
		}
	}
	if code, _ := get("user_id=0"); code != 400 {
		t.Errorf("user_id=0: %d, want 400", code)
	}
	rec := httptest.NewRecorder()
	s.GetUserTransactionHistory(rec, mux.SetURLVars(httptest.NewRequest("GET", "/", nil), map[string]string{"user_id": "0"}))
	if rec.Code != 400 {
		t.Errorf("history of user 0: %d, want 400", rec.Code)
	}
}

// Admin approvals saved before the hash was recorded up front stay approved
// with no hash. They are found by the TX ID in their memo, not called failed.
func TestSendStatusFindsAdminApprovalWithoutHash(t *testing.T) {
	s, f := sendService(t)
	dca, _ := telegram.GetUserByTelegramID(111111, *s.Bot)
	bob, _ := telegram.GetUserByTelegramID(222222, *s.Bot)
	longAgo := time.Now().Add(-time.Hour)
	hash := func(n int) string { return fmt.Sprintf("%064x", n) }
	approved := func(n int) *PendingTransaction {
		pt := NewPendingTransaction(&SendRequest{To: "222222", Amount: int64(2000 + n)}, dca, bob, "")
		pt.Status, pt.ApprovalTime = StatusApproved, &longAgo
		pt.SaveToDB(s.Bot)
		return pt
	}
	row := func(memoID string, n int, memo string) {
		tx := telegram.NewTransaction(s.Bot, dca, bob, 5000, telegram.TransactionType("api_send_admin_approved"))
		tx.Time, tx.Invoice.PaymentHash, tx.PayState = longAgo, hash(n), "unknown"
		tx.Memo = "💸 Admin-approved API Send from @dcauser to @bobuser. TX ID: " + memoID + memo
		if err := s.Bot.DB.Transactions.Create(tx).Error; err != nil {
			t.Fatal(err)
		}
	}

	paid := approved(1)
	row(paid.ID, 1, " Memo: "+payoutMemo)
	f.paid[hash(1)] = "dca"
	if _, st := s.status("dca", paid.ID); st != StatusExecuted {
		t.Errorf("paid: %s, want executed", st)
	}
	if pt, _ := LoadPendingTransaction(paid.ID, s.Bot); pt.PaymentHash != hash(1) {
		t.Errorf("paid: hash %q, want %q", pt.PaymentHash, hash(1))
	}

	// Another approval whose ID starts with this one's must not match it.
	notPaid := approved(2)
	row(notPaid.ID, 2, "")
	row(notPaid.ID+"0", 3, "") // newer, so a loose match would pick it
	f.paid[hash(3)] = "dca"
	if _, st := s.status("dca", notPaid.ID); st != StatusFailed {
		t.Errorf("not paid: %s, want failed", st)
	}

	if _, st := s.status("dca", approved(4).ID); st != StatusFailed {
		t.Errorf("no transfer: %s, want failed", st)
	}
}
