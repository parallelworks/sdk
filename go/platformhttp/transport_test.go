package platformhttp

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

func TestHTTPDialLeavesTimeForTheFourthProxyAndTLS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var firstAttempt time.Duration
		transport := (Config{}).newTransport(func(ctx context.Context, _, _ string) (net.Conn, error) {
			firstAttempt = attemptBudget(ctx, 4)
			return nil, context.DeadlineExceeded
		}, "")
		_, _ = transport.DialContext(t.Context(), "tcp", "platform.example:443")
		if firstAttempt != 5*time.Second {
			t.Fatalf("first of four proxies got %v, want 5s", firstAttempt)
		}
	})
}

func TestPlatformTLSNeedsExplicitOptOut(t *testing.T) {
	home := setProxyDiscoveryDirs(t)
	t.Setenv("PW_INSECURE_TLS", "1")
	t.Setenv("PW_PLATFORM_PROXY_TLS_NAME", "proxy.example")
	config := Config{}
	key := config.Key()
	writeStateProxyAddrs(t, home, "127.0.0.1:9999")
	if key == config.Key() {
		t.Fatal("publishing a platform proxy did not change the transport key")
	}
	transport := config.NewTransport()
	if transport.Proxy != nil || transport.DialContext == nil {
		t.Fatal("a discovered proxy should replace HTTP proxying with direct-first dialing")
	}
	tls := transport.TLSClientConfig
	if tls.InsecureSkipVerify || tls.ServerName != "" || tls.RootCAs == nil || transport.TLSHandshakeTimeout != 10*time.Second {
		t.Fatal("expected verification with system and DoD roots and no TLS name override for a discovered proxy")
	}
	withDoD := tls.RootCAs.Clone()
	if !withDoD.AppendCertsFromPEM(dodCA) || !tls.RootCAs.Equal(withDoD) {
		t.Fatal("the transport is missing bundled DoD certificates")
	}
	if got := transport.IdleConnTimeout; got != 90*time.Second {
		t.Fatalf("idle timeout = %v, want 90s", got)
	}
	insecure := Config{InsecureTLS: true}
	if insecure.Key() == config.Key() || !insecure.NewTransport().TLSClientConfig.InsecureSkipVerify {
		t.Fatal("an explicit TLS override should select an insecure transport")
	}
}
