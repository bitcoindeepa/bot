package network

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LightningTipBot/LightningTipBot/internal"
)

func TestIsPublicAddress(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.8.8.8", "::1", "10.0.0.5", "172.16.3.4", "192.168.1.1",
		"169.254.169.254", // cloud metadata
		"fe80::1", "fc00::1", "fd12::1", "0.0.0.0", "::", "100.64.0.1", "224.0.0.1",
		"255.255.255.255", "198.18.0.1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "ff02::1",
	}
	for _, a := range blocked {
		if IsPublicAddress(netip.MustParseAddr(a)) {
			t.Errorf("%s allowed", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "34.65.85.39", "2606:4700:4700::1111", "8.8.8.8"} {
		if !IsPublicAddress(netip.MustParseAddr(a)) {
			t.Errorf("%s blocked", a)
		}
	}
}

func TestCheckUserURL(t *testing.T) {
	refused := []string{
		"http://example.com/x", // clearnet must be https
		"ftp://example.com/x",
		"https://127.0.0.1:6060/admin/ban/1", // the admin API
		"https://[::1]:6060/",
		"https://10.1.2.3/",
		"https://169.254.169.254/latest/meta-data",
		"https://localhost:5000/",
		"https://lnbits:5000/", // single-label internal name
		"https://db.internal/",
		"https://printer.local/",
		"https://127.0.0.1@example.com/", // credentials in the URL
		"https://user:pw@example.com/",
		"https:///nohost",
	}
	for _, raw := range refused {
		u, _ := url.Parse(raw)
		if err := checkUserURL(u); err == nil {
			t.Errorf("%s allowed", raw)
		} else if !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("%s: %v is not ErrBlockedDestination", raw, err)
		}
	}
	for _, raw := range []string{
		"https://example.com/.well-known/lnurlp/alice",
		"https://1.1.1.1/x",
		"http://abcdefghijklmnop.onion/lnurl", // http is fine over Tor
		"https://abcdefghijklmnop.onion/lnurl",
	} {
		u, _ := url.Parse(raw)
		if err := checkUserURL(u); err != nil {
			t.Errorf("%s refused: %v", raw, err)
		}
	}
}

// The dial-time check catches names that resolve to internal addresses, so
// DNS tricks and redirects can't get around the URL check.
func TestGuardDialControlRefusesInternalAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "10.0.0.1:443", "169.254.169.254:80"} {
		if err := guardDialControl("tcp", addr, nil); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("%s: %v", addr, err)
		}
	}
	if err := guardDialControl("tcp", "1.1.1.1:443", nil); err != nil {
		t.Errorf("public address refused: %v", err)
	}
}

// A real request to a server on loopback never reaches it, by URL or by a
// name that resolves there.
func TestGetClientForSchemeNeverReachesLoopback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	for _, raw := range []string{srv.URL + "/admin/ban/1", "https://localhost" + port + "/x"} {
		u, _ := url.Parse(raw)
		c, err := GetClientForScheme(u)
		if err == nil {
			_, err = c.Get(raw)
		}
		if err == nil {
			t.Errorf("%s: request went through", raw)
		}
	}
	// The dial check itself, with the URL check out of the way: a client
	// built for a public URL still can't connect to loopback.
	pub, _ := url.Parse("https://example.com/")
	c, err := GetClientForScheme(pub)
	if err != nil {
		t.Fatal(err)
	}
	gt := c.Transport.(guardTransport)
	req := httptest.NewRequest(http.MethodGet, srv.URL, nil)
	req.RequestURI = ""
	if _, err := gt.next.RoundTrip(req); !errors.Is(err, ErrBlockedDestination) {
		t.Errorf("dial to %s: %v", srv.URL, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server was hit %d times", hits.Load())
	}
}

// The client itself refuses URLs the guard forbids, before any DNS or dial.
func TestGetClientForSchemeRefusesForbiddenURLs(t *testing.T) {
	for _, raw := range []string{"http://example.com/", "https://localhost/", "https://lnbits:5000/", "https://user:pw@example.com/", "https://10.0.0.1/"} {
		u, _ := url.Parse(raw)
		if _, err := GetClientForScheme(u); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestRedirectToInternalOrHTTPIsRefused(t *testing.T) {
	pub, _ := url.Parse("https://example.com/")
	c, err := GetClientForScheme(pub)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"https://127.0.0.1/admin", "http://example.com/", "https://localhost/"} {
		req := httptest.NewRequest(http.MethodGet, raw, nil)
		if err := c.CheckRedirect(req, []*http.Request{{}}); err == nil {
			t.Errorf("redirect to %s allowed", raw)
		}
	}
	ok := httptest.NewRequest(http.MethodGet, "https://example.org/next", nil)
	if err := c.CheckRedirect(ok, make([]*http.Request, maxUserRedirects)); err == nil {
		t.Error("redirect chain not capped")
	}
}

type bigBody struct{}

func (bigBody) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 3*MaxUserResponseBytes))), Request: r}, nil
}

func TestResponseBodyIsCapped(t *testing.T) {
	res, err := guardTransport{next: bigBody{}}.RoundTrip(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	if len(b) != MaxUserResponseBytes {
		t.Fatalf("read %d bytes", len(b))
	}
}

// Tor is never silently replaced by the clearnet.
func TestTorClientWithoutProxyFails(t *testing.T) {
	saved := internal.Configuration.Bot.TorProxy
	defer func() { internal.Configuration.Bot.TorProxy = saved }()
	internal.Configuration.Bot.TorProxy = nil
	if _, err := GetClient(ClientTypeTor); err == nil {
		t.Fatal("tor client without tor_proxy")
	}
	onion, _ := url.Parse("http://abcdefghijklmnop.onion/x")
	if _, err := GetClientForScheme(onion); err == nil {
		t.Fatal(".onion fetched without Tor")
	}
	if TorConfigured() {
		t.Fatal("TorConfigured without a proxy")
	}
}
