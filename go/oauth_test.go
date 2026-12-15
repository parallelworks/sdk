package parallelworks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	fileSession     = `"signInId":"id/1", "refreshToken":"pwor_secret"`
	keychainSession = `"signInId":"id/1", "keychainAccount":"account"`
	metadata        = `{"issuer":"https://example.test/api/oidc","token_endpoint":"https://example.test/new/token","revocation_endpoint":"https://example.test/new/revoke"}`
	rotated         = `{"token_type":"Bearer","access_token":"pwoa_new","expires_in":3600,"refresh_token":"pwor_new"}`
)

func oauthFixture(t *testing.T, session string, ttl time.Duration) string {
	t.Helper()
	t.Setenv("PW_CREDENTIALS_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("PW_CONTEXT", "")
	t.Setenv("PW_API_KEY", "pwoa_ignored")
	t.Setenv("PW_PLATFORM_HOST", "elsewhere.test")
	path, err := DefaultCredentialConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	expires, err := json.Marshal(time.Now().Add(ttl))
	if err != nil {
		t.Fatal(err)
	}
	data := strings.ReplaceAll(pwCredentialsFile, "example.com", "example.test")
	data = strings.Replace(data, `"keychainAccount": "work"`, session+`,"opaque":42,"expiresAt":`+string(expires), 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func oauthFixtureAuth(t *testing.T, keychain OAuthKeychain, rt roundTripperFunc) *OAuthAuth {
	t.Helper()
	if rt == nil {
		rt = func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected HTTP request")
			return nil, nil
		}
	}
	client := &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	auth, err := NewOAuthAuth(OAuthOptions{HTTPClient: client, Keychain: keychain})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

func oauthReply(code int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestOAuthSelectsAndPinsOneContext(t *testing.T) {
	oauthFixture(t, fileSession, time.Hour)
	if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
		cfg.CurrentIdentity = "agent"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewOAuthAuth(OAuthOptions{}); !errors.Is(err, ErrSignInExpired) {
		t.Fatalf("workload accepted: %v", err)
	}
	t.Setenv("PW_CONTEXT", "work")
	a := oauthFixtureAuth(t, nil, nil)
	t.Setenv("PW_CONTEXT", "missing")
	if _, err := NewOAuthAuth(OAuthOptions{}); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("missing context: %v", err)
	}
	if _, err := NewOAuthAuth(OAuthOptions{Context: "work"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PW_CREDENTIALS_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if a.PlatformHost() != "example.test" {
		t.Fatalf("host = %s", a.PlatformHost())
	}
	for _, target := range []string{"https://other.test", "http://example.test", "https://example.test:8443", "https://example.teſt", "https://@example.test", "https://user@example.test"} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Apply(req); err == nil || req.Header.Get("Authorization") != "" {
			t.Fatalf("allowed %s", target)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), "GET", "https://EXAMPLE.TEST:443/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "other.test"
	if err := a.Apply(req); err == nil {
		t.Fatal("allowed a different Host header")
	}
	req.Host = "example.test"
	if err := a.Apply(req); err != nil || req.Header.Get("Authorization") != "Bearer pwoa_work" {
		t.Fatalf("could not use selected context: %v", err)
	}
}

func TestOAuthMatchesTheOpenedIdentityNotTheCurrentName(t *testing.T) {
	oauthFixture(t, fileSession, time.Hour)
	cfg, err := LoadCredentialConfig()
	if err != nil {
		t.Fatal(err)
	}
	original := cfg.Identities["work"]
	other := original
	other.OAuth = json.RawMessage(`{"clientId":"pw-cli","signInId":"second","refreshToken":"pwor_other"}`)
	cfg.Identities["work"] = other
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	a := oauthFixtureAuth(t, nil, nil)
	if err := cfg.RenameContext("work", "renamed"); err != nil {
		t.Fatal(err)
	}
	cfg.Identities["work"] = original
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if a.MatchesIdentity(original) || !a.MatchesIdentity(cfg.Identities["renamed"]) {
		t.Fatal("matched the context name rather than the sign-in opened between reads")
	}
	other.Token = "pwoa_rotated"
	other.OAuth = json.RawMessage(`{"clientId":"pw-cli","signInId":"second","keychainAccount":"new"}`)
	if !a.MatchesIdentity(other) {
		t.Fatal("token rotation changed the login")
	}
	for _, change := range []func(*Identity){
		func(id *Identity) { id.Server = "other.test" },
		func(id *Identity) { id.CanonicalName = "user:other@example.test" },
		func(id *Identity) { id.Organization = "other" },
		func(id *Identity) { id.ApiKey = "api_key" },
		func(id *Identity) { id.Workload = json.RawMessage(`{}`) },
		func(id *Identity) { id.OAuth = nil },
	} {
		changed := other
		change(&changed)
		if a.MatchesIdentity(changed) {
			t.Fatal("accepted a different principal or invalid OAuth session")
		}
	}
}

func TestOAuthRequiresAnUnambiguousLogin(t *testing.T) {
	for _, session := range []string{`"refreshToken":"pwor_secret"`, fileSession + `,"keychainAccount":"other"`, fileSession + `,"clientId":"another-client"`} {
		oauthFixture(t, session, time.Hour)
		if _, err := NewOAuthAuth(OAuthOptions{}); !errors.Is(err, ErrSignInExpired) {
			t.Fatalf("accepted unsupported login: %v", err)
		}
	}
	oauthFixture(t, `"keychainAccount":"legacy"`, time.Hour)
	a := oauthFixtureAuth(t, nil, nil)
	if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
		return cfg.RenameContext("work", "new")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
		cfg.Identities["copy"] = cfg.Identities["new"]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Token(t.Context()); !errors.Is(err, ErrSignInExpired) {
		t.Fatalf("accepted duplicate: %v", err)
	}
	if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
		other := cfg.Identities["copy"]
		other.Organization = "other"
		cfg.Identities["copy"] = other
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Token(t.Context()); !errors.Is(err, ErrSignInExpired) {
		t.Fatalf("accepted a duplicate with conflicting metadata: %v", err)
	}
}

func TestOAuthSavesARotationEvenWhenCanceled(t *testing.T) {
	path := oauthFixture(t, fileSession, -time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/oidc/.well-known/openid-configuration":
			return oauthReply(200, metadata)
		case "/new/token":
			if r.Method != "POST" || r.PostFormValue("refresh_token") != "pwor_secret" || r.PostFormValue("grant_type") != "refresh_token" || r.PostFormValue("client_id") != "pw-cli" {
				t.Fatal("wrong grant")
			}
			cancel()
			if r.Context().Err() != nil {
				t.Fatal("canceled during rotation")
			}
			if _, bounded := r.Context().Deadline(); !bounded {
				t.Fatal("unbounded rotation")
			}
			editCtx, done := context.WithTimeout(t.Context(), time.Second)
			defer done()
			if err := UpdateCredentialConfigAt(editCtx, path, func(cfg *CredentialConfig) error {
				cfg.CurrentIdentity = "agent"
				return cfg.RenameContext("work", "new")
			}); err != nil {
				t.Fatal(err)
			}
			return oauthReply(200, rotated)
		default:
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
			return nil, nil
		}
	})
	t.Setenv("PW_CREDENTIALS_DIR", t.TempDir())
	if got, err := a.Token(ctx); err != nil || got != "pwoa_new" {
		t.Fatalf("rotation failed: %v", err)
	}
	if got, err := a.Token(t.Context()); err != nil || got != "pwoa_new" {
		t.Fatalf("rotation not saved: %v", err)
	}
	latest := readJSON(t, path)
	id := latest["identities"].(map[string]any)["new"].(map[string]any)
	oauth := id["oauth"].(map[string]any)
	if latest["currentIdentity"] != "agent" || latest["cspBucketCredentials"] == nil || id["passkey"] == nil || oauth["opaque"] != float64(42) || oauth["refreshToken"] != "pwor_new" {
		t.Fatal("lost unrelated state or the rotation")
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected permissions: %v, %v", info, err)
	}
}

func TestOAuthFailsClosedBeforeRotation(t *testing.T) {
	for _, which := range []string{"rotation", "credentials", "held", "symlink", "sudo"} {
		t.Run(which, func(t *testing.T) {
			path := oauthFixture(t, fileSession, -time.Minute)
			a := oauthFixtureAuth(t, nil, nil)
			var want error
			switch which {
			case "rotation", "credentials":
				lock := a.fileLock
				if which == "rotation" {
					lock = a.rotationLock
				}
				if err := os.MkdirAll(lock, 0700); err != nil {
					t.Fatal(err)
				}
			case "held":
				unlock, err := lockConfigPath(t.Context(), a.fileLock)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				want = context.DeadlineExceeded
			case "symlink":
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".moved", path); err != nil {
					t.Skip(err)
				}
			case "sudo":
				if os.Geteuid() != 0 {
					t.Skip("needs root")
				}
				if err := os.Chown(filepath.Dir(path), 65534, -1); err != nil {
					t.Skip(err)
				}
				t.Setenv("SUDO_USER", "test")
				want = ErrSudoWouldLockOut
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			_, err := a.Token(ctx)
			if err == nil || want != nil && !errors.Is(err, want) {
				t.Fatalf("unsafe rotation: %v", err)
			}
			if _, _, err := a.SignOut(ctx, true); err == nil {
				t.Fatal("unsafe sign-out")
			}
		})
	}
}

// A failing adapter must never put its error text or refresh token into a file or an error.
type failingOAuthKeychain struct{}

func (failingOAuthKeychain) Get(string, string) (string, error) { return "pwor_secret", nil }
func (failingOAuthKeychain) Set(_, _, token string) error       { return errors.New(token) }
func (failingOAuthKeychain) Delete(string, string) error        { return errors.New("pwor_secret") }

func TestOAuthDoesNotFallbackAfterRevokingAnUnsavedRotation(t *testing.T) {
	oauthFixture(t, keychainSession, time.Minute)
	var revoked string
	a := oauthFixtureAuth(t, failingOAuthKeychain{}, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/new/token":
			return oauthReply(200, rotated)
		case "/new/revoke":
			revoked = r.PostFormValue("token")
			return oauthReply(200, "")
		default:
			return oauthReply(200, metadata)
		}
	})
	token, err := a.Token(t.Context())
	if token != "" || !errors.Is(err, ErrOAuthKeychainUnavailable) || !errors.Is(err, ErrSignInExpired) || revoked != "pwor_new" {
		t.Fatalf("returned a revoked token or lost the storage error: %v", err)
	}
}

func TestOAuthKeychainFailureNeverDowngradesStorage(t *testing.T) {
	path := oauthFixture(t, keychainSession, -time.Minute)
	noStore := oauthFixtureAuth(t, nil, nil)
	if _, err := noStore.Token(t.Context()); !errors.Is(err, ErrOAuthKeychainUnavailable) {
		t.Fatalf("without keychain: %v", err)
	}
	if _, _, err := noStore.SignOut(t.Context(), true); !errors.Is(err, ErrOAuthKeychainUnavailable) {
		t.Fatalf("without keychain: %v", err)
	}
	var revoked []string
	a := oauthFixtureAuth(t, failingOAuthKeychain{}, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/new/token":
			return oauthReply(200, rotated)
		case "/new/revoke":
			revoked = append(revoked, r.PostFormValue("token"))
			return oauthReply(200, "")
		default:
			return oauthReply(200, metadata)
		}
	})
	if _, err := a.Token(t.Context()); !errors.Is(err, ErrOAuthKeychainUnavailable) || strings.Contains(err.Error(), "pwor_") {
		t.Fatalf("failed Set: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "pwor_") {
		t.Fatalf("keychain token on disk or unreadable credentials: %v", err)
	}
	_, revokeErr, err := a.SignOut(t.Context(), true)
	if err != nil || !errors.Is(revokeErr, ErrOAuthKeychainUnavailable) || strings.Contains(revokeErr.Error(), "pwor_") {
		t.Fatalf("failed Delete: %v, %v", revokeErr, err)
	}
	if len(revoked) != 2 || revoked[0] != "pwor_new" || revoked[1] != "pwor_secret" {
		t.Fatal("didn't clean up both tokens")
	}
}

func TestOAuthSignOutReportsRemoteFailureSeparately(t *testing.T) {
	path := oauthFixture(t, fileSession, time.Hour)
	a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
		if readJSON(t, path)["currentIdentity"] != "agent" {
			t.Fatal("revocation before local sign-out")
		}
		if r.Method == "GET" {
			return oauthReply(200, metadata)
		}
		if r.PostFormValue("token") != "pwor_secret" || r.PostFormValue("token_type_hint") != "refresh_token" {
			t.Fatal("wrong revocation request")
		}
		return oauthReply(400, `{"error":"pwor_secret"}`)
	})
	next, revokeErr, err := a.SignOut(t.Context(), true)
	if err != nil || next != "agent" || revokeErr == nil || strings.Contains(revokeErr.Error(), "pwor_secret") {
		t.Fatalf("sign-out: %q, %v, %v", next, revokeErr, err)
	}
	if _, err := a.Token(t.Context()); !errors.Is(err, ErrSignInExpired) {
		t.Fatalf("still signed in: %v", err)
	}
}
