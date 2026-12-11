package telegram

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	irate "github.com/LightningTipBot/LightningTipBot/internal/rate"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/eko/gocache/store"
	gocache "github.com/patrickmn/go-cache"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// fakeLNbits keeps wallet balances and pays its own invoices between them,
// enough for internal transfers. Anything else (Telegram) gets an "ok".
type fakeLNbits struct {
	mu       sync.Mutex
	balances map[string]int64  // msat, by wallet key (admin and invoice key share one entry)
	keyOf    map[string]string // admin or invoice key → wallet key
	invoices map[string]struct {
		wallet string
		msat   int64
	}
	newUsers    int
	failWallets int                         // fail this many wallet reads
	renamedTo   string                      // the last name a wallet was given
	paid        map[string]string           // payment hash → memo of its invoice, once paid
	memos       map[string]string           // payment hash → memo, for open invoices
	payments    map[string][]lnbits.Payment // extra payments listed per wallet key (e.g. pending ones)
	failInfo    bool                        // balance reads fail
}

func (f *fakeLNbits) addWallet(adminKey, inKey string, sats int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balances[adminKey] = sats * 1000
	f.keyOf[adminKey], f.keyOf[inKey] = adminKey, adminKey
}

func (f *fakeLNbits) sats(adminKey string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.balances[adminKey] / 1000
}

