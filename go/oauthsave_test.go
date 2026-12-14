package parallelworks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	saveWhoami = "/api/auth/whoami"
	saveOrg    = saveWhoami + "/organization"
)

type savePlatform struct {
	t            *testing.T
	verify       roundTripperFunc
	revoked      []string
	refuseRevoke bool
}

func (p *savePlatform) roundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "example.test" || r.URL.RawQuery != "" {
		p.t.Fatal("unexpected origin or query")
	}
	switch r.URL.Path {
	case saveWhoami, saveOrg:
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer pwoa_new" {
			p.t.Fatal("identity lookup did not use the new access token")
		}
		if p.verify != nil {
			return p.verify(r)
		}
		if r.URL.Path == saveWhoami {
			return oauthReply(200, `"user:alice"`)
		}
		return oauthReply(200, `"org2"`)
	case "/new/revoke":
		token := r.PostFormValue("token")
		hint := "refresh_token"
		if IsToken(token) {
			hint = "access_token"
		}
		if r.Method != "POST" || r.Header.Get("Authorization") != "" || r.PostFormValue("client_id") != "pw-cli" ||
			r.PostFormValue("token_type_hint") != hint || r.Context().Err() != nil {
			p.t.Fatal("invalid or cancelled revocation request")
		}
		p.revoked = append(p.revoked, token)
		if token == "pwor_secret" {
			cfg, err := LoadCredentialConfig()
			if err != nil || cfg.Identities["work"].Token != "pwoa_new" {
				p.t.Fatal("revoked the old session before committing its replacement")
			}
		}
		if p.refuseRevoke {
			return oauthReply(400, `{"error":"pwor_secret","error_description":"pwor_new"}`)
		}
		return oauthReply(200, "")
	default:
		p.t.Fatal("unexpected request")
		return nil, nil
	}
}

type saveKeychain struct {
	tokens map[string]string
	fail   string
	cancel context.CancelFunc
	added  string
}

func (k *saveKeychain) Get(service, account string) (string, error) {
	if k.fail == "get" {
		return "", errors.New("pwor_secret")
	}
	return k.tokens[service+":"+account], nil
}

func (k *saveKeychain) Set(service, account, token string) error {
	k.added = account
	k.tokens[service+":"+account] = token
	if k.cancel != nil {
		k.cancel()
	}
	if k.fail == "set" {
		return errors.New(token)
	}
	return nil
}

func (k *saveKeychain) Delete(service, account string) error {
	if k.fail == "delete" {
		return errors.New("pwor_secret")
	}
	delete(k.tokens, service+":"+account)
	return nil
}

func runOAuthSave(t *testing.T, ctx context.Context, a *OAuthAuth, name, refresh string) (string, error) {
	t.Helper()
	var out strings.Builder
	tokens := oauthTokens{AccessToken: "pwoa_new", TokenType: "Bearer", ExpiresIn: 3600, RefreshToken: refresh}
	subject, err := a.saveLogin(ctx, OAuthLoginOptions{ContextName: name, Out: &out}, tokens, "https://example.test/new/revoke")
	if text := subject + out.String() + fmt.Sprint(err); strings.Contains(text, "pwoa_") || strings.Contains(text, "pwor_") {
		t.Fatal("token leaked in the subject, output or error")
	}
	if err != nil && subject != "" || err == nil && subject != "alice" {
		t.Fatalf("subject = %q, error = %v", subject, err)
	}
	return out.String(), err
}

func saveCredentials(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestOAuthSaveVerifiesIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
		body       string
	}{
		{"HTML user", saveWhoami, 200, `<html>Sign in</html>`},
		{"HTML organization", saveOrg, 200, `<html>Sign in</html>`},
		{"null user", saveWhoami, 200, `null`},
		{"null organization", saveOrg, 200, `null`},
		{"empty user", saveWhoami, 200, `"user:"`},
		{"user whitespace", saveWhoami, 200, `"user: alice"`},
		{"user control", saveWhoami, 200, `"user:al\u001bice"`},
		{"whoami failed", saveWhoami, 401, `{"message":"pwoa_new pwor_new"}`},
		{"empty organization", saveOrg, 200, `""`},
		{"organization whitespace", saveOrg, 200, `"org2 "`},
		{"organization control", saveOrg, 200, `"or\ng"`},
		{"organization failed", saveOrg, 403, `{"message":"pwoa_new pwor_new"}`},
		{"cancelled", saveOrg, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := oauthFixture(t, fileSession, time.Hour)
			before := saveCredentials(t, path)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := savePlatform{t: t}
			p.verify = func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != tc.path {
					if r.URL.Path != saveWhoami {
						t.Fatal("requested organization after invalid whoami")
					}
					return oauthReply(200, `"user:alice"`)
				}
				if tc.status == 0 {
					cancel()
					return nil, errors.New("pwoa_new")
				}
				resp, err := oauthReply(tc.status, tc.body)
				if strings.HasPrefix(tc.body, "<html>") {
					resp.Header.Set("Content-Type", "text/html; charset=utf-8")
				}
				return resp, err
			}
			k := &saveKeychain{tokens: make(map[string]string)}
			out, err := runOAuthSave(t, ctx, oauthFixtureAuth(t, k, p.roundTrip), "", "pwor_new")
			if err == nil || tc.status == 0 && !errors.Is(err, context.Canceled) || out != "" {
				t.Fatalf("verification error = %v, output = %q", err, out)
			}
			if k.added != "" || saveCredentials(t, path) != before || !slices.Equal(p.revoked, []string{"pwor_new"}) {
				t.Fatal("unverified login was stored or not revoked")
			}
		})
	}
}

