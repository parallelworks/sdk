package parallelworks

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type oauthSession struct {
	ClientID        string    `json:"clientId"`
	ExpiresAt       time.Time `json:"expiresAt"`
	SignInID        string    `json:"signInId,omitempty"`
	RefreshToken    string    `json:"refreshToken,omitempty"`
	KeychainAccount string    `json:"keychainAccount,omitempty"`
}

// A context name alone cannot distinguish a legacy sign-in from its replacement.
func (s oauthSession) marker() string {
	if s.SignInID != "" {
		return s.SignInID
	}
	return s.KeychainAccount
}

func oauthSessionOf(id Identity) (oauthSession, bool) {
	var s oauthSession
	ok := id.ApiKey == "" && len(id.Workload) == 0 && (id.Token == "" || oauthBearer.MatchString(id.Token)) &&
		json.Unmarshal(id.OAuth, &s) == nil &&
		s.ClientID == oauthClientID && s.marker() != "" && (s.RefreshToken == "" || s.KeychainAccount == "")
	s.ExpiresAt = s.ExpiresAt.UTC()
	return s, ok
}

type oauthLogin struct {
	name    string
	id      Identity
	session oauthSession
}

func (s oauthLogin) valid() bool {
	return s.id.Token != "" && time.Now().Before(s.session.ExpiresAt)
}

func (s oauthLogin) due() bool {
	canRenew := s.session.RefreshToken != "" || s.session.KeychainAccount != ""
	return !s.valid() || canRenew && time.Until(s.session.ExpiresAt) <= oauthRefreshMargin
}

func (a *OAuthAuth) matches(s oauthSession) bool {
	if a.signInID != "" {
		return s.SignInID == a.signInID
	}
	if s.SignInID == "" {
		return s.KeychainAccount == a.account
	}
	// The last rotation of a legacy sign-in keeps its marker as a sign-in ID after deleting the account.
	return s.SignInID == a.account && s.KeychainAccount == "" && s.RefreshToken == ""
}

// MatchesIdentity compares a resolved snapshot with the opened sign-in, ignoring renames and token rotations.
func (a *OAuthAuth) MatchesIdentity(id Identity) bool {
	_, ok := a.matchingSession(id)
	return ok && a.samePrincipal(id)
}

func (a *OAuthAuth) matchingSession(id Identity) (oauthSession, bool) {
	s, ok := oauthSessionOf(id)
	return s, ok && a.matches(s)
}

func (a *OAuthAuth) samePrincipal(id Identity) bool {
	return id.Server == a.server && id.CanonicalName == a.canonicalName && id.Organization == a.organization
}

func (a *OAuthAuth) find(cfg *CredentialConfig) (oauthLogin, error) {
	var found oauthLogin
	for name, id := range cfg.Identities {
		s, ok := a.matchingSession(id)
		if !ok {
			continue
		}
		if found.name != "" || !a.samePrincipal(id) {
			return oauthLogin{}, ErrSignInExpired
		}
		found = oauthLogin{name: name, id: id, session: s}
	}
	if found.name == "" {
		return oauthLogin{}, ErrSignInExpired
	}
	return found, nil
}

