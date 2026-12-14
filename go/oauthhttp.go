package parallelworks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const oauthIssuerPath = "/api/oidc"

var errOAuthResponse = errors.New("the platform did not return a valid OAuth response")
var errOAuthIssuer = errors.New("the platform's OpenID configuration names another issuer")

// Only retain protocol decisions, never arbitrary response text or URLs.
type oauthFailure struct {
	status    int
	code      string
	transient bool
}

func (f *oauthFailure) Error() string {
	switch {
	case f.code != "":
		return "the platform refused the OAuth request"
	case f.status == 0:
		return "could not reach the platform's OAuth endpoint"
	default:
		return fmt.Sprintf("unexpected OAuth response (HTTP %d)", f.status)
	}
}

func oauthRefusal(code, description, errorURI string) string {
	switch code {
	case "authorization_pending", "slow_down", "expired_token", "invalid_grant":
		return code
	case "unauthorized_client":
		if u, err := url.Parse(errorURI); err == nil && u.Path == "/problems/activate/first_party_sign_in_disabled" {
			return "disabled"
		}
	case "access_denied":
		switch description {
		case "", "The user denied the request.", "The sign-in was denied.":
			return "cancelled"
		}
		return code
	}
	return "other"
}

func (a *OAuthAuth) discover(ctx context.Context, retry bool) (*OpenIDConfiguration, error) {
	body, err := a.exchange(ctx, a.origin.String()+oauthIssuerPath+"/.well-known/openid-configuration", nil, retry, false)
	if err != nil {
		return nil, err
	}
	var configuration OpenIDConfiguration
	if json.Unmarshal(body, &configuration) != nil {
		return nil, errOAuthResponse
	}
	issuer, err := url.Parse(configuration.Issuer)
	if err != nil || !a.onPlatform(issuer) || issuer.EscapedPath() != oauthIssuerPath || issuer.RawQuery != "" || issuer.ForceQuery || issuer.Fragment != "" {
		return nil, errOAuthIssuer
	}
	return &configuration, nil
}

type oauthTokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

func (a *OAuthAuth) rotate(ctx context.Context, endpoint, refresh string, retry bool) (oauthTokens, error) {
	body, err := a.exchange(ctx, endpoint, url.Values{
		"client_id": {oauthClientID}, "grant_type": {"refresh_token"}, "refresh_token": {refresh},
	}, retry, true)
	if err != nil {
		var failure *oauthFailure
		if errors.As(err, &failure) && failure.code == "invalid_grant" {
			return oauthTokens{}, ErrSignInExpired
		}
		return oauthTokens{}, err
	}
	return parseOAuthTokens(body)
}

func parseOAuthTokens(body []byte) (oauthTokens, error) {
	var tokens oauthTokens
	if json.Unmarshal(body, &tokens) != nil || !strings.EqualFold(tokens.TokenType, "Bearer") ||
		!oauthBearer.MatchString(tokens.AccessToken) ||
		tokens.ExpiresIn <= 0 || tokens.ExpiresIn > math.MaxInt64/int64(time.Second) {
		return oauthTokens{}, errOAuthResponse
	}
	return tokens, nil
}

func (a *OAuthAuth) revoke(ctx context.Context, endpoint, refresh, access string) error {
	token, hint := refresh, "refresh_token"
	if token == "" {
		// Revoking either token ends a native session, even after the refresh chain ends.
		token, hint = access, "access_token"
	}
	if token == "" {
		return nil
	}
	_, err := a.exchange(ctx, endpoint, url.Values{
		"client_id": {oauthClientID}, "token_type_hint": {hint}, "token": {token},
	}, true, false)
	return err
}

// As in pw, retry only unanswered requests and gateway/rate-limit failures, never a refusal from the authorization server.
func (a *OAuthAuth) exchange(ctx context.Context, endpoint string, form url.Values, retry, rotate bool) ([]byte, error) {
	u, err := url.Parse(endpoint)
	if err != nil || !a.onPlatform(u) || u.Fragment != "" {
		return nil, errors.New("OAuth requires an endpoint on the platform's own HTTPS origin")
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		requestCtx := ctx
		if rotate {
			// Stop between attempts, never while the platform may already have spent the token.
			requestCtx = context.WithoutCancel(ctx)
		}
		body, again, after, err := a.attempt(requestCtx, endpoint, form)
		if err == nil || !retry || !again || attempt == 2 || after > 5*time.Second {
			return body, err
		}
		delay := 500 * time.Millisecond << attempt
		delay = max(delay+rand.N(delay/2), after)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < delay {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// Neither endpoints (including redirect targets), server-provided error text nor transport errors are safe to log.
func (a *OAuthAuth) attempt(ctx context.Context, endpoint string, form url.Values) ([]byte, bool, time.Duration, error) {
	method := http.MethodGet
	var payload io.Reader
	if form != nil {
		method, payload = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, payload)
	if err != nil {
		return nil, false, 0, errors.New("invalid OAuth endpoint")
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		for _, refusal := range []error{ErrOffPlatformRedirect, ErrRedirectedAsGet, ErrInsecureRedirect, ErrTooManyRedirects} {
			if errors.Is(err, refusal) {
				return nil, false, 0, &RedirectRefusedError{Err: refusal}
			}
		}
		if ctx.Err() != nil {
			return nil, false, 0, ctx.Err()
		}
		transient := isRetryableNetworkError(err) && !errors.Is(err, http.ErrSchemeMismatch)
		return nil, transient, 0, &oauthFailure{transient: transient}
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, 0, ctx.Err()
		}
		return nil, true, 0, &oauthFailure{transient: true}
	}
	if len(body) > limit {
		return nil, false, 0, errOAuthResponse
	}
	var failure struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
		URI         string `json:"error_uri"`
	}
	parseErr := json.Unmarshal(body, &failure)
	if parseErr == nil && failure.Error != "" {
		code := oauthRefusal(failure.Error, failure.Description, failure.URI)
		return nil, false, 0, &oauthFailure{status: resp.StatusCode, code: code}
	}
	if resp.StatusCode/100 != 2 {
		code := resp.StatusCode
		again := code == http.StatusTooManyRequests || code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
		after, _ := retryAfter(resp)
		return nil, again, after, &oauthFailure{status: code, transient: code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout}
	}
	// A revocation can return a bare 200, but a proxy's HTML login page isn't a confirmation.
	if len(body) != 0 && parseErr != nil {
		return nil, false, 0, errOAuthResponse
	}
	return body, false, 0, nil
}
