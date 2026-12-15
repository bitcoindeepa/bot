package telegram

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"testing"
)

// TestMain keeps the tests off the network: everything that uses the default
// transport (prices, exchange rates) can only reach this machine.
func TestMain(m *testing.M) {
	t := http.DefaultTransport.(*http.Transport)
	t.Proxy = nil
	dial := t.DialContext
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, _, err := net.SplitHostPort(addr); err != nil || !net.ParseIP(host).IsLoopback() {
			return nil, fmt.Errorf("tests must not connect to %s", addr)
		}
		return dial(ctx, network, addr)
	}
	os.Exit(m.Run())
}
