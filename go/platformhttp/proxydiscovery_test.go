package platformhttp

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func deadLocalAddr(t *testing.T) string {
	t.Helper()
	ln := listenLocal(t)
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// setProxyDiscoveryDirs returns a new home, with XDG_STATE_HOME pointing outside it as a job's environment can.
func setProxyDiscoveryDirs(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PW_PLATFORM_PROXY_HOST", "")
	t.Setenv("PW_PLATFORM_PROXY_TLS_NAME", "")
	return home
}

func writeStateProxyAddrs(t *testing.T, home, content string) {
	t.Helper()
	dir := filepath.Join(home, ".local", "state", "pw")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PlatformProxyAddrsFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseProxyAddrs(t *testing.T) {
	got := ParseProxyAddrs("10.0.0.5:4001;172.16.0.2:4001,garbage,:80,10.0.0.9:0\n192.168.1.1:65535\n")
	want := []string{"10.0.0.5:4001", "172.16.0.2:4001", "192.168.1.1:65535"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDiscoveredPlatformProxyAddrsFromStateFile(t *testing.T) {
	home := setProxyDiscoveryDirs(t)
	writeStateProxyAddrs(t, home, "10.0.0.5:41234,172.16.0.2:41234\n")
	want := []string{"10.0.0.5:41234", "172.16.0.2:41234"}
	if got := DiscoveredPlatformProxyAddrs(); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func writeLegacyProxyAddrs(t *testing.T, home, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, "pw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(LegacyPlatformProxyAddrsPath(home), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveredPlatformProxyAddrsFromLegacyFile(t *testing.T) {
	home := setProxyDiscoveryDirs(t)
	writeLegacyProxyAddrs(t, home, "10.0.0.6:4001")
	if got := DiscoveredPlatformProxyAddrs(); !slices.Equal(got, []string{"10.0.0.6:4001"}) {
		t.Fatalf("got %v, want %q", got, "10.0.0.6:4001")
	}
}

func TestDiscoveredPlatformProxyAddrsPrefersStateFile(t *testing.T) {
	home := setProxyDiscoveryDirs(t)
	writeLegacyProxyAddrs(t, home, "10.0.0.6:4001")
	writeStateProxyAddrs(t, home, "10.0.0.5:41234")
	if got := DiscoveredPlatformProxyAddrs(); !slices.Equal(got, []string{"10.0.0.5:41234"}) {
		t.Fatalf("got %v, want %q", got, "10.0.0.5:41234")
	}
}

func TestDiscoveredPlatformProxyAddrsMissing(t *testing.T) {
	setProxyDiscoveryDirs(t)
	if got := DiscoveredPlatformProxyAddrs(); len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

func TestDiscoveredPlatformProxyAddrsInvalid(t *testing.T) {
	for _, content := range []string{"garbage", ":4001", "10.0.0.5:", "10.0.0.5:notaport", "10.0.0.5:0"} {
		t.Run(content, func(t *testing.T) {
			home := setProxyDiscoveryDirs(t)
			writeStateProxyAddrs(t, home, content)
			if got := DiscoveredPlatformProxyAddrs(); len(got) != 0 {
				t.Fatalf("got %v, want empty", got)
			}
		})
	}
}

func TestProxyDialerPromotesReachableAddr(t *testing.T) {
	dead := deadLocalAddr(t)
	proxyLn := listenLocal(t)
	defer proxyLn.Close()
	live := proxyLn.Addr().String()

	d := NewProxyDialer([]string{dead, live})
	conn, err := d.Dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); got != live {
		t.Fatalf("dialed %q, want %q", got, live)
	}
	if !slices.Equal(d.addrs, []string{live, dead}) {
		t.Fatalf("addrs after success %v, want %v first", d.addrs, live)
	}
}

func TestParseProxyAddrsDedupes(t *testing.T) {
	got := ParseProxyAddrs("10.0.0.5:4001,10.0.0.5:4001;172.16.0.2:4001")
	want := []string{"10.0.0.5:4001", "172.16.0.2:4001"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestAttemptBudgetSplitsDeadlineAcrossAddrs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got := attemptBudget(ctx, 5); got > 3*time.Second {
		t.Fatalf("budget %v leaves no room for the remaining addresses", got)
	}
	if got := attemptBudget(t.Context(), 5); got != proxyDialTimeout {
		t.Fatalf("got %v, want %v without a deadline", got, proxyDialTimeout)
	}
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
	defer cancel2()
	if got := attemptBudget(ctx2, 5); got <= 0 || got > 200*time.Millisecond {
		t.Fatalf("budget %v leaves no room for later addresses on a short deadline", got)
	}
}

func TestOnlyTheCurrentProxyListIsCached(t *testing.T) {
	addrs := []string{"proxy.example:4001"}
	first := sharedProxyDialer(addrs)
	if sharedProxyDialer(addrs) != first {
		t.Fatal("a new client lost the learned route for the current proxy list")
	}
	sharedProxyDialer([]string{"proxy.example:4002"})
	if sharedProxyDialer(addrs) == first {
		t.Fatal("the cache retained the old proxy list after a port change")
	}
}

func TestWithDiscoveredProxyAddrsAppendsPublishedAddrs(t *testing.T) {
	home := setProxyDiscoveryDirs(t)
	writeStateProxyAddrs(t, home, "10.0.0.5:4001,172.16.0.2:4001")
	got := WithDiscoveredProxyAddrs([]string{"203.0.113.9:4001", "10.0.0.5:4001"})
	want := []string{"203.0.113.9:4001", "10.0.0.5:4001", "172.16.0.2:4001"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := WithDiscoveredProxyAddrs(nil); len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

func TestProxyDialerAllUnreachable(t *testing.T) {
	d := NewProxyDialer([]string{deadLocalAddr(t), deadLocalAddr(t)})
	if _, err := d.Dial(t.Context()); err == nil {
		t.Fatal("expected error when every proxy is unreachable")
	}
}

func TestProxyFallbackDialContextPrefersDirect(t *testing.T) {
	directLn := listenLocal(t)
	defer directLn.Close()
	proxyLn := listenLocal(t)
	defer proxyLn.Close()

	dial := proxyFallbackDialContext([]string{proxyLn.Addr().String()})
	conn, err := dial(t.Context(), "tcp", directLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); got != directLn.Addr().String() {
		t.Fatalf("dialed %q, want direct %q", got, directLn.Addr().String())
	}
}

func TestProxyFallbackDialContextWalksProxyList(t *testing.T) {
	deadDirect := deadLocalAddr(t)
	deadProxy := deadLocalAddr(t)
	proxyLn := listenLocal(t)
	defer proxyLn.Close()

	dial := proxyFallbackDialContext([]string{deadProxy, proxyLn.Addr().String()})
	conn, err := dial(t.Context(), "tcp", deadDirect)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); got != proxyLn.Addr().String() {
		t.Fatalf("dialed %q, want proxy %q", got, proxyLn.Addr().String())
	}
}

func TestProxyFallbackDialContextBothUnreachable(t *testing.T) {
	dial := proxyFallbackDialContext([]string{deadLocalAddr(t)})
	if _, err := dial(t.Context(), "tcp", deadLocalAddr(t)); err == nil {
		t.Fatal("expected error when direct and proxy are unreachable")
	}
}

func TestPlatformProxyNetDialEnvListAlwaysProxies(t *testing.T) {
	setProxyDiscoveryDirs(t)
	proxyLn := listenLocal(t)
	defer proxyLn.Close()
	t.Setenv("PW_PLATFORM_PROXY_HOST", deadLocalAddr(t)+";"+proxyLn.Addr().String())

	directLn := listenLocal(t)
	defer directLn.Close()

	dial := (Config{}).DialContext()
	if dial == nil {
		t.Fatal("expected dial function when PW_PLATFORM_PROXY_HOST is set")
	}
	conn, err := dial(t.Context(), "tcp", directLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); got != proxyLn.Addr().String() {
		t.Fatalf("dialed %q, want proxy %q", got, proxyLn.Addr().String())
	}
}

func TestPlatformProxyNetDialNoneConfigured(t *testing.T) {
	setProxyDiscoveryDirs(t)
	if dial := (Config{}).DialContext(); dial != nil {
		t.Fatal("expected nil dial function when no proxy is configured")
	}
}

func TestNewTransportHasProxyFunc(t *testing.T) {
	setProxyDiscoveryDirs(t)
	transport := (Config{}).NewTransport()
	if transport.Proxy == nil {
		t.Fatal("expected a proxy function on the default transport")
	}
	if transport.DialContext != nil {
		t.Fatal("expected no platform proxy dialer when none is configured")
	}
}

func TestNewTransportPlatformProxySkipsHTTPProxy(t *testing.T) {
	setProxyDiscoveryDirs(t)
	t.Setenv("PW_PLATFORM_PROXY_HOST", "10.0.0.5:4001")
	t.Setenv("PW_PLATFORM_PROXY_TLS_NAME", "platform.example")
	transport := (Config{}).NewTransport()
	if got := transport.TLSClientConfig.ServerName; got != "platform.example" {
		t.Fatalf("explicit proxy TLS name = %q", got)
	}
	if transport.Proxy != nil {
		t.Fatal("expected no HTTP proxy when the platform proxy dialer is configured")
	}
	if transport.DialContext == nil {
		t.Fatal("expected the platform proxy dialer to be configured")
	}
}
