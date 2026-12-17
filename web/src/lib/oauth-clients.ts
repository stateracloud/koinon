// SPDX-License-Identifier: Apache-2.0

import { AssertionAudience, AssertionKey, ClientAuthMethod, type OAuthClient, type RSAKey } from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'

// The OAuth clients that an org admin enters for MCP sign-in (#1827; ADR 0096 A6.3 and A6.5).

/**
 * oauthRefusalMessage is the exact text of the refusal of a server that asks each user to sign in with OAuth
 * (OAuthMessage in internal/mcpservers/diagnose.go). The refusal carries no structured reason, so the Servers page
 * matches the whole text. A spec in internal/mcpservers/diagnose_test.go keeps the two the same.
 */
export const oauthRefusalMessage =
  'this server asks each user to sign in with OAuth, and MCP sign-in is off on this install; ask the operator to turn it on (api.mcpSignIn.enabled), or use a server that accepts a static token or API key'

/** clientAuthMethods are the client authentication methods that Koinon uses, in the order of the form. */
export const clientAuthMethods = [
  { value: ClientAuthMethod.CLIENT_SECRET_BASIC, label: 'Client secret, in the Authorization header (client_secret_basic)' },
  { value: ClientAuthMethod.CLIENT_SECRET_POST, label: 'Client secret, in the request body (client_secret_post)' },
  { value: ClientAuthMethod.PRIVATE_KEY_JWT, label: 'A client assertion signed with a key of Koinon (private_key_jwt)' },
  { value: ClientAuthMethod.NONE, label: 'None: a public client with PKCE (none)' },
] as const

/** assertionAudiences are the audiences of the client assertions of a private_key_jwt client (#1806). */
export const assertionAudiences = [
  { value: AssertionAudience.ISSUER, label: 'The issuer (the default)' },
  { value: AssertionAudience.TOKEN_ENDPOINT, label: 'The token endpoint (for example Okta, Entra ID, Ory Hydra)' },
] as const

/** assertionKeys are the key types of the client assertions of a private_key_jwt client (#1931). */
export const assertionKeys = [
  { value: AssertionKey.EC, label: 'An EC key, ES256 (the default)' },
  { value: AssertionKey.RSA, label: 'An RSA key, PS256 or RS256 (for example Auth0, Microsoft Entra ID)' },
] as const

/** assertionKeyLabel is the name of the key type of a private_key_jwt client. */
export function assertionKeyLabel(k: AssertionKey): string {
  return k === AssertionKey.RSA ? 'RSA (PS256 or RS256)' : 'EC (ES256)'
}

/**
 * keysToUpload are the next RSA keys that an admin must upload before they become current (#1964): each next RSA key
 * while at least one client signs its client assertions with an RSA key. An authorization server that takes an
 * uploaded key (Auth0, Microsoft Entra ID) refuses the client assertions of a key that it does not have.
 */
export function keysToUpload(clients: readonly OAuthClient[], keys: readonly RSAKey[]): RSAKey[] {
  if (!clients.some((c) => c.assertionKey === AssertionKey.RSA)) return []
  // A next key without a time never becomes current: the rotation replaces it.
  return keys.filter((k) => k.state === 'next' && k.earliestCurrentAt !== undefined)
}

/** rsaKeyFileName is the file name of the public key ('pem') or the certificate ('crt') of an RSA key. */
export function rsaKeyFileName(k: RSAKey, kind: 'pem' | 'crt'): string {
  return `koinon-${k.alg.toLowerCase()}-${k.kid.slice(0, 12)}.${kind}`
}

/** assertionAudienceLabel is the name of the audience of a private_key_jwt client. */
export function assertionAudienceLabel(a: AssertionAudience): string {
  return a === AssertionAudience.TOKEN_ENDPOINT ? 'The token endpoint' : 'The issuer'
}

/** usesSecret says the client authentication method sends a client secret. */
export function usesSecret(m: ClientAuthMethod): boolean {
  return m === ClientAuthMethod.CLIENT_SECRET_BASIC || m === ClientAuthMethod.CLIENT_SECRET_POST
}

/** clientAuthLabel is the short name of a client authentication method. */
export function clientAuthLabel(m: ClientAuthMethod): string {
  switch (m) {
    case ClientAuthMethod.NONE:
      return 'none'
    case ClientAuthMethod.CLIENT_SECRET_BASIC:
      return 'client_secret_basic'
    case ClientAuthMethod.CLIENT_SECRET_POST:
      return 'client_secret_post'
    case ClientAuthMethod.PRIVATE_KEY_JWT:
      return 'private_key_jwt'
    default:
      return 'unknown'
  }
}

/** OAuthClientForm is the state of the client form. secret is write-only: it is never filled from the server. */
export type OAuthClientForm = { issuer: string; clientId: string; auth: ClientAuthMethod; secret: string; audience: AssertionAudience; key: AssertionKey }

/** initialClientForm is an empty form for a new client of issuer, or the form of client to replace. */
export function initialClientForm(client?: OAuthClient, issuer = ''): OAuthClientForm {
  if (client) {
    return {
      issuer: client.issuer,
      clientId: client.clientId,
      auth: client.auth,
      secret: '',
      audience: client.assertionAudience || AssertionAudience.ISSUER,
      key: client.assertionKey || AssertionKey.EC,
    }
  }
  return { issuer, clientId: '', auth: ClientAuthMethod.CLIENT_SECRET_BASIC, secret: '', audience: AssertionAudience.ISSUER, key: AssertionKey.EC }
}

/** keepsSecret says an empty secret field keeps the stored secret of client: it has one and keeps a secret method. */
export function keepsSecret(f: OAuthClientForm, client?: OAuthClient): boolean {
  return !!client?.secretSet && usesSecret(f.auth)
}

/** clientFormErrors checks the form before it is sent. The server checks again. */
export function clientFormErrors(f: OAuthClientForm, client?: OAuthClient): { issuer?: string; clientId?: string; secret?: string } {
  const errors: { issuer?: string; clientId?: string; secret?: string } = {}
  if (!client) {
    let ok = false
    try {
      const u = new URL(f.issuer)
      ok = u.protocol === 'https:' && !u.search && !u.hash && !f.issuer.includes('#') && !f.issuer.includes('?')
    } catch {
      ok = false
    }
    if (!ok) errors.issuer = 'Enter the https URL of the authorization server, with no query or fragment, exactly as its metadata names it.'
  }
  if (!f.clientId.trim()) errors.clientId = 'Enter the client ID that the authorization server issued.'
  if (!usesSecret(f.auth) && f.secret) errors.secret = 'This client has no client secret. Leave the field empty.'
  if (usesSecret(f.auth) && !f.secret && !keepsSecret(f, client)) errors.secret = 'Enter the client secret.'
  return errors
}
