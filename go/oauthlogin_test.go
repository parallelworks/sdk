package parallelworks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
)

const loginConfiguration = `{
"issuer":"https://example.test/api/oidc",
"authorization_endpoint":"https://example.test/authorize",
"device_authorization_endpoint":"https://example.test/start",
"token_endpoint":"https://example.test/token",
"revocation_endpoint":"https://example.test/revoke",
"code_challenge_methods_supported":["S256"]}`

func TestOAuthLoginRejectsUnusableDiscoveryBeforePrompting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"wrong issuer", 200, strings.Replace(loginConfiguration, "/api/oidc", "/other", 1), ErrUnusableSignIn},
		{"off platform", 200, strings.Replace(loginConfiguration, "example.test/start", "external.test/start", 1), ErrUnusableSignIn},
		{"plain PKCE", 200, strings.Replace(loginConfiguration, "S256", "plain", 1), ErrUnusableSignIn},
		{"not found", 404, "", ErrUnusableSignIn},
		{"blocked", 403, "<html>secret</html>", ErrSignInBlocked},
		{"not JSON", 200, "<html>secret</html>", ErrUnusableSignIn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PW_CREDENTIALS_DIR", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			opts := OAuthLoginOptions{Host: "example.test", HTTPClient: &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/oidc/.well-known/openid-configuration" {
					t.Fatalf("unexpected request to %s", r.URL.Path)
				}
				return oauthReply(tc.status, tc.body)
			})}, OpenBrowser: func(context.Context, string) bool { t.Fatal("opened browser"); return false }}
			if _, err := LoginOAuth(t.Context(), opts); !errors.Is(err, tc.want) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestOAuthLoginDeviceAndBrowserFallback(t *testing.T) {
	for _, device := range []bool{true, false} {
		t.Run(fmt.Sprintf("device=%t", device), func(t *testing.T) {
			t.Setenv("PW_CREDENTIALS_DIR", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv("PW_API_KEY", "ignored")
			t.Setenv("PW_CONTEXT", "ignored")
			t.Setenv("PW_PLATFORM_HOST", "ignored.test")
			synctest.Test(t, func(t *testing.T) {
				opened := false
				var out strings.Builder
				jar, err := cookiejar.New(nil)
				if err != nil {
					t.Fatal(err)
				}
				platform := &url.URL{Scheme: "https", Host: "example.test", Path: "/"}
				jar.SetCookies(platform, []*http.Cookie{{Name: "session", Value: "other"}})
				client := &http.Client{Jar: jar, Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host != "example.test" || r.URL.Scheme != "https" {
						t.Fatalf("wrong login host: %v", r.URL)
					}
					if strings.HasPrefix(r.URL.Path, "/api/auth/") && r.Header.Get("Authorization") != "Bearer pwoa_new" {
						t.Fatal("did not validate with the new access token")
					}
					switch r.URL.Path {
					case "/api/oidc/.well-known/openid-configuration":
						return oauthReply(200, loginConfiguration)
					case "/start":
						return oauthReply(200, oauthDeviceStart)
					case "/token":
						if r.PostFormValue("grant_type") == "refresh_token" {
							return oauthReply(400, `{"error":"invalid_request"}`)
						}
						return oauthReply(200, rotated)
					case "/api/auth/whoami":
						if r.Header.Get("Cookie") != "" {
							return oauthReply(200, `"user:other"`)
						}
						return oauthReply(200, `"user:ada"`)
					case "/api/auth/whoami/organization":
						if r.Header.Get("Cookie") != "" {
							return oauthReply(200, `"other-org"`)
						}
						return oauthReply(200, `"acme"`)
					default:
						t.Fatalf("unexpected request to %s", r.URL.Path)
						return nil, nil
					}
				})}
				subject, err := LoginOAuth(t.Context(), OAuthLoginOptions{Host: "https://example.test/", Device: device, HTTPClient: client, Out: &out, OpenBrowser: func(context.Context, string) bool { opened = true; return false }})
				if err != nil || subject != "ada" || opened == device {
					t.Fatalf("subject=%q opened=%t err=%v", subject, opened, err)
				}
				if !strings.Contains(out.String(), "BCDF-GHJK") || !strings.Contains(out.String(), "plain text") || strings.Contains(out.String(), "secret") {
					t.Fatalf("unexpected prompt %q", out.String())
				}
				cfg, err := LoadCredentialConfig()
				if client.Jar != jar || len(jar.Cookies(platform)) != 1 {
					t.Fatal("login changed the caller's cookie jar")
				}
				if err != nil || cfg.CurrentIdentity != "user:ada@example.test" || cfg.Identities[cfg.CurrentIdentity].Organization != "acme" {
					t.Fatalf("did not select the canonical identity: %v", err)
				}
				if stat, err := os.Stat(cfg.path); err != nil || stat.Mode().Perm()&0077 != 0 && os.PathSeparator != '\\' {
					t.Fatalf("credentials are not private: %v %v", stat, err)
				}
				a, err := NewOAuthAuth(OAuthOptions{Context: cfg.CurrentIdentity, HTTPClient: client})
				if err != nil {
					t.Fatal(err)
				}
				if token, err := a.Token(t.Context()); err != nil || token != "pwoa_new" {
					t.Fatalf("could not use saved login: %v", err)
				}
			})
		})
	}
}
