package lnbits

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// From the BOLT11 spec examples: 250,000 sats, payment hash 0001..0102. The
// signature is valid, so it decodes, but it expired long ago.
const (
	trackerInvoice = "lnbc2500u1pvjluezpp5qqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqqqsyqcyq5rqwzqfqypqdq5xysxxatsyp3k7enxv4jsxqzpuaztrnwngzn3kdzw5hydlzf03qdgm2hdq27cqv3agm2awhz5se903vruatfhq77w3ls4evs3ch9zw97j25emudupq63nyw24cg27h2rspfj9srp"
	trackerHash    = "0001020304050607080900010203040506070809000102030405060708090102"
)

type trackerEvent struct{ kind, wallet, hash string }

type recordingTracker struct {
	mu     sync.Mutex
	events []trackerEvent
	amount int64
	// alreadyTracked makes Track report an earlier attempt is still followed.
	alreadyTracked bool
}

func (r *recordingTracker) Track(w, h string, msat int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, trackerEvent{"track", w, h})
	r.amount = msat
	return !r.alreadyTracked
}
func (r *recordingTracker) Sent(w, h string, errored bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	kind := "sent"
	if errored {
		kind = "sent-error"
	}
	r.events = append(r.events, trackerEvent{kind, w, h})
}
func (r *recordingTracker) Resolved(w, h string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, trackerEvent{"resolved", w, h})
}
func (r *recordingTracker) kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		out = append(out, e.kind)
	}
	return out
}

func equalKinds(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// Pay records the payment before lnbits sees it, and marks it sent once the
// request returns, whatever lnbits answered: a 5xx or a dropped connection
// does not mean the payment did not start.
func TestPayTracksBeforeSending(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusInternalServerError, http.StatusBadRequest} {
		rec := &recordingTracker{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := rec.kinds(); !equalKinds(got, "track") {
				t.Errorf("status %d: lnbits reached with tracker events %v, want [track]", status, got)
			}
			w.WriteHeader(status)
			w.Write([]byte(`{"payment_hash":"` + trackerHash + `"}`))
		}))
		c := &Client{url: srv.URL, tracker: rec}
		Wallet{ID: "w1", Adminkey: "a"}.Pay(PaymentParams{Out: true, Bolt11: trackerInvoice}, c)
		srv.Close()

		want := "sent"
		if status >= 300 {
			want = "sent-error"
		}
		if got := rec.kinds(); !equalKinds(got, "track", want) {
			t.Errorf("status %d: tracker events %v, want [track %s]", status, got, want)
		}
		if rec.events[0].wallet != "w1" || rec.events[0].hash != trackerHash || rec.amount != 250_000_000 {
			t.Errorf("status %d: tracked %+v, %d msat", status, rec.events[0], rec.amount)
		}
	}
}

// An incoming invoice, or an invoice that does not decode, is not tracked.
func TestPayTracksOnlyOutgoingInvoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	rec := &recordingTracker{}
	c := &Client{url: srv.URL, tracker: rec}
	Wallet{ID: "w1"}.Pay(PaymentParams{Out: false, Bolt11: trackerInvoice}, c)
	Wallet{ID: "w1"}.Pay(PaymentParams{Out: true, Bolt11: "lnbc-not-an-invoice"}, c)
	Wallet{ID: "w1"}.Pay(PaymentParams{Out: true}, c)
	if got := rec.kinds(); len(got) != 0 {
		t.Errorf("tracker events %v, want none", got)
	}
	// and a client without a tracker pays as before
	if _, err := (Wallet{ID: "w1"}).Pay(PaymentParams{Out: true, Bolt11: trackerInvoice}, &Client{url: srv.URL}); err != nil {
		t.Errorf("pay without tracker: %v", err)
	}
}

// Lookups never resolve a payment by themselves: only a caller that told the
// user the outcome does, through OutcomeReported, and only a final one.
func TestOnlyReportedOutcomesResolve(t *testing.T) {
	tests := []struct {
		body         string
		state        PaymentState
		wantResolved bool
	}{
		{`{"paid":true,"preimage":"6f1a2b"}`, PaymentStateSettled, true},
		{`{"paid":false,"status":"failed"}`, PaymentStateFailed, true},
		{`{"paid":false,"status":"pending"}`, PaymentStatePending, false},
	}
	for _, tt := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(tt.body))
		}))
		w := Wallet{ID: "w1", Inkey: "k"}
		rec := &recordingTracker{}
		c := Client{url: srv.URL, tracker: rec}

		s := c.WaitForOutgoingPayment(w, trackerHash, 0)
		c.PriorPayment(w, trackerHash)
		c.CheckOutgoingPayment(context.Background(), w, trackerHash)
		if got := rec.kinds(); len(got) != 0 {
			t.Errorf("lookups of %s: events %v, want none", tt.body, got)
		}
		if s.State != tt.state {
			t.Errorf("%s: state %s, want %s", tt.body, s.State, tt.state)
		}

		c.OutcomeReported(w, trackerHash, s)
		if got := equalKinds(rec.kinds(), "resolved"); got != tt.wantResolved {
			t.Errorf("OutcomeReported %s: events %v", tt.body, rec.kinds())
		}
		srv.Close()
	}
}

// A payment lnbits answers as already settled (an internal payment) is
// resolved at once; nobody needs to follow it.
func TestPaySettledAtOnceResolves(t *testing.T) {
	for body, want := range map[string]string{
		`{"payment_hash":"` + trackerHash + `","status":"success"}`: "resolved",
		`{"payment_hash":"` + trackerHash + `","status":"pending"}`: "sent",
		`{"payment_hash":"` + trackerHash + `"}`:                    "sent",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(body))
		}))
		rec := &recordingTracker{}
		inv, err := Wallet{ID: "w1", Adminkey: "a"}.Pay(PaymentParams{Out: true, Bolt11: trackerInvoice}, &Client{url: srv.URL, tracker: rec})
		srv.Close()
		if err != nil || inv.PaymentHash != trackerHash {
			t.Errorf("%s: pay = %+v, %v", body, inv, err)
		}
		if got := rec.kinds(); !equalKinds(got, "track", want) {
			t.Errorf("%s: tracker events %v, want [track %s]", body, got, want)
		}
	}
}

// When an earlier attempt with the same hash is still tracked, this attempt's
// answer (lnbits refusing the duplicate) does not touch that record.
func TestPayDuplicateAttemptLeavesRecord(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"detail":"Payment already in progress"}`))
	}))
	defer srv.Close()
	rec := &recordingTracker{alreadyTracked: true}
	if _, err := (Wallet{ID: "w1", Adminkey: "a"}).Pay(PaymentParams{Out: true, Bolt11: trackerInvoice}, &Client{url: srv.URL, tracker: rec}); err == nil {
		t.Fatal("duplicate pay did not error")
	}
	if got := rec.kinds(); !equalKinds(got, "track") {
		t.Errorf("tracker events %v, want only [track]", got)
	}
}

// SetPayTimeout bounds the pay request; a zero or negative value is ignored.
func TestSetPayTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{url: srv.URL}
	c.SetPayTimeout(0)
	if c.payHTTP != nil {
		t.Fatal("zero timeout replaced the pay client")
	}
	c.SetPayTimeout(50 * time.Millisecond)
	if _, err := (Wallet{}).Pay(PaymentParams{Out: true, Bolt11: trackerInvoice}, c); err == nil {
		t.Error("pay request outlived its timeout")
	}
}
