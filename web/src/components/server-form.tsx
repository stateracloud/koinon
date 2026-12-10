// SPDX-License-Identifier: Apache-2.0

import { useState, type FormEvent } from 'react'
import { SignInClientNotice } from '@/components/sign-in-client-notice'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import type { Server } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import type { McpActions } from '@/hooks/use-mcp-actions'
import { describeError } from '@/lib/api-error'
import { oauthRefusalMessage } from '@/lib/oauth-clients'
import { buildCreateRequest, buildUpdateRequest, dataLegs, formErrors, initialForm, initialMode, maxServerNameLength, serverErrorField, serverKinds, toggleLeg, transports, type CredentialMode } from '@/lib/mcp-servers'

export type ServerFormProps = {
  /** Set to edit that server; unset to add one. */
  server?: Server
  actions: Pick<McpActions, 'createServer' | 'updateServer'>
  onDone: () => void
  /** Called with the server's name, and its id (the new id for a new server). */
  onSaved?: (name: string, serverId: string) => void
}

/**
 * ServerForm adds or edits a remote MCP server entered in the UI. The credential is write-only: the
 * field is always empty, an edit keeps the stored one unless a new one is typed or removal is asked
 * for, and the typed value is cleared from the page as soon as it is sent.
 */
export function ServerForm({ server, actions, onDone, onSaved }: ServerFormProps) {
  const editing = !!server
  const [f, setF] = useState(() => initialForm(server))
  const [touched, setTouched] = useState(false)
  const [pending, setPending] = useState(false)
  // oauthUrl is the URL of a server that was refused because it asks each user to sign in with OAuth.
  const [refusal, setRefusal] = useState<{ message: string; field?: 'name' | 'url' | 'credential' | 'ca'; oauthUrl?: string }>()
  const set = (p: Partial<typeof f>) => setF((cur) => ({ ...cur, ...p }))

  const errors = formErrors(f, server)
  const invalid = Object.values(errors).some(Boolean)
  const err = (k: keyof typeof errors) => (touched ? errors[k] : undefined)
  const stored = !!server?.hasCredential && initialMode(server) === f.mode && !f.removeCredential

  async function submit(e: FormEvent) {
    e.preventDefault()
    setTouched(true)
    if (invalid) return
    setPending(true)
    setRefusal(undefined)
    const typed = f.value
    set({ value: '' }) // the secret leaves this page with the request
    try {
      let id = server?.id ?? ''
      if (server) await actions.updateServer(server.id, buildUpdateRequest(server, f))
      else id = (await actions.createServer(buildCreateRequest(f))).server?.id ?? ''
      onSaved?.(server?.name ?? f.name, id)
      onDone()
    } catch (e2) {
      const message = describeError(e2).message
      setRefusal({ message: typed ? `${message} The secret was cleared from this page. Type it again.` : message, field: serverErrorField(message), oauthUrl: message === oauthRefusalMessage ? f.url : undefined })
    } finally {
      setPending(false)
    }
  }

  const refused = (field: 'name' | 'url' | 'credential' | 'ca') => (refusal?.field === field ? refusal.message : undefined)
  const unplaced = refusal && !refusal.field ? refusal.message : undefined
  const describe = (id: string, ...extra: (string | undefined | false)[]) => [`${id}-help`, ...extra.filter(Boolean)].join(' ')

  return (
    <form onSubmit={(e) => void submit(e)} aria-label={editing ? `Edit server ${server.name}` : 'Connect a remote server'} className="bg-card grid gap-4 rounded-md border p-4" noValidate>
      <h2 className="text-base font-semibold">{editing ? `Edit ${server.name}` : 'Server details'}</h2>
      <div className="grid gap-1.5">
        <Label htmlFor="server-name">Name</Label>
        <Input
          id="server-name"
          value={f.name}
          onChange={(e) => set({ name: e.target.value })}
          disabled={editing}
          maxLength={maxServerNameLength}
          autoComplete="off"
          aria-invalid={!!(err('name') || refused('name'))}
          aria-describedby={describe('server-name', err('name') && 'server-name-error', refused('name') && 'server-name-refused')}
        />
        <p id="server-name-help" className="text-muted-foreground text-xs">
          {editing ? 'A server keeps its name.' : `Up to ${maxServerNameLength} lowercase letters, digits and dashes. Agents see its tools under this name.`}
        </p>
        {err('name') && (
          <p id="server-name-error" className="text-destructive text-xs">
            {err('name')}
          </p>
        )}
        {refused('name') && (
          <p id="server-name-refused" role="alert" className="text-destructive text-xs">
            {refused('name')}
          </p>
        )}
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="server-url">URL</Label>
        <Input
          id="server-url"
          type="url"
          inputMode="url"
          value={f.url}
          onChange={(e) => set({ url: e.target.value })}
          autoComplete="off"
          aria-invalid={!!(err('url') || refused('url'))}
          aria-describedby={describe('server-url', err('url') && 'server-url-error', refused('url') && 'server-url-refused')}
        />
        <p id="server-url-help" className="text-muted-foreground text-xs">
          The MCP endpoint. Koinon refuses private, loopback and cluster-internal addresses unless a platform admin allows them, and servers that ask each user to sign in with OAuth.
        </p>
        {err('url') && (
          <p id="server-url-error" className="text-destructive text-xs">
            {err('url')}
          </p>
        )}
        {refused('url') && (
          <p id="server-url-refused" role="alert" className="text-destructive text-xs">
            {refused('url')}
          </p>
        )}
        {/* A server that asks each user to sign in: say whether its authorization server needs a client that an admin enters (#1827). */}
        {refusal?.oauthUrl && <SignInClientNotice url={refusal.oauthUrl} />}
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="server-ca">CA certificate (optional)</Label>
        <textarea
          id="server-ca"
          value={f.caBundle}
          onChange={(e) => set({ caBundle: e.target.value })}
          rows={4}
          spellCheck={false}
          autoComplete="off"
          placeholder="-----BEGIN CERTIFICATE-----"
          className="border-input bg-background w-full rounded-md border px-3 py-2 font-mono text-xs"
          aria-invalid={!!(err('caBundle') || refused('ca'))}
          aria-describedby={describe('server-ca', err('caBundle') && 'server-ca-error', refused('ca') && 'server-ca-refused')}
        />
        <p id="server-ca-help" className="text-muted-foreground text-xs">
          For a server behind a private certificate authority. Only this CA is trusted for this server; leave empty to use the public roots. Certificates only, never a key.
        </p>
        {err('caBundle') && (
          <p id="server-ca-error" className="text-destructive text-xs">
            {err('caBundle')}
          </p>
        )}
        {refused('ca') && (
          <p id="server-ca-refused" role="alert" className="text-destructive text-xs">
            {refused('ca')}
          </p>
        )}
      </div>
      <div className="grid gap-1.5">
        <div className="flex items-center gap-2">
          <input
            id="server-insecure"
            type="checkbox"
            checked={f.insecureSkipVerify}
            onChange={(e) => set({ insecureSkipVerify: e.target.checked })}
            aria-invalid={!!err('insecureSkipVerify')}
            aria-describedby={describe('server-insecure', err('insecureSkipVerify') && 'server-insecure-error')}
          />
          <Label htmlFor="server-insecure">Skip certificate verification (insecure)</Label>
        </div>
        <p id="server-insecure-help" className="text-muted-foreground text-xs">
          Like curl -k. The connection is encrypted, but the server&apos;s identity is not checked. Use it for a test server only.
        </p>
        {f.insecureSkipVerify && (
          <p role="alert" className="text-destructive text-xs">
            Warning: with verification off, Koinon cannot tell this server from an impostor, and the server&apos;s credential can be sent to an impostor.
          </p>
        )}
        {err('insecureSkipVerify') && (
          <p id="server-insecure-error" className="text-destructive text-xs">
            {err('insecureSkipVerify')}
          </p>
        )}
      </div>
      <div className="grid gap-1.5">
        <div className="flex items-center gap-2">
          <input
            id="server-show-unreviewed"
            type="checkbox"
            checked={f.showUnreviewedTools}
            onChange={(e) => set({ showUnreviewedTools: e.target.checked })}
            aria-describedby="server-show-unreviewed-help"
          />
          <Label htmlFor="server-show-unreviewed">Show new tools before review</Label>
        </div>
        <p id="server-show-unreviewed-help" className="text-muted-foreground text-xs">
          Off: agents do not see a new tool of this server until an admin reviews it. On: agents see it at once, as cleaned text. Turn it on only for a server you trust. A tool whose text changed stays hidden until an admin reviews it.
        </p>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="server-transport">Transport</Label>
        <NativeSelect id="server-transport" value={f.transport} onChange={(e) => set({ transport: e.target.value })}>
          {transports.map((t) => (
            <option key={t.value} value={t.value}>
              {t.label}
            </option>
          ))}
        </NativeSelect>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="server-credential-mode">Credential</Label>
        <NativeSelect id="server-credential-mode" value={f.mode} onChange={(e) => set({ mode: e.target.value as CredentialMode, removeCredential: false })}>
          <option value="none">No credential</option>
          <option value="bearer">Bearer token</option>
          <option value="custom">Custom header</option>
        </NativeSelect>
      </div>
      {f.mode === 'custom' && (
        <div className="grid gap-1.5">
          <Label htmlFor="server-header">Header name</Label>
          <Input
            id="server-header"
            value={f.header}
            onChange={(e) => set({ header: e.target.value })}
            placeholder="X-Api-Key"
            autoComplete="off"
            aria-invalid={!!err('header')}
            aria-describedby={err('header') ? 'server-header-error' : undefined}
          />
          {err('header') && (
            <p id="server-header-error" className="text-destructive text-xs">
              {err('header')}
            </p>
          )}
        </div>
      )}
      {f.mode !== 'none' && (
        <div className="grid gap-1.5">
          <Label htmlFor="server-secret">{f.mode === 'bearer' ? 'Token' : 'Header value'}</Label>
          <Input
            id="server-secret"
            type="password"
            value={f.value}
            onChange={(e) => set({ value: e.target.value })}
            autoComplete="new-password"
            spellCheck={false}
            disabled={f.removeCredential}
            aria-invalid={!!(err('value') || refused('credential'))}
            aria-describedby={describe('server-secret', err('value') && 'server-secret-error', refused('credential') && 'server-secret-refused')}
          />
          <p id="server-secret-help" className="text-muted-foreground text-xs">
            {stored
              ? 'A credential is stored. Leave empty to keep it.'
              : server?.credentialLostAt && !f.removeCredential
                ? 'The stored credential was lost with a key-encryption key. Type it again.'
                : f.mode === 'bearer'
                ? 'Sent as Authorization: Bearer <token>.'
                : 'Sent as the value of this header, without a prefix.'}{' '}
            Koinon stores it encrypted and never shows it again. A new credential takes about three minutes to reach the gateway.
          </p>
          {err('value') && (
            <p id="server-secret-error" className="text-destructive text-xs">
              {err('value')}
            </p>
          )}
          {refused('credential') && (
            <p id="server-secret-refused" role="alert" className="text-destructive text-xs">
              {refused('credential')}
            </p>
          )}
        </div>
      )}
      {editing && (server.hasCredential || !!server.credentialLostAt) && (
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={f.removeCredential} onChange={(e) => set({ removeCredential: e.target.checked, value: e.target.checked ? '' : f.value })} />
          Remove credential
        </label>
      )}
      {!editing && (
        <fieldset className="grid gap-2 rounded-md border p-3">
          <legend className="px-1 text-sm font-medium">What this server exposes</legend>
          <div className="grid gap-1.5">
            <Label htmlFor="server-kind">Kind</Label>
            <NativeSelect id="server-kind" value={f.kind} onChange={(e) => set({ kind: e.target.value })}>
              {serverKinds.map((k) => (
                <option key={k.value} value={k.value}>
                  {k.label}
                </option>
              ))}
            </NativeSelect>
          </div>
          {dataLegs.map((l) => (
            <label key={l.value} className="flex items-center gap-2 text-sm" title={l.help}>
              <input type="checkbox" checked={f.legs.includes(l.value)} onChange={(e) => set({ legs: toggleLeg(f.legs, l.value, e.target.checked) })} />
              {l.label}
            </label>
          ))}
          <p className="text-muted-foreground text-xs">The leak guard uses this to decide what the server may receive and return. A server nobody described counts as all of them, so leave a box ticked unless you know the server does not do it.</p>
        </fieldset>
      )}
      {!editing && <p className="text-muted-foreground text-xs">The tools of a new server start in the Ask tier: a human approves each call until you set another tier.</p>}
      {unplaced && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{unplaced}</AlertDescription>
        </Alert>
      )}
      <div className="flex justify-end gap-2">
        <Button type="button" variant="outline" onClick={onDone} disabled={pending}>
          Cancel
        </Button>
        <Button type="submit" disabled={pending}>
          {editing ? 'Save server' : 'Connect server'}
        </Button>
      </div>
    </form>
  )
}