func TestOAuthSaveReplacesSession(t *testing.T) {
	for _, tc := range []struct {
		name, session, refresh, fail, warning string
	}{
		{"file", fileSession, "pwor_new", "", "plain text"},
		{"access only", fileSession, "", "", ""},
		{"keychain", keychainSession, "pwor_new", "", ""},
		{"old token unavailable", keychainSession, "pwor_new", "get", "revoke the replaced sign-in"},
		{"revocation failed", keychainSession, "pwor_new", "revoke", "revoke the replaced sign-in"},
		{"deletion failed", keychainSession, "pwor_new", "delete", "remove the replaced sign-in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := oauthFixture(t, tc.session, time.Hour)
			p := savePlatform{t: t, refuseRevoke: tc.fail == "revoke"}
			k := &saveKeychain{tokens: map[string]string{"pw-cli:account": "pwor_secret"}, fail: tc.fail}
			var store OAuthKeychain
			if tc.session == keychainSession {
				store = k
			}
			a := oauthFixtureAuth(t, store, p.roundTrip)
			if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
				return cfg.SetCurrentContext("agent")
			}); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			out, err := runOAuthSave(t, t.Context(), a, "", tc.refresh)
			if err != nil || !strings.Contains(out, tc.warning) || tc.warning == "" && out != "" {
				t.Fatalf("save: %v, warning = %q", err, out)
			}
			wantRevoked := []string{"pwor_secret"}
			if tc.fail == "get" {
				wantRevoked = nil
			}
			if !slices.Equal(p.revoked, wantRevoked) {
				t.Fatal("wrong session revoked")
			}
			cfg, err := LoadCredentialConfigFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			id := cfg.Identities["work"]
			if cfg.CurrentIdentity != "work" || len(cfg.Identities) != 2 || id.Token != "pwoa_new" || id.Organization != "org2" ||
				id.CanonicalName != "user:alice@example.test" || id.extra["passkey"] == nil || cfg.extra["cspBucketCredentials"] == nil {
				t.Fatal("did not update the matching context in place")
			}
			s, ok := oauthSessionOf(id)
			if !ok || s.SignInID == "" || s.SignInID == "id/1" || s.ExpiresAt.Before(start.Add(time.Hour)) || s.ExpiresAt.After(time.Now().Add(time.Hour)) {
				t.Fatal("invalid replacement session")
			}
			if store == nil {
				if s.RefreshToken != tc.refresh || s.KeychainAccount != "" {
					t.Fatal("wrong file storage")
				}
			} else {
				if strings.Contains(saveCredentials(t, path), "pwor_") || s.KeychainAccount == "" || s.KeychainAccount == "account" || k.tokens["pw-cli:"+s.KeychainAccount] != tc.refresh {
					t.Fatal("refresh token not stored exclusively in a new account")
				}
				if _, kept := k.tokens["pw-cli:account"]; kept != (tc.fail != "") {
					t.Fatal("wrong cleanup of old account")
				}
			}
		})
	}
}

func TestOAuthSaveRevokesAccessOnly(t *testing.T) {
	for _, tc := range []struct{ contextName, revoke string }{
		{"work", "pwoa_work"}, {"agent", "pwoa_new"},
	} {
		oauthFixture(t, `"signInId":"access-only"`, time.Hour)
		p := savePlatform{t: t}
		out, err := runOAuthSave(t, t.Context(), oauthFixtureAuth(t, nil, p.roundTrip), tc.contextName, "")
		if (err != nil) != (tc.contextName == "agent") || out != "" || !slices.Equal(p.revoked, []string{tc.revoke}) {
			t.Fatalf("wrong access-only cleanup for %s: %v", tc.contextName, err)
		}
	}
}

