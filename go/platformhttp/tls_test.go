//go:build go1.27

package platformhttp_test

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parallelworks/sdk/go/v8/platformhttp"
)

func TestTLSConfigFallsBackWithoutMLKEM1024(t *testing.T) {
	for name, test := range map[string]struct {
		serverCurves []tls.CurveID
		want         tls.CurveID
	}{
		"ML-KEM-1024":       {[]tls.CurveID{tls.MLKEM1024, tls.X25519}, tls.MLKEM1024},
		"hybrids and P-384": {[]tls.CurveID{tls.X25519MLKEM768, tls.SecP384r1MLKEM1024, tls.CurveP384}, tls.CurveP384},
		"P-256 only":        {[]tls.CurveID{tls.CurveP256}, tls.CurveP256},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			server.TLS = &tls.Config{CurvePreferences: test.serverCurves}
			server.StartTLS()
			t.Cleanup(server.Close)

			config := platformhttp.Config{}.TLSConfig()
			config.RootCAs = x509.NewCertPool()
			config.RootCAs.AddCert(server.Certificate())
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}}
			t.Cleanup(client.CloseIdleConnections)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.TLS.CurveID != test.want {
				t.Fatalf("negotiated %v, want %v", resp.TLS.CurveID, test.want)
			}
		})
	}
}
