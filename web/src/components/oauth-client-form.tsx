// SPDX-License-Identifier: Apache-2.0

import { useState, type FormEvent } from 'react'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import { AssertionAudience, AssertionKey, ClientAuthMethod, type OAuthClient } from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'
import type { OAuthClientActions } from '@/hooks/use-oauth-client-actions'
import { describeError } from '@/lib/api-error'
import { assertionAudiences, assertionKeys, clientAuthMethods, clientFormErrors, initialClientForm, keepsSecret, usesSecret } from '@/lib/oauth-clients'

export type OAuthClientFormProps = {
  /** Set to replace that client; unset to enter a new one. */
  client?: OAuthClient
  /** The issuer to fill in for a new client, for example from the Servers page. */
  issuer?: string
  /** The URL of the public keys of private_key_jwt clients, or "" when the install has no https public URL. */
  jwksUrl?: string
  actions: Pick<OAuthClientActions, 'createClient' | 'replaceClient'>
  onDone: () => void
  onSaved?: (client: OAuthClient | undefined) => void
}

/**
 * OAuthClientForm enters or replaces the OAuth client of one authorization server (#1827). The client secret is
 * write-only: the field is always empty, a replace keeps the stored secret unless a new one is typed, and the
 * typed value is cleared from the page as soon as it is sent.
 */
