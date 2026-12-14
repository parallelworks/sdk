package parallelworks

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"time"
)

// Both fields are printed directly to the terminal.
var oauthPromptValue = regexp.MustCompile(`^[!-~]+$`)

func (a *OAuthAuth) deviceLogin(ctx context.Context, configuration *OpenIDConfiguration, opts OAuthLoginOptions) (oauthTokens, error) {
	body, err := a.exchange(ctx, configuration.DeviceAuthorizationEndpoint, url.Values{
		"client_id": {oauthClientID}, "scope": {oauthScopes}, "device_name": {opts.DeviceName},
	}, true, false)
	if err != nil {
		return oauthTokens{}, err
	}
	var start struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int32  `json:"expires_in"`
		Interval        int32  `json:"interval"`
	}
	if json.Unmarshal(body, &start) != nil || start.DeviceCode == "" || start.Interval < 0 || start.ExpiresIn < 0 ||
		!oauthPromptValue.MatchString(start.UserCode) || !oauthPromptValue.MatchString(start.VerificationURI) {
		return oauthTokens{}, errOAuthResponse
	}
	page, err := url.Parse(start.VerificationURI)
	if err != nil || !a.onPlatform(page) || page.Fragment != "" {
		return oauthTokens{}, errOAuthResponse
	}
	if start.Interval == 0 {
		start.Interval = 5
	}
	if start.ExpiresIn == 0 {
		start.ExpiresIn = 600
	}
	poll, cancel := context.WithTimeoutCause(ctx, time.Duration(start.ExpiresIn)*time.Second, ErrSignInCodeExpired)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return oauthTokens{}, err
	}
	opts.OnDeviceCode(OAuthDevicePrompt{Host: a.PlatformHost(), VerificationURI: start.VerificationURI, UserCode: start.UserCode})

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":  {oauthClientID}, "device_code": {start.DeviceCode},
	}
	interval := time.Duration(start.Interval) * time.Second
	for {
		select {
		case <-poll.Done():
			return oauthTokens{}, context.Cause(poll)
		case <-time.After(interval):
		}
		body, err := a.exchange(poll, configuration.TokenEndpoint, form, false, false)
		if err == nil {
			return parseOAuthTokens(body)
		}
		if poll.Err() != nil {
			return oauthTokens{}, context.Cause(poll)
		}
		// RFC 8628 section 3.5: slow down all subsequent polls, not just the next one.
		var failure *oauthFailure
		if !errors.As(err, &failure) {
			return oauthTokens{}, err
		}
		if failure.transient || failure.code == "slow_down" {
			interval += 5 * time.Second
		} else if failure.code != "authorization_pending" {
			return oauthTokens{}, oauthLoginError(err)
		}
	}
}
