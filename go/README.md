# Parallel Works Go Client

Official Go client for the Parallel Works ACTIVATE platform API.

## Requirements

- Go 1.25 or later

## Installation

```bash
go get github.com/parallelworks/sdk/go/v8
```

The module path ends in the SDK's major version, which follows the platform's. To move from v7 to v8, change your imports from `github.com/parallelworks/sdk/go/v7` to `github.com/parallelworks/sdk/go/v8`.

## Quick Start

The simplest way to create a client — just pass your credential:

```go
import parallelworks "github.com/parallelworks/sdk/go/v8"

// The platform host is automatically extracted from your credential
client, err := parallelworks.NewClientFromCredential(os.Getenv("PW_API_KEY"))
if err != nil {
    log.Fatal(err)
}

workflows, err := client.ListWorkflows(context.Background())
```

## Authentication

### Signed In With `pw auth`

For programs you run yourself, sign in once with `pw auth`, then create the client from the pw credentials file:

```go
client, err := parallelworks.NewClientFromCredentialConfig()
```

The credential is picked as the `pw` CLI picks it: `PW_API_KEY`, then `WithContext`, `PW_CONTEXT`, and the current context. A signed-in context stays signed in: the client runs `pw auth token --print -o json` for an access token, reads its lifetime from the response (an RFC 6749 token response), and runs it again a minute before the token expires, the way a Kubernetes exec credential plugin or an AWS `credential_process` works, so only the `pw` CLI ever rotates the sign-in's refresh token. `WithCLICommand` and `WithCLITimeout` set the `pw` executable (default `pw` on `PATH`) and how long one run may take (default one minute). Without `pw` on `PATH`, requests fail with `ErrSignInExpired`.

For unattended jobs such as CI, use an API key in `PW_API_KEY` instead.

### Signing in without running `pw`

`LoginOAuth` opens a browser or asks for a device code, verifies the user and organization, and saves the sign-in as the current context that `pw` and the SDK share. For a terminal without a browser:

```go
subject, err := parallelworks.LoginOAuth(ctx, parallelworks.OAuthLoginOptions{
    Host:       "cloud.parallel.works",
    HTTPClient: parallelworks.NewPlatformHTTPClient(platformhttp.Config{}),
    Keychain:   keychain, // Your OAuthKeychain adapter.
    Device:     true,
})
```

For browser sign-in, leave `Device` false and supply `OpenBrowser` to start a browser and return immediately. If the opener is nil or returns false, the SDK uses a device code. Prompts and warnings go to standard error unless you supply `Out`, `OnBrowserURL` or `OnDeviceCode`. Show sign-in links and codes to the user, never in logs.

A nil `Keychain` permits plain-text refresh tokens in the credentials file. The SDK does not fall back to a file when keychain storage fails or replace a keychain-backed login with a file-backed one. For an API key or token, call `subject, organization, err := parallelworks.VerifyCredential(ctx, opts.Host, credential, opts.HTTPClient)`. On success, pass the raw results to `parallelworks.SaveCredential(ctx, opts, subject, organization, credential)`. Replacing a saved OAuth login attempts to revoke the old session after saving the new one.

### Renewing a saved sign-in without running `pw`

Use `NewOAuthAuth` to share an existing `pw auth login` with the CLI without calling it. Use the sign-in's own host for API requests:

```go
httpClient := parallelworks.NewPlatformHTTPClient(platformhttp.Config{})
auth, err := parallelworks.NewOAuthAuth(parallelworks.OAuthOptions{
    HTTPClient: httpClient,
    Keychain:   keychain, // Your OAuthKeychain adapter, or nil for file-backed sign-ins.
})
if err != nil {
    return err
}
client := parallelworks.NewClient("https://"+auth.PlatformHost(),
    parallelworks.WithHTTPClient(httpClient), parallelworks.WithAuth(auth))
```

`OAuthOptions.Context` selects a login, defaulting to `PW_CONTEXT` and then the current context. `PW_API_KEY` and `PW_PLATFORM_HOST` do not override it. The provider follows context renames but returns `ErrSignInExpired` if the login is removed or replaced. If you already resolved an identity, use `auth.MatchesIdentity(id)` to check that the provider opened that same login. It does not renew API keys or workload registrations.

