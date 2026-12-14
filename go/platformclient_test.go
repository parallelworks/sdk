package parallelworks

import (
	"errors"
	"testing"
	"time"

	"github.com/parallelworks/sdk/go/v8/platformhttp"
)

func TestPlatformClientKeepsTheOriginAndMethod(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PW_PLATFORM_PROXY_HOST", "")
	client := NewPlatformHTTPClient(platformhttp.Config{})
	if client.Timeout != 30*time.Second {
		t.Fatalf("timeout = %v", client.Timeout)
	}
	for _, tc := range []struct {
		from, to, sent, next string
		want                 error
	}{
		{"http://h:80", "https://H:443", "POST", "POST", nil},
		{"https://h", "https://h:443", "POST", "GET", ErrRedirectedAsGet},
		{"https://h", "http://h", "GET", "GET", ErrInsecureRedirect},
		{"https://h", "https://other", "GET", "GET", ErrOffPlatformRedirect},
		{"https://h", "https://@h", "GET", "GET", ErrOffPlatformRedirect},
		{"https://h", "https://other", "POST", "POST", ErrOffPlatformRedirect},
		{"https://s.example", "https://ſ.example", "POST", "POST", ErrOffPlatformRedirect},
	} {
		req, via := redirectRequest(t, tc.sent, tc.from, tc.to)
		req.Method = tc.next
		err := client.CheckRedirect(req, via)
		var refused *RedirectRefusedError
		if !errors.Is(err, tc.want) || (err != nil && !errors.As(err, &refused)) {
			t.Errorf("%s %s to %s %s: got %T %v, want %v", tc.sent, tc.from, tc.next, tc.to, err, err, tc.want)
		}
	}
}
