// The client the browser uses: nothing here reads a credentials file or runs the pw CLI, so a web app that imports
// it from '@parallelworks/client/core' ships none of that.
import { type ApiError, problemMiddleware } from '@parallelworks/problem'
import createClient, {
  type ClientOptions as OpenAPIClientOptions,
  type Middleware,
} from 'openapi-fetch'
import type { TokenProvider } from './credentials'
import { isApiKey } from './tokens'
import type { paths } from './types/api'

export type OpenAPIFetchClient = ReturnType<typeof createClient<paths>>

export interface ClientOptions extends Omit<OpenAPIClientOptions, 'baseUrl'> {
  /**
   * The Accept-Language for error details. Outside a browser it defaults to
   * the locale environment (see `acceptLanguageFromEnv`).
   */
  acceptLanguage?: string
}

/**
 * The language of the POSIX locale environment (LC_ALL, then LC_MESSAGES,
 * then LANG) as a language tag: `ja_JP.UTF-8` is `ja-JP`. Undefined when none
 * is set or the locale is C or POSIX.
 */
export function acceptLanguageFromEnv(
  env: Record<string, string | undefined> = (
    globalThis as { process?: { env?: Record<string, string | undefined> } }
  ).process?.env ?? {}
): string | undefined {
  const locale = env['LC_ALL'] || env['LC_MESSAGES'] || env['LANG']
  const tag = locale?.split('.')[0]?.split('@')[0]
  if (!tag || tag === 'C' || tag === 'POSIX' || !/^[\w-]+$/.test(tag)) {
    return undefined
  }
  return tag.replace(/_/g, '-')
}

/**
 * The absolute URL documenting an error's problem type, resolved against the
 * API's base URL. Undefined for `about:blank`, which documents nothing.
 */
export function problemTypeUrl(
  error: ApiError,
  baseUrl: string
): string | undefined {
  if (error.type === 'about:blank') {
    return undefined
  }
  try {
    return new URL(error.type, baseUrl).toString()
  } catch {
    return undefined
  }
}

interface NodeModuleBuiltin {
  createRequire(url: string): (id: string) => unknown
}

// The release stamps the version in package.json, which only Node.js can read here. A bundle that moved
// this module finds some other package.json, so only this package's own counts.
function sdkVersion(): string {
  const get = (
    globalThis as { process?: { getBuiltinModule?: (id: string) => unknown } }
  ).process?.getBuiltinModule
  try {
    const nodeModule = get?.('node:module') as NodeModuleBuiltin | undefined
    const pkg = nodeModule?.createRequire(import.meta.url)('../package.json') as
      | { name?: unknown; version?: unknown }
      | undefined
    return pkg?.name === '@parallelworks/client' &&
      typeof pkg.version === 'string'
      ? pkg.version
      : '0'
  } catch {
    return '0'
  }
}

/** The User-Agent the client sends outside a browser, which sends its own. */
export const USER_AGENT = `parallelworks-typescript-sdk/${sdkVersion()}`

/** Parallel Works API client, with the credential the browser or a script already has. */
export class Client {
  private baseUrl: string
  private options: ClientOptions
  private authHeader: string | undefined
  private tokenProvider: TokenProvider | undefined

  constructor(baseUrl: string, options: ClientOptions = {}) {
    this.baseUrl = baseUrl
    this.options = options
  }

  /**
   * Authenticate with an API Key using Basic Auth
   *
   * Best for long-running integrations with configurable expiration.
   * API keys can be generated from your ACTIVATE account settings.
   *
   * @param apiKey - Your API key from account settings
   * @returns Configured API client ready to make requests
   */
  withApiKey(apiKey: string): OpenAPIFetchClient {
    // Trim whitespace to handle env vars with trailing newlines
    apiKey = apiKey.trim()
    // API Keys use Basic Auth with base64(apiKey:)
    const encoded =
      typeof btoa !== 'undefined'
        ? btoa(`${apiKey}:`)
        : Buffer.from(`${apiKey}:`).toString('base64')
    this.authHeader = `Basic ${encoded}`
    this.tokenProvider = undefined
    return this.build()
  }

