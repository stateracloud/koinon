// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { timestampFromDate } from '@bufbuild/protobuf/wkt'
import { describe, expect, it } from 'vitest'
import { SignInSchema } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { parseMcpSignInResult, signInsByServer, signInText } from '@/lib/mcp-sign-in'

const at = new Date('2026-12-10T09:30:00Z')
const signIn = create(SignInSchema, {
  id: 'si-1',
  serverId: 's-docs',
  issuer: 'https://auth.example.com',
  issuerHost: 'auth.example.com',
  signerName: 'Ada',
  signedInAt: timestampFromDate(at),
  status: 'active',
  renewable: true,
})

describe('signInText', () => {
  it('names the server, the person and the issuer host, and advises a service account', () => {
    const t = signInText(signIn, 'docs')
    expect(t.account).toBe('Agents in this org call docs with the account that Ada signed in with at auth.example.com.')
    expect(t.when).toBe(`Signed in ${at.toLocaleString()}.`)
    expect(t.advice).toMatch(/^Use a dedicated service account at auth\.example\.com/)
    expect(t.park).toBeUndefined()
  })
  it('says that runs park when the gateway holds no refresh token', () => {
    expect(signInText(create(SignInSchema, { ...signIn, renewable: false }), 'docs').park).toBe(
      'auth.example.com gave no refresh token. Runs park when the access token expires, until a person signs in again.',
    )
  })
})

describe('signInsByServer', () => {
  it('keeps the sign-ins that agents use or that need a new sign-in, not the revoked or lost ones', () => {
    const m = signInsByServer([
      signIn,
      create(SignInSchema, { ...signIn, id: 'si-2', serverId: 's-wiki', status: 'needs_sign_in' }),
      create(SignInSchema, { ...signIn, id: 'si-3', serverId: 's-old', status: 'revoked' }),
      create(SignInSchema, { ...signIn, id: 'si-4', serverId: 's-gone', status: 'lost' }),
    ])
    expect([...m.keys()]).toEqual(['s-docs', 's-wiki'])
  })
})

describe('parseMcpSignInResult', () => {
  it('accepts only the results of the callback', () => {
    expect(parseMcpSignInResult('issuer_mismatch')).toBe('issuer_mismatch')
    expect(parseMcpSignInResult('constructor')).toBeUndefined()
    expect(parseMcpSignInResult(['signed_in'])).toBeUndefined()
  })
})
