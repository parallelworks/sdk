package parallelworks

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOAuthDoesNotSendSecretsOffPlatform(t *testing.T) {
	for _, tc := range []struct {
		name, replace, with string
		signOut             bool
	}{
		{"issuer host", "example.test/api/oidc", "other.test/api/oidc", false},
		{"issuer path", "/api/oidc", "/other", false},
		{"issuer query", "/api/oidc", "/api/oidc?pwor_secret", false},
		{"other origin", "https://example.test/new/token", "https://elsewhere.test/token", false},
		{"other port", "example.test/new/token", "example.test:8443/new/token", false},
		{"userinfo", "example.test/new/token", "pwor_secret@example.test/new/token", false},
		{"unicode", "example.test/new/token", "example.teſt/new/token", false},
		{"insecure", "https://example.test/new/token", "http://example.test/new/token", false},
		{"fragment", "/new/token", "/new/token#pwor_secret", false},
		{"revocation", "example.test/new/revoke", "other.test/revoke", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oauthFixture(t, fileSession, -time.Minute)
			a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" {
					t.Fatal("posted to an untrusted endpoint")
				}
				return oauthReply(200, strings.Replace(metadata, tc.replace, tc.with, 1))
			})
			var err error
			if tc.signOut {
				_, err, _ = a.SignOut(t.Context(), true)
			} else {
				_, err = a.Token(t.Context())
			}
			if err == nil || strings.Contains(err.Error(), "pwor_secret") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestOAuthEnforcesRedirectPolicyOnInjectedClient(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		code           int
		want           error
	}{
		{"off-platform", "https://other.test/token?pwor_secret", 307, ErrOffPlatformRedirect},
		{"insecure", "http://example.test/token?pwor_secret", 307, ErrInsecureRedirect},
		{"userinfo", "https://@example.test/token?pwor_secret", 307, ErrOffPlatformRedirect},
		{"as GET", "/token?pwor_secret", 303, ErrRedirectedAsGet},
		{"same platform POST", "/token", 307, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oauthFixture(t, fileSession, -time.Minute)
			posts := 0
			a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/oidc/.well-known/openid-configuration":
					return oauthReply(200, metadata)
				case "/new/token":
					posts++
					resp, _ := oauthReply(tc.code, "")
					resp.Header.Set("Location", tc.location)
					return resp, nil
				default:
					if tc.want != nil || r.Method != "POST" || r.PostFormValue("refresh_token") != "pwor_secret" {
						t.Fatal("unsafe redirect")
					}
					return oauthReply(200, rotated)
				}
			})
			_, err := a.Token(t.Context())
			if posts != 1 || !errors.Is(err, tc.want) || err != nil && strings.Contains(err.Error(), "pwor_secret") {
				t.Fatalf("posts = %d, err = %v", posts, err)
			}
		})
	}
}

func TestOAuthSignOutRejectsALoginPageInsteadOfRevocation(t *testing.T) {
	oauthFixture(t, `"signInId":"ended"`, time.Hour)
	a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return oauthReply(200, metadata)
		}
		if r.PostFormValue("token") != "pwoa_work" || r.PostFormValue("token_type_hint") != "access_token" {
			t.Fatal("wrong revocation request for a login without a refresh token")
		}
		return oauthReply(200, "<html>sign in</html>")
	})
	_, revokeErr, err := a.SignOut(t.Context(), true)
	if err != nil || !errors.Is(revokeErr, errOAuthResponse) {
		t.Fatalf("sign-out: %v, %v", revokeErr, err)
	}
}

func TestOAuthRejectsInvalidResponses(t *testing.T) {
	for _, body := range []string{
		strings.Replace(rotated, "Bearer", "Basic", 1),
		strings.Replace(rotated, "pwoa_new", "", 1),
		strings.Replace(rotated, "pwoa_new", `pwoa_new\u0000`, 1),
		strings.Replace(rotated, "3600", "0", 1),
		strings.Replace(rotated, "3600", "9223372036854775807", 1),
		rotated + strings.Repeat(" ", 1<<20),
	} {
		oauthFixture(t, fileSession, -time.Minute)
		a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
			if r.Method == "GET" {
				return oauthReply(200, metadata)
			}
			return oauthReply(200, body)
		})
		if token, err := a.Token(t.Context()); token != "" || !errors.Is(err, errOAuthResponse) {
			t.Fatalf("malformed response: %v", err)
		}
	}
}

func TestOAuthRetriesOnlyTransientFailures(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		ttl                     time.Duration
		status                  int
		body, retryAfter, token string
		wantErr                 bool
	}{
		{"retry", -time.Minute, 429, `{"error":true}`, "1", "pwoa_new", false},
		{"too long", -time.Minute, 503, "", "20", "", true},
		{"OAuth error", -time.Minute, 503, `{"error":"pwor_secret"}`, "", "", true},
		{"transport error", -time.Minute, 0, "", "", "", true},
		{"not expired", time.Minute, 502, "", "", "pwoa_work", false},
		{"invalid grant", time.Minute, 400, `{"error":"invalid_grant","error_description":"pwor_secret"}`, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oauthFixture(t, fileSession, tc.ttl)
			var failed time.Time
			a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					return oauthReply(200, metadata)
				}
				if !failed.IsZero() {
					if tc.name != "retry" || time.Since(failed) < time.Second {
						t.Fatal("retried too soon or unexpectedly")
					}
					return oauthReply(200, rotated)
				}
				failed = time.Now()
				if tc.status == 0 {
					return nil, errors.Join(context.Canceled, errors.New("pwor_secret"))
				}
				resp, _ := oauthReply(tc.status, tc.body)
				resp.Header.Set("Retry-After", tc.retryAfter)
				return resp, nil
			})
			token, err := a.Token(t.Context())
			if failed.IsZero() || token != tc.token || (err != nil) != tc.wantErr || err != nil && strings.Contains(err.Error(), "pwor_secret") {
				t.Fatalf("unexpected result: %v", err)
			}
			if tc.name == "invalid grant" && !errors.Is(err, ErrSignInExpired) {
				t.Fatalf("invalid grant: %v", err)
			}
		})
	}
}
