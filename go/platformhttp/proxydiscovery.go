package platformhttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PlatformProxyAddrsFile lists every address the proxy is reachable on;
// multi-homed login nodes publish all candidates because only the compute
// node knows which networks it can route to.
const PlatformProxyAddrsFile = ".proxy_addrs"

const proxyDialTimeout = 10 * time.Second

// LegacyPlatformProxyAddrsPath is where agents before v8.3.0 also wrote the proxy's addresses.
func LegacyPlatformProxyAddrsPath(homeDir string) string {
	return filepath.Join(homeDir, "pw", PlatformProxyAddrsFile)
}

// ParseProxyAddrs parses a proxy address list, dropping invalid and duplicate
// entries. Both comma and semicolon separate entries: files use commas, while
// PW_PLATFORM_PROXY_HOST uses semicolons because scheduler directives
// (#SBATCH --export, #PBS -v) treat commas as the variable separator.
func ParseProxyAddrs(raw string) []string {
	var addrs []string
	seen := map[string]struct{}{}
	for _, entry := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n'
	}) {
		addr := strings.TrimSpace(entry)
		host, portRaw, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			continue
		}
		port, err := strconv.Atoi(portRaw)
		if err != nil || port < 1 || port > 65535 {
			continue
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		addrs = append(addrs, addr)
	}
	return addrs
}

func DiscoveredPlatformProxyAddrs() []string {
	data, err := readProxyAddrsFile()
	if err != nil {
		return nil
	}
	return ParseProxyAddrs(string(data))
}

// WithDiscoveredProxyAddrs appends what the controller published to an
// explicitly configured list, because a submission path may only know the
// address the platform reached the controller on, not one this node can route to.
func WithDiscoveredProxyAddrs(addrs []string) []string {
	if len(addrs) == 0 {
		return addrs
	}
	combined := make([]string, 0, len(addrs))
	seen := map[string]struct{}{}
	for _, list := range [][]string{addrs, DiscoveredPlatformProxyAddrs()} {
		for _, addr := range list {
			if _, dup := seen[addr]; dup {
				continue
			}
			seen[addr] = struct{}{}
			combined = append(combined, addr)
		}
	}
	return combined
}

func readProxyAddrsFile() ([]byte, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	// A controller and a job may not share XDG_STATE_HOME, so pw always publishes this relative to home.
	if data, err := os.ReadFile(filepath.Join(homeDir, ".local", "state", "pw", PlatformProxyAddrsFile)); err == nil {
		return data, nil
	}
	return os.ReadFile(LegacyPlatformProxyAddrsPath(homeDir))
}

// ProxyDialer tries addresses in order and remembers which one answered for subsequent connections.
type ProxyDialer struct {
	mu    sync.Mutex
	addrs []string
}

func NewProxyDialer(addrs []string) *ProxyDialer {
	return &ProxyDialer{addrs: append([]string(nil), addrs...)}
}

var sharedProxy struct {
	sync.Mutex
	key    string
	dialer *ProxyDialer
}

// Clients share the learned address until the controller publishes a different list.
func sharedProxyDialer(addrs []string) *ProxyDialer {
	key := strings.Join(addrs, ",")
	sharedProxy.Lock()
	defer sharedProxy.Unlock()
	if sharedProxy.dialer == nil || sharedProxy.key != key {
		sharedProxy.key, sharedProxy.dialer = key, NewProxyDialer(addrs)
	}
	return sharedProxy.dialer
}

func (d *ProxyDialer) Dial(ctx context.Context) (net.Conn, error) {
	d.mu.Lock()
	addrs := append([]string(nil), d.addrs...)
	d.mu.Unlock()
	if len(addrs) == 0 {
		return nil, errors.New("no proxy addresses configured")
	}
	var errs []error
	for i, addr := range addrs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		attemptCtx, cancel := context.WithTimeout(ctx, attemptBudget(ctx, len(addrs)-i))
		conn, err := (&net.Dialer{}).DialContext(attemptCtx, "tcp", addr)
		cancel()
		if err == nil {
			if i > 0 {
				d.promote(addr)
			}
			return conn, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", addr, err))
	}
	return nil, errors.Join(errs...)
}

// attemptBudget splits the caller's remaining deadline across the addresses left
// to try, so a blackholed one cannot consume it all and strand the reachable one.
func attemptBudget(ctx context.Context, remaining int) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok || remaining < 1 {
		return proxyDialTimeout
	}
	return min(proxyDialTimeout, time.Until(deadline)/time.Duration(remaining))
}

func (d *ProxyDialer) NetDialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	return d.Dial(ctx)
}

func (d *ProxyDialer) promote(addr string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, a := range d.addrs {
		if a == addr {
			copy(d.addrs[1:i+1], d.addrs[:i])
			d.addrs[0] = addr
			return
		}
	}
}

func platformProxy() (func(context.Context, string, string) (net.Conn, error), string) {
	if proxyAddrs := WithDiscoveredProxyAddrs(ParseProxyAddrs(os.Getenv("PW_PLATFORM_PROXY_HOST"))); len(proxyAddrs) > 0 {
		return sharedProxyDialer(proxyAddrs).NetDialContext, os.Getenv("PW_PLATFORM_PROXY_TLS_NAME")
	}
	if proxyAddrs := DiscoveredPlatformProxyAddrs(); len(proxyAddrs) > 0 {
		return proxyFallbackDialContext(proxyAddrs), ""
	}
	return nil, ""
}

func proxyFallbackDialContext(proxyAddrs []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxies := sharedProxyDialer(proxyAddrs)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialer := &net.Dialer{Timeout: 10 * time.Second}
		directCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, directErr := dialer.DialContext(directCtx, network, addr)
		cancel()
		if directErr == nil {
			return conn, nil
		}
		proxyConn, proxyErr := proxies.Dial(ctx)
		if proxyErr != nil {
			return nil, errors.Join(directErr, proxyErr)
		}
		return proxyConn, nil
	}
}
