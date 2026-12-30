package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
)

const (
	reconHashA = "aa00000000000000000000000000000000000000000000000000000000000000"
	reconHashB = "bb00000000000000000000000000000000000000000000000000000000000000"
	// From the BOLT11 spec examples: 250,000 sats, hash 0001..0102.
	reconInvoice     = "lnbc2500u1pvjluezpp5qqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqypqdq5xysxxatsyp3k7enxv4jsxqzpuaztrnwngzn3kdzw5hydlzf03qdgm2hdq27cqv3agm2awhz5se903vruatfhq77w3ls4evs3ch9zw97j25emudupq63nyw24cg27h2rspfj9srp"
	reconInvoiceHash = "0001020304050607080900010203040506070809000102030405060708090102"
)

// reconFixture is a reconciler over an in-memory Bunt with a stubbed lnbits
// lookup and a clock the test moves.
type reconFixture struct {
	r            *paymentReconciler
	clock        time.Time
	mu           sync.Mutex
	states       map[string]lnbits.PaymentState // hash -> what lnbits answers
	missing      map[string]bool                // hash -> lnbits answers 404
	lookupErr    error
	checks       map[string]int
	returned     []PaymentWatch
	delivered    []PaymentWatch
	stillPending []PaymentWatch
}

func newReconFixture(t *testing.T) *reconFixture {
	t.Helper()
	bot := buntBot(t)
	f := &reconFixture{
		clock:   time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		states:  map[string]lnbits.PaymentState{},
		missing: map[string]bool{},
		checks:  map[string]int{},
	}
	f.r = &paymentReconciler{
		db: bot.Bunt,
		check: func(_ context.Context, w lnbits.Wallet, hash string) (lnbits.PaymentSettlement, bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.checks[hash]++
			if f.lookupErr != nil {
				return lnbits.PaymentSettlement{}, false, f.lookupErr
			}
			if f.missing[hash] {
				return lnbits.PaymentSettlement{}, false, nil
			}
			return lnbits.PaymentSettlement{State: f.states[hash]}, true, nil
		},
		user: func(walletID string) (*lnbits.User, error) {
			if walletID == "gone" {
				return nil, nil
			}
			return &lnbits.User{Name: "u-" + walletID, Wallet: &lnbits.Wallet{ID: walletID}}, nil
		},
		tell: func(u *lnbits.User, p PaymentWatch, e paymentEvent) {
			f.mu.Lock()
			defer f.mu.Unlock()
			switch e {
			case paymentEventReturned:
				f.returned = append(f.returned, p)
			case paymentEventDelivered:
				f.delivered = append(f.delivered, p)
			case paymentEventStillPending:
				f.stillPending = append(f.stillPending, p)
			}
		},
		minAge: 75 * time.Second,
		now:    func() time.Time { return f.clock },
	}
	return f
}

// send tracks a payment and marks its pay request returned, as Wallet.Pay does.
func (f *reconFixture) send(wallet, hash string, msat int64) {
	f.r.Track(wallet, hash, msat)
	f.r.Sent(wallet, hash, false)
}

func (f *reconFixture) tracked(wallet, hash string) bool {
	ok, _ := f.r.db.Exists(&PaymentWatch{WalletID: wallet, PaymentHash: hash})
	return ok
}

func (f *reconFixture) pass() reconcileResult { return f.r.pass(context.Background()) }

// passLater runs a pass once every open payment is due again.
func (f *reconFixture) passLater() reconcileResult {
	f.clock = f.clock.Add(paymentRecheckMax)
	return f.pass()
}

