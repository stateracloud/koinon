// SPDX-License-Identifier: Apache-2.0

import type { Server, SignIn } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { formatTime } from '@/lib/providers'

/** The results the MCP sign-in callback sends back in ?mcp_sign_in= (internal/mcpsignin, ResultParam). */
export type McpSignInResult = 'signed_in' | 'signin' | 'expired' | 'denied' | 'issuer_mismatch' | 'revoked' | 'refused' | 'failed' | 'key_refused'

export const mcpSignInResultText: Record<McpSignInResult, string> = {
  signed_in: 'The sign-in is stored. Agents in this org with a grant to the server call it with this account.',
  signin: 'You were not signed in to Koinon. Sign in, then start the MCP sign-in again.',
  expired: 'The sign-in request expired, was already used or was started by another person. Start it again.',
  denied: 'The authorization server did not sign you in because the sign-in was not authorized.',
  issuer_mismatch: 'Koinon refused the answer: it did not come from the authorization server that the sign-in started at.',
  revoked: 'The sign-in of this server was revoked while you signed in. Remove the revoked sign-in, then start again.',
  refused: 'The authorization server refused the sign-in. Try again, or ask the administrator of the server.',
  failed: 'Koinon could not store the sign-in. Try again later.',
  key_refused:
    'The authorization server refused the client assertion: it does not have the RSA key of Koinon that signed it. Upload that key to the authorization server, then sign in again.',
}

/** parseX5tS256 accepts only an x5t#S256: the base64url SHA-256 of a certificate (#1964; KeyParam in internal/mcpsignin). */
export function parseX5tS256(v: unknown): string | undefined {
  return typeof v === 'string' && /^[A-Za-z0-9_-]{43}$/.test(v) ? v : undefined
}

/** parseMcpSignInResult accepts only the known results of the callback. */
export function parseMcpSignInResult(v: unknown): McpSignInResult | undefined {
  return typeof v === 'string' && Object.hasOwn(mcpSignInResultText, v) ? (v as McpSignInResult) : undefined
}

/**
 * signInText is what the UI says about an org sign-in (ADR 0096 A2.2): whose account the agents use, when that
 * person signed in, the advice for a service account, and the park note when the gateway holds no refresh token.
 */
export function signInText(s: SignIn, server: string): { account: string; when: string; advice: string; park?: string } {
  const who = s.signerName || 'a person who is no longer in Koinon'
  return {
    account: `Agents in this org call ${server} with the account that ${who} signed in with at ${s.issuerHost}.`,
    when: `Signed in ${formatTime(s.signedInAt)}.`,
    advice: `Use a dedicated service account at ${s.issuerHost}: every agent with a grant to ${server} acts with this account, and ${s.issuerHost} records each call as made by it.`,
    park: s.renewable ? undefined : `${s.issuerHost} gave no refresh token. Runs park when the access token expires, until a person signs in again.`,
  }
}

/** signInsByServer indexes the sign-ins by server. Only an active sign-in or one that needs a new sign-in shows. */
export function signInsByServer(list: readonly SignIn[]): Map<string, SignIn> {
  const m = new Map<string, SignIn>()
  for (const s of list) {
    if (s.status === 'active' || s.status === 'needs_sign_in') m.set(s.serverId, s)
  }
  return m
}

/** signInStatusText says what the state of a sign-in means for the agents (ADR 0096 section 3, "Storage"). */
export function signInStatusText(status: string): string {
  switch (status) {
    case 'active':
      return 'Agents use it.'
    case 'needs_sign_in':
      return 'A person must sign in again: agents cannot use it.'
    case 'lost':
      return 'The key of its tokens is lost: a person must sign in again.'
    case 'revoked':
      return 'It is revoked and not removed yet: revoke it again to remove it.'
    default:
      return ''
  }
}

/** needsSignIn says a server waits for a sign-in: it asks for one, and the org has no active sign-in to it (issue #1805). */
export function needsSignIn(server: Server, signIn: SignIn | undefined): boolean {
  return server.signInRequired && signIn?.status !== 'active'
}
