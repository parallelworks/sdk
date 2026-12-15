import {
  Client as CoreClient,
  type ClientOptions,
  type OpenAPIFetchClient,
} from './core'
import {
  CLIAuth,
  hostForUnnamedCredential,
  loadCredentialConfig,
  type ResolveOptions,
  resolveIdentity,
} from './credentials'
import {
  CredentialError,
  extractPlatformHost,
  isToken,
  NoPlatformHostError,
} from './tokens'
import type { paths } from './types/api'

export {
  acceptLanguageFromEnv,
  type ClientOptions,
  problemTypeUrl,
  USER_AGENT,
} from './core'
export * from './credentials'
export * from './tokens'

export type { paths }
export type { components, operations } from './types/api'
export {
  ApiError,
  codeForStatus,
  FieldError,
  fromResponseBody,
  problemMediaType,
  toApiError,
} from '@parallelworks/problem'

export interface CredentialConfigOptions extends ClientOptions, ResolveOptions {
  /** The pw executable that renews a `pw auth` sign-in, looked up on PATH. */
  cliCommand?: string | undefined
  /** Bounds each run of the pw CLI that renews a `pw auth` sign-in. */
  cliTimeoutMs?: number | undefined
}

function withScheme(host: string): string {
  return host.startsWith('http://') || host.startsWith('https://')
    ? host
    : `https://${host}`
}

/**
 * Parallel Works API Client
 *
 * @example
 * ```ts
 * import { Client } from '@parallelworks/client'
 *
 * // Signed in with `pw auth`: the client asks the pw CLI to renew the token
 * const client = Client.fromCredentialConfig()
 *
 * // Using API Key (Basic Auth) - for unattended jobs such as CI
 * const client = new Client('https://activate.parallel.works')
 *   .withApiKey('pwt_...')
 *
 * // Or let the client extract the host from your credential
 * const client = Client.fromCredential(process.env.PW_API_KEY!)
 *
 * // Make requests
 * const { data, error } = await client.GET('/api/storage')
 * ```
 */
export class Client extends CoreClient {
  /**
   * Create a client using only a credential.
   *
   * The platform host is automatically extracted from the credential:
   * - For API keys and workflow run, instance and cluster session tokens: host
   *   is decoded from the first part after the prefix
   * - For JWT tokens: host is read from the platform_host claim
   * - For access tokens (pwoa_), which name no host: PW_PLATFORM_HOST, else
   *   the server of the credentials file's selected context (Node.js only)
   *
   * @param credential - Your API key or token
   * @param options - Additional client options
   * @returns Configured API client ready to make requests
   * @throws CredentialError if the credential format is invalid
   *
   * @example
   * ```ts
   * // Just pass your credential - no URL needed!
   * const client = Client.fromCredential(process.env.PW_API_KEY!)
   * ```
   */
  static fromCredential(
    credential: string,
    options: ClientOptions = {}
  ): OpenAPIFetchClient {
    let host: string
    try {
      host = extractPlatformHost(credential)
    } catch (e) {
      const fallback =
        e instanceof NoPlatformHostError
          ? hostForUnnamedCredential()
          : undefined
      if (!fallback) {
        throw e
      }
      host = fallback
    }
    return new Client(withScheme(host), options).withCredential(credential)
  }

  /**
   * Create a client from the pw credentials file (Node.js only), picking the
   * credential as the CLI and the Go SDK do: PW_API_KEY, then the `context`
   * option, PW_CONTEXT, and the file's current context.
   *
   * A context signed in with `pw auth` stays signed in: when its access token
   * nears expiry the client runs `pw auth token --print` for a renewed one
   * (see `CLIAuth`), so sign in once and let scripts run. Unattended jobs such
   * as CI should use an API key in PW_API_KEY instead.
   *
   * @example
   * ```ts
   * const client = Client.fromCredentialConfig()
   * const { data } = await client.GET('/api/storage')
   * ```
   */
  static fromCredentialConfig(
    options: CredentialConfigOptions = {}
  ): OpenAPIFetchClient {
    const {
      context,
      platformHost,
      cliCommand,
      cliTimeoutMs,
      ...clientOptions
    } = options
    const config = loadCredentialConfig()
    const { context: name, identity } = resolveIdentity(config, {
      context,
      platformHost,
    })
    const client = new Client(withScheme(identity.server), clientOptions)
    if (identity.apikey) {
      return isToken(identity.apikey)
        ? client.withToken(identity.apikey)
        : client.withApiKey(identity.apikey)
    }
    if (identity.oauth || identity.workload) {
      return client.withTokenProvider(
        new CLIAuth({
          command: cliCommand,
          context: name,
          timeoutMs: cliTimeoutMs,
        })
      )
    }
    if (!identity.token) {
      throw new CredentialError('you must first authenticate using "pw auth"')
    }
    return client.withToken(identity.token)
  }
}

export default Client