// pending -> failed: the sats are reported back once, and running the job
// again does nothing.
func TestReconcileFailedReturnsOnce(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 12_345_000)
	f.states[reconHashA] = lnbits.PaymentStatePending
	f.clock = f.clock.Add(2 * time.Minute)

	if res := f.pass(); res.Pending != 1 || res.Returned != 0 || len(f.returned) != 0 {
		t.Fatalf("still pending: %+v, returned %v", res, f.returned)
	}
	if !f.tracked("w1", reconHashA) {
		t.Fatal("a pending payment was forgotten")
	}

	f.states[reconHashA] = lnbits.PaymentStateFailed // the node gave up
	if res := f.passLater(); res.Returned != 1 {
		t.Fatalf("failed payment not returned: %+v", res)
	}
	if len(f.returned) != 1 || f.returned[0].AmountMsat != 12_345_000 || f.returned[0].WalletID != "w1" {
		t.Fatalf("returned = %+v", f.returned)
	}
	if f.tracked("w1", reconHashA) {
		t.Error("a resolved payment is still tracked")
	}

	for i := 0; i < 3; i++ {
		if res := f.pass(); res != (reconcileResult{}) {
			t.Fatalf("re-run %d did something: %+v", i, res)
		}
	}
	if len(f.returned) != 1 || f.checks[reconHashA] != 2 {
		t.Errorf("after re-runs: returned %d times, %d lookups", len(f.returned), f.checks[reconHashA])
	}

	// A retry of the same invoice is a new attempt: if it fails too, that
	// failure is reported, once.
	f.send("w1", reconHashA, 12_345_000)
	f.clock = f.clock.Add(2 * time.Minute)
	f.pass()
	f.pass()
	if len(f.returned) != 2 {
		t.Errorf("retry failure reported %d times in total, want 2", len(f.returned))
	}
}

// pending -> settled is never reported as returned.
func TestReconcileSettledNeverReturns(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 5_000_000)
	f.states[reconHashA] = lnbits.PaymentStatePending
	f.clock = f.clock.Add(2 * time.Minute)
	f.pass()
	f.states[reconHashA] = lnbits.PaymentStateSettled
	if res := f.passLater(); res.Settled != 1 || res.Returned != 0 {
		t.Fatalf("settled: %+v", res)
	}
	f.pass()
	if len(f.returned) != 0 || f.tracked("w1", reconHashA) {
		t.Errorf("settled payment: returned %v, tracked %v", f.returned, f.tracked("w1", reconHashA))
	}
}

// Anything short of lnbits saying failed or settled leaves the payment
// alone: pending, an answer it cannot classify, or a lookup error.
func TestReconcileUnsureLeavesPaymentAlone(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 1000)
	f.send("w2", reconHashB, 1000)
	f.states[reconHashA] = lnbits.PaymentStatePending
	f.states[reconHashB] = lnbits.PaymentStateUnknown
	f.clock = f.clock.Add(2 * time.Minute)
	for i := 0; i < 3; i++ {
		if res := f.passLater(); res.Pending != 2 || res.Returned != 0 {
			t.Fatalf("pass %d: %+v", i, res)
		}
	}
	f.lookupErr = errors.New("lnbits down")
	if res := f.passLater(); res.Pending != 2 {
		t.Fatalf("lookup error: %+v", res)
	}
	if len(f.returned) != 0 || !f.tracked("w1", reconHashA) || !f.tracked("w2", reconHashB) {
		t.Errorf("unsure payments changed: returned %v", f.returned)
	}
}

// A payment is left to its caller until the caller has stopped waiting.
func TestReconcileWaitsForCaller(t *testing.T) {
	f := newReconFixture(t)
	f.states[reconHashA] = lnbits.PaymentStateFailed
	f.r.Track("w1", reconHashA, 1000) // pay request still running

	f.clock = f.clock.Add(5 * time.Minute)
	f.pass()
	if f.checks[reconHashA] != 0 {
		t.Fatal("checked a payment whose pay request is still running")
	}
	f.r.Sent("w1", reconHashA, false)
	f.clock = f.clock.Add(60 * time.Second)
	f.pass()
	if f.checks[reconHashA] != 0 {
		t.Fatal("checked a payment its caller may still be waiting on")
	}
	f.clock = f.clock.Add(20 * time.Second)
	if res := f.pass(); res.Returned != 1 {
		t.Fatalf("not checked once the caller stopped waiting: %+v", res)
	}

	// A pay request that never returned (the bot restarted) is checked
	// after paymentUnsentCheckAfter.
	f.states[reconHashB] = lnbits.PaymentStateFailed
	f.r.Track("w2", reconHashB, 1000)
	f.clock = f.clock.Add(paymentUnsentCheckAfter)
	if res := f.pass(); res.Returned != 1 {
		t.Fatalf("unsent payment not checked: %+v", res)
	}
}