  /**
   * Authenticate with a Bearer token, sent as is and never renewed.
   *
   * For a script, sign in once with `pw auth` and use `fromCredentialConfig`,
   * which renews the token; for an unattended job such as CI, use an API key.
   *
   * @param token - A token, such as one `pw auth token --print` printed
   * @returns Configured API client ready to make requests
   */
  withToken(token: string): OpenAPIFetchClient {
    // Trim whitespace to handle env vars with trailing newlines
    this.authHeader = `Bearer ${token.trim()}`
    this.tokenProvider = undefined
    return this.build()
  }

  /**
   * Authenticate with automatic credential type detection
   *
   * Automatically detects whether the credential is an API key (starts with "pwt_")
   * or a token and configures the appropriate authentication method.
   *
   * @param credential - Your API key or token
   * @returns Configured API client ready to make requests
   */
  withCredential(credential: string): OpenAPIFetchClient {
    if (isApiKey(credential)) {
      return this.withApiKey(credential)
    }
    return this.withToken(credential)
  }

  /**
   * Authenticate each request with a Bearer token the provider supplies, such
   * as a `CLIAuth` that renews a `pw auth` sign-in.
   *
   * @param provider - Supplies the current token
   * @returns Configured API client ready to make requests
   */
  withTokenProvider(provider: TokenProvider): OpenAPIFetchClient {
    this.authHeader = undefined
    this.tokenProvider = provider
    return this.build()
  }

  /**
   * Build the openapi-fetch client with configured options.
   *
   * @returns Configured openapi-fetch client instance
   */
  build(): OpenAPIFetchClient {
    const { acceptLanguage: language, ...options } = this.options
    const outsideBrowser = typeof document === 'undefined'
    const acceptLanguage =
      language ?? (outsideBrowser ? acceptLanguageFromEnv() : undefined)
    const client = createClient<paths>({
      baseUrl: this.baseUrl,
      ...options,
      headers: {
        ...(outsideBrowser && { 'User-Agent': USER_AGENT }),
        ...(acceptLanguage && { 'Accept-Language': acceptLanguage }),
        ...options.headers,
        ...(this.authHeader && { Authorization: this.authHeader }),
      },
    })
    const provider = this.tokenProvider
    if (provider) {
      client.use({
        async onRequest({ request }) {
          request.headers.set(
            'Authorization',
            `Bearer ${await provider.token()}`
          )
          return request
        },
      })
    }
    client.use(problemMiddleware)

    // Attach HTTP status code to error response bodies so consumers
    // (e.g. SWR hooks) can distinguish 404s from other errors.
    // openapi-fetch parses the body after middleware, so we replace the
    // response with one whose body includes the status field.
    // Also guarantee `message` is populated, from a problem's detail when it
    // has one: upstream infrastructure (WAFs, proxies) can return non-2xx with
    // an empty body, which would otherwise short-circuit openapi-fetch (it
    // returns `error: undefined` when Content-Length is 0) and leave consumers
    // with no error to react to.
    const statusMiddleware: Middleware = {
      async onResponse({ response }) {
        if (!response.ok) {
          const body = await response.json().catch(() => ({}))
          const record =
            body && typeof body === 'object'
              ? (body as Record<string, unknown>)
              : {}
          record['status'] = response.status
          if (typeof record['message'] !== 'string' || !record['message']) {
            record['message'] =
              (typeof record['detail'] === 'string' && record['detail']) ||
              response.statusText ||
              `Request failed with status ${response.status}`
          }
          // Strip Content-Length from the original headers — we're replacing
          // the body, and a stale `Content-Length: 0` from an empty upstream
          // response causes openapi-fetch to skip body parsing entirely.
          const headers = new Headers(response.headers)
          headers.delete('content-length')
          return new Response(JSON.stringify(record), {
            status: response.status,
            statusText: response.statusText,
            headers,
          })
        }
        return response
      },
    }
    client.use(statusMiddleware)

    return client
  }
}
