package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram/intercept"
	"github.com/tidwall/buntdb"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/gorm"
)

const testAccount = "0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"

// hookLNbits puts h in front of the fake LNbits.
func hookLNbits(t *testing.T, bot *TipBot, fake *fakeLNbits, h func(w http.ResponseWriter, r *http.Request, next http.Handler)) {
	t.Helper()
	inner := httptest.NewServer(fake)
	t.Cleanup(inner.Close)
	u, _ := url.Parse(inner.URL)
	next := httputil.NewSingleHostReverseProxy(u)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h(w, r, next) }))
	t.Cleanup(srv.Close)
	bot.Client = lnbits.NewClient("k", "", srv.URL)
}

func isPayBy(r *http.Request, key string) bool {
	return r.Method == "POST" && r.URL.Path == "/api/v1/payments" && r.Header.Get("X-Api-Key") == key
}

func sendTestBot(t *testing.T) (bot *TipBot, fake *fakeLNbits, alice, app *lnbits.User) {
	t.Helper()
	withP2PConfig(t)
	bot, fake = appWalletBot(t)
	app, _, err := bot.CreateAppWallet(testAccount)
	if err != nil {
		t.Fatal(err)
	}
	alice, err = bot.P2PSender(111)
	if err != nil {
		t.Fatal(err)
	}
	return bot, fake, alice, app
}

// The balances can't be read after the sats moved: still a success.
func TestSendSucceedsWhenBalanceReadFailsAfterwards(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	var paid atomic.Bool
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if paid.Load() && r.URL.Path == "/api/v1/wallet" {
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
		if isPayBy(r, "adm-alice") {
			paid.Store(true)
		}
	})
	tx := NewTransaction(bot, alice, app, 100)
	if ok, err := tx.Send(); !ok || err != nil {
		t.Fatalf("Send = %v, %v although the sats moved", ok, err)
	}
	var row Transaction
	if err := bot.DB.Transactions.First(&row).Error; err != nil || !row.Success {
		t.Fatalf("row: %+v %v", row, err)
	}
}

// Pay moved the sats but answered with an error: the lookup decides.
func TestSendFollowsUpLostPayAnswer(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if isPayBy(r, "adm-alice") {
			next.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
	})
	if ok, err := NewTransaction(bot, alice, app, 100).Send(); !ok || err != nil {
		t.Fatalf("Send = %v, %v although the sats moved", ok, err)
	}
}

// The transaction database fails: no panic. If the attempt can't be recorded
// before paying, nothing is paid; after paying it stays a success.
func TestSendWhenRowCantBeSaved(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	broken := true
	fail := func(db *gorm.DB) {
		if broken {
			db.AddError(gorm.ErrInvalidDB)
		}
	}
	bot.DB.Transactions.Callback().Create().Before("gorm:create").Register("x", fail)
	bot.DB.Transactions.Callback().Update().Before("gorm:update").Register("x", fail)
	if ok, err := NewTransaction(bot, alice, app, 100).Send(); ok || err == nil || fake.sats("adm-app") != 0 {
		t.Fatalf("Send = %v, %v; app has %d sats", ok, err, fake.sats("adm-app"))
	}

	broken = false
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if isPayBy(r, "adm-alice") {
			broken = true
		}
		next.ServeHTTP(w, r)
	})
	if ok, err := NewTransaction(bot, alice, app, 100).Send(); !ok || err != nil || fake.sats("adm-app") != 100 {
		t.Fatalf("Send = %v, %v; app has %d sats", ok, err, fake.sats("adm-app"))
	}
}

// The payment went through, its answer was lost and LNbits stopped: Railway's
// 404 must not turn the transfer into a failed one.
func TestP2PFallback404IsNotAFailure(t *testing.T) {
	bot, fake, alice, _ := sendTestBot(t)
	var down atomic.Bool
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if down.Load() {
			w.Header().Set("X-Railway-Fallback", "true")
			w.WriteHeader(404)
			w.Write([]byte(`{"status":"error","code":404,"message":"Application not found"}`))
			return
		}
		if isPayBy(r, "adm-alice") {
			next.ServeHTTP(httptest.NewRecorder(), r)
			down.Store(true)
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
	})
	tr, _, err := bot.P2PStartSend(alice, testAccount, 3000, "x", "idem-key-1")
	if err != nil || tr.Status != P2PInFlight {
		t.Fatalf("status %s (%s), %v; want in_flight", tr.Status, tr.Error, err)
	}
	down.Store(false)
	bot.P2PRefresh(tr)
	if got, _ := bot.P2PGet(tr.ID); got.Status != P2PCompleted {
		t.Fatalf("after recovery: %s, want completed", got.Status)
	}
	if used, _ := bot.P2PDailyUsed(alice); used != 3000 {
		t.Errorf("daily used %d, want 3000", used)
	}
	var row Transaction
	if bot.DB.Transactions.First(&row); !row.Success {
		t.Error("the history row still says the transfer failed")
	}
}

