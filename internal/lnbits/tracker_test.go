package lnbits

import (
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
}

func (r *recordingTracker) Track(w, h string, msat int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, trackerEvent{"track", w, h})
	r.amount = msat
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

// A caller that sees the payment settle or fail resolves it; one that sees it
// still pending does not. The tracker's own lookup never resolves.
func TestSettlementLookupsResolve(t *testing.T) {
	tests := []struct {
		body         string
		wantResolved bool
	}{
		{`{"paid":true,"preimage":"6f1a2b"}`, true},
		{`{"paid":false,"status":"failed"}`, true},
		{`{"paid":false,"status":"pending"}`, false},
	}
	for _, tt := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(tt.body))
		}))
		w := Wallet{ID: "w1", Inkey: "k"}

		rec := &recordingTracker{}
		Client{url: srv.URL, tracker: rec}.WaitForOutgoingPayment(w, trackerHash, 0)
		if got := equalKinds(rec.kinds(), "resolved"); got != tt.wantResolved {
			t.Errorf("WaitForOutgoingPayment %s: events %v", tt.body, rec.kinds())
		}

		rec = &recordingTracker{}
		Client{url: srv.URL, tracker: rec}.PriorPayment(w, trackerHash)
		if got := equalKinds(rec.kinds(), "resolved"); got != tt.wantResolved {
			t.Errorf("PriorPayment %s: events %v", tt.body, rec.kinds())
		}

		rec = &recordingTracker{}
		c := Client{url: srv.URL, tracker: rec}
		c.CheckOutgoingPayment(w, trackerHash)
		if got := rec.kinds(); len(got) != 0 {
			t.Errorf("CheckOutgoingPayment %s: events %v, want none", tt.body, got)
		}
		if c.tracker == nil {
			t.Error("CheckOutgoingPayment removed the client's tracker")
		}
		srv.Close()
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
