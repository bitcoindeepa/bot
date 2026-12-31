package telegram

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal/i18n"
	"github.com/LightningTipBot/LightningTipBot/internal/lnbits"
	"github.com/LightningTipBot/LightningTipBot/internal/storage"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram/intercept"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	lnurl "github.com/fiatjaf/go-lnurl"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	i18n2 "github.com/nicksnyder/go-i18n/v2/i18n"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

// A Telegram user must not be able to make the bot fetch an internal URL,
// such as the admin API on loopback: /lnurl http://127.0.0.1:6060/admin/ban/1.
func TestHandleLNURLNeverFetchesInternalURLs(t *testing.T) {
	// Count connections, not requests: even a TCP connect or TLS handshake to
	// an internal address must not happen.
	var hits atomic.Int32
	countConns := func(net.Conn, http.ConnState) {}
	countConns = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			hits.Add(1)
		}
	}
	plain := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	plain.Config.ConnState = countConns
	plain.Start()
	defer plain.Close()
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tlsSrv.Config.ConnState = countConns
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	port := tlsSrv.URL[strings.LastIndex(tlsSrv.URL, ":"):]

	encoded, err := lnurl.LNURLEncode(plain.URL + "/admin/ban/1")
	if err != nil {
		t.Fatal(err)
	}
	bot := &TipBot{}
	for _, in := range []string{
		plain.URL + "/admin/ban/1",
		tlsSrv.URL + "/admin/ban/1",
		"https://localhost" + port + "/admin/ban/1",
		"https://lnbits" + port + "/api/v1/wallet",
		"https://169.254.169.254/latest/meta-data/",
		encoded,
		"lnurlp://127.0.0.1" + port + "/x",
	} {
		if _, _, err := bot.HandleLNURL(in); err == nil {
			t.Errorf("%s: fetched", in)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("internal server was reached %d times", hits.Load())
	}
}

const lnurlTestMetadata = `[["text/plain","Pay Bob"]]`

func lnurlTestInvoice(t *testing.T, amountMsat int64, metadata string) string {
	t.Helper()
	key, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	rand.Read(hash[:])
	inv, err := zpay32.NewInvoice(&chaincfg.MainNetParams, hash, time.Now(),
		zpay32.Amount(lnwire.MilliSatoshi(amountMsat)),
		zpay32.DescriptionHash(sha256.Sum256([]byte(metadata))),
		zpay32.Expiry(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pr, err := inv.Encode(zpay32.MessageSigner{SignCompact: func(msg []byte) ([]byte, error) {
		return ecdsa.SignCompact(key, chainhash.HashB(msg), true)
	}})
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

// runLNURLPaySend drives lnurlPayHandlerSend for alice paying 5000 sat to an
// LNURL-pay server that answers the callback with pr. It returns the error
// and the invoice the bot accepted ("" if none).
func runLNURLPaySend(t *testing.T, pr string) (error, string) {
	t.Helper()
	withP2PConfig(t)
	bot, _ := appWalletBot(t)
	alice, err := bot.P2PSender(111)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"pr": pr})
	}))
	t.Cleanup(srv.Close)
	saved := userURLClient
	t.Cleanup(func() { userURLClient = saved })
	userURLClient = func(*url.URL) (*http.Client, error) { return srv.Client(), nil }

	state := &LnurlPayState{Base: storage.New(storage.ID("lnurlp-1")), From: alice, Amount: 5_000_000,
		LNURLPayParams: lnurl.LNURLPayParams{Callback: srv.URL + "/cb", EncodedMetadata: lnurlTestMetadata,
			MinSendable: 1000, MaxSendable: 10_000_000}}
	if err := state.Set(state, bot.Bunt); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(EnterAmountStateData{ID: state.ID, Type: "LnurlPayState", Amount: 5_000_000})
	alice.StateKey = lnbits.UserHasEnteredAmount
	alice.StateData = string(data)
	tg := bot.Telegram.NewContext(tb.Update{Message: &tb.Message{ID: 1, Sender: alice.Telegram, Text: "5000",
		Chat: &tb.Chat{ID: alice.Telegram.ID, Type: tb.ChatPrivate}}})
	base := context.WithValue(context.WithValue(context.Background(), "uid", "uid-lnurlp"), "user", alice)
	base = context.WithValue(base, "publicLocalizer", i18n2.NewLocalizer(i18n.Bundle, "en"))
	base = context.WithValue(base, "publicLanguageCode", "en")
	ctx := intercept.Context{Context: base,
		TeleContext: intercept.TeleContext{Context: tg}}
	_, err = bot.lnurlPayHandlerSend(ctx)
	fn, gerr := state.Get(state, bot.Bunt)
	if gerr != nil {
		t.Fatal(gerr)
	}
	return err, fn.(*LnurlPayState).LNURLPayValues.PR
}

// The LNURL-pay server is untrusted: an invoice for another amount, or not
// committed to the metadata the user saw, is never passed on to be paid.
func TestLNURLPayRefusesMismatchedInvoice(t *testing.T) {
	for name, pr := range map[string]func(t *testing.T) string{
		"wrong amount":   func(t *testing.T) string { return lnurlTestInvoice(t, 9_000_000, lnurlTestMetadata) },
		"wrong metadata": func(t *testing.T) string { return lnurlTestInvoice(t, 5_000_000, `[["text/plain","Pay Mallory"]]`) },
		"not an invoice": func(t *testing.T) string { return "lnbc1garbage" },
	} {
		t.Run(name, func(t *testing.T) {
			err, accepted := runLNURLPaySend(t, pr(t))
			if err == nil || accepted != "" {
				t.Fatalf("err %v, accepted %q", err, accepted)
			}
		})
	}
}

func TestLNURLPayAcceptsMatchingInvoice(t *testing.T) {
	pr := lnurlTestInvoice(t, 5_000_000, lnurlTestMetadata)
	_, accepted := runLNURLPaySend(t, pr)
	if accepted != pr {
		t.Fatalf("matching invoice not accepted: %q", accepted)
	}
}