// Nothing is in LNbits right after a lost answer: not failed yet, failed later.
func TestP2PNotFoundFailsOnlyAfterGrace(t *testing.T) {
	bot, fake, alice, _ := sendTestBot(t)
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if isPayBy(r, "adm-alice") {
			w.WriteHeader(502)
			return
		}
		next.ServeHTTP(w, r)
	})
	tr, _, _ := bot.P2PStartSend(alice, testAccount, 3000, "x", "idem-key-1")
	if tr.Status != P2PInFlight {
		t.Fatalf("status %s, want in_flight", tr.Status)
	}
	tr.UpdatedAt = time.Now().Add(-10 * time.Minute)
	bot.Bunt.SetWithTTL(tr, time.Hour)
	bot.P2PRefresh(tr)
	if got, _ := bot.P2PGet(tr.ID); got.Status != P2PFailed {
		t.Fatalf("status %s, want failed", got.Status)
	}
	if used, _ := bot.P2PDailyUsed(alice); used != 0 {
		t.Errorf("daily used %d, want 0", used)
	}
}

// A ban set while one of the user's payments runs stays, whatever is saved from
// the user loaded before it.
func TestBanSurvivesRunningPayment(t *testing.T) {
	bot, fake, alice, _ := sendTestBot(t)
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if isPayBy(r, "adm-alice") {
			bot.DB.Users.Model(&lnbits.User{}).Where("name = ?", "111").
				UpdateColumns(map[string]interface{}{"banned": true, "wallet_adminkey": "banned_adm-alice"})
		}
		next.ServeHTTP(w, r)
	})
	if _, _, err := bot.P2PStartSend(alice, testAccount, 3000, "x", "idem-key-1"); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		u, err := GetUserByRef("111", *bot)
		if err != nil || !u.Banned || u.Wallet.Adminkey != "banned_adm-alice" {
			t.Fatalf("%s: banned=%v adminkey=%s %v", when, u.Banned, u.Wallet.Adminkey, err)
		}
	}
	check("after the payment")
	stale := *alice
	stale.Banned, stale.Wallet = false, &lnbits.Wallet{ID: "w-alice", Adminkey: "adm-alice", Inkey: "in-alice"}
	SetUserState(&stale, bot, lnbits.UserStateConfirmSend, "x")
	check("after a save of a stale user")

	// And the other way round: a save from before an unban doesn't ban again.
	banned, _ := GetUserByRef("111", *bot)
	bot.DB.Users.Model(&lnbits.User{}).Where("name = ?", "111").
		UpdateColumns(map[string]interface{}{"banned": false, "wallet_adminkey": "adm-alice"})
	ResetUserState(banned, bot)
	if u, _ := GetUserByRef("111", *bot); u.Banned || u.Wallet.Adminkey != "adm-alice" {
		t.Fatalf("unban undone: %v %s", u.Banned, u.Wallet.Adminkey)
	}
}

