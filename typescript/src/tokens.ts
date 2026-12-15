// Credentials and the hosts they name, which the browser and Node.js both read.

/** Prefix for Parallel Works API keys */
export const API_KEY_PREFIX = 'pwt_'

/**
 * Prefix for opaque access tokens, such as the one `pw auth` saves. Sent as a
 * Bearer token; it names no platform host.
 */
export const OPAQUE_ACCESS_TOKEN_PREFIX = 'pwoa_'

/**
 * Prefix for a workflow run's opaque token. It names its platform host like an
 * API key and is sent as a Bearer token.
 */
export const WORKFLOW_RUN_TOKEN_PREFIX = 'pwwr_'

/** Prefix for an instance agent's opaque token, named and sent like a workflow run's. */
export const INSTANCE_TOKEN_PREFIX = 'pwin_'

/** Prefix for a cluster session's opaque token, named and sent like a workflow run's. */
export const CLUSTER_SESSION_TOKEN_PREFIX = 'pwcs_'

const HOST_NAMING_TOKEN_PREFIXES = [
  WORKFLOW_RUN_TOKEN_PREFIX,
  INSTANCE_TOKEN_PREFIX,
  CLUSTER_SESSION_TOKEN_PREFIX,
]

function hostNamingTokenPrefix(credential: string): string | undefined {
  return HOST_NAMING_TOKEN_PREFIXES.find(prefix =>
    credential.startsWith(prefix)
  )
}

/** Error thrown when credential parsing fails */
export class CredentialError extends Error {
  constructor(message: string) {
    super(message)
    this.name = 'CredentialError'
  }
}

/** Raised when a credential names no platform host and nothing else supplies one. */
export class NoPlatformHostError extends CredentialError {
  constructor(message = 'could not extract platform host from credential') {
    super(message)
    this.name = 'NoPlatformHostError'
  }
}

/** Raised when the pw CLI cannot provide a token for a `pw auth` sign-in and no earlier one is still valid. */
export class SignInExpiredError extends CredentialError {
  constructor(cause: unknown) {
    super(
      `the pw CLI could not provide a token for the pw auth sign-in; run pw auth again, or install pw: ${cause instanceof Error ? cause.message : String(cause)}`
    )
    this.name = 'SignInExpiredError'
  }
}

/**
 * Check if a credential is an API key.
 *
 * API keys start with the prefix "pwt_".
 *
 * @param credential - The credential string to check
 * @returns True if the credential appears to be an API key
 */
export function isApiKey(credential: string): boolean {
  return credential.trim().startsWith(API_KEY_PREFIX)
}

/**
 * Check if a credential is sent as a Bearer token: a JWT, whose three
 * base64-encoded parts are separated by dots, an opaque access token, or a
 * workflow run's, instance's or cluster session's token.
 *
 * @param credential - The credential string to check
 * @returns True if the credential appears to be a token
 */
export function isToken(credential: string): boolean {
  const trimmed = credential.trim()
  if (
    trimmed.startsWith(OPAQUE_ACCESS_TOKEN_PREFIX) ||
    hostNamingTokenPrefix(trimmed) !== undefined
  ) {
    return true
  }
  const parts = trimmed.split('.')
  return parts.length === 3 && !trimmed.startsWith(API_KEY_PREFIX)
}

/**
 * Extract the platform host from an API key or JWT token.
 *
 * For API keys (pwt_xxxx.yyyy) and workflow run, instance and cluster session
 * tokens (pwwr_, pwin_, pwcs_ followed by xxxx.yyyy): decodes the first part
 * after the prefix to get the host
 * For JWT tokens: decodes the payload (second segment) and reads platform_host field
 *
 * @param credential - The API key or JWT token
 * @returns The platform host (e.g., "activate.parallel.works")
 * @throws NoPlatformHostError for an opaque access token, which names no host
 * @throws CredentialError if the credential format is invalid
 */
export function extractPlatformHost(credential: string): string {
  credential = credential.trim()
  if (isApiKey(credential)) {
    return extractHostFromApiKey(credential, API_KEY_PREFIX)
  }
  const prefix = hostNamingTokenPrefix(credential)
  if (prefix !== undefined) {
    return extractHostFromApiKey(credential, prefix)
  }
  if (credential.startsWith(OPAQUE_ACCESS_TOKEN_PREFIX)) {
    throw new NoPlatformHostError()
  }
  if (isToken(credential)) {
    return extractHostFromToken(credential)
  }
  throw new CredentialError('Invalid credential format')
}

function extractHostFromApiKey(apiKey: string, prefix: string): string {
  const withoutPrefix = apiKey.slice(prefix.length)

  // Split by dot
  const dotIndex = withoutPrefix.indexOf('.')
  if (dotIndex === -1) {
    throw new CredentialError('Invalid API key format')
  }

  const encodedHost = withoutPrefix.slice(0, dotIndex)

  // Decode base64 (handle both browser and Node.js)
  let host: string
  try {
    if (typeof atob !== 'undefined') {
      // Browser - handle URL-safe base64
      const normalized = encodedHost.replace(/-/g, '+').replace(/_/g, '/')
      host = atob(normalized)
    } else {
      // Node.js
      host = Buffer.from(encodedHost, 'base64url').toString()
    }
  } catch {
    try {
      // Fallback to standard base64
      if (typeof atob !== 'undefined') {
        host = atob(encodedHost)
      } else {
        host = Buffer.from(encodedHost, 'base64').toString()
      }
    } catch (e) {
      throw new CredentialError(`Could not decode API key host: ${e}`)
    }
  }

  if (!host) {
    throw new CredentialError('No platform host in API key')
  }

  return host
}

function extractHostFromToken(token: string): string {
  const parts = token.split('.')
  if (parts.length !== 3) {
    throw new CredentialError('Invalid JWT format')
  }

  const payload = parts[1]

  // Decode base64url payload
  let payloadJson: string
  try {
    if (typeof atob !== 'undefined') {
      // Browser - handle URL-safe base64
      const normalized = payload!.replace(/-/g, '+').replace(/_/g, '/')
      // Add padding if needed
      const padded = normalized + '='.repeat((4 - (normalized.length % 4)) % 4)
      payloadJson = atob(padded)
    } else {
      // Node.js
      payloadJson = Buffer.from(payload!, 'base64url').toString()
    }
  } catch (e) {
    throw new CredentialError(`Could not decode JWT payload: ${e}`)
  }

  let claims: { platform_host?: string }
  try {
    claims = JSON.parse(payloadJson)
  } catch (e) {
    throw new CredentialError(`Could not parse JWT claims: ${e}`)
  }

  if (!claims.platform_host) {
    throw new CredentialError('No platform_host in JWT claims')
  }

  return claims.platform_host
}
