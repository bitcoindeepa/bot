package network

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	"golang.org/x/net/proxy"
)

type ClientType string

const (
	ClientTypeClearNet = "clearnet"
	ClientTypeTor      = "tor"
)

// checks if strings contains http(s)://*.onion
var isOnion = regexp.MustCompile("^https?\\:\\/\\/[\\w\\-\\.]+\\.onion")

// GetClientForScheme returns the client for fetching a URL a user supplied
// (LNURL, lightning address, callbacks): the Tor client for .onion, the
// clearnet client otherwise. Either way it only reaches public addresses over
// https (http for .onion), follows at most a few redirects that pass the same
// checks, and reads at most MaxUserResponseBytes of a response.
func GetClientForScheme(u *url.URL) (*http.Client, error) {
	return GetUserURLClient(u, nil, false)
}

// GetUserURLClient is GetClientForScheme with a TLS config for the transport
// (nil for the defaults) and, with viaTor, the Tor client for clearnet hosts
// too. It fails when Tor is needed but tor_proxy is not configured.
func GetUserURLClient(u *url.URL, tlsConf *tls.Config, viaTor bool) (*http.Client, error) {
	if err := checkUserURL(u); err != nil {
		return nil, err
	}
	clientType := ClientType(ClientTypeClearNet)
	if viaTor || isOnion.FindString(u.String()) != "" || u.Scheme == "onion" {
		clientType = ClientTypeTor
	}
	client, err := GetClient(clientType)
	if err != nil {
		return nil, err
	}
	return guardClient(client, tlsConf, client.Transport != nil && clientType == ClientTypeClearNet), nil
}

// TorConfigured reports whether a Tor SOCKS proxy is set up.
func TorConfigured() bool {
	cfg := internal.Configuration.Bot.TorProxy
	return cfg != nil && cfg.Host != ""
}

func GetClient(clientType ClientType) (*http.Client, error) {
	client := http.Client{
		Timeout: 10 * time.Second,
	}
	var cfg *internal.SocksConfiguration
	switch clientType {
	case ClientTypeClearNet:
		cfg = internal.Configuration.Bot.SocksProxy
	case ClientTypeTor:
		cfg = internal.Configuration.Bot.TorProxy
	default:
		return nil, fmt.Errorf("[GetClient] invalid clientType")
	}
	if cfg == nil || cfg.Host == "" {
		if clientType == ClientTypeTor {
			// Never send what was meant for Tor over the clearnet.
			return nil, fmt.Errorf("[GetClient] tor_proxy is not configured")
		}
		return &client, nil
	}
	// The SOCKS dialer below does the proxying; an HTTP proxy setting on top
	// would send requests to the SOCKS port as if it were an HTTP proxy.
	specialTransport := &http.Transport{}
	var auth *proxy.Auth
	if cfg.Username != "" && cfg.Password != "" {
		auth = &proxy.Auth{User: cfg.Username, Password: cfg.Password}
	}
	d, err := proxy.SOCKS5("tcp", cfg.Host, auth, &net.Dialer{
		Timeout:   20 * time.Second,
		Deadline:  time.Now().Add(time.Second * 10),
		KeepAlive: -1,
	})
	if err != nil {
		// Fail rather than silently going out without the proxy.
		return nil, fmt.Errorf("[GetClient] %s proxy: %w", clientType, err)
	}
	specialTransport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return d.Dial(network, addr)
	}
	client.Transport = specialTransport
	return &client, nil
}
