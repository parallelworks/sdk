package parallelworks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"
)

const oauthScopes = "openid profile email offline_access"

var (
	ErrSignInCodeExpired = errors.New("the sign-in code expired before it was approved")
	ErrSignInCancelled   = errors.New("the sign-in was cancelled in the browser")
	ErrSignInDisabled    = errors.New("an administrator turned off CLI sign-in on this platform")
	ErrSignInBlocked     = errors.New("the platform returned an unexpected response to sign-in")
	ErrUnusableSignIn    = errors.New("this host does not support ACTIVATE CLI sign-in")
	errBrowserUnusable   = errors.New("no browser could be opened")
)

type OAuthBrowserPrompt struct {
	Host string
	URL  string
}

type OAuthDevicePrompt struct {
	Host            string
	VerificationURI string
	UserCode        string
}

// OAuthLoginOptions selects a platform and how to ask the user to sign in.
type OAuthLoginOptions struct {
	Host string
	// ContextName defaults to an existing context for this subject and platform, or a new one named subject@host.
	ContextName string
	HTTPClient  *http.Client
	// A nil Keychain allows saving the refresh token in the credentials file. A failed Set does not.
	Keychain   OAuthKeychain
	Device     bool
	DeviceName string
	// Timeout bounds the wait for a browser callback, not the exchange that follows. Zero means five minutes.
	Timeout time.Duration
	// Out receives warnings and any prompts without callbacks. Defaults to standard error.
	Out io.Writer
	// OpenBrowser starts the browser and returns immediately. A nil opener or false return selects a device code.
	OpenBrowser  func(context.Context, string) bool
	OnBrowserURL func(OAuthBrowserPrompt)
	OnDeviceCode func(OAuthDevicePrompt)
}

func (o *OAuthLoginOptions) defaults() {
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Minute
	}
	if o.DeviceName == "" {
		o.DeviceName, _ = os.Hostname()
	}
	if o.Out == nil {
		o.Out = os.Stderr
	}
	if o.OnBrowserURL == nil {
		o.OnBrowserURL = func(p OAuthBrowserPrompt) {
			fmt.Fprintf(o.Out, "If your browser did not open, visit:\n\n  %s\n\n", p.URL)
		}
	}
	if o.OnDeviceCode == nil {
		o.OnDeviceCode = func(p OAuthDevicePrompt) {
			fmt.Fprintf(o.Out, "To sign in, open %s on any device and enter the code %s.\n", p.VerificationURI, p.UserCode)
		}
	}
}

// LoginOAuth signs in through the browser or a device code, saves the login as the current context and returns its subject.
func LoginOAuth(ctx context.Context, opts OAuthLoginOptions) (string, error) {
	a, err := newLoginAuth(opts)
	if err != nil {
		return "", err
	}
	opts.Host = a.server
	opts.defaults()
	configuration, err := a.discover(ctx, true)
	if err != nil {
		var f *oauthFailure
		if errors.Is(err, errOAuthResponse) || errors.Is(err, errOAuthIssuer) || errors.As(err, &f) && f.status == http.StatusNotFound {
			return "", ErrUnusableSignIn
		}
		return "", oauthLoginError(err)
	}
	if !slices.Contains(configuration.CodeChallengeMethodsSupported, "S256") {
		return "", ErrUnusableSignIn
	}
	for _, endpoint := range []string{configuration.AuthorizationEndpoint, configuration.TokenEndpoint, configuration.DeviceAuthorizationEndpoint} {
		u, err := url.Parse(endpoint)
		if err != nil || !a.onPlatform(u) || u.Fragment != "" {
			return "", ErrUnusableSignIn
		}
	}
	save := func(tokens oauthTokens) (string, error) {
		return a.saveLogin(ctx, opts, tokens, configuration.RevocationEndpoint)
	}
	if !opts.Device && opts.OpenBrowser != nil {
		subject, err := a.browserLogin(ctx, configuration, opts, save)
		if !errors.Is(err, errBrowserUnusable) {
			return subject, oauthLoginError(err)
		}
		fmt.Fprintln(opts.Out, "Could not open a browser, so signing in with a code instead.")
	}
	tokens, err := a.deviceLogin(ctx, configuration, opts)
	if err != nil {
		return "", oauthLoginError(err)
	}
	return save(tokens)
}

func oauthLoginError(err error) error {
	var f *oauthFailure
	if !errors.As(err, &f) {
		return err
	}
	switch f.code {
	case "cancelled":
		return ErrSignInCancelled
	case "disabled":
		return ErrSignInDisabled
	case "expired_token":
		return ErrSignInCodeExpired
	}
	if f.status != 0 && !f.transient && (f.code == "" || f.status != http.StatusBadRequest && f.status != http.StatusUnauthorized) {
		return fmt.Errorf("%w (HTTP %d)", ErrSignInBlocked, f.status)
	}
	return err
}