`auth.Token(ctx)` and authenticated requests renew the login under the same locks as `pw`. Both processes must use the same credentials and cache directories. Let an in-flight renewal finish before exiting so the SDK can save the new refresh token. For keychain-backed logins, supply a concurrency-safe adapter with bounded calls to the OS credential store. If that store is unavailable, the SDK never copies its refresh token to disk.

`next, revokeErr, err := auth.SignOut(ctx, force)` removes this login locally and then revokes its refresh token or, if the refresh chain ended, its last access token. Pass `true` to allow removing the current context. If `err` is nil, local removal succeeded; check `revokeErr` separately for any failure to revoke the token or delete the keychain entry.

### Saving a Context

`UpdateCredentialConfig` changes the credentials file as it is on disk and saves it while holding the lock the `pw` CLI takes to write it, so neither undoes what the other wrote meanwhile, such as a sign-in `pw` renewed:

```go
err := parallelworks.UpdateCredentialConfig(ctx, func(cfg *parallelworks.CredentialConfig) error {
    return cfg.UpsertContext("", canonicalName, server, org, apiKey)
})
```

Fields of the file the SDK doesn't model, such as the bucket credentials `pw` caches, are written back unchanged. `Save` and `SaveTo` take the same lock and keep those fields too, but write the contexts as they were loaded.

A network home directory can keep the lock of a process that died, so a writer removes a lock file that stays held and untouched for 10 seconds; a live holder touches its lock while it holds it. When another process takes the lock over before a save, the function runs again on the file as it is then, so it should only change `cfg`. To write the file your own way under the same lock, use `WithCredentialConfigLock`.

### Automatic Host Detection

API keys (`pwt_...`) and JWT tokens contain the platform host encoded within them. Use `NewClientFromCredential` to automatically extract it:

```go
// API key — host decoded from first segment after pwt_
client, _ := parallelworks.NewClientFromCredential("pwt_Y2xvdWQucGFyYWxsZWwud29ya3M.xxxxx")
// Connects to: https://cloud.parallel.works

// JWT token — host read from platform_host claim
client, _ := parallelworks.NewClientFromCredential("eyJhbGci...")
// Connects to the host in the token's platform_host claim

// Access token (pwoa_...), which names no host: PW_PLATFORM_HOST, else the
// server of the credentials file's selected context
client, _ := parallelworks.NewClientFromCredential(token)
```

### Explicit Host

If you prefer to specify the host explicitly:

```go
// API Key (Basic Auth)
client := parallelworks.NewClient(
    "https://cloud.parallel.works",
    parallelworks.WithAuth(&parallelworks.BasicAuth{
        Username: "pwt_...",
    }),
)

// Bearer token, sent as is and never renewed
client := parallelworks.NewClient(
    "https://cloud.parallel.works",
    parallelworks.WithAuth(&parallelworks.BearerAuth{
        Token: token,
    }),
)
```

### Credential Helpers

```go
parallelworks.IsAPIKey("pwt_abc.xyz")        // true
parallelworks.IsToken("eyJ.abc.def")         // true
parallelworks.ExtractPlatformHost("pwt_...")  // "cloud.parallel.works", nil
```

## Client Options

```go
client := parallelworks.NewClient(
    "https://cloud.parallel.works",
    parallelworks.WithAuth(&parallelworks.BasicAuth{Username: "pwt_..."}),
    parallelworks.WithHTTPClient(customHTTPClient),
    parallelworks.WithUserAgent("my-app/1.0"),
    parallelworks.WithDefaultRetry(),
    parallelworks.WithMiddleware(loggingMiddleware),
)
```

### Platform proxy and DoD certificates

To use the same network settings as the `pw` CLI, pass a platform HTTP client to the SDK:

```go
import (
    parallelworks "github.com/parallelworks/sdk/go/v8"
    "github.com/parallelworks/sdk/go/v8/platformhttp"
)

httpClient := parallelworks.NewPlatformHTTPClient(platformhttp.Config{})
client, err := parallelworks.NewClientFromCredentialConfig(parallelworks.WithHTTPClient(httpClient))
```

