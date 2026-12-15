package parallelworks

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/parallelworks/sdk/go/v8/platformhttp"
)

const (
	oauthClientID      = "pw-cli"
	oauthRefreshMargin = 2 * time.Minute
)

// ErrOAuthKeychainUnavailable means the sign-in's OS credential store could not be used.
var ErrOAuthKeychainUnavailable = errors.New("the sign-in needs access to the OS credential store")

// OAuthKeychain accesses pw's OS credential store. Implementations must bound their calls and be safe for concurrent use.
type OAuthKeychain interface {
	Get(service, account string) (string, error)
	Set(service, account, token string) error
	Delete(service, account string) error
}

// OAuthOptions selects a saved OAuth sign-in independently of PW_API_KEY and PW_PLATFORM_HOST.
type OAuthOptions struct {
	// Context defaults to PW_CONTEXT and then the file's current context.
	Context string
	// HTTPClient supplies the transport and timeout for OAuth only. Redirects always keep the origin and method.
	HTTPClient *http.Client
	// Keychain is required to renew or revoke a keychain-backed sign-in. Its refresh token never falls back to disk.
	Keychain OAuthKeychain
}

// OAuthAuth authenticates as one saved pw-cli sign-in without running pw. It follows renames but not replacement logins.
type OAuthAuth struct {
	path, fileLock, rotationLock        string
	origin                              *url.URL
	server, canonicalName, organization string
	signInID, account                   string
	client                              *http.Client
	keychain                            OAuthKeychain
}

// NewOAuthAuth opens a sign-in saved by pw auth login, without contacting the platform or the keychain.
func NewOAuthAuth(options OAuthOptions) (*OAuthAuth, error) {
	path, fileLock, err := oauthPaths()
	if err != nil {
		return nil, err
	}
	cfg, err := loadOAuthConfig(path)
	if err != nil {
		return nil, err
	}
	name := cfg.selectedContext(options.Context)
	if name == "" {
		return nil, ErrNoContextConfigured
	}
	id, ok := cfg.Identities[name]
	if !ok {
		return nil, ErrContextNotFound
	}
	s, ok := oauthSessionOf(id)
	if !ok {
		return nil, ErrSignInExpired
	}
	origin, err := oauthOrigin(id.Server)
	if err != nil {
		return nil, err
	}
	return &OAuthAuth{
		path: path, fileLock: fileLock, rotationLock: oauthRotationLock(fileLock, s.marker()),
		signInID: s.SignInID, account: s.KeychainAccount,
		origin: origin, server: id.Server, canonicalName: id.CanonicalName, organization: id.Organization,
		client: oauthHTTPClient(options.HTTPClient), keychain: options.Keychain,
	}, nil
}

func oauthPaths() (path, fileLock string, err error) {
	path, err = DefaultCredentialConfigPath()
	if err != nil {
		return "", "", err
	}
	if !filepath.IsAbs(path) {
		return "", "", errors.New("OAuth requires an absolute credentials path")
	}
	fileLock, err = CredentialConfigLockPath(path)
	if err != nil {
		return "", "", err
	}
	if !filepath.IsAbs(fileLock) {
		return "", "", errors.New("OAuth requires an absolute cache path")
	}
	return path, fileLock, nil
}

var unsafeOAuthLockChars = regexp.MustCompile(`[^A-Za-z0-9._@-]`)

func oauthRotationLock(fileLock, marker string) string {
	return filepath.Join(filepath.Dir(fileLock), "oauth-"+unsafeOAuthLockChars.ReplaceAllString(marker, "_")+".lock")
}

// RFC 6750 section 2.1, for both saved and freshly issued access tokens.
var oauthBearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

func oauthOrigin(server string) (*url.URL, error) {
	host := strings.TrimSpace(server)
	if strings.HasPrefix(strings.ToLower(host), "https://") {
		host = host[len("https://"):]
	}
	host = strings.TrimRight(host, "/")
	origin, err := url.Parse("https://" + host)
	if err != nil || origin.Hostname() == "" || strings.HasSuffix(host, ":") || strings.ContainsAny(host, "/?#@ ") {
		return nil, errors.New("OAuth requires an HTTPS platform host")
	}
	return origin, nil
}

func oauthHTTPClient(in *http.Client) *http.Client {
	if in == nil {
		return NewPlatformHTTPClient(platformhttp.Config{})
	}
	client := *in
	client.CheckRedirect = CheckPlatformRedirect
	if client.Timeout <= 0 || client.Timeout > 30*time.Second {
		client.Timeout = 30 * time.Second
	}
	return SafeRedirects(&client)
}

// PlatformHost is the sign-in's host including any port, without the https:// prefix.
func (a *OAuthAuth) PlatformHost() string { return a.origin.Host }

// Apply authenticates a request to the sign-in's own HTTPS origin only.
func (a *OAuthAuth) Apply(req *http.Request) error {
	if !a.onPlatform(req.URL) || req.Host != "" && !a.onPlatform(&url.URL{Scheme: "https", Host: req.Host}) {
		return errors.New("refusing to send the sign-in's token off its platform")
	}
	token, err := a.Token(req.Context())
	if err != nil {
		return err
	}
	return (&BearerAuth{Token: token}).Apply(req)
}

func (a *OAuthAuth) onPlatform(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.Opaque == "" && samePlatformOrigin(a.origin, u)
}

// Token returns the saved access token, renewing it under pw's rotation lock when it is near expiry.
func (a *OAuthAuth) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	saved, err := a.read()
	if err != nil {
		return "", err
	}
	if !saved.due() {
		return saved.id.Token, nil
	}
	token, err := a.renew(ctx)
	if err == nil || errors.Is(err, ErrSignInExpired) || ctx.Err() != nil {
		return token, err
	}
	// A temporary renewal failure shouldn't break a request the existing token still serves. Recheck the sign-in first.
	latest, readErr := a.read()
	if readErr != nil {
		return "", readErr
	}
	if latest.valid() {
		return latest.id.Token, nil
	}
	return "", err
}

func (a *OAuthAuth) lockRotation(ctx context.Context) (func(), error) {
	if sudoWouldLockOut(os.Geteuid(), os.Getenv("SUDO_USER"), filepath.Dir(a.path)) {
		return nil, ErrSudoWouldLockOut
	}
	return lockConfigPath(ctx, a.rotationLock)
}
