package parallelworks

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestVerifyCredential(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	platform := &url.URL{Scheme: "https", Host: "example.test:8443", Path: "/"}
	jar.SetCookies(platform, []*http.Cookie{{Name: "session", Value: "other"}})
	for _, tc := range []struct {
		name, credential, htmlPath string
		bearer                     bool
	}{
		{"token", "pwoa_static", "", true},
		{"API key", "pwt_example.fake", "", false},
		{"HTML user", "pwt_example.fake", saveWhoami, false},
		{"HTML organization", "pwoa_static", saveOrg, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Jar: jar, Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme != platform.Scheme || r.URL.Host != platform.Host || r.Header.Get("Cookie") != "" {
					t.Fatal("unexpected origin or ambient session")
				}
				if tc.bearer {
					if r.Header.Get("Authorization") != "Bearer "+tc.credential {
						t.Fatal("missing bearer token")
					}
				} else if user, password, ok := r.BasicAuth(); !ok || user != tc.credential || password != "" {
					t.Fatal("missing API key")
				}
				body, contentType := "user:alice", "text/plain; charset=utf-8"
				if r.URL.Path == tc.htmlPath {
					body, contentType = "<html>Sign in</html>", "text/html"
				} else if r.URL.Path == saveOrg {
					body, contentType = `"org2"`, "Application/JSON; charset=utf-8"
				} else if r.URL.Path != saveWhoami {
					t.Fatal("unexpected identity endpoint")
				}
				resp, err := oauthReply(200, body)
				resp.Header.Set("Content-Type", contentType)
				return resp, err
			})}
			who, org, err := VerifyCredential(t.Context(), platform.String(), tc.credential, client)
			if client.Jar != jar || len(jar.Cookies(platform)) != 1 {
				t.Fatal("modified caller's cookie jar")
			}
			if tc.htmlPath != "" {
				if err == nil || who != "" || org != "" {
					t.Fatal("accepted an HTML identity")
				}
			} else if err != nil || who != "user:alice" || org != "org2" {
				t.Fatalf("wrong identity: %q, %q, %v", who, org, err)
			}
		})
	}
}

func TestSaveCredentialPreservesLegacyFields(t *testing.T) {
	path := oauthFixture(t, fileSession, time.Hour)
	const canonical = "user:alice@example.test"
	if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
		id := cfg.Identities["work"]
		delete(cfg.Identities, "work")
		id.Name, id.CanonicalName, id.OAuth = canonical, "", nil
		cfg.Identities[canonical] = id
		return cfg.SetCurrentContext(canonical)
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveCredential(t.Context(), OAuthLoginOptions{Host: "example.test"}, "user:alice", "org2", "pwt_example.fake"); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadCredentialConfigFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	id := cfg.Identities[canonical]
	if id.extra["passkey"] == nil || id.CanonicalName != canonical || id.ApiKey != "pwt_example.fake" {
		t.Fatal("did not update the legacy identity in place")
	}
}

func TestSaveCredentialStatic(t *testing.T) {
	t.Setenv("PW_CREDENTIALS_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("PW_CONTEXT", "ignored")
	t.Setenv("PW_PLATFORM_HOST", "ignored.test")
	opts := OAuthLoginOptions{Host: "https://example.test:8443/", HTTPClient: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("revalidated a static credential or discovered OAuth unnecessarily")
		return nil, nil
	})}}
	const canonical = "user:alice@example.test:8443"
	for _, tc := range []struct{ key, token string }{
		{"pwt_example.fake", ""}, {"", "pwoa_fake"}, {"pwcd_example.fake", ""}, {"", "a.b.c"}, {"other", ""},
	} {
		if err := SaveCredential(t.Context(), opts, "user:alice", "org2", tc.key+tc.token); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadCredentialConfig()
		if err != nil {
			t.Fatal(err)
		}
		id := cfg.Identities[canonical]
		if len(cfg.Identities) != 1 || cfg.CurrentIdentity != canonical || id.CanonicalName != canonical || id.Server != "example.test:8443" ||
			id.Organization != "org2" || id.ApiKey != tc.key || id.Token != tc.token || len(id.OAuth) != 0 {
			t.Fatal("wrong context or static credential type")
		}
	}
}

