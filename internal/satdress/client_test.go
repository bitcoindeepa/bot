package satdress

import (
	"encoding/pem"
	"net/http/httptest"
	"testing"
)

// A user's node host is user input: the bot must not call internal addresses
// or plain http on the clearnet with it.
func TestSetupHttpClientRefusesInternalHosts(t *testing.T) {
	for _, host := range []string{
		"https://127.0.0.1:8080", "https://127.0.0.1@10.0.0.1", "https://10.0.0.1:3000",
		"https://169.254.169.254", "https://localhost:8080", "http://example.com", "https://lnbits:5000",
	} {
		if _, err := SetupHttpClient(LNBitsParams{Host: host, Key: "k"}); err == nil {
			t.Errorf("%s accepted", host)
		}
		if _, err := SetupHttpClient(LNDParams{Host: host, Macaroon: "m"}); err == nil {
			t.Errorf("LND %s accepted", host)
		}
	}
	if _, err := SetupHttpClient(LNBitsParams{Host: "https://lnbits.example.com", Key: "k"}); err != nil {
		t.Errorf("public https host refused: %v", err)
	}
}

func TestTLSIsVerifiedUnlessOnionWithoutCert(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	cases := []struct {
		name       string
		backend    BackendParams
		skip, pins bool
	}{
		{"clearnet, no cert: system roots", LNBitsParams{Host: "https://node.example.com"}, false, false},
		{"clearnet, cert: pinned", LNBitsParams{Host: "https://node.example.com", Cert: string(certPEM)}, false, true},
		{"LND with cert: pinned", LNDParams{Host: "https://node.example.com", Cert: certPEM}, false, true},
		{"onion, no cert: Tor authenticates", LNBitsParams{Host: "https://abcdefghijklmnop.onion"}, true, false},
		{"onion, cert: pinned", LNDParams{Host: "https://abcdefghijklmnop.onion", Cert: certPEM}, false, true},
	}
	for _, c := range cases {
		conf, err := tlsConfigFor(c.backend)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if conf.InsecureSkipVerify != c.skip || (conf.RootCAs != nil) != c.pins {
			t.Errorf("%s: skip=%v pinned=%v", c.name, conf.InsecureSkipVerify, conf.RootCAs != nil)
		}
	}
	if _, err := tlsConfigFor(LNBitsParams{Host: "https://x.example.com", Cert: "not a cert"}); err == nil {
		t.Error("garbage certificate accepted")
	}
}