// A caller that saw the outcome and told the user resolves the payment, so
// the user is not told twice.
func TestReconcileSkipsResolvedByCaller(t *testing.T) {
	f := newReconFixture(t)
	f.states[reconHashA] = lnbits.PaymentStateFailed
	f.send("w1", reconHashA, 1000)
	f.r.Resolved("w1", reconHashA)
	f.clock = f.clock.Add(time.Hour)
	f.pass()
	if f.checks[reconHashA] != 0 || len(f.returned) != 0 {
		t.Errorf("resolved payment checked %d times, returned %v", f.checks[reconHashA], f.returned)
	}
}

// lnbits has no record: nothing was debited. Forget it, but only once the pay
// request cannot still be on its way, and never report sats back.
func TestReconcileMissingPayment(t *testing.T) {
	f := newReconFixture(t)
	f.missing[reconHashA] = true
	f.send("w1", reconHashA, 1000)
	f.clock = f.clock.Add(2 * time.Minute)
	if res := f.pass(); res.Pending != 1 || !f.tracked("w1", reconHashA) {
		t.Fatalf("young missing payment: %+v", res)
	}
	f.clock = f.clock.Add(paymentForgetMissingAfter)
	if res := f.pass(); res.Forgotten != 1 || f.tracked("w1", reconHashA) {
		t.Fatalf("old missing payment: %+v", res)
	}
	if len(f.returned) != 0 {
		t.Errorf("missing payment reported back: %v", f.returned)
	}
}

// A wallet that no bot user owns is forgotten without a lookup.
func TestReconcileUnknownWallet(t *testing.T) {
	f := newReconFixture(t)
	f.send("gone", reconHashA, 1000)
	f.clock = f.clock.Add(time.Hour)
	if res := f.pass(); res.Forgotten != 1 || f.checks[reconHashA] != 0 {
		t.Fatalf("unknown wallet: %+v, %d lookups", res, f.checks[reconHashA])
	}
}

// Overlapping passes report a failed payment once.
func TestReconcileConcurrentPassesReturnOnce(t *testing.T) {
	f := newReconFixture(t)
	f.states[reconHashA] = lnbits.PaymentStateFailed
	f.send("w1", reconHashA, 1000)
	f.clock = f.clock.Add(time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); f.pass() }()
	}
	wg.Wait()
	if len(f.returned) != 1 {
		t.Errorf("returned %d times, want 1", len(f.returned))
	}
}

func TestReconcileMinAge(t *testing.T) {
	if got := reconcileMinAge(90*time.Second, 60*time.Second); got != 90*time.Second {
		t.Errorf("interval longer than caller waits: %s", got)
	}
	if got := reconcileMinAge(15*time.Second, 120*time.Second); got != 135*time.Second {
		t.Errorf("long api send wait: %s", got)
	}
	if got := reconcileMinAge(15*time.Second, 0); got != p2pSettleWait+paymentCallerMargin {
		t.Errorf("p2p wait: %s", got)
	}
}

func TestPaymentEventMessage(t *testing.T) {
	saved := formatPaymentSats
	defer func() { formatPaymentSats = saved }()
	formatPaymentSats = func(sats int64) string { return fmt.Sprintf("%d sat", sats) }

	p := PaymentWatch{AmountMsat: 12_345_000}
	for e, want := range map[paymentEvent]string{
		paymentEventReturned:     "↩️ Your payment of 12345 sat didn't go through. The sats are back in your balance.",
		paymentEventDelivered:    "✅ Your payment of 12345 sat was delivered.",
		paymentEventStillPending: "⏳ Your payment of 12345 sat is still being delivered. Your sats are safe: they will either arrive or come back to your balance.",
	} {
		if m := paymentEventMessage(p, e); m != want {
			t.Errorf("event %d: %q", e, m)
		}
	}
	if m := paymentEventMessage(PaymentWatch{}, paymentEventReturned); m != "↩️ Your payment didn't go through. The sats are back in your balance." {
		t.Errorf("amountless: %q", m)
	}
	p.PayErrored = true
	if m := paymentEventMessage(p, paymentEventReturned); m != "" {
		t.Errorf("failure the command already reported: %q", m)
	}
	// The command said it was taking longer, not that it failed
	p.ToldPending = true
	if m := paymentEventMessage(p, paymentEventReturned); !strings.HasPrefix(m, "↩️") {
		t.Errorf("unclear send that then failed: %q", m)
	}
}

