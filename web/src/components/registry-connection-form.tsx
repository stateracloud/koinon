// SPDX-License-Identifier: Apache-2.0

import { useState, type FormEvent, type ReactNode } from 'react'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import { Textarea } from '@/components/ui/textarea'
import { LoginScheme, type RegistryConnection } from '@/gen/koinon/registry/v1alpha1/registry_pb'
import type { RegistryConnectionActions } from '@/hooks/use-registry-connection-actions'
import { describeError } from '@/lib/api-error'
import { initialRegistryForm, keepsLogin, needsPlatformAdmin, registryFormats, registryFormErrors, splitList, type RegistryForm } from '@/lib/registry-connections'

export type RegistryConnectionFormProps = {
  /** Set to change that connection; unset to add a new one. */
  connection?: RegistryConnection
  /** platformAdmin is true when the user is a platform admin, who alone can save a port other than 443. */
  platformAdmin: boolean
  actions: Pick<RegistryConnectionActions, 'create' | 'update'>
  onDone: () => void
  onSaved?: (c: RegistryConnection | undefined) => void
}

/**
 * RegistryConnectionForm adds or changes a private package registry of the org (ADR 0139 decision 9, #2005). The
 * password or token is write-only: the field is always empty, a change keeps the stored login unless a new one is
 * typed, and the typed value is cleared from the page as soon as it is sent.
 */