func loadOAuthConfig(path string) (*CredentialConfig, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("OAuth requires a regular credentials file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return LoadCredentialConfigFrom(path)
}

func (a *OAuthAuth) read() (oauthLogin, error) {
	cfg, err := loadOAuthConfig(a.path)
	if err != nil {
		return oauthLogin{}, err
	}
	return a.find(cfg)
}

func (a *OAuthAuth) refreshToken(s oauthSession) (string, error) {
	if s.KeychainAccount == "" {
		return s.RefreshToken, nil
	}
	if a.keychain == nil {
		return "", ErrOAuthKeychainUnavailable
	}
	token, err := a.keychain.Get(oauthClientID, s.KeychainAccount)
	if err != nil || token == "" {
		return "", ErrOAuthKeychainUnavailable
	}
	return token, nil
}

// As in pw, probe the same directory and temporary file pattern as the atomic save before spending a refresh token.
func probeOAuthSave(path string) error {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(path) + ".tmp." + rand.Text()
	file, err := dir.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_ = file.Close()
	return dir.Remove(name)
}

// Lock order is rotation, then file. Never hold the file lock over an HTTP request.
func (a *OAuthAuth) withFile(ctx context.Context, fn func(cfg *CredentialConfig, saved oauthLogin, confirm func() error) error) error {
	lock, err := lockCredentialsPath(ctx, a.fileLock)
	if err != nil {
		return err
	}
	defer lock.unlock()
	cfg, err := loadOAuthConfig(a.path)
	if err != nil {
		return err
	}
	saved, err := a.find(cfg)
	if err != nil {
		return err
	}
	return fn(cfg, saved, lock.Confirm)
}

func (a *OAuthAuth) renew(ctx context.Context) (string, error) {
	unlock, err := a.lockRotation(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	var saved oauthLogin
	var due bool
	err = a.withFile(ctx, func(_ *CredentialConfig, latest oauthLogin, _ func() error) error {
		saved, due = latest, latest.due()
		if due {
			return probeOAuthSave(a.path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !due {
		return saved.id.Token, nil
	}
	refresh, err := a.refreshToken(saved.session)
	if err != nil {
		return "", err
	}
	if refresh == "" {
		return "", ErrSignInExpired
	}
	configuration, err := a.discover(ctx, !saved.valid())
	if err != nil {
		return "", err
	}
	latest, err := a.read()
	if err != nil {
		return "", err
	}
	if !latest.unchanged(saved) {
		return "", ErrSignInExpired
	}
	tokens, err := a.rotate(ctx, configuration.TokenEndpoint, refresh, !saved.valid())
	if err != nil {
		return "", err
	}
	// Once rotation begins a canceled caller must not strand the only copy of the new token.
	expires := time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	saveCtx := context.WithoutCancel(ctx)
	var stored bool
	err = a.withFile(saveCtx, func(cfg *CredentialConfig, latest oauthLogin, confirm func() error) error {
		if !latest.unchanged(saved) {
			return ErrSignInExpired
		}
		if account := latest.session.KeychainAccount; account != "" {
			current, err := a.refreshToken(latest.session)
			if err != nil {
				return err
			}
			if current != refresh {
				return ErrSignInExpired
			}
			if tokens.RefreshToken != "" {
				if err := a.keychain.Set(oauthClientID, account, tokens.RefreshToken); err != nil {
					return ErrOAuthKeychainUnavailable
				}
				// Even a failed file write leaves the account pointing to the new token.
				stored = true
			}
		}
		return a.saveRotation(cfg, latest, tokens, expires, confirm)
	})
	if err != nil {
		if !stored {
			_ = a.revoke(saveCtx, configuration.RevocationEndpoint, tokens.RefreshToken, tokens.AccessToken)
			// Revocation ends the entire session, including the old access token Token would fall back to.
			if !errors.Is(err, ErrSignInExpired) {
				return "", errors.Join(ErrSignInExpired, err)
			}
		}
		return "", err
	}
	return tokens.AccessToken, nil
}

func (s oauthLogin) unchanged(started oauthLogin) bool {
	return s.session == started.session && s.id.Token == started.id.Token
}

func (a *OAuthAuth) saveRotation(cfg *CredentialConfig, latest oauthLogin, tokens oauthTokens, expires time.Time, confirm func() error) error {
	var s oauthSession
	var extra map[string]json.RawMessage
	if err := unmarshalWithUnknown(latest.id.OAuth, &s, &extra); err != nil {
		return ErrSignInExpired
	}
	s.ExpiresAt = expires
	account := s.KeychainAccount
	if account == "" {
		s.RefreshToken = tokens.RefreshToken
	} else if tokens.RefreshToken == "" {
		s.SignInID, s.KeychainAccount = s.marker(), ""
	}
	data, err := marshalWithUnknown(s, extra)
	if err != nil {
		return err
	}
	latest.id.Token, latest.id.OAuth = tokens.AccessToken, data
	cfg.Identities[latest.name] = latest.id
	if err := writeCredentialFile(a.path, cfg, confirm); err != nil {
		return err
	}
	if account != "" && s.KeychainAccount == "" {
		_ = a.keychain.Delete(oauthClientID, account)
	}
	return nil
}

// SignOut removes this exact login (force required if current), then revokes it; revokeErr reports remote or keychain cleanup failure.
func (a *OAuthAuth) SignOut(ctx context.Context, force bool) (newCurrent string, revokeErr, err error) {
	unlock, err := a.lockRotation(ctx)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	var refresh, access string
	err = a.withFile(ctx, func(cfg *CredentialConfig, saved oauthLogin, confirm func() error) error {
		var err error
		newCurrent, err = cfg.DeleteContext(saved.name, force)
		if err != nil {
			return err
		}
		refresh, err = a.refreshToken(saved.session)
		if err != nil {
			return err
		}
		access = saved.id.Token
		if err := writeCredentialFile(a.path, cfg, confirm); err != nil {
			return err
		}
		if account := saved.session.KeychainAccount; account != "" && a.keychain.Delete(oauthClientID, account) != nil {
			revokeErr = ErrOAuthKeychainUnavailable
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	if refresh != "" || access != "" {
		configuration, err := a.discover(ctx, true)
		if err == nil {
			err = a.revoke(ctx, configuration.RevocationEndpoint, refresh, access)
		}
		revokeErr = errors.Join(revokeErr, err)
	}
	return newCurrent, revokeErr, nil
}
