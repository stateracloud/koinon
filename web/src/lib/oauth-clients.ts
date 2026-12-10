// SPDX-License-Identifier: Apache-2.0

import { ClientAuthMethod, type OAuthClient } from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'

// The OAuth clients that an org admin enters for MCP sign-in (#1827; ADR 0096 A6.3 and A6.5).

/**
 * oauthRefusalMessage is the exact text of the refusal of a server that asks each user to sign in with OAuth
 * (OAuthMessage in internal/mcpservers/diagnose.go). The refusal carries no structured reason, so the Servers page
 * matches the whole text. A spec in internal/mcpservers/diagnose_test.go keeps the two the same.
 */
export const oauthRefusalMessage =
  'this server asks each user to sign in with OAuth, which Koinon does not support yet (planned for v0.2); use a server that accepts a static token or API key'

/** clientAuthMethods are the client authentication methods that Koinon uses, in the order of the form. */
export const clientAuthMethods = [
  { value: ClientAuthMethod.CLIENT_SECRET_BASIC, label: 'Client secret, in the Authorization header (client_secret_basic)' },
  { value: ClientAuthMethod.CLIENT_SECRET_POST, label: 'Client secret, in the request body (client_secret_post)' },
  { value: ClientAuthMethod.NONE, label: 'None: a public client with PKCE (none)' },
] as const

/** clientAuthLabel is the short name of a client authentication method. */
export function clientAuthLabel(m: ClientAuthMethod): string {
  switch (m) {
    case ClientAuthMethod.NONE:
      return 'none'
    case ClientAuthMethod.CLIENT_SECRET_BASIC:
      return 'client_secret_basic'
    case ClientAuthMethod.CLIENT_SECRET_POST:
      return 'client_secret_post'
    default:
      return 'unknown'
  }
}

/** OAuthClientForm is the state of the client form. secret is write-only: it is never filled from the server. */
export type OAuthClientForm = { issuer: string; clientId: string; auth: ClientAuthMethod; secret: string }

/** initialClientForm is an empty form for a new client of issuer, or the form of client to replace. */
export function initialClientForm(client?: OAuthClient, issuer = ''): OAuthClientForm {
  if (client) return { issuer: client.issuer, clientId: client.clientId, auth: client.auth, secret: '' }
  return { issuer, clientId: '', auth: ClientAuthMethod.CLIENT_SECRET_BASIC, secret: '' }
}

/** keepsSecret says an empty secret field keeps the stored secret of client: it has one and keeps a secret method. */
export function keepsSecret(f: OAuthClientForm, client?: OAuthClient): boolean {
  return !!client?.secretSet && f.auth !== ClientAuthMethod.NONE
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
  if (f.auth === ClientAuthMethod.NONE && f.secret) errors.secret = 'A public client has no client secret. Leave the field empty.'
  if (f.auth !== ClientAuthMethod.NONE && !f.secret && !keepsSecret(f, client)) errors.secret = 'Enter the client secret.'
  return errors
}
