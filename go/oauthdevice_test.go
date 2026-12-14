package parallelworks

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const oauthDeviceStart = `{"device_code":"secret","user_code":"BCDF-GHJK","verification_uri":"https://example.test/device","expires_in":600}`

func TestOAuthDevicePolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts, prompts, polls int
		var last time.Time
		waits := []int{5, 5, 10, 15, 20, 20}
		a, config := oauthProtocol(func(r *http.Request) (*http.Response, error) {
			if r.PostFormValue("client_id") != "pw-cli" {
				t.Fatal("wrong client")
			}
			if r.URL.Path == "/start" {
				if r.PostFormValue("scope") != oauthScopes || r.PostFormValue("device_name") != "laptop" {
					t.Fatal("wrong device authorization request")
				}
				starts++
				if starts == 1 {
					return oauthReply(503, "")
				}
				return oauthReply(200, oauthDeviceStart)
			}
			if r.URL.Path != "/token" || r.PostFormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
				r.PostFormValue("device_code") != "secret" || len(r.PostForm) != 3 {
				t.Fatal("wrong poll")
			}
			if elapsed := time.Since(last); elapsed != time.Duration(waits[polls])*time.Second {
				t.Fatalf("poll %d after %v, want %ds", polls, elapsed, waits[polls])
			}
			last = time.Now()
			polls++
			switch polls {
			case 1, 5:
				return oauthReply(400, `{"error":"authorization_pending"}`)
			case 2:
				return oauthReply(400, `{"error":"slow_down"}`)
			case 3:
				return nil, io.EOF
			case 4:
				return oauthReply(502, "upstream unavailable")
			default:
				return oauthReply(200, rotated)
			}
		})
		tokens, err := a.deviceLogin(t.Context(), config, OAuthLoginOptions{DeviceName: "laptop", OnDeviceCode: func(p OAuthDevicePrompt) {
			prompts++
			last = time.Now()
			if p.Host != "example.test" || p.VerificationURI != "https://example.test/device" || p.UserCode != "BCDF-GHJK" {
				t.Fatal("unexpected device prompt")
			}
		}})
		if err != nil || tokens.AccessToken != "pwoa_new" || starts != 2 || prompts != 1 || polls != len(waits) {
			t.Fatalf("starts=%d prompts=%d polls=%d err=%v", starts, prompts, polls, err)
		}
	})
}

func TestOAuthDevicePollingStops(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		want        error
		seconds     int
	}{
		{"expired", `{"error":"expired_token"}`, ErrSignInCodeExpired, 2},
		{"denied", `{"error":"access_denied"}`, ErrSignInCancelled, 2},
		{"refused", `{"error":"secret"}`, nil, 2},
		{"local expiry", `{"error":"authorization_pending"}`, ErrSignInCodeExpired, 3},
		{"caller deadline", "", context.DeadlineExceeded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx := t.Context()
				if tc.want == context.DeadlineExceeded {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				a, config := oauthProtocol(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/start" {
						return oauthReply(200, strings.Replace(oauthDeviceStart, "600", `3,"interval":2`, 1))
					}
					return oauthReply(400, tc.reply)
				})
				_, err := a.deviceLogin(ctx, config, OAuthLoginOptions{OnDeviceCode: func(OAuthDevicePrompt) {}})
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || strings.Contains(err.Error(), "secret") || time.Since(start) != time.Duration(tc.seconds)*time.Second {
					t.Fatalf("after %v: %v", time.Since(start), err)
				}
			})
		})
	}
}

func TestOAuthDeviceRejectsBadPrompts(t *testing.T) {
	for _, body := range []string{
		strings.Replace(oauthDeviceStart, "example.test", "other.test", 1),
		strings.Replace(oauthDeviceStart, "https:", "http:", 1),
		strings.Replace(oauthDeviceStart, "example.test", "secret@example.test", 1),
		strings.Replace(oauthDeviceStart, "BCDF-GHJK", `\u001b[31m`, 1),
		strings.Replace(oauthDeviceStart, "secret", "", 1),
		strings.Replace(oauthDeviceStart, "600", "9223372036854775807", 1),
	} {
		a, config := oauthProtocol(func(*http.Request) (*http.Response, error) { return oauthReply(200, body) })
		_, err := a.deviceLogin(t.Context(), config, OAuthLoginOptions{OnDeviceCode: func(OAuthDevicePrompt) { t.Fatal("prompted") }})
		if !errors.Is(err, errOAuthResponse) {
			t.Fatalf("got %v", err)
		}
	}
}
