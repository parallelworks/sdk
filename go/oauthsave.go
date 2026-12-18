package parallelworks

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func newLoginAuth(opts OAuthLoginOptions) (*OAuthAuth, error) {
	origin, err := oauthOrigin(opts.Host)
	if err != nil {
		return nil, err
	}
	path, lock, err := oauthPaths()
	if err != nil {
		return nil, err
	}
	if sudoWouldLockOut(os.Geteuid(), os.Getenv("SUDO_USER"), filepath.Dir(path)) {
		return nil, ErrSudoWouldLockOut
	}
	return &OAuthAuth{origin: origin, server: origin.Host, path: path, fileLock: lock, client: loginHTTPClient(opts.HTTPClient), keychain: opts.Keychain}, nil
}

func loginHTTPClient(in *http.Client) *http.Client {
	client := oauthHTTPClient(in)
	// Ingress authenticates session cookies before the credential being verified.
	client.Jar = nil
	return client
}

func validStaticCredential(credential string) bool {
	return validOAuthName(credential) && strings.IndexFunc(credential, unicode.IsSpace) < 0
}

// VerifyCredential checks a token or API key on host and returns the raw subject and organization for SaveCredential.
func VerifyCredential(ctx context.Context, host, credential string, httpClient *http.Client) (subject, organization string, err error) {
	if !validStaticCredential(credential) {
		return "", "", ErrInvalidCredential
	}
	origin, err := oauthOrigin(host)
	if err != nil {
		return "", "", err
	}
	var auth AuthProvider = &BasicAuth{Username: credential}
	if IsToken(credential) {
		auth = &BearerAuth{Token: credential}
	}
	return verifyIdentity(ctx, origin.String(), loginHTTPClient(httpClient), auth)
}

func verifyIdentity(ctx context.Context, origin string, httpClient *http.Client, auth AuthProvider) (string, string, error) {
	client := NewClient(origin, WithHTTPClient(httpClient), WithAuth(auth), WithMiddleware(oauthIdentityResponse))
	who, err := client.GetWhoami(ctx)
	if err != nil || who == nil || !validOAuthName(strings.TrimPrefix(*who, "user:")) {
		return "", "", oauthIdentityError(ctx)
	}
	org, err := client.GetWhoamiOrganization(ctx)
	if err != nil || org == nil || !validOAuthName(*org) {
		return "", "", oauthIdentityError(ctx)
	}
	return *who, *org, nil
}

// SaveCredential writes a static credential verified on opts.Host to the credentials file, using the raw whoami subject and organization.
func SaveCredential(ctx context.Context, opts OAuthLoginOptions, subject, organization, credential string) error {
	if !validOAuthName(strings.TrimPrefix(subject, "user:")) || !validOAuthName(organization) {
		return oauthIdentityError(ctx)
	}
	if !validStaticCredential(credential) {
		return ErrInvalidCredential
	}
	a, err := newLoginAuth(opts)
	if err != nil {
		return err
	}
	old, err := a.commitLogin(ctx, opts.ContextName, subject+"@"+a.server, organization, credential, oauthSession{})
	if err != nil {
		return err
	}
	a.revokeReplaced(ctx, opts.Out, old, "")
	return nil
}

func (a *OAuthAuth) saveLogin(ctx context.Context, opts OAuthLoginOptions, tokens oauthTokens, revokeURL string) (string, error) {
	session := oauthSession{ClientID: oauthClientID, SignInID: rand.Text(), ExpiresAt: time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)}
	committed := false
	defer func() {
		if committed {
			return
		}
		if session.KeychainAccount != "" && a.keychain.Delete(oauthClientID, session.KeychainAccount) != nil {
			fmt.Fprintln(opts.Out, "Could not remove the unsaved sign-in from the OS credential store.")
		}
		if a.revoke(context.WithoutCancel(ctx), revokeURL, tokens.RefreshToken, tokens.AccessToken) != nil {
			fmt.Fprintln(opts.Out, "Could not revoke the unsaved sign-in. Sign it out under Settings > Connected apps.")
		}
	}()

	who, org, err := verifyIdentity(ctx, a.origin.String(), a.client, &BearerAuth{Token: tokens.AccessToken})
	if err != nil {
		return "", err
	}
	if tokens.RefreshToken != "" {
		if a.keychain == nil {
			session.RefreshToken = tokens.RefreshToken
		} else {
			session.KeychainAccount = rand.Text()
			if a.keychain.Set(oauthClientID, session.KeychainAccount, tokens.RefreshToken) != nil {
				return "", ErrOAuthKeychainUnavailable
			}
		}
	}
	old, err := a.commitLogin(ctx, opts.ContextName, who+"@"+a.server, org, tokens.AccessToken, session)
	if err != nil {
		return "", err
	}
	committed = true
	if session.RefreshToken != "" {
		fmt.Fprintln(opts.Out, "No OS credential store is configured, so the sign-in is saved in plain text in the credentials file.")
	}
	a.revokeReplaced(ctx, opts.Out, old, revokeURL)
	return strings.TrimPrefix(who, "user:"), nil
}

func (a *OAuthAuth) revokeReplaced(ctx context.Context, out io.Writer, old oauthLogin, revokeURL string) {
	if old.session.marker() == "" {
		return
	}
	if out == nil {
		out = os.Stderr
	}
	ctx = context.WithoutCancel(ctx)
	refresh, err := a.refreshToken(old.session)
	if err == nil && revokeURL == "" {
		var configuration *OpenIDConfiguration
		configuration, err = a.discover(ctx, true)
		if err == nil {
			revokeURL = configuration.RevocationEndpoint
		}
	}
	if err == nil {
		err = a.revoke(ctx, revokeURL, refresh, old.id.Token)
	}
	if err != nil {
		fmt.Fprintln(out, "Could not revoke the replaced sign-in. Sign it out under Settings > Connected apps.")
	} else if account := old.session.KeychainAccount; account != "" && a.keychain.Delete(oauthClientID, account) != nil {
		fmt.Fprintln(out, "Could not remove the replaced sign-in from the OS credential store.")
	}
}

