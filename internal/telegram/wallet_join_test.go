package telegram

import (
	stderrors "errors"
	"strconv"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/tidwall/buntdb"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

const joinAccount = "0b7d0c1e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"

// joinBot is appWalletBot with an app wallet (joinAccount) holding appSats.
// Telegram user 111 (alice) has a Telegram wallet with 50,000 sats.
func joinBot(t *testing.T, appSats int64) (*TipBot, *fakeLNbits) {
	t.Helper()
	withP2PConfig(t)
	bot, fake := appWalletBot(t)
	if err := bot.DB.Users.AutoMigrate(&lnbits.StandingOrder{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bot.CreateAppWallet(joinAccount); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.balances["adm-app"] = appSats * 1000
	fake.mu.Unlock()
	return bot, fake
}

var alice = &tb.User{ID: 111, FirstName: "Alice", Username: "alice", LanguageCode: "en"}

func p2pCode(err error) string {
	var pe *P2PError
	if stderrors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func countJoinRows(t *testing.T, bot *TipBot) int64 {
	t.Helper()
	var n int64
	bot.DB.Transactions.Model(&Transaction{}).Where("type = ? AND success = ?", "wallet_join", true).Count(&n)
	return n
}

func loadRow(t *testing.T, bot *TipBot, name string) *lnbits.User {
	t.Helper()
	u := &lnbits.User{}
	if err := bot.DB.Users.Where("name = ?", name).First(u).Error; err != nil {
		t.Fatal(err)
	}
	return u
}

// Every way of finding Telegram user id's wallet finds the one with this
// account ID.
func assertTelegramFinds(t *testing.T, bot *TipBot, id int64, username, account string) {
	t.Helper()
	if u, err := GetUserByTelegramID(id, *bot); err != nil || AccountIDOf(u) != account {
		t.Fatalf("GetUserByTelegramID: %v %+v", err, u)
	}
	if u, err := GetLnbitsUser(&tb.User{ID: id}, *bot); err != nil || AccountIDOf(u) != account {
		t.Fatalf("GetLnbitsUser: %v %+v", err, u)
	}
	if u, err := GetLnbitsUserWithSettings(&tb.User{ID: id}, *bot); err != nil || AccountIDOf(u) != account {
		t.Fatalf("GetLnbitsUserWithSettings: %v %+v", err, u)
	}
	if u, err := GetUser(&tb.User{ID: id, Username: username}, *bot); err != nil || AccountIDOf(u) != account {
		t.Fatalf("GetUser: %v %+v", err, u)
	}
	if u, err := GetUserByRef(strconv.FormatInt(id, 10), *bot); err != nil || AccountIDOf(u) != account {
		t.Fatalf("GetUserByRef: %v %+v", err, u)
	}
	if username != "" {
		if u, err := GetUserByTelegramUsername(username, *bot); err != nil || AccountIDOf(u) != account {
			t.Fatalf("GetUserByTelegramUsername: %v %+v", err, u)
		}
	}
	if u, err := bot.P2PSender(id); err != nil || AccountIDOf(u) != account {
		t.Fatalf("P2PSender: %v %+v", err, u)
	}
}

// A Telegram user without a wallet: the app wallet just gets their
// Telegram ID, and /init then finds it instead of making a wallet.
func TestJoinWithoutTelegramWallet(t *testing.T) {
	bot, fake := joinBot(t, 700)
	bob := &tb.User{ID: 222, FirstName: "Bob", Username: "bob"}

	j, err := bot.JoinTelegramWallet(bob, joinAccount)
	if err != nil || j.MovedSats != 0 || j.RetiredAccountID != "" || TelegramIDOf(j.Wallet) != 222 || AccountIDOf(j.Wallet) != joinAccount {
		t.Fatalf("join: %v %+v", err, j)
	}
	app := loadRow(t, bot, joinAccount)
	if app.Telegram.FirstName != "Bob" || app.Telegram.Username != "bob" || app.LimitsKey != joinAccount || UserKey(app) != joinAccount {
		t.Fatalf("app wallet after join: %+v key %s", app.Telegram, app.LimitsKey)
	}
	assertTelegramFinds(t, bot, 222, "bob", joinAccount)

	// /init finds it: no new LNbits user.
	users := fake.newUsers
	u, created, _, err := bot.P2PInit(bob, "")
	if err != nil || created || AccountIDOf(u) != joinAccount || fake.newUsers != users {
		t.Fatalf("init after join: %v created=%v %+v", err, created, u)
	}
	// A repeat is a no-op.
	j, err = bot.JoinTelegramWallet(bob, joinAccount)
	if err != nil || j.MovedSats != 0 || j.RetiredAccountID != "" {
		t.Fatalf("repeat: %v %+v", err, j)
	}
	if fake.sats("adm-app") != 700 {
		t.Fatalf("app balance %d", fake.sats("adm-app"))
	}
}

// Both wallets have sats: the Telegram wallet's whole balance moves, it is
// retired, and Telegram finds the app wallet from then on.
func TestJoinMovesBalanceAndRetires(t *testing.T) {
	bot, fake := joinBot(t, 1000)
	staleApp, _ := GetUserByAccountID(joinAccount, *bot) // loaded before the join
	staleOld, _ := GetUserByTelegramID(111, *bot)

	j, err := bot.JoinTelegramWallet(alice, joinAccount)
	if err != nil {
		t.Fatal(err)
	}
	if j.MovedSats != 50000 || j.RetiredAccountID != TelegramAccountID(111) || TelegramIDOf(j.Wallet) != 111 {
		t.Fatalf("join: %+v", j)
	}
	if fake.sats("adm-alice") != 0 || fake.sats("adm-app") != 51000 {
		t.Fatalf("balances old=%d app=%d", fake.sats("adm-alice"), fake.sats("adm-app"))
	}
	// One transfer, with the join memo in LNbits and in the bot's history.
	if n := countJoinRows(t, bot); n != 1 {
		t.Fatalf("%d join transfers", n)
	}
	var row Transaction
	bot.DB.Transactions.Where("type = ?", "wallet_join").First(&row)
	if row.Memo != JoinMemo || row.FromAccount != TelegramAccountID(111) || row.ToAccount != joinAccount || row.Amount != 50000 {
		t.Fatalf("history row %+v", row)
	}
	for _, memo := range fake.paid {
		if memo != JoinMemo {
			t.Fatalf("LNbits memo %q", memo)
		}
	}

	// The old wallet is retired: kept, but not found by anything.
	old := loadRow(t, bot, "111")
	if !old.Retired() || old.RetiredInto != joinAccount || old.RetiredTelegramID != 111 || TelegramIDOf(old) != 0 || old.Telegram.Username != "" || old.Wallet.ID != "w-alice" {
		t.Fatalf("old wallet %+v %+v", old, old.Telegram)
	}
	assertTelegramFinds(t, bot, 111, "alice", joinAccount)
	if _, err := GetUserByAccountID(TelegramAccountID(111), *bot); err == nil {
		t.Fatal("retired wallet found by account ID")
	}
	if _, err := bot.P2PResolve(TelegramAccountID(111)); err == nil {
		t.Fatal("retired wallet can receive")
	}

	// Copies loaded before the join can't undo it.
	if err := UpdateUserRecord(staleOld, *bot); !stderrors.Is(err, lnbits.ErrWalletRetired) {
		t.Fatalf("stale save of the retired wallet: %v", err)
	}
	if err := UpdateUserRecord(staleApp, *bot); err != nil {
		t.Fatal(err)
	}
	if TelegramIDOf(loadRow(t, bot, joinAccount)) != 111 {
		t.Fatal("a stale save detached Telegram from the app wallet")
	}
	other := &lnbits.User{Name: joinAccount, ID: staleApp.ID, AccountID: joinAccount, Wallet: staleApp.Wallet, Telegram: &tb.User{ID: 999}}
	if err := bot.DB.Users.Save(other).Error; !stderrors.Is(err, lnbits.ErrTelegramChanged) {
		t.Fatalf("save with another Telegram ID: %v", err)
	}
	// A copy of the retired wallet can't send or receive.
	app, _ := GetUserByAccountID(joinAccount, *bot)
	fake.mu.Lock()
	fake.balances["adm-alice"] = 10 * 1000 // a stray payment
	fake.mu.Unlock()
	if ok, _ := NewTransaction(bot, staleOld, app, 5).Send(); ok {
		t.Fatal("a retired wallet sent")
	}
	if ok, _ := NewTransaction(bot, app, staleOld, 5).Send(); ok {
		t.Fatal("a retired wallet received")
	}
	// The start-up migration leaves it alone.
	if err := migrateAccountIDs(bot.DB.Users); err != nil {
		t.Fatal(err)
	}
	assertTelegramFinds(t, bot, 111, "alice", joinAccount)

	// A repeat answers like a no-op.
	j, err = bot.JoinTelegramWallet(alice, joinAccount)
	if err != nil || j.MovedSats != 0 || j.RetiredAccountID != "" || countJoinRows(t, bot) != 1 {
		t.Fatalf("repeat: %v %+v", err, j)
	}
}

// A crash after the money moved and before the old wallet was retired: the
// retry finishes the job without moving anything again.
func TestJoinRetryAfterCrashBeforeRetire(t *testing.T) {
	bot, fake := joinBot(t, 0)
	crash := stderrors.New("crash")
	joinBeforeRetire = func() error { return crash }
	t.Cleanup(func() { joinBeforeRetire = func() error { return nil } })

	if _, err := bot.JoinTelegramWallet(alice, joinAccount); err != crash {
		t.Fatalf("first try: %v", err)
	}
	if fake.sats("adm-alice") != 0 || fake.sats("adm-app") != 50000 || countJoinRows(t, bot) != 1 {
		t.Fatalf("after crash: old=%d app=%d", fake.sats("adm-alice"), fake.sats("adm-app"))
	}
	if loadRow(t, bot, "111").Retired() || TelegramIDOf(loadRow(t, bot, joinAccount)) != 0 {
		t.Fatal("retired before the crash point")
	}

	joinBeforeRetire = func() error { return nil }
	j, err := bot.JoinTelegramWallet(alice, joinAccount)
	if err != nil || j.MovedSats != 50000 || j.RetiredAccountID != TelegramAccountID(111) {
		t.Fatalf("retry: %v %+v", err, j)
	}
	if fake.sats("adm-alice") != 0 || fake.sats("adm-app") != 50000 || countJoinRows(t, bot) != 1 {
		t.Fatalf("after retry: old=%d app=%d rows=%d", fake.sats("adm-alice"), fake.sats("adm-app"), countJoinRows(t, bot))
	}
	assertTelegramFinds(t, bot, 111, "alice", joinAccount)
}

// A crash in the middle of a transfer (paid, outcome not recorded): the
// retry asks LNbits, counts it, and doesn't pay again.
func TestJoinResumesCutOffTransfer(t *testing.T) {
	bot, fake := joinBot(t, 0)
	old, _ := GetUserByTelegramID(111, *bot)
	app, _ := GetUserByAccountID(joinAccount, *bot)
	rec := &walletJoin{Base: storage.New(storage.ID(walletJoinKey(111))), TelegramID: 111, FromName: "111",
		FromAccountID: AccountIDOf(old), ToAccountID: joinAccount, Completed: map[string]int64{}}
	tr := &P2PTransfer{Base: storage.New(storage.ID(joinTransferID(rec, 1))), Kind: P2PKindInternal, Status: P2PProcessing,
		FromAccountID: AccountIDOf(old), FromUserKey: UserKey(old), ToAccountID: joinAccount, ToUserKey: UserKey(app),
		Amount: 50000, Memo: JoinMemo}
	rec.Transfers = []string{tr.ID}
	if err := bot.walletJoinSave(rec); err != nil {
		t.Fatal(err)
	}
	inv, err := app.Wallet.Invoice(lnbits.InvoiceParams{Amount: 50000, Memo: JoinMemo}, bot.Client)
	if err != nil {
		t.Fatal(err)
	}
	tr.InternalPaymentHash = inv.PaymentHash
	if err := bot.p2pSave(tr); err != nil || !bot.p2pClaim(tr) {
		t.Fatal("save/claim")
	}
	if _, err := old.Wallet.Pay(lnbits.PaymentParams{Out: true, Bolt11: inv.PaymentRequest}, bot.Client); err != nil {
		t.Fatal(err)
	}
	// ... and the bot stopped here.

	j, err := bot.JoinTelegramWallet(alice, joinAccount)
	if err != nil || j.MovedSats != 50000 || j.RetiredAccountID != TelegramAccountID(111) {
		t.Fatalf("resume: %v %+v", err, j)
	}
	if fake.sats("adm-alice") != 0 || fake.sats("adm-app") != 50000 || len(fake.paid) != 1 {
		t.Fatalf("old=%d app=%d payments=%d", fake.sats("adm-alice"), fake.sats("adm-app"), len(fake.paid))
	}
	if got, _ := bot.P2PGet(tr.ID); got.Status != P2PCompleted {
		t.Fatalf("transfer %s", got.Status)
	}
}

// Anything pending on the Telegram wallet stops the join before any money
// moves, with telegram_wallet_busy.
func TestJoinBusy(t *testing.T) {
	cases := map[string]func(t *testing.T, bot *TipBot, fake *fakeLNbits){
		"savings pot": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			old, _ := GetUserByTelegramID(111, *bot)
			if err := bot.DB.Users.Create(&lnbits.SavingsPot{ID: "pot-1", UserID: old.ID, Name: "trip", Balance: 100}).Error; err != nil {
				t.Fatal(err)
			}
		},
		"standing order": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			old, _ := GetUserByTelegramID(111, *bot)
			if err := bot.DB.Users.Create(&lnbits.StandingOrder{ID: "so-1", UserID: old.ID, PotName: "trip", DayOfMonth: 1, Amount: 10, Active: true}).Error; err != nil {
				t.Fatal(err)
			}
		},
		"unpaid invoice": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			fake.payments["adm-alice"] = []lnbits.Payment{{Pending: true, Amount: 21000, Bolt11: testInvoice(t, 21000, time.Now(), time.Hour), PaymentHash: "aa"}}
		},
		"payment in flight": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			fake.payments["adm-alice"] = []lnbits.Payment{{Status: "pending", Amount: -21000, PaymentHash: "bb"}}
		},
		"p2p transfer": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			old, _ := GetUserByTelegramID(111, *bot)
			tr := &P2PTransfer{Base: storage.New(storage.ID(newP2PID())), Kind: P2PKindInvoice, Status: P2PInFlight,
				FromTelegramID: 111, FromAccountID: AccountIDOf(old), FromUserKey: UserKey(old), Amount: 10, PaymentHash: "cc"}
			t.Cleanup(p2pTrack(tr.ID)) // running: refresh leaves it alone
			if err := bot.p2pSave(tr); err != nil {
				t.Fatal(err)
			}
		},
		"collect request": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			old, _ := GetUserByTelegramID(111, *bot)
			c := &CollectRequest{Base: storage.New(storage.ID(newCollectID())), Status: CollectPending, PayerTelegramID: 111,
				PayerAccountID: AccountIDOf(old), PayerUserKey: UserKey(old), Amount: 10, ExpiresAt: time.Now().Add(time.Minute)}
			if err := bot.collectSave(c); err != nil {
				t.Fatal(err)
			}
		},
		"approval": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			old, _ := GetUserByTelegramID(111, *bot)
			a := &APIApprovalData{Base: storage.New(storage.ID("api-111-10-abcde")), FromUser: old, Amount: 10, ExpiresAt: time.Now().Add(time.Hour)}
			if err := a.Set(a, bot.Bunt); err != nil {
				t.Fatal(err)
			}
		},
		"send waiting for approval": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			// api.PendingTransaction, as the API stores it.
			v := `{"id":"pending-alice-bob-10-1","from_account_id":"` + TelegramAccountID(111) + `","status":"pending","expiry_time":"` +
				time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`
			if err := bot.Bunt.Update(func(tx *buntdb.Tx) error { _, _, err := tx.Set("pending-alice-bob-10-1", v, nil); return err }); err != nil {
				t.Fatal(err)
			}
		},
		"reservation": func(t *testing.T, bot *TipBot, fake *fakeLNbits) {
			old, _ := GetUserByTelegramID(111, *bot)
			r, _, err := bot.ReserveBalance(old, 10)
			if err != nil || r == nil {
				t.Fatal(err)
			}
			t.Cleanup(r.Release)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			bot, fake := joinBot(t, 0)
			setup(t, bot, fake)
			_, err := bot.JoinTelegramWallet(alice, joinAccount)
			if p2pCode(err) != "telegram_wallet_busy" {
				t.Fatalf("got %v", err)
			}
			if fake.sats("adm-alice") != 50000 || fake.sats("adm-app") != 0 || loadRow(t, bot, "111").Retired() {
				t.Fatal("money moved or the wallet was retired")
			}
			assertTelegramFinds(t, bot, 111, "alice", TelegramAccountID(111))
		})
	}

	// An expired invoice isn't pending any more.
	bot, fake := joinBot(t, 0)
	fake.payments["adm-alice"] = []lnbits.Payment{{Pending: true, Amount: 21000, Bolt11: testInvoice(t, 21000, time.Now().Add(-2*time.Hour), time.Hour), PaymentHash: "dd"}}
	if j, err := bot.JoinTelegramWallet(alice, joinAccount); err != nil || j.MovedSats != 50000 {
		t.Fatalf("expired invoice: %v %+v", err, j)
	}
}

func TestJoinRefusals(t *testing.T) {
	bot, fake := joinBot(t, 0)
	for _, id := range []string{"", "nope", TelegramAccountID(111), "0B7D0C1E-2F3A-4B5C-8D9E-0F1A2B3C4D5E"} {
		if _, err := bot.JoinTelegramWallet(alice, id); p2pCode(err) != "invalid_account_id" {
			t.Fatalf("%q: %v", id, err)
		}
	}
	if _, err := bot.JoinTelegramWallet(alice, "11111111-2222-4333-8444-555555555555"); p2pCode(err) != "account_not_found" {
		t.Fatalf("unknown account: %v", err)
	}
	if _, err := bot.JoinTelegramWallet(&tb.User{ID: 5, IsBot: true}, joinAccount); p2pCode(err) != "sender_not_allowed" {
		t.Fatalf("bot account: %v", err)
	}

	// Bob joins the app wallet; then alice can't.
	if _, err := bot.JoinTelegramWallet(&tb.User{ID: 222, Username: "bob"}, joinAccount); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.JoinTelegramWallet(alice, joinAccount); p2pCode(err) != "account_has_telegram" {
		t.Fatalf("taken wallet: %v", err)
	}
	// Bob is on an app wallet now, so he can't join a second one.
	second := "22222222-3333-4444-8555-666666666666"
	if _, _, err := bot.CreateAppWallet(second); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.JoinTelegramWallet(&tb.User{ID: 222}, second); p2pCode(err) != "telegram_in_use" {
		t.Fatalf("second app wallet: %v", err)
	}
	// Alice has a join to another wallet open: only that one can finish.
	rec := &walletJoin{Base: storage.New(storage.ID(walletJoinKey(111))), TelegramID: 111, FromName: "111", ToAccountID: joinAccount, Completed: map[string]int64{}}
	if err := bot.walletJoinSave(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.JoinTelegramWallet(alice, second); p2pCode(err) != "telegram_in_use" {
		t.Fatalf("open join elsewhere: %v", err)
	}
	if fake.sats("adm-alice") != 50000 {
		t.Fatal("money moved")
	}
}

func TestJoinLNbitsDown(t *testing.T) {
	bot, fake := joinBot(t, 0)
	fake.mu.Lock()
	fake.failInfo = true
	fake.mu.Unlock()
	if _, err := bot.JoinTelegramWallet(alice, joinAccount); p2pCode(err) != "wallet_unavailable" {
		t.Fatalf("got %v", err)
	}
	if loadRow(t, bot, "111").Retired() {
		t.Fatal("retired without moving the balance")
	}
	fake.mu.Lock()
	fake.failInfo = false
	fake.mu.Unlock()
	if j, err := bot.JoinTelegramWallet(alice, joinAccount); err != nil || j.MovedSats != 50000 {
		t.Fatalf("retry: %v %+v", err, j)
	}
}
