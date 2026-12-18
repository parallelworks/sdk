// Package platformhttp dials ACTIVATE through the same platform proxies as pw.
package platformhttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

//go:embed dod.pem
var dodCA []byte

// Config uses the platform proxy settings from the environment and pw's home state directory.
type Config struct {
	// InsecureTLS disables certificate verification. Only a CLI should opt in for PW_INSECURE_TLS=1.
	InsecureTLS bool
}

// Key changes when the platform proxy moves or the TLS settings change.
func (c Config) Key() string {
	return fmt.Sprintf("%t %q %q %q", c.InsecureTLS, os.Getenv("PW_PLATFORM_PROXY_HOST"), os.Getenv("PW_PLATFORM_PROXY_TLS_NAME"), DiscoveredPlatformProxyAddrs())
}

// DialContext returns a platform-only dialer, or nil when no proxy is configured.
func (c Config) DialContext() func(context.Context, string, string) (net.Conn, error) {
	dial, _ := platformProxy()
	return dial
}

// NewTransport trusts the system and DoD roots. Only use it for the platform: an explicit proxy replaces every destination.
func (c Config) NewTransport() *http.Transport {
	return c.newTransport(platformProxy())
}

var rootCAs = sync.OnceValue(func() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(dodCA)
	return pool
})

// TLSConfig is a new config for any connection to the platform: it trusts the system and DoD roots and, built with Go
// 1.27 or later, offers CNSA 2.0's ML-KEM-1024 key exchange, falling back to P-384 and then P-256.
func (c Config) TLSConfig() *tls.Config {
	return &tls.Config{InsecureSkipVerify: c.InsecureTLS, RootCAs: rootCAs(), CurvePreferences: curvePreferences}
}

func (c Config) newTransport(dial func(context.Context, string, string) (net.Conn, error), serverName string) *http.Transport {
	tlsConfig := c.TLSConfig()
	tlsConfig.ServerName = serverName
	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
	}
	if dial == nil {
		// A platform proxy dials in place of the destination, not on top of an HTTP proxy.
		transport.Proxy = http.ProxyFromEnvironment
	} else {
		// net/http detaches the request deadline before dialing. Leave ten of the client's thirty seconds for TLS.
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return dial(ctx, network, addr)
		}
	}
	return transport
}
