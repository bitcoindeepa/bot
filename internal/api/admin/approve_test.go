package admin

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

	"github.com/LightningTipBot/LightningTipBot/internal/api"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram"
	"github.com/eko/gocache/store"
	"github.com/gorilla/mux"
	gocache "github.com/patrickmn/go-cache"
	tb "gopkg.in/lightningtipbot/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// approveLNbits is LNbits (and Telegram) for the admin approve tests. Wallet
// "x" has the keys adm-x and in-x.
type approveLNbits struct {
	sync.Mutex
	sats     map[string]int64
	invoices map[string]struct {
		to   string
		sats int64
	}
	paid   map[string]string // payment hash → paying wallet
	pays   int
	lose   bool              // Pay moves the sats, answers 502, and LNbits stays down
	refuse bool              // Pay answers 520 and moves nothing
	down   bool              // every LNbits call fails
	onPay  func(hash string) // runs when a pay request arrives
}

func (f *approveLNbits) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	k := r.Header.Get("X-Api-Key")
	wallet := k[strings.Index(k, "-")+1:]
	switch {
	case k != "" && f.down:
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
			f.invoices[h] = struct {
				to   string
				sats int64
			}{wallet, b.Amount}
			json.NewEncoder(w).Encode(lnbits.Invoice{PaymentHash: h, PaymentRequest: "lnfake" + h})
			return
		}
		h := strings.TrimPrefix(b.Bolt11, "lnfake")
		if f.onPay != nil {
			f.onPay(h)
		}
		if f.refuse {
			w.WriteHeader(520)
			json.NewEncoder(w).Encode(map[string]string{"detail": "no route", "status": "failed"})
			return
		}
		inv := f.invoices[h]
		f.sats[wallet] -= inv.sats
		f.sats[inv.to] += inv.sats
		f.paid[h] = wallet
		f.pays++
		if f.lose {
			f.down = true
			w.WriteHeader(502)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"payment_hash": h, "status": "success"})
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

// approveService has dca (@dcauser, 111111) with 100,000 sats and bob
// (@bobuser, 222222) with none, and a 5,000 sat send from dca to bob waiting
// for an admin.
func approveService(t *testing.T) (Service, *approveLNbits, *api.PendingTransaction) {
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
	if err := users.AutoMigrate(&lnbits.User{}, &lnbits.SavingsPot{}); err != nil {
		t.Fatal(err)
	}
	if err := txs.AutoMigrate(&telegram.Transaction{}); err != nil {
		t.Fatal(err)
	}
	f := &approveLNbits{sats: map[string]int64{"dca": 100000}, paid: map[string]string{}, invoices: map[string]struct {
		to   string
		sats int64
	}{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	for name, id := range map[string]int64{"dca": 111111, "bob": 222222} {
		u := &lnbits.User{Name: name, ID: "lnb-" + name, AccountID: telegram.TelegramAccountID(id), Initialized: true,
			AnonID: name, AnonIDSha256: name, UUID: name, Telegram: &tb.User{ID: id, Username: name + "user"},
			Wallet: &lnbits.Wallet{ID: "w-" + name, Adminkey: "adm-" + name, Inkey: "in-" + name}}
		if err := users.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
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
	dca, _ := telegram.GetUserByTelegramID(111111, *bot)
	bob, _ := telegram.GetUserByTelegramID(222222, *bot)
	pt := api.NewPendingTransaction(&api.SendRequest{To: "222222", Amount: 5000, Memo: "payout 7"}, dca, bob, "")
	if err := pt.SaveToDB(bot); err != nil {
		t.Fatal(err)
	}
	return New(bot), f, pt
}

func (s Service) approve(id string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := mux.SetURLVars(httptest.NewRequest("POST", "/admin/pending/"+id+"/approve", nil), map[string]string{"id": id})
	s.ApprovePendingTransaction(rec, r)
	return rec
}

func (s Service) load(t *testing.T, id string) *api.PendingTransaction {
	t.Helper()
	pt, err := api.LoadPendingTransaction(id, s.bot)
	if err != nil {
		t.Fatal(err)
	}
	return pt
}

// The hash is stored before the transfer is paid, and the request ends
// executed with it.
func TestAdminApproveRecordsHashBeforePaying(t *testing.T) {
	s, f, pt := approveService(t)
	// What is stored when the pay request arrives (read from bunt itself).
	var status, hash, paying string
	f.onPay = func(h string) {
		paying = h
		at := &api.PendingTransaction{Base: storage.New(storage.ID(pt.ID))}
		if err := s.bot.Bunt.Get(at); err != nil {
			t.Errorf("load at pay time: %v", err)
			return
		}
		status, hash = at.Status, at.PaymentHash
	}
	if rec := s.approve(pt.ID); rec.Code != 200 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if status != api.StatusInFlight || hash == "" || hash != paying {
		t.Fatalf("when paid: %s %q (paying %q); want in_flight with the hash", status, hash, paying)
	}
	if got := s.load(t, pt.ID); got.Status != api.StatusExecuted || got.PaymentHash != hash {
		t.Fatalf("after: %s %q, want executed %q", got.Status, got.PaymentHash, hash)
	}
	if f.sats["bob"] != 5000 {
		t.Fatalf("bob has %d", f.sats["bob"])
	}
}

// The payment went through but its answer was lost and LNbits is down: the
// request stays in flight with its hash, is not reported failed, and can't be
// approved again.
func TestAdminApproveUnresolvedStaysInFlight(t *testing.T) {
	s, f, pt := approveService(t)
	f.lose = true
	if rec := s.approve(pt.ID); rec.Code != http.StatusAccepted {
		t.Fatalf("approve: %d %s, want 202", rec.Code, rec.Body)
	}
	got := s.load(t, pt.ID)
	if got.Status != api.StatusInFlight || got.PaymentHash == "" {
		t.Fatalf("after: %s %q, want in_flight with the hash", got.Status, got.PaymentHash)
	}
	f.Lock()
	f.down = false
	f.Unlock()
	if rec := s.approve(pt.ID); rec.Code != http.StatusBadRequest {
		t.Fatalf("second approve: %d, want 400", rec.Code)
	}
	if f.pays != 1 || f.sats["bob"] != 5000 {
		t.Fatalf("paid %d times, bob has %d", f.pays, f.sats["bob"])
	}
}

// LNbits refused the payment: nothing was sent, and the request says failed.
func TestAdminApproveRefusedIsFailed(t *testing.T) {
	s, f, pt := approveService(t)
	f.refuse = true
	if rec := s.approve(pt.ID); rec.Code != http.StatusInternalServerError {
		t.Fatalf("approve: %d %s, want 500", rec.Code, rec.Body)
	}
	if got := s.load(t, pt.ID); got.Status != api.StatusFailed {
		t.Fatalf("after: %s, want failed", got.Status)
	}
	if f.pays != 0 || f.sats["bob"] != 0 {
		t.Fatalf("paid %d times, bob has %d", f.pays, f.sats["bob"])
	}
}