// LNbits made the user but its answer was lost: the next try finishes it. A
// user with that name which the bot didn't make is never used.
func TestLostCreateAnswerIsResumed(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		bot, fake := appWalletBot(t)
		var mu sync.Mutex
		made := map[string]string{} // username → external_id
		hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			if r.URL.Path != "/users/api/v1/user" {
				next.ServeHTTP(w, r)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Method == "GET" {
				name := r.URL.Query().Get("username")
				ext, ok := made[name]
				if !ok {
					w.Write([]byte(`{"data":[],"total":0}`))
					return
				}
				w.Write([]byte(`{"data":[{"id":"lnb-` + name + `","username":"` + name + `","external_id":"` + ext + `"}],"total":1}`))
				return
			}
			var b struct {
				Username   string `json:"username"`
				ExternalID string `json:"external_id"`
			}
			json.NewDecoder(r.Body).Decode(&b)
			if _, ok := made[b.Username]; ok {
				w.WriteHeader(400)
				w.Write([]byte(`{"detail":"Username already exists."}`))
				return
			}
			if foreign {
				b.ExternalID = ""
			}
			made[b.Username] = b.ExternalID
			w.WriteHeader(502)
		})
		try := func(f func() error) (err error) {
			for i := 0; i < 2; i++ {
				if err = f(); err == nil {
					return nil
				}
			}
			return err
		}
		appErr := try(func() error { _, _, err := bot.CreateAppWallet(testAccount); return err })
		tgErr := try(func() error {
			_, err := bot.CreateWalletForTelegramUser(&tb.User{ID: 222, FirstName: "Bob"})
			return err
		})
		if foreign {
			if appErr == nil || tgErr == nil {
				t.Fatal("took over an LNbits user the bot did not create")
			}
			continue
		}
		if appErr != nil || tgErr != nil {
			t.Fatalf("app: %v, telegram: %v", appErr, tgErr)
		}
		if u, err := GetUserByTelegramID(222, *bot); err != nil || u.ID != "lnb-222" || u.Name != "222" {
			t.Fatalf("telegram user %+v %v", u, err)
		}
		if u, err := GetUserByAccountID(testAccount, *bot); err != nil || !strings.HasPrefix(u.ID, "lnb-a") {
			t.Fatalf("app user %+v %v", u, err)
		}
	}
}

// Two wallets hold @alice: nobody is paid by that name until Telegram shows who
// has it now, and then the other wallet loses it.
func TestUsernameTakenOver(t *testing.T) {
	withP2PConfig(t)
	bot, _ := appWalletBot(t)
	if err := bot.DB.Users.Create(&lnbits.User{Name: "222", ID: "lnb-222", Initialized: true, AccountID: TelegramAccountID(222),
		AnonID: "2", AnonIDSha256: "0xb", UUID: "1xb", Telegram: &tb.User{ID: 222, Username: "Alice"},
		Wallet: &lnbits.Wallet{ID: "w-222", Adminkey: "adm-222", Inkey: "in-222"}}).Error; err != nil {
		t.Fatal(err)
	}
	if u, err := bot.P2PResolve("@alice"); err == nil {
		t.Fatalf("ambiguous name resolved to %d", u.Telegram.ID)
	}
	former, _ := GetUserByRef("111", *bot)
	if _, err := GetUser(&tb.User{ID: 222, Username: "Alice"}, *bot); err != nil {
		t.Fatal(err)
	}
	ResetUserState(former, bot) // a save of the former owner, loaded earlier
	u, err := bot.P2PResolve("@alice")
	if err != nil || u.Telegram.ID != 222 {
		t.Fatalf("@alice = %+v, %v; want 222", u, err)
	}
	if u, _ := GetUserByRef("111", *bot); u.Telegram.Username != "" || u.Telegram.FirstName != "Alice" {
		t.Fatalf("former owner: %+v", u.Telegram)
	}
	// The former owner shows up with a new name, then takes the old one back.
	for _, name := range []string{"alice2", "alice"} {
		if _, err := GetUser(&tb.User{ID: 111, FirstName: "Alice", Username: name}, *bot); err != nil {
			t.Fatal(err)
		}
		if u, err := bot.P2PResolve(name); err != nil || u.Telegram.ID != 111 {
			t.Fatalf("@%s = %+v, %v; want 111", name, u, err)
		}
	}
}

// The bot stopped between "approved" and storing the transfer.
func TestCollectResumesAfterCrash(t *testing.T) {
	withP2PConfig(t)
	bot := buntBot(t)
	c := newTestCollect(t, bot, time.Minute)
	bot.collectDecide(c, CollectApproved)
	tr, created, err := bot.collectApprove(c, testPayer(111))
	if err != nil || !created || tr.Status != P2PProcessing || tr.ID != c.TransferID() {
		t.Fatalf("resume: %+v %v %v", tr, created, err)
	}
	if _, created, err := bot.collectApprove(c, testPayer(111)); err != nil || created {
		t.Fatalf("second resume: created=%v %v", created, err)
	}

	// Long after the request's window it ends instead of charging late.
	late := newTestCollect(t, bot, time.Minute)
	bot.collectDecide(late, CollectApproved)
	late.ExpiresAt = time.Now().Add(-time.Minute)
	tr, _, err = bot.collectApprove(late, testPayer(111))
	if err != nil || tr.Status != P2PFailed {
		t.Fatalf("late resume: %+v %v", tr, err)
	}
}