func TestSaveCredentialReplacesOAuth(t *testing.T) {
	for _, tc := range []struct {
		session, fail, warning string
		revoke                 bool
	}{
		{fileSession, "file", "", true},
		{`"signInId":"id"`, "access only", "", true},
		{keychainSession, "keychain", "", true},
		{keychainSession, "no store", "revoke the replaced sign-in", false},
		{keychainSession, "get", "revoke the replaced sign-in", false},
		{keychainSession, "off platform", "revoke the replaced sign-in", false},
		{keychainSession, "revoke", "revoke the replaced sign-in", true},
		{keychainSession, "delete", "remove the replaced sign-in", true},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			path := oauthFixture(t, tc.session, time.Hour)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			k := &saveKeychain{tokens: map[string]string{"pw-cli:account": "pwor_secret"}, fail: tc.fail}
			var out strings.Builder
			var revoked bool
			a := oauthFixtureAuth(t, k, func(r *http.Request) (*http.Response, error) {
				cancel()
				cfg, err := LoadCredentialConfig()
				if err != nil || cfg.Identities["work"].ApiKey != "pwcd_example.fake" || r.Context().Err() != nil {
					t.Fatal("cleanup not performed independently after commit")
				}
				if r.URL.Host != "example.test" || r.URL.Scheme != "https" || r.Header.Get("Authorization") != "" {
					t.Fatal("sent credentials off platform or authenticated cleanup")
				}
				switch r.URL.Path {
				case "/api/oidc/.well-known/openid-configuration":
					if tc.fail == "off platform" {
						return oauthReply(200, strings.Replace(metadata, "example.test/new/revoke", "other.test/revoke", 1))
					}
					return oauthReply(200, metadata)
				case "/new/revoke":
					token, hint := "pwor_secret", "refresh_token"
					if tc.fail == "access only" {
						token, hint = "pwoa_work", "access_token"
					}
					if revoked || r.PostFormValue("token") != token || r.PostFormValue("token_type_hint") != hint {
						t.Fatal("wrong revocation")
					}
					revoked = true
					if tc.fail == "revoke" {
						return oauthReply(400, `{"error":"pwor_secret"}`)
					}
					return oauthReply(200, "")
				default:
					t.Fatal("unexpected HTTP request")
					return nil, nil
				}
			})
			opts := OAuthLoginOptions{Host: "example.test", HTTPClient: a.client, Keychain: k, Out: &out}
			if tc.fail == "no store" {
				opts.Keychain = nil
			}
			if err := SaveCredential(ctx, opts, "user:alice", "org2", "pwcd_example.fake"); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadCredentialConfigFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			id := cfg.Identities["work"]
			if cfg.CurrentIdentity != "work" || len(cfg.Identities) != 2 || id.Token != "" || len(id.OAuth) != 0 || id.ApiKey != "pwcd_example.fake" ||
				id.Organization != "org2" || id.extra["passkey"] == nil || cfg.extra["cspBucketCredentials"] == nil || strings.Contains(saveCredentials(t, path), "pwor_") {
				t.Fatal("did not safely replace the matching sign-in in place")
			}
			if _, err := a.Token(t.Context()); !errors.Is(err, ErrSignInExpired) {
				t.Fatalf("old sign-in still usable: %v", err)
			}
			if revoked != tc.revoke || k.added != "" || (len(k.tokens) == 0) != (tc.fail == "keychain") {
				t.Fatal("incorrect cleanup of old session")
			}
			if msg := out.String(); !strings.Contains(msg, tc.warning) || tc.warning == "" && msg != "" || strings.Contains(msg, "pwor_") || strings.Contains(msg, "pwcd_") {
				t.Fatal("missing, unexpected or unsafe cleanup warning")
			}
		})
	}
}