export function OAuthClientForm({ client, issuer, jwksUrl, actions, onDone, onSaved }: OAuthClientFormProps) {
  const replacing = !!client
  const [f, setF] = useState(() => initialClientForm(client, issuer))
  const [touched, setTouched] = useState(false)
  const [pending, setPending] = useState(false)
  const [refusal, setRefusal] = useState<string>()
  const set = (p: Partial<typeof f>) => setF((cur) => ({ ...cur, ...p }))
  const errors = clientFormErrors(f, client)
  const err = (k: keyof typeof errors) => (touched ? errors[k] : undefined)
  const keep = keepsSecret(f, client)
  const hasSecret = usesSecret(f.auth)
  const isKey = f.auth === ClientAuthMethod.PRIVATE_KEY_JWT

  async function submit(e: FormEvent) {
    e.preventDefault()
    setTouched(true)
    if (Object.values(errors).some(Boolean)) return
    setPending(true)
    setRefusal(undefined)
    const typed = f.secret
    set({ secret: '' }) // the secret leaves this page with the request
    const input = {
      clientId: f.clientId.trim(),
      auth: f.auth,
      clientSecret: hasSecret ? typed : '',
      assertionAudience: isKey ? f.audience : AssertionAudience.ISSUER,
      assertionKey: isKey ? f.key : AssertionKey.EC,
    }
    try {
      const res = client ? await actions.replaceClient(client.id, input) : await actions.createClient(f.issuer.trim(), input)
      onSaved?.(res.client)
      onDone()
    } catch (e2) {
      const message = describeError(e2).message
      setRefusal(typed ? `${message} The secret was cleared from this page. Type it again.` : message)
    } finally {
      setPending(false)
    }
  }

  return (
    <form
      onSubmit={(e) => void submit(e)}
      aria-label={replacing ? `Replace the OAuth client of ${client.issuer}` : 'Enter an OAuth client'}
      className="bg-card grid gap-4 rounded-md border p-4"
      noValidate
    >
      <h2 className="text-base font-semibold">{replacing ? `Replace the client of ${client.issuer}` : 'Enter an OAuth client'}</h2>
      <div className="grid gap-1.5">
        <Label htmlFor="oauth-issuer">Issuer</Label>
        <Input
          id="oauth-issuer"
          type="url"
          value={f.issuer}
          onChange={(e) => set({ issuer: e.target.value })}
          disabled={replacing}
          autoComplete="off"
          spellCheck={false}
          aria-invalid={!!err('issuer')}
          aria-describedby={['oauth-issuer-help', err('issuer') && 'oauth-issuer-error'].filter(Boolean).join(' ')}
        />
        <p id="oauth-issuer-help" className="text-muted-foreground text-xs">
          {replacing
            ? 'A client keeps its issuer. For another authorization server, enter a new client.'
            : 'The issuer of the authorization server, exactly as its metadata names it. The org has one client for each issuer.'}
        </p>
        {err('issuer') && (
          <p id="oauth-issuer-error" className="text-destructive text-xs">
            {err('issuer')}
          </p>
        )}
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="oauth-client-id">Client ID</Label>
        <Input
          id="oauth-client-id"
          value={f.clientId}
          onChange={(e) => set({ clientId: e.target.value })}
          autoComplete="off"
          spellCheck={false}
          aria-invalid={!!err('clientId')}
          aria-describedby={err('clientId') ? 'oauth-client-id-error' : undefined}
        />
        {err('clientId') && (
          <p id="oauth-client-id-error" className="text-destructive text-xs">
            {err('clientId')}
          </p>
        )}
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="oauth-auth">Client authentication</Label>
        <NativeSelect id="oauth-auth" value={f.auth} onChange={(e) => set({ auth: Number(e.target.value) as ClientAuthMethod, secret: '' })}>
          {clientAuthMethods.map((m) => (
            <option key={m.value} value={m.value}>
              {m.label}
            </option>
          ))}
        </NativeSelect>
      </div>
      {isKey && (
        <div className="grid gap-1.5">
          <Label htmlFor="oauth-audience">Audience of the client assertion</Label>
          <NativeSelect
            id="oauth-audience"
            value={f.audience}
            onChange={(e) => set({ audience: Number(e.target.value) as AssertionAudience })}
            aria-describedby="oauth-audience-help"
          >
            {assertionAudiences.map((a) => (
              <option key={a.value} value={a.value}>
                {a.label}
              </option>
            ))}
          </NativeSelect>
          <p id="oauth-audience-help" className="text-muted-foreground text-xs">
            Koinon signs each request with a key of its own and has no client secret. Most authorization servers take the issuer. Choose the token endpoint only when the authorization server asks for it; its token
            endpoint must be on the origin of the issuer.
          </p>
          <Label htmlFor="oauth-key">Key of the client assertion</Label>
          <NativeSelect id="oauth-key" value={f.key} onChange={(e) => set({ key: Number(e.target.value) as AssertionKey })} aria-describedby="oauth-key-help">
            {assertionKeys.map((k) => (
              <option key={k.value} value={k.value}>
                {k.label}
              </option>
            ))}
          </NativeSelect>
          {f.key === AssertionKey.RSA ? (
            <p id="oauth-key-help" className="text-xs">
              Upload an RSA key of Koinon to the authorization server: the public key (Auth0) or the certificate (Microsoft Entra ID), from the list of RSA keys on this page. Koinon signs with PS256, or with RS256 when the
              authorization server lists RS256 and not PS256. Upload the current key and the next key. Koinon changes its keys about every 30 days.
            </p>
          ) : jwksUrl ? (
            <p id="oauth-key-help" className="text-xs">
              Register this URL of the public keys at the authorization server (jwks_uri): <span className="font-mono break-all">{jwksUrl}</span>
            </p>
          ) : (
            <p id="oauth-key-help" className="text-destructive text-xs">
              This install has no https public URL, so the authorization server cannot read the public keys of Koinon.
            </p>
          )}
        </div>
      )}
      {hasSecret && (
        <div className="grid gap-1.5">
          <Label htmlFor="oauth-secret">Client secret</Label>
          <Input
            id="oauth-secret"
            type="password"
            value={f.secret}
            onChange={(e) => set({ secret: e.target.value })}
            autoComplete="new-password"
            spellCheck={false}
            aria-invalid={!!err('secret')}
            aria-describedby={['oauth-secret-help', err('secret') && 'oauth-secret-error'].filter(Boolean).join(' ')}
          />
          <p id="oauth-secret-help" className="text-muted-foreground text-xs">
            {keep ? 'A secret is set. Leave empty to keep it. ' : ''}
            Koinon encrypts the secret to the gateway key when you save it. Only the gateway can read it, and Koinon never shows it again.
          </p>
          {err('secret') && (
            <p id="oauth-secret-error" className="text-destructive text-xs">
              {err('secret')}
            </p>
          )}
        </div>
      )}
      {refusal && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{refusal}</AlertDescription>
        </Alert>
      )}
      <div className="flex justify-end gap-2">
        <Button type="button" variant="outline" onClick={onDone} disabled={pending}>
          Cancel
        </Button>
        <Button type="submit" disabled={pending}>
          {replacing ? 'Replace client' : 'Save client'}
        </Button>
      </div>
    </form>
  )
}