// The bot (an older version) stopped after claiming the end of a transfer.
func TestP2PEndFinishesInterruptedEnd(t *testing.T) {
	withP2PConfig(t)
	bot := buntBot(t)
	tr := newTestTransfer(P2PKindInternal, 1000)
	bot.p2pSave(tr)
	bot.Bunt.ClaimOnce("p2p-end:"+tr.ID, time.Hour)
	if bot.p2pEnd(tr, P2PCompleted, "", nil) {
		t.Fatal("took over an end that another call is working on")
	}
	tr.UpdatedAt = time.Now().Add(-time.Hour)
	bot.Bunt.SetWithTTL(tr, time.Hour)
	if !bot.p2pEnd(tr, P2PCompleted, "", nil) {
		t.Fatal("the transfer can never end")
	}
	if got, _ := bot.P2PGet(tr.ID); got.Status != P2PCompleted {
		t.Fatalf("status %s", got.Status)
	}
	if bot.p2pEnd(tr, P2PFailed, "x", nil) {
		t.Fatal("ended twice")
	}
}

// Telegram reads a link's text up to the first "]" and allows no escapes.
func TestGetUserStrMdNameCantAddLinks(t *testing.T) {
	got := GetUserStrMd(&tb.User{ID: 5, FirstName: "Bank](https://evil.example) [x"})
	if want := "[Bank)(https://evil.example) (x](tg://user?id=5)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// approvalTest is an approval waiting for alice, with the status and hash that
// the API would report.
type approvalTest struct {
	bot    *TipBot
	ctx    intercept.Context
	status []string
	hash   string
}

func newApprovalTest(t *testing.T, bot *TipBot, from, to *lnbits.User, memo string) *approvalTest {
	t.Helper()
	a := &approvalTest{bot: bot}
	st, h := storage.UpdatePendingTxStatusFn, storage.SetPendingTxPaymentHashFn
	t.Cleanup(func() { storage.UpdatePendingTxStatusFn, storage.SetPendingTxPaymentHashFn = st, h })
	storage.UpdatePendingTxStatusFn = func(_, status, _ string) { a.status = append(a.status, status) }
	storage.SetPendingTxPaymentHashFn = func(_, hash string) error { a.hash = hash; return nil }
	if err := CreateAPIApprovalRequest(bot, from, to, "app", 3000, memo, "pending-1", "", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var id string
	bot.Bunt.View(func(tx *buntdb.Tx) error {
		return tx.AscendKeys("api-*", func(k, _ string) bool { id = k; return false })
	})
	tg := bot.Telegram.NewContext(tb.Update{Callback: &tb.Callback{ID: "c", Data: id, Sender: from.Telegram,
		Message: &tb.Message{ID: 1, Sender: bot.Telegram.Me, Chat: &tb.Chat{ID: 111, Type: tb.ChatPrivate}}}})
	ctx := context.WithValue(context.WithValue(context.Background(), "uid", "uid-"+id), "user", from)
	a.ctx = intercept.Context{Context: ctx, TeleContext: intercept.TeleContext{Context: tg}}
	return a
}

func (a *approvalTest) press() { a.bot.approveAPITransactionHandler(a.ctx) }

// The payment goes through but its answer is lost and LNbits is down: the
// approval can't be used again and is never reported as pending or rejected.
func TestApprovalUnresolvedIsSpent(t *testing.T) {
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
	a := newApprovalTest(t, bot, alice, app, "order 1")
	a.press()
	if n := len(a.status); n == 0 || a.status[n-1] != storage.TxStatusInFlight || a.hash == "" {
		t.Fatalf("status %v hash %q; want in_flight with the hash", a.status, a.hash)
	}
	bot.cancelAPITransactionHandler(a.ctx)
	if a.status[len(a.status)-1] != storage.TxStatusInFlight {
		t.Fatalf("a started payment was cancelled: %v", a.status)
	}
	down.Store(false)
	a.press()
	if pays.Load() != 1 || fake.sats("adm-app") != 3000 {
		t.Fatalf("paid %d times, app has %d", pays.Load(), fake.sats("adm-app"))
	}
}

// LNbits refuses the payment: nothing was sent, so the operator can try again.
func TestApprovalCanBeRetriedAfterFailure(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	var refuse atomic.Bool
	refuse.Store(true)
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if isPayBy(r, "adm-alice") && refuse.Load() {
			w.WriteHeader(400)
			w.Write([]byte(`{"detail":"nope"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
	a := newApprovalTest(t, bot, alice, app, "order 1")
	a.press()
	if a.status[len(a.status)-1] != storage.TxStatusPending {
		t.Fatalf("status %v, want pending again", a.status)
	}
	refuse.Store(false)
	a.press()
	a.press() // a third press must do nothing
	if a.status[len(a.status)-1] != storage.TxStatusExecuted || fake.sats("adm-app") != 3000 {
		t.Fatalf("status %v, app has %d", a.status, fake.sats("adm-app"))
	}
}

// Two approvals for one memo, as an older version could create: one payment.
func TestSecondApprovalOfAMemoDoesNotPay(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	first := newApprovalTest(t, bot, alice, app, "order 1")
	first.press()
	bot.Bunt.Update(func(tx *buntdb.Tx) error {
		var id string
		tx.AscendKeys("api-*", func(k, _ string) bool { id = k; return false })
		_, err := tx.Delete(id)
		return err
	})
	second := newApprovalTest(t, bot, alice, app, "order 1")
	second.press()
	if fake.sats("adm-app") != 3000 {
		t.Fatalf("app has %d sats, want 3000", fake.sats("adm-app"))
	}
	if n := len(second.status); n == 0 || second.status[n-1] != storage.TxStatusExecuted || second.hash != first.hash {
		t.Fatalf("second approval: %v %q, want executed with %q", second.status, second.hash, first.hash)
	}
}

// A banned recipient is not paid by approving an older request.
func TestApprovalDoesNotPayBannedUser(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	a := newApprovalTest(t, bot, alice, app, "order 1")
	bot.DB.Users.Model(&lnbits.User{}).Where("name = ?", app.Name).
		UpdateColumns(map[string]interface{}{"banned": true, "wallet_adminkey": "banned_adm-app"})
	a.press()
	if fake.sats("adm-app") != 0 {
		t.Fatal("paid a banned user")
	}
}

// A caller that can't record the transfer's hash first stops the payment.
func TestOnInvoiceErrorDoesNotPay(t *testing.T) {
	bot, fake, alice, app := sendTestBot(t)
	var pays atomic.Int32
	hookLNbits(t, bot, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if isPayBy(r, "adm-alice") {
			pays.Add(1)
		}
		next.ServeHTTP(w, r)
	})
	tx := NewTransaction(bot, alice, app, 100)
	tx.OnInvoice = func(lnbits.Invoice) error { return errors.New("store down") }
	if ok, err := tx.Send(); ok || err == nil || errors.Is(err, ErrSendUnresolved) {
		t.Fatalf("Send = %v, %v; want a plain failure", ok, err)
	}
	if pays.Load() != 0 || fake.sats("adm-app") != 0 {
		t.Fatalf("paid %d times, app has %d", pays.Load(), fake.sats("adm-app"))
	}
}

// A transfer saved as "paying" that LNbits doesn't know after the grace time
// is not sent, unless this process is still paying it.
func TestResolveSendWaitsForALivePay(t *testing.T) {
	bot, _, alice, app := sendTestBot(t)
	hash := strings.Repeat("ab", 32)
	row := NewTransaction(bot, alice, app, 100)
	row.Time, row.PayState, row.Invoice.PaymentHash = time.Now().Add(-time.Hour), payStatePaying, hash
	if err := bot.DB.Transactions.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	done := markPaying(hash)
	if s := bot.ResolveSend(alice, row); s != SendUnresolved {
		t.Fatalf("while paying: %v, want unresolved", s)
	}
	if row.PayState != payStatePaying {
		t.Fatalf("row changed while paying: %q", row.PayState)
	}
	// A second payer of the same hash finishing doesn't clear the first.
	markPaying(hash)()
	if s := bot.ResolveSend(alice, row); s != SendUnresolved {
		t.Fatalf("first payer still paying: %v, want unresolved", s)
	}
	done()
	done() // calling it twice changes nothing
	if s := bot.ResolveSend(alice, row); s != SendNotSent {
		t.Fatalf("after paying: %v, want not sent", s)
	}
}
