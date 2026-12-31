package telegram

import (
	"encoding/hex"
	"encoding/pem"
	"net/http/httptest"
	"testing"

	"github.com/LightningTipBot/LightningTipBot/internal/satdress"
	"github.com/LightningTipBot/LightningTipBot/internal/telegram/intercept"
	tb "gopkg.in/lightningtipbot/telebot.v3"
)

// The certificate given to "/node add lnd" is kept, so the bot verifies the
// node's TLS against it instead of not verifying at all.
func TestNodeAddLNDKeepsCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	// LND's tls.cert (PEM), hex-encoded as satdress expects
	certHex := hex.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	m := &tb.Message{Text: "/node add lnd https://node.example.com:8080 0201036c6e64 " + certHex}
	params, err := parseUserSettingInput(intercept.Context{}, m)
	if err != nil {
		t.Fatal(err)
	}
	lnd, ok := params.(satdress.LNDParams)
	if !ok || len(lnd.Cert) == 0 || lnd.CertString == "" {
		t.Fatalf("certificate dropped: %+v", params)
	}
}
