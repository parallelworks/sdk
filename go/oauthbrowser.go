package parallelworks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

func (a *OAuthAuth) browserLogin(ctx context.Context, configuration *OpenIDConfiguration, opts OAuthLoginOptions, save func(oauthTokens) (string, error)) (string, error) {
	authorize, err := url.Parse(configuration.AuthorizationEndpoint)
	if err != nil || !a.onPlatform(authorize) || authorize.Fragment != "" {
		return "", errOAuthResponse
	}
	params, err := url.ParseQuery(authorize.RawQuery)
	if err != nil {
		return "", errOAuthResponse
	}

	// A tokenless refresh should fail. Only an unreachable platform or a disabled client stops the browser.
	_, err = a.exchange(ctx, configuration.TokenEndpoint, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {oauthClientID},
	}, true, false)
	var failure *oauthFailure
	if err != nil && (!errors.As(err, &failure) || failure.status == 0 || failure.code == "disabled") {
		return "", oauthLoginError(err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("could not listen for the browser on 127.0.0.1: %w", err)
	}
	defer listener.Close()
	redirect := "http://" + listener.Addr().String() + "/callback"

	// Hex avoids base64url strings the platform firewall mistakes for SQL comments.
	var random [48]byte
	rand.Read(random[:])
	state, verifier := hex.EncodeToString(random[:16]), hex.EncodeToString(random[16:])
	challenge := sha256.Sum256([]byte(verifier))
	params.Set("client_id", oauthClientID)
	params.Set("redirect_uri", redirect)
	params.Set("response_type", "code")
	params.Set("scope", oauthScopes)
	params.Set("state", state)
	params.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	params.Set("code_challenge_method", "S256")
	params.Del("device_name")
	authorize.RawQuery = params.Encode()

	callback := &oauthLoopback{state: state, received: make(chan url.Values, 1), landing: make(chan string), sent: make(chan struct{})}
	server := &http.Server{Handler: callback, ReadTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	defer close(callback.landing)

	opened := opts.OpenBrowser(ctx, authorize.String())
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !opened {
		return "", errBrowserUnusable
	}
	opts.OnBrowserURL(OAuthBrowserPrompt{Host: a.PlatformHost(), URL: authorize.String()})

	// Only the caller redeems and saves, never a late callback after fallback or timeout.
	var query url.Values
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(opts.Timeout):
		return "", fmt.Errorf("timed out after %s waiting for the browser sign-in", opts.Timeout)
	case query = <-callback.received:
	}
	tokens, err := a.redeemBrowserCode(ctx, configuration, query, redirect, verifier, opts.DeviceName)
	var subject string
	if err == nil {
		// Even on cancellation, save must be able to revoke a newly issued token.
		subject, err = save(tokens)
	}
	path := "/device/signed-in"
	if errors.Is(err, ErrSignInCancelled) {
		path = "/device/sign-in-failed?reason=cancelled"
	} else if err != nil {
		path = "/device/sign-in-failed?reason=failed"
	}
	callback.landing <- a.origin.String() + path
	<-callback.sent
	return subject, err
}

func (a *OAuthAuth) redeemBrowserCode(ctx context.Context, configuration *OpenIDConfiguration, query url.Values, redirect, verifier, deviceName string) (oauthTokens, error) {
	if configuration.AuthorizationResponseIssParameterSupported || query.Has("iss") {
		if len(query["iss"]) != 1 || query.Get("iss") != configuration.Issuer {
			return oauthTokens{}, errOAuthResponse
		}
	}
	if query.Has("error") {
		code := oauthRefusal(query.Get("error"), query.Get("error_description"), query.Get("error_uri"))
		return oauthTokens{}, oauthLoginError(&oauthFailure{code: code})
	}
	if len(query["code"]) != 1 || query.Get("code") == "" {
		return oauthTokens{}, errOAuthResponse
	}
	// A lost response may already have spent the code.
	body, err := a.exchange(ctx, configuration.TokenEndpoint, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {oauthClientID},
		"code":          {query.Get("code")},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
		"device_name":   {deviceName},
	}, false, false)
	if err != nil {
		return oauthTokens{}, oauthLoginError(err)
	}
	return parseOAuthTokens(body)
}

type oauthLoopback struct {
	state    string
	claimed  atomic.Bool
	received chan url.Values
	landing  chan string
	sent     chan struct{}
}

func (l *oauthLoopback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet || r.URL.EscapedPath() != "/callback" {
		http.NotFound(w, r)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["state"]) != 1 || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(l.state)) != 1 {
		http.Error(w, "This request does not match the sign-in.", http.StatusBadRequest)
		return
	}
	if !l.claimed.CompareAndSwap(false, true) {
		http.Error(w, "This sign-in was already handled.", http.StatusConflict)
		return
	}
	defer close(l.sent)
	l.received <- query
	if location := <-l.landing; location != "" {
		w.Header().Set("Location", location)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusFound)
		// Send the whole redirect before the listener closes.
		_ = http.NewResponseController(w).Flush()
	}
}