// A payment the user was told is on its way: one "still being delivered"
// notice after paymentStillPendingAfter, then one "delivered" when it settles.
func TestReconcileToldPendingFollowsUp(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 5_000_000)
	if !markToldPending(f.r.db, "w1", reconHashA) {
		t.Fatal("markToldPending refused a tracked payment")
	}
	f.states[reconHashA] = lnbits.PaymentStatePending

	f.clock = f.clock.Add(2 * time.Minute)
	f.pass()
	if len(f.stillPending) != 0 {
		t.Fatal("still-pending notice sent too early")
	}
	f.clock = f.clock.Add(paymentStillPendingAfter)
	for i := 0; i < 3; i++ {
		f.pass()
	}
	if len(f.stillPending) != 1 {
		t.Fatalf("still-pending notices = %d, want 1", len(f.stillPending))
	}

	f.states[reconHashA] = lnbits.PaymentStateSettled
	f.passLater()
	f.passLater()
	if len(f.delivered) != 1 || len(f.returned) != 0 || f.tracked("w1", reconHashA) {
		t.Errorf("delivered %d, returned %d, tracked %v", len(f.delivered), len(f.returned), f.tracked("w1", reconHashA))
	}
}

// Without the user having been told it is on its way, a settled payment and a
// long-pending one stay quiet: the command already said "sent".
func TestReconcileQuietUnlessToldPending(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 1000)
	f.send("w2", reconHashB, 1000)
	f.states[reconHashA] = lnbits.PaymentStatePending
	f.states[reconHashB] = lnbits.PaymentStateSettled
	f.clock = f.clock.Add(time.Hour)
	f.pass()
	f.pass()
	if len(f.delivered)+len(f.stillPending)+len(f.returned) != 0 {
		t.Errorf("delivered %v, still pending %v, returned %v", f.delivered, f.stillPending, f.returned)
	}
}

// A told-pending payment that then fails gets the returned notice only.
func TestReconcileToldPendingThenFails(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 1000)
	markToldPending(f.r.db, "w1", reconHashA)
	f.states[reconHashA] = lnbits.PaymentStateFailed
	f.clock = f.clock.Add(2 * time.Minute)
	f.pass()
	if len(f.returned) != 1 || len(f.delivered) != 0 {
		t.Errorf("returned %d, delivered %d", len(f.returned), len(f.delivered))
	}
}

// markToldPending reports false when nothing will follow up.
func TestMarkToldPendingUntracked(t *testing.T) {
	f := newReconFixture(t)
	if markToldPending(f.r.db, "w1", reconHashA) {
		t.Error("untracked payment marked")
	}
	if markToldPending(nil, "w1", reconHashA) {
		t.Error("nil db marked")
	}
}

func TestPayPendingMessage(t *testing.T) {
	if m := payPendingMessage(true); !strings.Contains(m, "We'll let you know") {
		t.Errorf("tracked: %q", m)
	}
	if m := payPendingMessage(false); strings.Contains(m, "We'll let you know") || !strings.Contains(m, "/balance") {
		t.Errorf("untracked: %q", m)
	}
}

// When the pay request errored and the command said the payment failed, a
// failure is still resolved and the balance refreshed (the message is skipped,
// see TestPaymentEventMessage). A success is never reported as returned: the
// user, who may have been told it failed, hears it was delivered.
func TestReconcileAfterPayError(t *testing.T) {
	f := newReconFixture(t)
	f.r.Track("w1", reconHashA, 1000)
	f.r.Sent("w1", reconHashA, true)
	f.r.Track("w2", reconHashB, 2000)
	f.r.Sent("w2", reconHashB, true)
	f.states[reconHashA] = lnbits.PaymentStateFailed
	f.states[reconHashB] = lnbits.PaymentStateSettled
	f.clock = f.clock.Add(2 * time.Minute)
	if res := f.pass(); res.Returned != 1 || res.Settled != 1 {
		t.Fatalf("%+v", res)
	}
	f.pass()
	if len(f.returned) != 1 || !f.returned[0].PayErrored || f.returned[0].PaymentHash != reconHashA {
		t.Errorf("returned = %+v", f.returned)
	}
	if len(f.delivered) != 1 || f.delivered[0].PaymentHash != reconHashB {
		t.Errorf("delivered = %+v", f.delivered)
	}
}