// The generated string decoder also accepts a proxy's HTML sign-in page as raw text.
func oauthIdentityResponse(req *http.Request, next RoundTripFunc) (*http.Response, error) {
	resp, err := next(req)
	if err != nil || resp.Header.Get("Content-Type") == "" {
		return resp, err
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" && mediaType != "text/plain" {
		return resp, errOAuthResponse
	}
	resp.Header.Set("Content-Type", mediaType)
	return resp, nil
}

func validOAuthName(s string) bool {
	return s != "" && utf8.ValidString(s) && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

func oauthIdentityError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("could not verify the signed-in user and organization")
}

func (a *OAuthAuth) commitLogin(ctx context.Context, name, canonical, org, credential string, session oauthSession) (oauthLogin, error) {
	if name != "" && !validOAuthName(name) {
		return oauthLogin{}, errors.New("invalid context name")
	}
	var pinned oauthSession
	for {
		lock, err := lockCredentialsPath(ctx, a.fileLock)
		if err != nil {
			return oauthLogin{}, err
		}
		cfg, old, err := a.stageLogin(name, canonical, org, credential)
		if err != nil {
			lock.unlock()
			return oauthLogin{}, err
		}
		s := old.session
		if pinned.marker() == "" && s.marker() != "" {
			// Take locks in rotation order, then re-read the refresh token a concurrent renewal may have replaced.
			lock.unlock()
			release, err := lockConfigPath(ctx, oauthRotationLock(a.fileLock, s.marker()))
			if err != nil {
				return oauthLogin{}, err
			}
			defer release()
			pinned = s
			continue
		}
		defer lock.unlock()
		if s.marker() != pinned.marker() || s.KeychainAccount != pinned.KeychainAccount && (s.KeychainAccount != "" || s.RefreshToken != "") {
			return oauthLogin{}, ErrContextAlreadyExists
		}
		if pinned.KeychainAccount != "" && session.RefreshToken != "" {
			return oauthLogin{}, ErrOAuthKeychainUnavailable
		}
		if credential == old.id.Token {
			// Keep the identical access-only token alive as a static credential.
			old = oauthLogin{}
		}
		id := cfg.Identities[cfg.CurrentIdentity]
		id.ApiKey, id.Token, id.CanonicalName = "", credential, canonical
		if session.ClientID != "" {
			id.OAuth, err = json.Marshal(session)
			if err != nil {
				return oauthLogin{}, err
			}
		} else if !IsToken(credential) {
			id.ApiKey, id.Token = credential, ""
		}
		cfg.Identities[cfg.CurrentIdentity] = id
		if err := ctx.Err(); err != nil {
			return oauthLogin{}, err
		}
		return old, writeCredentialFile(a.path, cfg, lock.Confirm)
	}
}

func (a *OAuthAuth) stageLogin(name, canonical, org, credential string) (*CredentialConfig, oauthLogin, error) {
	cfg, err := loadOAuthConfig(a.path)
	if err != nil {
		return nil, oauthLogin{}, err
	}
	before := maps.Clone(cfg.Identities)
	// Legacy contexts used the canonical name as their key. Match them in place to preserve unmodeled fields.
	if id, ok := before[canonical]; name == "" && ok && id.CanonicalName == "" && id.Server == a.server {
		id.CanonicalName = canonical
		cfg.Identities[canonical] = id
	}
	if err := cfg.UpsertContext(name, canonical, a.server, org, credential); err != nil {
		return nil, oauthLogin{}, err
	}
	name = cfg.CurrentIdentity
	prev, ok := before[name]
	if !ok {
		return cfg, oauthLogin{}, nil
	}
	if len(prev.Workload) != 0 {
		return nil, oauthLogin{}, ErrContextIsWorkload
	}
	// Never replace a different account or send its refresh token to the new server.
	if prev.Server != a.server || prev.CanonicalName != "" && prev.CanonicalName != canonical {
		return nil, oauthLogin{}, ErrContextAlreadyExists
	}
	if len(prev.OAuth) == 0 {
		return cfg, oauthLogin{}, nil
	}
	old, valid := oauthSessionOf(prev)
	if !valid || prev.CanonicalName == "" || !validOAuthName(old.marker()) || old.KeychainAccount != "" && !validOAuthName(old.KeychainAccount) {
		return nil, oauthLogin{}, ErrContextAlreadyExists
	}
	// Check both snapshots: a rotation can change the access token while we wait,
	// but revoking the rotated grant would still invalidate the pasted token.
	if credential == prev.Token && (old.RefreshToken != "" || old.KeychainAccount != "") {
		return nil, oauthLogin{}, ErrContextAlreadyExists
	}
	if old.RefreshToken == "" && old.KeychainAccount == "" && prev.Token == "" {
		return nil, oauthLogin{}, ErrContextAlreadyExists
	}
	for other, id := range before {
		if other == name {
			continue
		}
		if prev.Token != "" && prev.Token == id.Token {
			return nil, oauthLogin{}, ErrMultipleContexts
		}
		var s oauthSession
		if json.Unmarshal(id.OAuth, &s) == nil && (s.marker() == old.marker() ||
			old.KeychainAccount != "" && s.KeychainAccount == old.KeychainAccount ||
			old.RefreshToken != "" && s.RefreshToken == old.RefreshToken) {
			return nil, oauthLogin{}, ErrMultipleContexts
		}
	}
	return cfg, oauthLogin{name: name, id: prev, session: old}, nil
}
