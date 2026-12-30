package network

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
)

// Requests to URLs that users supply (LNURL, lightning addresses, callbacks)
// must never reach the bot's own network: the admin API on loopback, LNbits,
// databases or cloud metadata. These guards are applied to every client
// GetClientForScheme returns.

// ErrBlockedDestination is returned when a user-supplied URL points at a
// private, loopback or otherwise internal address.
var ErrBlockedDestination = errors.New("destination address is not allowed")

// MaxUserResponseBytes caps how much of a response from a user-supplied URL
// is read. LNURL responses are small JSON documents.
const MaxUserResponseBytes = 1 << 20

const maxUserRedirects = 5

// blockedPrefixes are address ranges a user-supplied URL may not reach, on top
// of what netip classifies as loopback, private, link-local, multicast or
// unspecified.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT, also used by cloud private networks
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, includes broadcast
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2001:db8::/32"),  // documentation
	netip.MustParsePrefix("fec0::/10"),      // deprecated site-local
	netip.MustParsePrefix("100::/64"),       // discard
}

// IsPublicAddress reports whether ip may be reached from a user-supplied URL.
func IsPublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// guardDialControl runs after DNS resolution, right before each connection,
// so a name that resolves (or re-resolves) to an internal address is refused
// whatever the URL said, redirects included.
func guardDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !IsPublicAddress(ip) {
		return fmt.Errorf("%w: %s", ErrBlockedDestination, host)
	}
	return nil
}

// checkUserURL refuses URLs a user may not make the bot fetch: anything but
// https on the clearnet (http is allowed for .onion, as LUD-01 says), and
// hosts that are internal names or literal internal addresses.
func checkUserURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: no URL", ErrBlockedDestination)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("%w: no host", ErrBlockedDestination)
	}
	onion := strings.HasSuffix(host, ".onion")
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && onion:
	default:
		return fmt.Errorf("%w: scheme %q (https only)", ErrBlockedDestination, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: credentials in URL", ErrBlockedDestination)
	}
	if onion {
		return nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".local") || !strings.Contains(host, ".") {
		return fmt.Errorf("%w: %s", ErrBlockedDestination, host)
	}
	if ip, err := netip.ParseAddr(host); err == nil && !IsPublicAddress(ip) {
		return fmt.Errorf("%w: %s", ErrBlockedDestination, host)
	}
	return nil
}

// checkResolvedHost resolves a clearnet host and refuses it if any address is
// internal. Used when a SOCKS proxy dials for us, so the dial-time check
// can't see the address.
func checkResolvedHost(ctx context.Context, u *url.URL) error {
	host := u.Hostname()
	if strings.HasSuffix(strings.ToLower(host), ".onion") {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !IsPublicAddress(ip) {
			return fmt.Errorf("%w: %s", ErrBlockedDestination, host)
		}
		return nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if !IsPublicAddress(a) {
			return fmt.Errorf("%w: %s resolves to %s", ErrBlockedDestination, host, a)
		}
	}
	return nil
}

// guardTransport checks each request's URL (redirects included) before
// sending it and caps the response body.
type guardTransport struct {
	next        http.RoundTripper
	resolveHost bool // a proxy dials, so check DNS answers here
}

func (t guardTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := checkUserURL(r.URL); err != nil {
		return nil, err
	}
	if t.resolveHost {
		if err := checkResolvedHost(r.Context(), r.URL); err != nil {
			return nil, err
		}
	}
	res, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	res.Body = limitedBody{Reader: io.LimitReader(res.Body, MaxUserResponseBytes), Closer: res.Body}
	return res, nil
}

type limitedBody struct {
	io.Reader
	io.Closer
}

// guardClient wraps client so it can only reach public destinations.
// tlsConf, if set, replaces the transport's TLS config. proxied says a SOCKS
// proxy does the dialing.
func guardClient(client *http.Client, tlsConf *tls.Config, proxied bool) *http.Client {
	base, _ := client.Transport.(*http.Transport)
	if base == nil {
		dialer := &net.Dialer{Timeout: client.Timeout, Control: guardDialControl}
		base = &http.Transport{
			Proxy:               nil, // never via HTTP(S)_PROXY: the proxy would dial, unchecked
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: client.Timeout,
			ForceAttemptHTTP2:   true,
		}
	}
	if tlsConf != nil {
		base.TLSClientConfig = tlsConf
	}
	client.Transport = guardTransport{next: base, resolveHost: proxied}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxUserRedirects {
			return errors.New("too many redirects")
		}
		return checkUserURL(req.URL)
	}
	return client
}