func TestSaveCredentialRefusesUnsafeReplacement(t *testing.T) {
	path := oauthFixture(t, fileSession, time.Hour)
	before := saveCredentials(t, path)
	a := oauthFixtureAuth(t, nil, nil)
	for _, tc := range []struct {
		name, subject, org, credential string
		want                           error
	}{
		{"agent", "user:alice", "org1", "pwoa_static", ErrContextIsWorkload},
		{"work", "user:bob", "org1", "pwoa_static", ErrContextAlreadyExists},
		{"work", "user:alice", "org1", "pwoa_work", ErrContextAlreadyExists},
		{"work", "user:alice", "org1", "", ErrInvalidCredential},
		{"work", "user:alice", "org1", "invalid\nheader", ErrInvalidCredential},
		{"work", "user:", "org1", "pwoa_static", nil},
		{"work", "user:alice", "org1\n", "pwoa_static", nil},
	} {
		opts := OAuthLoginOptions{Host: "example.test", ContextName: tc.name, HTTPClient: a.client}
		err := SaveCredential(t.Context(), opts, tc.subject, tc.org, tc.credential)
		if err == nil || tc.want != nil && !errors.Is(err, tc.want) || saveCredentials(t, path) != before {
			t.Fatalf("did not refuse unsafe replacement: %v", err)
		}
	}
}

func TestSaveCredentialKeepsIdenticalAccessToken(t *testing.T) {
	oauthFixture(t, `"signInId":"id"`, time.Hour)
	a := oauthFixtureAuth(t, nil, nil)
	opts := OAuthLoginOptions{Host: "example.test", HTTPClient: a.client}
	if err := SaveCredential(t.Context(), opts, "user:alice", "org2", "pwoa_work"); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadCredentialConfig()
	if err != nil || cfg.Identities["work"].Token != "pwoa_work" || len(cfg.Identities["work"].OAuth) != 0 {
		t.Fatalf("access-only token not retained as static: %v", err)
	}
}

func TestSaveCredentialDoesNotFollowReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := oauthFixture(t, fileSession, time.Hour)
		a := oauthFixtureAuth(t, nil, nil)
		unlock, err := a.lockRotation(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			opts := OAuthLoginOptions{Host: "example.test", HTTPClient: a.client}
			result <- SaveCredential(t.Context(), opts, "user:alice", "org2", "pwoa_static")
		}()
		synctest.Wait()
		err = UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
			return cfg.UpsertContext("work", "user:alice@example.test", "example.test", "org1", "pwoa_other")
		})
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, ErrContextAlreadyExists) || !strings.Contains(saveCredentials(t, path), "pwoa_other") {
			t.Fatalf("did not preserve concurrent replacement: %v", err)
		}
	})
}

func TestSaveCredentialWaitsForRotation(t *testing.T) {
	for _, credential := range []string{"pwoa_static", "pwoa_work", "pwoa_new"} {
		t.Run(credential, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := oauthFixture(t, fileSession, time.Minute)
				before := saveCredentials(t, path)
				result := make(chan error, 1)
				var revoked []string
				opts := OAuthLoginOptions{Host: "example.test", ContextName: "work"}
				a := oauthFixtureAuth(t, nil, func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/new/token":
						go func() { result <- SaveCredential(t.Context(), opts, "user:alice", "org2", credential) }()
						synctest.Wait()
						if saveCredentials(t, path) != before {
							t.Fatal("replaced a sign-in during rotation")
						}
						return oauthReply(200, rotated)
					case "/new/revoke":
						revoked = append(revoked, r.PostFormValue("token"))
						return oauthReply(200, "")
					default:
						return oauthReply(200, metadata)
					}
				})
				opts.HTTPClient = a.client
				if _, err := a.Token(t.Context()); err != nil {
					t.Fatal(err)
				}
				err := <-result
				if credential != "pwoa_static" {
					if !errors.Is(err, ErrContextAlreadyExists) || len(revoked) != 0 || !strings.Contains(saveCredentials(t, path), "pwor_new") {
						t.Fatalf("failed to preserve the pasted token's rotating session: %v", err)
					}
					return
				}
				if err != nil || len(revoked) != 1 || revoked[0] != "pwor_new" || !strings.Contains(saveCredentials(t, path), "pwoa_static") {
					t.Fatalf("did not revoke the rotated refresh token and save the static token: %v", err)
				}
			})
		})
	}
}