export function RegistryConnectionForm({ connection, platformAdmin, actions, onDone, onSaved }: RegistryConnectionFormProps) {
  const editing = !!connection
  const [f, setF] = useState<RegistryForm>(() => initialRegistryForm(connection))
  const [touched, setTouched] = useState(false)
  const [pending, setPending] = useState(false)
  const [refusal, setRefusal] = useState<string>()
  const set = (p: Partial<RegistryForm>) => setF((cur) => ({ ...cur, ...p }))
  const errors = registryFormErrors(f, connection)
  const err = (k: keyof typeof errors) => (touched ? errors[k] : undefined)
  const keep = keepsLogin(f, connection)
  const portNeedsAdmin = needsPlatformAdmin(f) && !platformAdmin

  async function submit(e: FormEvent) {
    e.preventDefault()
    setTouched(true)
    if (Object.values(errors).some(Boolean)) return
    setPending(true)
    setRefusal(undefined)
    const typed = f.secret
    set({ secret: '' }) // the login leaves this page with the request
    const input = {
      name: f.name.trim(),
      host: f.host.trim().toLowerCase(),
      port: f.port.trim() ? Number(f.port.trim()) : 0,
      pathPrefixes: splitList(f.pathPrefixes),
      formats: f.formats,
      downloadHosts: splitList(f.downloadHosts),
      goHosts: splitList(f.goHosts),
      placeholders: splitList(f.placeholders),
      loginScheme: f.scheme,
      loginUser: f.scheme === LoginScheme.BASIC ? f.user.trim() : '',
      loginSecret: typed,
    }
    try {
      const res = connection ? await actions.update(connection.id, input) : await actions.create(input)
      onSaved?.(res.connection)
      onDone()
    } catch (e2) {
      const message = describeError(e2).message
      setRefusal(typed ? `${message} The password or token was cleared from this page. Type it again.` : message)
    } finally {
      setPending(false)
    }
  }

  const field = (id: string, label: string, control: ReactNode, help: ReactNode, error?: string) => (
    <div className="grid gap-1.5">
      <Label htmlFor={id}>{label}</Label>
      {control}
      {help && (
        <p id={`${id}-help`} className="text-muted-foreground text-xs">
          {help}
        </p>
      )}
      {error && (
        <p id={`${id}-error`} className="text-destructive text-xs">
          {error}
        </p>
      )}
    </div>
  )
  const described = (id: string, error?: string) => ({
    'aria-invalid': !!error,
    'aria-describedby': [`${id}-help`, error && `${id}-error`].filter(Boolean).join(' '),
  })
  const list = (id: string, key: 'pathPrefixes' | 'downloadHosts' | 'goHosts' | 'placeholders', label: string, help: string, placeholder: string) =>
    field(
      id,
      label,
      <Textarea id={id} rows={2} value={f[key]} onChange={(e) => set({ [key]: e.target.value })} placeholder={placeholder} spellCheck={false} {...described(id, err(key as keyof typeof errors))} />,
      help,
      err(key as keyof typeof errors),
    )

  return (
    <form onSubmit={(e) => void submit(e)} aria-label={editing ? `Change the registry ${connection.name}` : 'Add a registry'} className="bg-card grid gap-4 rounded-md border p-4" noValidate>
      <h2 className="text-base font-semibold">{editing ? `Change the registry ${connection.name}` : 'Add a registry'}</h2>
      {field(
        'registry-name',
        'Name',
        <Input id="registry-name" value={f.name} onChange={(e) => set({ name: e.target.value })} autoComplete="off" {...described('registry-name', err('name'))} />,
        'A name for the admins of the org, for example "Artifactory".',
        err('name'),
      )}
      <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_8rem]">
        {field(
          'registry-host',
          'Host',
          <Input id="registry-host" value={f.host} onChange={(e) => set({ host: e.target.value })} placeholder="artifactory.example.com" autoComplete="off" spellCheck={false} {...described('registry-host', err('host'))} />,
          'The DNS name that the package managers use, not an IP address. A name at a private address works only in a range that the platform admin permits for the install.',
          err('host'),
        )}
        {field(
          'registry-port',
          'Port',
          <Input id="registry-port" inputMode="numeric" value={f.port} onChange={(e) => set({ port: e.target.value })} placeholder="443" autoComplete="off" {...described('registry-port', err('port'))} />,
          portNeedsAdmin ? <span className="text-destructive">Only a platform admin can save a port other than 443.</span> : 'Empty is 443.',
          err('port'),
        )}
      </div>
      <fieldset className="grid gap-1.5" aria-describedby={['registry-formats-help', err('formats') && 'registry-formats-error'].filter(Boolean).join(' ')}>
        <legend className="text-sm leading-none font-medium">Package formats</legend>
        <div className="mt-2 grid grid-cols-2 gap-2 sm:grid-cols-4">
          {registryFormats.map((fmt) => {
            const id = `registry-format-${fmt.value}`
            const on = f.formats.includes(fmt.value)
            return (
              <div key={fmt.value} className="flex items-center gap-2">
                <input
                  id={id}
                  type="checkbox"
                  className="accent-primary size-4"
                  checked={on}
                  onChange={(e) => set({ formats: e.target.checked ? [...f.formats, fmt.value].sort((a, b) => a - b) : f.formats.filter((x) => x !== fmt.value) })}
                />
                <Label htmlFor={id} className="font-normal">
                  {fmt.label}
                </Label>
              </div>
            )
          })}
        </div>
        <p id="registry-formats-help" className="text-muted-foreground text-xs">
          The formats that this registry serves to the agents.
        </p>
        {err('formats') && (
          <p id="registry-formats-error" className="text-destructive text-xs">
            {err('formats')}
          </p>
        )}
      </fieldset>
      {list('registry-paths', 'pathPrefixes', 'Path prefixes', 'The paths of the registry that the login is for, one on each line. Empty: every path.', '/artifactory/api/npm/npm-remote/')}
      {list('registry-downloads', 'downloadHosts', 'Download hosts', 'The hosts that the registry sends a download to, one on each line. The agent gets them with no login.', 'cdn.example.com')}
      {list('registry-go', 'goHosts', 'Private Go modules', 'The module path prefixes that Go treats as private (GOPRIVATE), one on each line.', 'example.com/team')}
      {list('registry-placeholders', 'placeholders', 'Token variables', 'The names of the variables that projects read the registry token from, for example in .npmrc, one on each line. The sandbox gets a placeholder under each name, never the login.', 'NPM_TOKEN')}
      <section aria-labelledby="registry-login-title" className="grid gap-4 rounded-md border p-3">
        <h3 id="registry-login-title" className="text-sm font-semibold">
          Login
        </h3>
        <Alert role="note">
          <AlertDescription>
            Use a read-only login. The gateway adds it to the requests of the agents. A registry can return the login, or a token made from it, in an answer, and the agent can read every answer. A read-only login can
            download packages, but it cannot publish or delete them.
          </AlertDescription>
        </Alert>
        {field(
          'registry-scheme',
          'Kind of login',
          <NativeSelect id="registry-scheme" value={f.scheme} onChange={(e) => set({ scheme: Number(e.target.value) as LoginScheme, secret: '' })} aria-describedby="registry-scheme-help">
            <option value={LoginScheme.BASIC}>User name and password or token</option>
            <option value={LoginScheme.BEARER}>Token only (Bearer)</option>
          </NativeSelect>,
          null,
        )}
        {f.scheme === LoginScheme.BASIC &&
          field(
            'registry-user',
            'User name',
            <Input id="registry-user" value={f.user} onChange={(e) => set({ user: e.target.value })} autoComplete="off" spellCheck={false} {...described('registry-user', err('user'))} />,
            'The user name is not secret. Admins of the org can see it.',
            err('user'),
          )}
        {field(
          'registry-secret',
          f.scheme === LoginScheme.BASIC ? 'Password or token' : 'Token',
          <Input id="registry-secret" type="password" value={f.secret} onChange={(e) => set({ secret: e.target.value })} autoComplete="new-password" spellCheck={false} {...described('registry-secret', err('secret'))} />,
          <>
            {keep
              ? 'A login is set. Leave empty to keep it. '
              : connection?.loginLostAt
                ? 'The login is lost with a lost gateway key. Enter it again. '
                : editing
                  ? 'A new host, port, user name or kind of login needs a new password or token. '
                  : ''}
            Koinon encrypts the login to the gateway key when you save it. Only the gateway can read it. Koinon never shows it again, and the agents never get it.
          </>,
          err('secret'),
        )}
      </section>
      <p className="text-muted-foreground text-xs">
        A port other than 443, a private address and a company CA need the platform admin, who permits them for the install.
      </p>
      {refusal && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{refusal}</AlertDescription>
        </Alert>
      )}
      <div className="flex flex-wrap gap-2">
        <Button type="submit" disabled={pending || portNeedsAdmin}>
          {pending ? 'Saving…' : editing ? 'Save changes' : 'Add registry'}
        </Button>
        <Button type="button" variant="outline" onClick={onDone} disabled={pending}>
          Cancel
        </Button>
      </div>
    </form>
  )
}