// A Telegram command whose send was unclear tells the sender it is taking
// longer and asks the job to follow up; the job then tells them the outcome,
// either way, once.
func TestUnresolvedSendNoticeFollowsUp(t *testing.T) {
	saved := formatPaymentSats
	defer func() { formatPaymentSats = saved }()
	formatPaymentSats = func(sats int64) string { return fmt.Sprintf("%d sat", sats) }

	for _, final := range []lnbits.PaymentState{lnbits.PaymentStateSettled, lnbits.PaymentStateFailed} {
		f := newReconFixture(t)
		bot := &TipBot{Bunt: f.r.db}
		f.r.Track("w1", reconHashA, 5_000_000)
		f.r.Sent("w1", reconHashA, true) // the pay request errored
		tx := &Transaction{Amount: 5000, FromWallet: "w1", Invoice: lnbits.Invoice{PaymentHash: reconHashA}}
		if m := bot.unresolvedSendNotice(tx); !strings.Contains(m, "Don't send it again") || !strings.Contains(m, "5000 sat") {
			t.Fatalf("followed notice: %q", m)
		}
		f.states[reconHashA] = final
		f.clock = f.clock.Add(2 * time.Minute)
		f.pass()
		f.passLater()
		want := map[lnbits.PaymentState][2]int{lnbits.PaymentStateSettled: {1, 0}, lnbits.PaymentStateFailed: {0, 1}}[final]
		if len(f.delivered) != want[0] || len(f.returned) != want[1] {
			t.Fatalf("%s: delivered %d, returned %d", final, len(f.delivered), len(f.returned))
		}
		if final == lnbits.PaymentStateFailed && paymentEventMessage(f.returned[0], paymentEventReturned) == "" {
			t.Error("the sats coming back after an unclear send must be told")
		}
	}

	// Nothing follows it (the job is off): ask them to check first
	f := newReconFixture(t)
	bot := &TipBot{Bunt: f.r.db}
	tx := &Transaction{Amount: 5000, FromWallet: "w1", Invoice: lnbits.Invoice{PaymentHash: reconHashA}}
	if m := bot.unresolvedSendNotice(tx); !strings.Contains(m, "/balance") || strings.Contains(m, "we'll tell you") {
		t.Errorf("unfollowed notice: %q", m)
	}
}

// reconLNbits is a stand-in lnbits that holds one wallet balance and debits it
// optimistically on pay, like lnbits does. Its node fails the payment when
// told to; the debit is reversed only when lnbits itself marks the payment
// failed during a lookup, which is what real lnbits does.
type reconLNbits struct {
	mu          sync.Mutex
	balanceMsat int64
	status      string // "pending", "failed", "success"
	nodeFailed  bool
	posts       atomic.Int64
	lookups     atomic.Int64
	other       atomic.Int64
}

func (l *reconLNbits) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/payments":
		l.posts.Add(1)
		l.balanceMsat -= 250_000_000
		l.status = "pending"
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"payment_hash":"` + reconInvoiceHash + `","status":"pending"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/payments/"+reconInvoiceHash:
		l.lookups.Add(1)
		// lnbits re-checks a pending payment with its funding source
		if l.status == "pending" && l.nodeFailed {
			l.status = "failed"
			l.balanceMsat += 250_000_000
		}
		w.Write([]byte(`{"paid":` + map[bool]string{true: "true", false: "false"}[l.status == "success"] +
			`,"status":"` + l.status + `","details":{"status":"` + l.status + `"}}`))
	default:
		l.other.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}
}