Use this client only for the platform. It trusts the system and DoD certificate authorities, offers the CNSA 2.0 ML-KEM-1024 key exchange first when built with Go 1.27 or later (falling back to P-384, then P-256), and refuses redirects off the platform or ones that change the request method. Its timeout is 30 seconds. Set `httpClient.Timeout = 0` before first use for streaming requests.

`PW_PLATFORM_PROXY_HOST` is a list of `host:port` addresses separated by semicolons or commas. When set, the client dials a platform proxy instead of the request address and uses `PW_PLATFORM_PROXY_TLS_NAME` if set. Addresses published by the controller in `~/.local/state/pw/.proxy_addrs` are tried after the configured ones, or after a direct connection fails if none are configured. With no platform proxy, standard HTTP proxy settings apply.

`config.DialContext()` gives non-HTTP platform connections the same route, and `config.TLSConfig()` the same TLS settings. Rebuild the transport when `config.Key()` changes. The SDK does not read `PW_INSECURE_TLS`; only set `config.InsecureTLS` for testing, since it disables certificate verification. Existing SDK clients keep their usual defaults.

### Retry

Enable automatic retries with exponential backoff:

```go
// Use default retry config (3 retries, retries on 429/5xx)
client := parallelworks.NewClient(url, parallelworks.WithDefaultRetry())

// Or customize
client := parallelworks.NewClient(url, parallelworks.WithRetry(parallelworks.RetryConfig{
    MaxRetries:           5,
    BaseDelay:            2 * time.Second,
    MaxDelay:             60 * time.Second,
    Multiplier:           2.0,
    RetryableStatusCodes: []int{429, 500, 502, 503, 504},
}))
```

### Middleware

Add custom middleware to intercept requests:

```go
logging := func(req *http.Request, next parallelworks.RoundTripFunc) (*http.Response, error) {
    log.Printf("%s %s", req.Method, req.URL)
    return next(req)
}

client := parallelworks.NewClient(url, parallelworks.WithMiddleware(logging))
```

### Redirects

The client follows a redirect on the origin it called. To another origin, it follows only a GET or HEAD without a body, or the GET a 303 asks for, and sends no credentials there. Any other redirect elsewhere comes back as an `*APIError` with its 3xx status. It stops at a redirect from https to plain http (`ErrInsecureRedirect`) and at a request redirected 10 times (`ErrTooManyRedirects`), and does not retry either.

An `http.Client` passed to `WithHTTPClient` with a `CheckRedirect` of its own keeps that policy instead. `parallelworks.CheckRedirect` is exported to build one on.

Either policy's refusal comes back as a `*RedirectRefusedError` wrapping the policy's error, which `errors.Is` and `errors.As` see through, and is never retried.

## Error Handling

API errors can be matched with sentinel errors using `errors.Is`:

```go
_, err := client.ListWorkflows(ctx)
if errors.Is(err, parallelworks.ErrNotFound) {
    // handle 404
} else if errors.Is(err, parallelworks.ErrUnauthorized) {
    // handle 401
}
```

`WithProblemDetails` asks for errors as [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem details, with the detail in the given language. `AsProblem` reads any API error, including an older server's error envelope, as a `*ProblemError` with a stable `Code()`, the server's `Detail()`, each invalid field in `Problem.Errors`, and `TypeURL`, the page documenting the problem:

```go
client := parallelworks.NewClient(url, parallelworks.WithProblemDetails(parallelworks.AcceptLanguageFromEnv()))

_, err := client.ListWorkflows(ctx)
if p, ok := parallelworks.AsProblem(err); ok {
    fmt.Println(p.Code(), p.Detail())
    for _, fe := range p.Problem.Errors {
        fmt.Println(" ", fe.String())
    }
    fmt.Println(p.TypeURL(client.BaseURL()))
}
```

## Documentation

For full API documentation, visit [https://parallelworks.com/docs](https://parallelworks.com/docs).

## License

Apache-2.0
