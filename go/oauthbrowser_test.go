package parallelworks

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func oauthProtocol(rt roundTripperFunc) (*OAuthAuth, *OpenIDConfiguration) {
	origin, _ := oauthOrigin("example.test")
	a := &OAuthAuth{origin: origin, client: oauthHTTPClient(&http.Client{Transport: rt})}
	return a, &OpenIDConfiguration{
		Issuer:                      "https://example.test/api/oidc",
		AuthorizationEndpoint:       "https://example.test/authorize?tenant=acme&state=stale&client_id=x&client_id=y",
		TokenEndpoint:               "https://example.test/token",
		DeviceAuthorizationEndpoint: "https://example.test/start",
	}
}

func TestOAuthBrowserLogin(t *testing.T) {
	for _, tc := range []struct {
		name, answer, landing string
		redeems, saves        int
	}{
		{"ok", "code=grant", "signed-in", 1, 1},
		{"cancelled", "error=access_denied", "sign-in-failed?reason=cancelled", 0, 0},
		{"denied", "error=access_denied&error_description=secret", "sign-in-failed?reason=failed", 0, 0},
		{"wrong issuer", "code=grant&iss=secret", "sign-in-failed?reason=failed", 0, 0},
		{"duplicate code", "code=grant&code=other", "sign-in-failed?reason=failed", 0, 0},
		{"gateway error", "code=grant", "sign-in-failed?reason=failed", 1, 0},
		{"cancel during exchange", "code=grant", "sign-in-failed?reason=failed", 1, 1},
		{"save failed", "code=grant", "sign-in-failed?reason=failed", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			browser := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			visit := func(target string, want int) string {
				resp, err := browser.Get(target)
				if err != nil {
					t.Error(err)
					return ""
				}
				resp.Body.Close()
				if resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
					t.Errorf("loopback: %v %v", resp.Status, resp.Header)
				}
				return resp.Header.Get("Location")
			}
			var opened, callback, challenge string
			var probes, prompts, redeems, saves int
			a, config := oauthProtocol(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/token" || r.PostFormValue("client_id") != "pw-cli" {
					t.Fatal("unexpected endpoint or client")
				}
				if r.PostFormValue("grant_type") == "refresh_token" && !r.PostForm.Has("refresh_token") {
					probes++
					return oauthReply(400, `{"error":"invalid_request"}`)
				}
				redeems++
				verifier := r.PostFormValue("code_verifier")
				sum := sha256.Sum256([]byte(verifier))
				if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(verifier) || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge ||
					r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("code") != "grant" ||
					r.PostFormValue("device_name") != "laptop" || r.PostFormValue("redirect_uri") != strings.Split(callback, "?")[0] {
					t.Fatal("wrong code redemption")
				}
				visit(callback, http.StatusConflict)
				if tc.name == "gateway error" {
					return oauthReply(502, "secret")
				}
				if tc.name == "cancel during exchange" {
					cancel()
				}
				return oauthReply(200, rotated)
			})
			landed := make(chan string, 1)
			opts := OAuthLoginOptions{DeviceName: "laptop", Timeout: 5 * time.Second}
			opts.OpenBrowser = func(_ context.Context, target string) bool {
				opened = target
				u, err := url.Parse(target)
				if err != nil || probes != 1 {
					t.Fatal("expected a URL after one preflight")
				}
				q := u.Query()
				if q.Get("tenant") != "acme" || len(q["client_id"]) != 1 || q.Get("client_id") != "pw-cli" || q.Has("device_name") ||
					q.Get("response_type") != "code" || q.Get("scope") != oauthScopes || q.Get("code_challenge_method") != "S256" ||
					len(q["state"]) != 1 || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(q.Get("state")) ||
					!regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+/callback$`).MatchString(q.Get("redirect_uri")) {
					t.Fatal("wrong authorization parameters")
				}
				challenge = q.Get("code_challenge")
				visit(q.Get("redirect_uri")+"?state=forged&code=stolen", http.StatusBadRequest)
				callback = q.Get("redirect_uri") + "?state=" + q.Get("state") + "&" + tc.answer
				go func() { landed <- visit(callback, http.StatusFound) }()
				return true
			}
			opts.OnBrowserURL = func(p OAuthBrowserPrompt) {
				prompts++
				if p.Host != "example.test" || p.URL != opened {
					t.Fatal("unexpected browser prompt")
				}
			}
			subject, err := a.browserLogin(ctx, config, opts, func(tokens oauthTokens) (string, error) {
				saves++
				if tokens.AccessToken != "pwoa_new" || tokens.RefreshToken != "pwor_new" {
					t.Fatal("wrong tokens saved")
				}
				if err := ctx.Err(); err != nil {
					return "", err
				}
				if tc.name == "save failed" {
					return "", errors.New("save failed")
				}
				return "ada", nil
			})
			if prompts != 1 || (tc.name == "ok") != (err == nil) || (subject == "ada") != (err == nil) ||
				errors.Is(err, ErrSignInCancelled) != (tc.name == "cancelled") || errors.Is(err, context.Canceled) != (tc.name == "cancel during exchange") ||
				err != nil && strings.Contains(err.Error(), "secret") || redeems != tc.redeems || saves != tc.saves {
				t.Fatalf("subject=%q err=%v redeems=%d saves=%d", subject, err, redeems, saves)
			}
			if location := <-landed; location != "https://example.test/device/"+tc.landing {
				t.Fatalf("redirected to %q", location)
			}
		})
	}
}

func TestOAuthBrowserPreflight(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		a, config := oauthProtocol(func(*http.Request) (*http.Response, error) {
			if disabled {
				return oauthReply(403, `{"error":"unauthorized_client","error_uri":"/problems/activate/first_party_sign_in_disabled"}`)
			}
			return oauthReply(400, `{"error":"invalid_grant"}`)
		})
		opened := false
		opts := OAuthLoginOptions{OpenBrowser: func(context.Context, string) bool { opened = true; return false }}
		_, err := a.browserLogin(t.Context(), config, opts, nil)
		if opened == disabled || errors.Is(err, ErrSignInDisabled) != disabled || errors.Is(err, errBrowserUnusable) == disabled {
			t.Fatalf("disabled=%v opened=%v err=%v", disabled, opened, err)
		}
	}
}