// End to end against a stand-in lnbits: a payment the node fails comes back
// through lnbits, the job reports it once, and the bot itself never asks
// lnbits to credit anything.
func TestReconcileAgainstFakeLNbits(t *testing.T) {
	ln := &reconLNbits{balanceMsat: 300_000_000}
	srv := httptest.NewServer(ln)
	defer srv.Close()

	f := newReconFixture(t)
	client := lnbits.NewClient("admin", "token", srv.URL)
	client.SetPaymentTracker(f.r)
	f.r.check = client.CheckOutgoingPayment
	wallet := lnbits.Wallet{ID: "w1", Adminkey: "a", Inkey: "k"}
	f.r.user = func(string) (*lnbits.User, error) {
		return &lnbits.User{Name: "u1", Wallet: &wallet}, nil
	}

	if _, err := wallet.Pay(lnbits.PaymentParams{Out: true, Bolt11: reconInvoice}, client); err != nil {
		t.Fatal(err)
	}
	if !f.tracked("w1", reconInvoiceHash) {
		t.Fatal("payment not tracked")
	}
	f.clock = f.clock.Add(2 * time.Minute)
	f.pass()
	if len(f.returned) != 0 || ln.balanceMsat != 50_000_000 {
		t.Fatalf("in flight: returned %v, balance %d", f.returned, ln.balanceMsat)
	}

	ln.mu.Lock()
	ln.nodeFailed = true
	ln.mu.Unlock()
	f.passLater()
	f.passLater()
	if len(f.returned) != 1 || f.returned[0].AmountMsat != 250_000_000 {
		t.Fatalf("returned = %+v", f.returned)
	}
	if ln.balanceMsat != 300_000_000 {
		t.Errorf("balance = %d msat, want the debit reversed once (300000000)", ln.balanceMsat)
	}
	if ln.posts.Load() != 1 || ln.other.Load() != 0 {
		t.Errorf("bot made %d pay requests and %d other calls; it must only look payments up", ln.posts.Load(), ln.other.Load())
	}
	if ln.lookups.Load() != 2 {
		t.Errorf("lookups = %d, want 2 (pending, then failed; nothing after it resolved)", ln.lookups.Load())
	}
}

// A payment that settles on the stand-in lnbits is never reported back and
// the balance stays debited.
func TestReconcileAgainstFakeLNbitsSettled(t *testing.T) {
	ln := &reconLNbits{balanceMsat: 300_000_000}
	srv := httptest.NewServer(ln)
	defer srv.Close()
	f := newReconFixture(t)
	client := lnbits.NewClient("admin", "token", srv.URL)
	client.SetPaymentTracker(f.r)
	f.r.check = client.CheckOutgoingPayment
	wallet := lnbits.Wallet{ID: "w1", Adminkey: "a", Inkey: "k"}
	f.r.user = func(string) (*lnbits.User, error) { return &lnbits.User{Name: "u1", Wallet: &wallet}, nil }

	wallet.Pay(lnbits.PaymentParams{Out: true, Bolt11: reconInvoice}, client)
	ln.mu.Lock()
	ln.status = "success"
	ln.mu.Unlock()
	f.clock = f.clock.Add(2 * time.Minute)
	if res := f.pass(); res.Settled != 1 {
		t.Fatalf("%+v", res)
	}
	f.pass()
	if len(f.returned) != 0 || ln.balanceMsat != 50_000_000 {
		t.Errorf("settled payment: returned %v, balance %d", f.returned, ln.balanceMsat)
	}
}

// Sending the same invoice again while an earlier attempt is followed keeps
// that attempt's record: the user it was promised to still hears the outcome.
func TestReconcileDuplicateAttemptKeepsRecord(t *testing.T) {
	f := newReconFixture(t)
	f.send("w1", reconHashA, 7_000_000)
	markToldPending(f.r.db, "w1", reconHashA)
	created := f.clock

	f.clock = f.clock.Add(time.Minute)
	if f.r.Track("w1", reconHashA, 7_000_000) {
		t.Fatal("a second attempt replaced the open record")
	}
	p := &PaymentWatch{WalletID: "w1", PaymentHash: reconHashA}
	if err := f.r.db.Get(p); err != nil {
		t.Fatal(err)
	}
	if !p.ToldPending || p.PayErrored || !p.CreatedAt.Equal(created) {
		t.Fatalf("record changed by the duplicate attempt: %+v", p)
	}

	f.states[reconHashA] = lnbits.PaymentStateFailed
	f.passLater()
	if len(f.returned) != 1 || paymentEventMessage(f.returned[0], paymentEventReturned) == "" {
		t.Errorf("the original payment's failure was not told: %+v", f.returned)
	}
}