func (f *fakeLNbits) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	wallet := f.keyOf[r.Header.Get("X-Api-Key")]
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/users/api/v1/user":
		f.newUsers++
		json.NewEncoder(w).Encode(map[string]string{"id": "lnb-app"})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/users/api/v1/user/") && f.failWallets > 0:
		f.failWallets--
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"detail":"down"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/users/api/v1/user/"):
		f.balances["adm-app"] = 0
		f.keyOf["adm-app"], f.keyOf["in-app"] = "adm-app", "adm-app"
		json.NewEncoder(w).Encode([]lnbits.Wallet{{ID: "w-app", Adminkey: "adm-app", Inkey: "in-app"}})
	case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/wallet":
		var body struct {
			Name string `json:"name"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.renamedTo = body.Name
		w.Write([]byte(`{}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/wallet" && f.failInfo:
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"detail":"down"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/wallet":
		json.NewEncoder(w).Encode(map[string]int64{"balance": f.balances[wallet]})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/payments":
		list := f.payments[wallet]
		if list == nil {
			list = []lnbits.Payment{}
		}
		json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/payments/"):
		if _, ok := f.paid[strings.TrimPrefix(r.URL.Path, "/api/v1/payments/")]; !ok {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"detail":"Payment does not exist."}`))
			return
		}
		json.NewEncoder(w).Encode(lnbits.LNbitsPayment{Paid: true, Preimage: "01"})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/payments":
		var body struct {
			Out    bool   `json:"out"`
			Amount int64  `json:"amount"`
			Memo   string `json:"memo"`
			Bolt11 string `json:"bolt11"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if !body.Out {
			b := make([]byte, 32)
			rand.Read(b)
			hash := hex.EncodeToString(b)
			f.invoices[hash] = struct {
				wallet string
				msat   int64
			}{wallet, body.Amount * 1000}
			if f.memos != nil {
				f.memos[hash] = body.Memo
			}
			json.NewEncoder(w).Encode(lnbits.Invoice{PaymentHash: hash, PaymentRequest: "lnfake" + hash})
			return
		}
		hash := strings.TrimPrefix(body.Bolt11, "lnfake")
		inv, ok := f.invoices[hash]
		if !ok || f.balances[wallet] < inv.msat {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"detail":"insufficient balance"}`))
			return
		}
		f.balances[wallet] -= inv.msat
		f.balances[inv.wallet] += inv.msat
		delete(f.invoices, hash)
		if f.paid != nil {
			f.paid[hash] = f.memos[hash]
		}
		json.NewEncoder(w).Encode(lnbits.Invoice{PaymentHash: hash})
	default:
		w.Write([]byte(`{"ok":true,"result":{"message_id":1,"chat":{"id":111}}}`))
	}
}

// appWalletBot is a TipBot with real sqlite user and transaction tables, a
// fake LNbits, and Telegram user 111 (alice) holding 50,000 sats.
func appWalletBot(t *testing.T) (*TipBot, *fakeLNbits) {
	t.Helper()
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name)), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
		if err != nil {
			t.Fatal(err)
		}
		closeOnCleanup(t, db)
		return db
	}
	users, txs := open("users.db"), open("tx.db")
	if err := users.AutoMigrate(&lnbits.User{}, &lnbits.SavingsPot{}); err != nil {
		t.Fatal(err)
	}
	if err := migrateAccountIDs(users); err != nil {
		t.Fatal(err)
	}
	if err := txs.AutoMigrate(&Transaction{}); err != nil {
		t.Fatal(err)
	}
	alice := &lnbits.User{Name: "111", ID: "lnb-alice", Initialized: true, AccountID: TelegramAccountID(111),
		AnonID: "1", AnonIDSha256: "0xalice", UUID: "1xalice",
		Telegram: &tb.User{ID: 111, FirstName: "Alice", Username: "alice"},
		Wallet:   &lnbits.Wallet{ID: "w-alice", Adminkey: "adm-alice", Inkey: "in-alice"}}
	if err := users.Create(alice).Error; err != nil {
		t.Fatal(err)
	}
	fake := &fakeLNbits{balances: map[string]int64{}, keyOf: map[string]string{}, invoices: map[string]struct {
		wallet string
		msat   int64
	}{}, paid: map[string]string{}, memos: map[string]string{}, payments: map[string][]lnbits.Payment{}}
	fake.addWallet("adm-alice", "in-alice", 50000)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	irate.Start()
	tg, err := tb.NewBot(tb.Settings{URL: srv.URL, Token: "1:x", Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	tg.Me = &tb.User{ID: 1, Username: "testbot"}
	bunt := storage.NewBunt(":memory:")
	t.Cleanup(func() { bunt.Close() })
	return &TipBot{
		DB:       &Databases{Users: users, Transactions: txs},
		Bunt:     bunt,
		Cache:    Cache{GoCacheStore: store.NewGoCache(gocache.New(time.Minute, time.Minute), nil)},
		Client:   lnbits.NewClient("k", "", srv.URL),
		Telegram: tg,
	}, fake
}

func TestAppWalletSendsAndReceives(t *testing.T) {
	withP2PConfig(t)
	bot, fake := appWalletBot(t)
	account := "0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"

	app, created, err := bot.CreateAppWallet(account)
	if err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	if again, created, err := bot.CreateAppWallet(account); err != nil || created || again.Wallet.ID != app.Wallet.ID || fake.newUsers != 1 {
		t.Fatalf("repeat create: created=%v err=%v lnbits users=%d", created, err, fake.newUsers)
	}
	if _, _, err := bot.CreateAppWallet(strings.ToUpper(account)); err == nil {
		t.Fatal("upper-case account ID accepted")
	}

	// Loaded back from the database it has no Telegram user, and its keys
	// are the account ID.
	app, err = GetUserByAccountID(account, *bot)
	if err != nil {
		t.Fatal(err)
	}
	if HasTelegram(app) || app.Name != account || UserKey(app) != account || p2pEligible(app) != "" {
		t.Fatalf("app wallet: telegram=%+v name=%s key=%s eligible=%q", app.Telegram, app.Name, UserKey(app), p2pEligible(app))
	}
	if _, err := bot.P2PSenderRef(account); err != nil {
		t.Fatalf("app wallet can't send: %v", err)
	}

	// Alice pays the app wallet by account ID.
	alice, _ := bot.P2PSender(111)
	tr, _, err := bot.P2PStartSend(alice, account, 3000, "hi", "idem-key-1")
	if err != nil || tr.Status != P2PCompleted || tr.ToAccountID != account || tr.ToTelegramID != 0 {
		t.Fatalf("alice → app: %v %+v", err, tr)
	}
	if fake.sats("adm-app") != 3000 || fake.sats("adm-alice") != 47000 {
		t.Fatalf("balances app=%d alice=%d", fake.sats("adm-app"), fake.sats("adm-alice"))
	}

	// The app wallet pays alice back. Its limits are keyed by its account ID.
	tr, _, err = bot.P2PStartSend(app, "111", 1000, "", "idem-key-2")
	if err != nil || tr.Status != P2PCompleted || tr.FromAccountID != account || tr.FromTelegramID != 0 || tr.FromKey() != account {
		t.Fatalf("app → alice: %v %+v", err, tr)
	}
	if used, _ := bot.P2PDailyUsed(app); used != 1000 {
		t.Fatalf("app wallet daily used %d, want 1000", used)
	}
	if used, _ := bot.P2PDailyUsed(alice); used != 3000 {
		t.Fatalf("alice daily used %d, want 3000", used)
	}
	// A retry with the same key returns the same transfer.
	if again, created, _ := bot.P2PStartSend(app, "111", 1000, "", "idem-key-2"); created || again.ID != tr.ID {
		t.Fatal("idempotency key not honoured for an app wallet")
	}
	// Sending to yourself by account ID is refused.
	if _, _, err := bot.P2PStartSend(app, account, 10, "", "idem-key-3"); err == nil {
		t.Fatal("app wallet sent to itself")
	}

	// History rows carry the account IDs.
	var rows []Transaction
	bot.DB.Transactions.Where("from_account = ? OR to_account = ?", account, account).Order("id").Find(&rows)
	if len(rows) != 2 || rows[0].ToAccount != account || rows[0].ToId != 0 || rows[1].FromAccount != account || rows[1].ToId != 111 {
		t.Fatalf("history rows: %+v", rows)
	}
	if !strings.HasPrefix(rows[0].ToUser, "app:") {
		t.Fatalf("label %q", rows[0].ToUser)
	}
}

func TestAppWalletCollect(t *testing.T) {
	withP2PConfig(t)
	bot, fake := appWalletBot(t)
	account := "0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"
	app, _, err := bot.CreateAppWallet(account)
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.balances["adm-app"] = 5000 * 1000
	fake.mu.Unlock()
	collector, _ := bot.P2PSender(111)

	c, _, err := bot.CollectCreate("dca", collector, app, 2000, 100000, "sale", "order-0001", 280)
	if err != nil || c.PayerAccountID != account || c.PayerTelegramID != 0 {
		t.Fatalf("create: %v %+v", err, c)
	}
	tr, err := bot.CollectCharge(c.ID, app)
	if err != nil || tr.Status != P2PCompleted {
		t.Fatalf("charge: %v %+v", err, tr)
	}
	if fake.sats("adm-app") != 3000 || fake.sats("adm-alice") != 52000 {
		t.Fatalf("balances app=%d alice=%d", fake.sats("adm-app"), fake.sats("adm-alice"))
	}
	// Someone else can't pay it.
	if _, err := bot.CollectCharge(c.ID, collector); err == nil {
		t.Fatal("another user paid the collect request")
	}
}

func TestLNbitsAppUsername(t *testing.T) {
	name := lnbitsAppUsername("0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e")
	if name != "a0b7d0c1e2f3a4b5c8d9" || len(name) != 20 {
		t.Fatalf("got %q", name)
	}
}

// Messages to a wallet without Telegram are skipped, not sent or panicking.
func TestNoRecipient(t *testing.T) {
	var none *tb.User
	if !noRecipient(none) || !noRecipient(nil) || !noRecipient(&tb.User{}) || noRecipient(&tb.User{ID: 5}) {
		t.Fatal("noRecipient")
	}
	if GetUserStr(nil) != "unknown" || DisplayName(nil) != "" {
		t.Fatal("nil-safe names")
	}
}

// A create that failed after LNbits made the user finishes on the next try,
// with the same LNbits user.
func TestAppWalletResumesCreate(t *testing.T) {
	bot, fake := appWalletBot(t)
	account := "0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"
	fake.failWallets = 2 // the read inside CreateUserWithInitialWallet and ours
	if _, _, err := bot.CreateAppWallet(account); err == nil {
		t.Fatal("create with LNbits failing worked")
	}
	if _, err := GetUserByAccountID(account, *bot); err == nil {
		t.Fatal("an unfinished wallet can be looked up")
	}
	u, created, err := bot.CreateAppWallet(account)
	if err != nil || !created || u.Wallet.ID != "w-app" || u.ID != "lnb-app" || fake.newUsers != 1 {
		t.Fatalf("resume: created=%v err=%v lnbits users=%d", created, err, fake.newUsers)
	}
	// The first try stopped before LNbits' rename, so the resume names it
	if want := "app " + account; fake.renamedTo != want || u.Wallet.Name != want {
		t.Fatalf("wallet named %q (stored %q), want %q", fake.renamedTo, u.Wallet.Name, want)
	}
}

// A version-5 account ID belongs to a Telegram wallet, so an app wallet can't take one.
func TestAppWalletRefusesTelegramAccountIDs(t *testing.T) {
	bot, fake := appWalletBot(t)
	for _, id := range []string{TelegramAccountID(111), TelegramAccountID(424242)} {
		if _, _, err := bot.CreateAppWallet(id); err == nil {
			t.Fatalf("%s accepted", id)
		}
	}
	if fake.newUsers != 0 {
		t.Fatal("LNbits was asked for a user")
	}
}