func TestOAuthSaveDoesNotDowngradeToFile(t *testing.T) {
	path := oauthFixture(t, keychainSession, time.Hour)
	before := saveCredentials(t, path)
	p := savePlatform{t: t}
	a := oauthFixtureAuth(t, nil, p.roundTrip)
	out, err := runOAuthSave(t, t.Context(), a, "", "pwor_new")
	if !errors.Is(err, ErrOAuthKeychainUnavailable) || out != "" || !slices.Equal(p.revoked, []string{"pwor_new"}) || saveCredentials(t, path) != before {
		t.Fatalf("failed to preserve keychain login and revoke only the unsaved login: %v", err)
	}
}

func TestOAuthSaveRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"set", ErrOAuthKeychainUnavailable},
		{"cancel after set", context.Canceled},
		{"write", nil},
		{"workload", ErrContextIsWorkload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := oauthFixture(t, keychainSession, time.Hour)
			before := saveCredentials(t, path)
			p := savePlatform{t: t, refuseRevoke: tc.name == "write"}
			k := &saveKeychain{tokens: map[string]string{"pw-cli:account": "pwor_secret"}, fail: tc.name}
			a := oauthFixtureAuth(t, k, p.roundTrip)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			name := "work"
			switch tc.name {
			case "cancel after set":
				k.cancel = cancel
			case "write":
				// The credentials name fits, but its atomic temporary file exceeds NAME_MAX.
				a.path = filepath.Join(filepath.Dir(path), strings.Repeat("c", 240))
				if err := os.Rename(path, a.path); err != nil {
					t.Skip(err)
				}
			case "workload":
				name = "agent"
			}
			out, err := runOAuthSave(t, ctx, a, name, "pwor_new")
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("save error = %v, want %v", err, tc.want)
			}
			if p.refuseRevoke && !strings.Contains(out, "revoke the unsaved sign-in") || !p.refuseRevoke && out != "" {
				t.Fatalf("unexpected warning: %q", out)
			}
			if k.added == "" || len(k.tokens) != 1 || k.tokens["pw-cli:account"] != "pwor_secret" || !slices.Equal(p.revoked, []string{"pwor_new"}) {
				t.Fatal("failed to clean up only the new refresh token")
			}
			if saveCredentials(t, a.path) != before {
				t.Fatal("failed save changed the credentials file")
			}
		})
	}
}

func TestOAuthSaveCommitConflicts(t *testing.T) {
	const alice = "user:alice@example.test"
	for _, tc := range []struct {
		name, contextName, canonical string
		want                         error
	}{
		{"different user", "work", "user:bob@example.test", ErrContextAlreadyExists},
		{"different server", "work", alice, ErrContextAlreadyExists},
		{"different OAuth client", "work", alice, ErrContextAlreadyExists},
		{"implicit name collision", "", "user:bob@example.test", ErrContextAlreadyExists},
		{"implicit workload collision", "", "user:bob@example.test", ErrContextIsWorkload},
		{"multiple matches", "", alice, ErrMultipleContexts},
		{"shared sign-in", "work", alice, ErrMultipleContexts},
		{"shared account", "work", alice, ErrMultipleContexts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := oauthFixture(t, keychainSession, time.Hour)
			a := oauthFixtureAuth(t, nil, nil)
			if err := UpdateCredentialConfig(t.Context(), func(cfg *CredentialConfig) error {
				id := cfg.Identities["work"]
				switch tc.name {
				case "different server":
					id.Server = "other.test"
					cfg.Identities["work"] = id
				case "different OAuth client":
					id.OAuth = json.RawMessage(`{"clientId":"other","signInId":"id/1","keychainAccount":"account"}`)
					cfg.Identities["work"] = id
				case "implicit name collision":
					return cfg.RenameContext("work", tc.canonical)
				case "implicit workload collision":
					return cfg.RenameContext("agent", tc.canonical)
				case "multiple matches", "shared sign-in", "shared account":
					id.Name, id.Token = "copy", "pwoa_other"
					if tc.name == "shared sign-in" {
						id.OAuth = json.RawMessage(`{"clientId":"pw-cli","signInId":"id/1","keychainAccount":"other"}`)
					} else if tc.name == "shared account" {
						id.OAuth = json.RawMessage(`{"clientId":"pw-cli","signInId":"other","keychainAccount":"account"}`)
					}
					cfg.Identities[id.Name] = id
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := saveCredentials(t, path)
			_, err := a.commitLogin(t.Context(), tc.contextName, tc.canonical, "org2", "pwoa_new", oauthSession{ClientID: oauthClientID, SignInID: "new"})
			if !errors.Is(err, tc.want) || saveCredentials(t, path) != before {
				t.Fatalf("conflicting login: %v, want %v and unchanged credentials", err, tc.want)
			}
		})
	}
}