// New payments are looked at before ones that stayed pending through many
// passes, and a payment that stays pending is looked up less and less often.
func TestReconcileNewPaymentsFirst(t *testing.T) {
	f := newReconFixture(t)
	for i := 0; i < paymentChecksPerPass+5; i++ {
		hash := fmt.Sprintf("%064x", i+1)
		f.send("w1", hash, 1000)
		f.states[hash] = lnbits.PaymentStatePending
	}
	// Many passes: these become long-pending.
	for i := 0; i < 8; i++ {
		f.passLater()
	}
	f.send("w2", reconHashB, 1000)
	f.states[reconHashB] = lnbits.PaymentStateFailed
	f.clock = f.clock.Add(2 * time.Minute)
	if res := f.pass(); res.Returned != 1 {
		t.Fatalf("new payment not checked first: %+v, %d lookups", res, f.checks[reconHashB])
	}

	if got := []time.Duration{recheckAfter(1), recheckAfter(2), recheckAfter(3), recheckAfter(20)}; got[0] != time.Minute || got[1] != 2*time.Minute || got[2] != 4*time.Minute || got[3] != paymentRecheckMax {
		t.Errorf("recheckAfter = %v", got)
	}
	// A pending payment is not looked up again before its next check is due.
	g := newReconFixture(t)
	g.send("w1", reconHashA, 1000)
	g.states[reconHashA] = lnbits.PaymentStatePending
	g.clock = g.clock.Add(2 * time.Minute)
	g.pass()
	g.clock = g.clock.Add(30 * time.Second)
	g.pass()
	if g.checks[reconHashA] != 1 {
		t.Errorf("looked up %d times within a minute, want 1", g.checks[reconHashA])
	}
}

// A final outcome a P2P transfer takes is not told by the job as well.
func TestReconcileHandsOffToSender(t *testing.T) {
	for _, state := range []lnbits.PaymentState{lnbits.PaymentStateFailed, lnbits.PaymentStateSettled} {
		f := newReconFixture(t)
		var handed []lnbits.PaymentState
		f.r.handOff = func(u *lnbits.User, p PaymentWatch, s lnbits.PaymentSettlement) bool {
			handed = append(handed, s.State)
			return true
		}
		f.send("w1", reconHashA, 1000)
		markToldPending(f.r.db, "w1", reconHashA)
		f.states[reconHashA] = lnbits.PaymentStatePending
		f.clock = f.clock.Add(2 * time.Minute)
		f.pass()
		if len(handed) != 0 {
			t.Fatalf("%s: a pending payment was handed off", state)
		}
		f.states[reconHashA] = state
		f.passLater()
		if len(handed) != 1 || len(f.returned)+len(f.delivered) != 0 || f.tracked("w1", reconHashA) {
			t.Errorf("%s: handed %v, returned %d, delivered %d, tracked %v", state, handed, len(f.returned), len(f.delivered), f.tracked("w1", reconHashA))
		}
	}
}

// A P2P invoice transfer left in flight that then fails gets one failure
// message, whether the job or a client poll finds the failure first.
func TestReconcileP2PInFlightFailsOnce(t *testing.T) {
	withP2PConfig(t)
	bot := p2pTestBot(t)
	tgSends := fakeBackends(t, bot, `{"paid": false, "status": "failed", "details": {"status": "failed"}}`)
	hash := strings.Repeat("ab", 32)
	tr := &P2PTransfer{Base: storage.New(storage.ID(newP2PID())), Kind: P2PKindInvoice, Status: P2PProcessing,
		FromTelegramID: 111, PaymentHash: hash, Amount: 100000, IdempotencyKey: "reconcile-p2p"}
	if err := bot.p2pSave(tr); err != nil {
		t.Fatal(err)
	}
	if !bot.p2pLockInvoice(tr) {
		t.Fatal("could not lock the invoice")
	}

	r := bot.newPaymentReconciler(time.Minute)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	var told int
	r.tell = func(*lnbits.User, PaymentWatch, paymentEvent) { told++ }
	r.Track("w1", hash, 100_000_000)
	r.Sent("w1", hash, false)
	from, err := GetUserByTelegramID(111, *bot)
	if err != nil {
		t.Fatal(err)
	}
	bot.p2pMarkInFlight(from, tr) // the settlement wait ran out
	sendsBefore := tgSends.Load()

	clock = clock.Add(5 * time.Minute)
	if res := r.pass(context.Background()); res.Returned != 1 {
		t.Fatalf("pass: %+v", res)
	}
	got, _ := bot.P2PGet(tr.ID)
	if got.Status != P2PFailed {
		t.Errorf("transfer %s after the job saw it fail, want failed", got.Status)
	}
	bot.Bunt.DeleteKey("p2p-check:" + tr.ID)
	bot.P2PRefresh(got) // the client polls afterwards
	if told != 0 || tgSends.Load()-sendsBefore != 1 {
		t.Errorf("job notices %d, Telegram messages %d; want 0 and 1", told, tgSends.Load()-sendsBefore)
	}
}
